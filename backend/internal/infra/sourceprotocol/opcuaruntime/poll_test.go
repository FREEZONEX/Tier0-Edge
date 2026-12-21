package opcuaruntime

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"backend/internal/domain/sourcehealth"
	"backend/internal/domain/sourcestream"
	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/ua"
	"github.com/stretchr/testify/require"
)

func TestPollFixedPointBatchNegotiation(t *testing.T) {
	for _, tc := range []struct {
		name             string
		advertised       *ua.DataValue
		configured, want int
	}{
		{"smaller than metadata read", variantDataValue(uint32(2)), 20, 2},
		{"zero defaults", variantDataValue(uint32(0)), 0, discoveryBatchSize},
		{"capability absent", nil, 0, discoveryBatchSize},
		{"configured without capability", nil, 12, 12},
		{"configured below server", variantDataValue(uint32(64)), 12, 12},
		{"huge advertised value", variantDataValue(uint32(math.MaxUint32)), 0, 70},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newFakeWatchSession()
			capID := ua.NewNumericNodeID(0, id.Server_ServerCapabilities_OperationLimits_MaxNodesPerRead)
			if tc.advertised != nil {
				s.attributes[nodeIDString(capID)] = map[ua.AttributeID]*ua.DataValue{ua.AttributeIDValue: tc.advertised}
			}
			nodes := make([]string, 70)
			for i := range nodes {
				nodes[i] = fmt.Sprintf("ns=1;s=Temp%d", i)
				addVariable(s, nodes[i], nodes[i], valueAttributes(nodes[i], 23, time.Now()))
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			read := pollSession{s, func(req ...*ua.ReadValueID) ([]*ua.DataValue, error) {
				if tc.advertised != nil {
					n, _ := numericOf(tc.advertised)
					if n > 0 && int64(len(req)) > n {
						return nil, ua.StatusBadTooManyOperations
					}
				}
				return s.Read(ctx, req...)
			}}
			body := Request{Method: "poll", Definition: *watchDefinition(nodes...), PointSchema: true, IncludeReadBatches: true}
			body.Definition.OPCUA.ReadBatchSize = tc.configured
			w := newRecordingWriter()
			done := make(chan error, 1)
			go func() { done <- pollFixedPoints(ctx, read, &body.Definition, body, w) }()
			waitForCondition(t, "last batch", func() bool { return strings.Contains(w.body(), `"unattempted":0`) })
			cancel()
			require.NoError(t, <-done)
			events, batches := pollLines(t, w.body())
			require.GreaterOrEqual(t, len(events), len(nodes))
			require.Equal(t, tc.want, batches[0].Requested)
			last := batches[(len(nodes)-1)/tc.want]
			require.Zero(t, last.Unattempted)
			require.Equal(t, len(nodes), last.CompletedGood+last.Good)
		})
	}
}

type pollSession struct {
	*fakeWatchSession
	read func(...*ua.ReadValueID) ([]*ua.DataValue, error)
}

func (s pollSession) Read(_ context.Context, nodes ...*ua.ReadValueID) ([]*ua.DataValue, error) {
	return s.read(nodes...)
}

type pollLine struct {
	watchEvent
	ReadBatch *sourcehealth.OPCUAReadBatch `json:"readBatch"`
}

func pollLines(t *testing.T, body string) (events []watchEvent, batches []sourcehealth.OPCUAReadBatch) {
	t.Helper()
	for _, text := range strings.Split(strings.TrimSpace(body), "\n") {
		if text == "" {
			continue
		}
		var line pollLine
		require.NoError(t, json.Unmarshal([]byte(text), &line))
		if line.ReadBatch != nil {
			require.Empty(t, line.ResourceRef, "diagnostics must never be published as data")
			batches = append(batches, *line.ReadBatch)
		} else {
			events = append(events, line.watchEvent)
		}
	}
	return events, batches
}

func TestPollBatchesQualityTimeoutAndShortResponse(t *testing.T) {
	points := make([]*discoveredPoint, 266)
	for i := range points {
		node := fmt.Sprintf("ns=1;i=%d", i+1)
		points[i] = &discoveredPoint{resource: &sourcestream.NativeResource{
			ID: "opcua:" + node, Metadata: map[string]any{"nodeId": node, "namespaceUri": "urn:test"},
		}}
	}
	for _, tc := range []struct {
		name   string
		second []*ua.DataValue
		err    error
	}{
		{"service timeout", nil, ua.StatusBadTimeout},
		{"short response", []*ua.DataValue{variantDataValue(int32(7)), nil, {Status: ua.StatusBadTimeout}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			session := pollSession{read: func(nodes ...*ua.ReadValueID) ([]*ua.DataValue, error) {
				calls++
				if calls == 2 {
					return tc.second, tc.err
				}
				values := make([]*ua.DataValue, len(nodes))
				for i := range values {
					values[i] = variantDataValue(int32(1))
				}
				values[0] = &ua.DataValue{Status: ua.StatusBadTimeout}
				values[1] = &ua.DataValue{Status: ua.StatusUncertain}
				return values, nil
			}}
			w := newRecordingWriter()
			err := sampleDiscoveryPoints(context.Background(), session, points, Request{Method: "poll", IncludeReadBatches: true}, nil, "opcua:root", 32, w)
			require.Error(t, err)
			require.Equal(t, 2, calls)
			events, batches := pollLines(t, w.body())
			require.Len(t, batches, 2)
			a, b := batches[0], batches[1]
			require.Equal(t, []int{266, 1, 32, 32, 30, 1, 1, 0, 234}, []int{a.Total, a.BatchNumber, a.Requested, a.Returned, a.Good, a.Bad, a.Uncertain, a.Unknown, a.Unattempted})
			require.Equal(t, 30, b.CompletedGood)
			require.Equal(t, 202, b.Unattempted)
			require.Contains(t, string(events[0].Data), `"statusCode":"BadTimeout"`)
			require.Contains(t, string(events[1].Data), `"statusCode":"Uncertain"`)
			require.Contains(t, string(events[2].Data), `"good":true`)
			if tc.err != nil {
				require.ErrorIs(t, err, ua.StatusBadTimeout)
				require.Equal(t, "BadTimeout", b.StatusCode)
				require.Nil(t, b.ResponseHeaderObserved)
				require.Equal(t, 32, b.Unknown)
				require.Zero(t, b.Bad)
				require.Len(t, events, 32)
			} else {
				require.NotNil(t, b.ResponseHeaderObserved)
				require.True(t, *b.ResponseHeaderObserved)
				require.Equal(t, []int{2, 1, 1, 30}, []int{b.Returned, b.Good, b.Bad, b.Unknown})
				require.Len(t, events, 34)
			}
		})
	}
}

func TestFixedPollResolvesNamespaceAndSamplesUnchangedValues(t *testing.T) {
	s := newFakeWatchSession()
	s.namespaces = []string{"urn:standard", "urn:another", "urn:test"}
	const declared = "ns=1;s=Temp"
	const actual = "ns=2;s=Temp"
	addVariable(s, actual, "Temperature", valueAttributes("Temperature", 23, time.Now()))
	offline := nodeAttributes("Offline I/O")
	offline[ua.AttributeIDValue] = &ua.DataValue{Status: ua.StatusBadNoCommunication}
	addVariable(s, "ns=2;s=Offline", "Offline I/O", offline)
	body := Request{Method: "poll", Definition: *watchDefinition(declared, "ns=1;s=Offline"), SourceID: 4, PointIdentity: true, PointSchema: true, NamespaceURIs: map[string]string{"1": "urn:test"}, IncludeReadBatches: true}
	w := newRecordingWriter()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- pollFixedPoints(ctx, s, &body.Definition, body, w) }()
	waitForCondition(t, "at least two polls on an unchanged point", func() bool {
		return strings.Count(w.body(), `"readBatch"`) >= 2
	})
	cancel()
	require.NoError(t, <-done)
	events, batches := pollLines(t, w.body())
	require.GreaterOrEqual(t, len(events), 4)
	require.Equal(t, 1, batches[0].Good)
	require.Equal(t, 1, batches[0].Bad)
	require.Contains(t, string(events[1].Data), `"statusCode":"BadNoCommunication"`)
	require.Contains(t, string(events[1].Data), `"value":null`)
	require.Equal(t, "opcua:"+declared, events[0].ResourceRef)
	require.Contains(t, string(events[0].Data), `"nodeId":"`+actual+`"`)
	var first, second struct {
		SampleTime      int64
		SourceTimestamp string
	}
	require.NoError(t, json.Unmarshal(events[0].Data, &first))
	require.NoError(t, json.Unmarshal(events[2].Data, &second))
	require.Greater(t, second.SampleTime, first.SampleTime)
	require.Equal(t, first.SourceTimestamp, second.SourceTimestamp)
	require.Nil(t, s.sub, "poll must not open a subscription")
	body.NamespaceIndexPinned = true
	err := pollFixedPoints(context.Background(), s, &body.Definition, body, newRecordingWriter())
	require.EqualError(t, err, codeResourceScope)
}

func TestFixedPollDeletedPointDoesNotBlockPeersOrRecovery(t *testing.T) {
	s := newFakeWatchSession()
	const missing = "ns=1;s=Repair"
	const healthy = "ns=1;s=Temp"
	addVariable(s, healthy, "Temperature", valueAttributes("Temperature", 17, time.Now()))
	body := Request{Method: "poll", Definition: *watchDefinition(missing, healthy), PointIdentity: true, PointSchema: true, IncludeReadBatches: true}
	w := newRecordingWriter()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- pollFixedPoints(ctx, s, &body.Definition, body, w) }()
	waitForCondition(t, "first batch", func() bool { return strings.Contains(w.body(), `"readBatch"`) })
	first, batches := pollLines(t, w.body())
	require.Equal(t, 1, batches[0].Good)
	require.Equal(t, 1, batches[0].Bad)
	require.Contains(t, string(first[0].Data), `"statusCode":"BadNodeIdUnknown"`)
	require.NotContains(t, string(first[0].Data), `"sampleSchema":`)
	require.Contains(t, string(first[1].Data), `"value":17`)
	// Restore the point without reconnecting or redeploying.
	addVariable(s, missing, "Repaired", valueAttributes("Repaired", 91, time.Now()))
	waitForCondition(t, "restored point", func() bool { return strings.Contains(w.body(), `"value":91`) })
	cancel()
	require.NoError(t, <-done)
	events, _ := pollLines(t, w.body())
	for _, event := range events {
		if strings.Contains(string(event.Data), `"value":91`) {
			require.Contains(t, string(event.Data), `"statusCode":"Good"`)
			require.Contains(t, string(event.Data), `"sampleSchema"`)
			return
		}
	}
	t.Fatal("restored point did not return its typed value")
}

func TestFixedPollMetadataServiceFailureDoesNotFabricatePointQuality(t *testing.T) {
	s := newFakeWatchSession()
	body := Request{Method: "poll", Definition: *watchDefinition("ns=1;s=Temp"), IncludeReadBatches: true}
	for _, status := range []ua.StatusCode{ua.StatusBadTimeout, ua.StatusBadNodeIDUnknown} {
		c := pollSession{s, func(nodes ...*ua.ReadValueID) ([]*ua.DataValue, error) {
			if nodes[0].AttributeID == ua.AttributeIDDisplayName {
				return nil, status
			}
			return s.Read(context.Background(), nodes...)
		}}
		w := newRecordingWriter()
		err := pollFixedPoints(context.Background(), c, &body.Definition, body, w)
		require.ErrorIs(t, err, status)
		require.Empty(t, w.body())
	}
}

func TestFixedPollDeniedMetadataPreservesActualValueQuality(t *testing.T) {
	s := newFakeWatchSession()
	const denied = "ns=1;s=HiddenMetadata"
	const changed = "ns=1;s=ChangedType"
	const unsupported = "ns=1;s=Unsupported"
	attrs := valueAttributes("Hidden metadata", 14, time.Now())
	attrs[ua.AttributeIDDisplayName] = &ua.DataValue{Status: ua.StatusBadUserAccessDenied}
	addVariable(s, denied, "Hidden metadata", attrs)
	changedAttrs := nodeAttributes("Changed type") // declared Double
	changedAttrs[ua.AttributeIDValue] = variantDataValue("raw")
	addVariable(s, changed, "Changed type", changedAttrs)
	unsupportedAttrs := valueAttributes("Unsupported", 47, time.Now())
	unsupportedAttrs[ua.AttributeIDDataType] = variantDataValue(ua.NewNumericNodeID(0, uint32(ua.TypeIDUint64)))
	addVariable(s, unsupported, "Unsupported", unsupportedAttrs)
	body := Request{Method: "poll", Definition: *watchDefinition(denied, changed, unsupported), PointIdentity: true, PointSchema: true, IncludeReadBatches: true}
	w := newRecordingWriter()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- pollFixedPoints(ctx, s, &body.Definition, body, w) }()
	waitForCondition(t, "two read results", func() bool { return strings.Count(w.body(), `"readBatch"`) >= 2 })
	cancel()
	require.NoError(t, <-done)
	events, batches := pollLines(t, w.body())
	require.Equal(t, 3, batches[0].Good)
	require.Empty(t, batches[0].StatusCode)
	require.Contains(t, string(events[0].Data), `"statusCode":"Good"`)
	require.Contains(t, string(events[0].Data), `"value":14`)
	require.Contains(t, string(events[0].Data), `"sampleSchemaStatus":"unavailable"`)
	require.Contains(t, string(events[0].Data), `BadUserAccessDenied`)
	require.NotContains(t, string(events[0].Data), `"sampleSchema":`)
	require.Contains(t, string(events[1].Data), `"value":"raw"`)
	require.Contains(t, string(events[1].Data), `"sampleSchemaStatus":"incompatibleValue"`)
	require.Contains(t, string(events[2].Data), `"sampleSchemaStatus":"unsupported"`)
	require.Contains(t, string(events[2].Data), `"value":47`)
}

func TestPollOnceFinishesEmptyRound(t *testing.T) {
	s := newFakeWatchSession()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	body := Request{Method: "poll", PollOnce: true, Definition: *watchDefinition("ns=2;s=temperature")}
	scheduled := body
	scheduled.PollOnce = false
	manualKey, err := watchKeyOf(body)
	require.NoError(t, err)
	scheduledKey, err := watchKeyOf(scheduled)
	require.NoError(t, err)
	require.NotEqual(t, scheduledKey, manualKey)
	w := newRecordingWriter()
	loads := 0
	err = pollPoints(ctx, s, body, nil, "", time.Hour, func(session) ([]*discoveredPoint, error) { loads++; return nil, nil }, w)
	require.NoError(t, err)
	require.NoError(t, ctx.Err())
	require.Equal(t, 1, loads)
	require.Equal(t, "1", w.Header().Get("X-Tier0-Poll-Once"))
}
