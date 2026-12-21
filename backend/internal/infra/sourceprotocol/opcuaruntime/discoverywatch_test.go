package opcuaruntime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"backend/internal/domain/sourcestream"
	"github.com/gopcua/opcua/ua"
	"github.com/stretchr/testify/require"
)

// addDiscoveryRoot registers the rule's root object in the attribute table.
func addDiscoveryRoot(session *fakeWatchSession, id string) {
	addVariable(session, id, "Line", map[ua.AttributeID]*ua.DataValue{
		ua.AttributeIDDisplayName: variantDataValue(&ua.LocalizedText{Text: "Line"}),
		ua.AttributeIDNodeClass:   variantDataValue(uint32(ua.NodeClassObject)),
	})
}

// addChild links a child below the parent for the discovery browse and gives
// the child its describe() attributes.
func addChild(session *fakeWatchSession, parentID, childID, name string, attrs map[ua.AttributeID]*ua.DataValue) {
	nodeID, err := parseNodeID(childID)
	if err != nil {
		panic(err)
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	session.children[parentID] = append(session.children[parentID], &ua.ReferenceDescription{
		ReferenceTypeID: ua.NewNumericNodeID(0, refHierarchicalReferences),
		IsForward:       true,
		NodeID:          &ua.ExpandedNodeID{NodeID: nodeID},
		BrowseName:      &ua.QualifiedName{NamespaceIndex: 1, Name: name},
		DisplayName:     &ua.LocalizedText{EncodingMask: ua.LocalizedTextText, Text: name},
		NodeClass:       ua.NodeClassVariable,
	})
	session.attributes[childID] = attrs
}

func discoveryRule() *sourcestream.OPCUADiscoveryRule {
	return &sourcestream.OPCUADiscoveryRule{
		Root:         "ns=1;s=Line",
		NamespaceURI: "urn:test",
		Prefix:       "Temp",
		ValueType:    "number",
		IntervalMs:   1000,
		AutoInclude:  true,
	}
}

func discoveryBody(rule *sourcestream.OPCUADiscoveryRule, pointSchema bool) Request {
	return Request{
		SourceID:    52,
		PointSchema: pointSchema,
		Discovery:   rule,
		Definition:  *watchDefinition("ns=1;s=Line"),
	}
}

func valueAttributes(name string, v float64, stamp time.Time) map[ua.AttributeID]*ua.DataValue {
	attrs := nodeAttributes(name)
	attrs[ua.AttributeIDValue] = &ua.DataValue{
		EncodingMask:    ua.DataValueValue | ua.DataValueStatusCode | ua.DataValueSourceTimestamp | ua.DataValueServerTimestamp,
		Value:           ua.MustVariant(v),
		Status:          ua.StatusOK,
		SourceTimestamp: stamp,
		ServerTimestamp: stamp,
	}
	return attrs
}

func stringAttributes(name string, text string, stamp time.Time) map[ua.AttributeID]*ua.DataValue {
	attrs := nodeAttributes(name)
	attrs[ua.AttributeIDDataType] = variantDataValue(ua.NewNumericNodeID(0, 12))
	attrs[ua.AttributeIDValue] = &ua.DataValue{
		EncodingMask:    ua.DataValueValue | ua.DataValueStatusCode | ua.DataValueSourceTimestamp | ua.DataValueServerTimestamp,
		Value:           ua.MustVariant(text),
		Status:          ua.StatusOK,
		SourceTimestamp: stamp,
		ServerTimestamp: stamp,
	}
	return attrs
}

func TestDiscoveryWatchRuleValidation(t *testing.T) {
	session := newFakeWatchSession()
	addDiscoveryRoot(session, "ns=1;s=Line")
	cases := map[string]func(rule *sourcestream.OPCUADiscoveryRule, body *Request){
		"unknown sampling method": func(rule *sourcestream.OPCUADiscoveryRule, body *Request) {
			body.Method = "snapshot"
		},
		"unknown value type": func(rule *sourcestream.OPCUADiscoveryRule, body *Request) {
			rule.ValueType = "numeric"
		},
		"declared without point schema": func(rule *sourcestream.OPCUADiscoveryRule, body *Request) {
			rule.ValueType = "declared"
			body.PointSchema = false
		},
		"empty node ids": func(rule *sourcestream.OPCUADiscoveryRule, body *Request) {
			body.Definition = *watchDefinition()
		},
		"two node ids": func(rule *sourcestream.OPCUADiscoveryRule, body *Request) {
			body.Definition = *watchDefinition("ns=1;s=Line", "ns=1;s=Other")
		},
		"node ids off the rule root": func(rule *sourcestream.OPCUADiscoveryRule, body *Request) {
			body.Definition = *watchDefinition("ns=1;s=Other")
		},
		"short interval": func(rule *sourcestream.OPCUADiscoveryRule, body *Request) {
			rule.IntervalMs = 999
		},
		"long interval": func(rule *sourcestream.OPCUADiscoveryRule, body *Request) {
			rule.IntervalMs = 86400001
		},
		"empty namespace": func(rule *sourcestream.OPCUADiscoveryRule, body *Request) {
			rule.NamespaceURI = ""
		},
	}
	for name, mutate := range cases {
		rule := discoveryRule()
		body := discoveryBody(rule, true)
		mutate(rule, &body)
		writer := newRecordingWriter()
		done := make(chan error, 1)
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			done <- discoveryWatch(ctx, session, body, writer)
		}()
		var err error
		select {
		case err = <-done:
		case <-time.After(3 * time.Second):
			cancel()
			t.Fatalf("%s: discoveryWatch kept running for an invalid rule", name)
		}
		cancel()
		if !isProtocolFailure(err) {
			t.Fatalf("%s: discoveryWatch returned %v", name, err)
		}
		if writer.headWritten() {
			t.Fatalf("%s: response head moved for an invalid rule", name)
		}
	}
}

func TestDiscoveryWatchMissingNamespace(t *testing.T) {
	session := newFakeWatchSession()
	addDiscoveryRoot(session, "ns=1;s=Line")
	rule := discoveryRule()
	rule.NamespaceURI = "urn:missing"
	writer := newRecordingWriter()
	err := discoveryWatch(context.Background(), session, discoveryBody(rule, false), writer)
	if !isProtocolFailure(err) {
		t.Fatalf("discoveryWatch returned %v", err)
	}
	if writer.headWritten() {
		t.Fatal("response head moved for a missing namespace")
	}
}

func TestDiscoveryWatchRootNotAnObject(t *testing.T) {
	session := newFakeWatchSession()
	addVariable(session, "ns=1;s=Line", "Line", nodeAttributes("Line"))
	writer := newRecordingWriter()
	err := discoveryWatch(context.Background(), session, discoveryBody(discoveryRule(), false), writer)
	if !isProtocolFailure(err) {
		t.Fatalf("discoveryWatch returned %v", err)
	}
	if writer.headWritten() {
		t.Fatal("response head moved for an invalid root")
	}
}

func TestDiscoveryWatchScansAndSamples(t *testing.T) {
	session := newFakeWatchSession()
	addDiscoveryRoot(session, "ns=1;s=Line")
	stamp := time.Date(2026, 10, 1, 1, 2, 3, 0, time.UTC)
	addChild(session, "ns=1;s=Line", "ns=1;s=Temp1", "Temp1", valueAttributes("Temp1", 21.5, stamp))
	addChild(session, "ns=1;s=Line", "ns=1;s=TempText", "TempText", stringAttributes("TempText", "text", stamp))
	addChild(session, "ns=1;s=Line", "ns=1;s=Pressure", "Pressure", valueAttributes("Pressure", 3.2, stamp))
	addChild(session, "ns=1;s=Line", "ns=1;s=Folder", "Folder", map[ua.AttributeID]*ua.DataValue{
		ua.AttributeIDDisplayName: variantDataValue(&ua.LocalizedText{Text: "Folder"}),
		ua.AttributeIDNodeClass:   variantDataValue(uint32(ua.NodeClassObject)),
	})
	addChild(session, "ns=1;s=Line", "ns=1;s=Other", "Other", valueAttributes("Other", 9, stamp))

	writer := newRecordingWriter()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- discoveryWatch(ctx, session, discoveryBody(discoveryRule(), false), writer)
	}()
	waitForHead(t, writer)
	// Only the Temp-prefixed numeric points pass the rule; TempText fails the
	// value type, Pressure and the folder fail the prefix.
	waitForCondition(t, "one sampled event", func() bool {
		return len(readEvents(t, writer.body())) == 1
	})

	events := readEvents(t, writer.body())
	var data struct {
		RecordID     string          `json:"recordId"`
		NodeID       string          `json:"nodeId"`
		NamespaceUri string          `json:"namespaceUri"`
		SampleTime   int64           `json:"sampleTime"`
		Value        json.RawMessage `json:"value"`
		Good         bool            `json:"good"`
		StatusCode   string          `json:"statusCode"`
	}
	if err := json.Unmarshal(events[0].Data, &data); err != nil {
		t.Fatalf("data: %v", err)
	}
	if events[0].ResourceRef != "opcua:ns=1;s=Line" {
		t.Fatalf("resourceRef: got %q", events[0].ResourceRef)
	}
	if data.NodeID != "ns=1;s=Temp1" {
		t.Fatalf("sampled point: got %q", data.NodeID)
	}
	if !data.Good || data.StatusCode != "Good" {
		t.Fatalf("quality: %+v", data)
	}
	if data.NamespaceUri != "urn:test" {
		t.Fatalf("namespaceUri: %q", data.NamespaceUri)
	}
	if data.SampleTime != stamp.UnixMilli() {
		t.Fatalf("sampleTime: %d", data.SampleTime)
	}
	if string(data.Value) != "21.5" {
		t.Fatalf("value: %s", data.Value)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("discoveryWatch returned %v", err)
	}
}

func TestDiscoveryWatchRoutesFromCurrentRoot(t *testing.T) {
	s := newFakeWatchSession()
	s.namespaces = []string{"http://opcfoundation.org/UA/", "urn:machine", "urn:test"}
	rule := discoveryRule()
	// The rule was saved with ns=1. The server now exposes its root at ns=2.
	const root = "ns=2;s=Line"
	addDiscoveryRoot(s, root)
	link := func(parent string, child *ua.NodeID, class ua.NodeClass, name string) {
		s.children[parent] = append(s.children[parent], replayReference(child, class, name))
	}
	link(root, ua.NewStringNodeID(1, "Station"), ua.NodeClassObject, "Station")
	link(root, ua.NewStringNodeID(2, "Other"), ua.NodeClassObject, "Other")
	const station = "ns=1;s=Station"
	link(station, ua.NewStringNodeID(2, "Line"), ua.NodeClassObject, "Cycle")
	addChild(s, station, "ns=2;s=Temp", "Temperature", valueAttributes("Temperature", 23, time.Now()))
	link("ns=2;s=Other", ua.NewStringNodeID(2, "Temp"), ua.NodeClassVariable, "Temperature")
	scan := func() []*discoveredPoint {
		t.Helper()
		points, err := scanDiscoveryPoints(context.Background(), s, 52, rule, true, nil, nil)
		require.NoError(t, err)
		return points
	}
	require.Empty(t, scan())
	rule.Recursive = true
	first := scan()
	require.Len(t, first, 1)
	addChild(s, station, "ns=2;s=Temp2", "Temperature2", valueAttributes("Temperature2", 25, time.Now()))
	points := scan()
	require.Len(t, points, 2)
	writer := newRecordingWriter()
	require.NoError(t, sampleDiscoveryPoints(context.Background(), s, points, Request{PointSchema: true}, nil, "opcua:"+rule.Root, discoveryBatchSize, writer))
	events := readEvents(t, writer.body())
	require.Len(t, events, 2)
	for i, event := range events {
		var data struct {
			NodeID     string                `json:"nodeId"`
			FolderPath []discoveryFolderItem `json:"folderPath"`
		}
		require.NoError(t, json.Unmarshal(event.Data, &data))
		require.Equal(t, []string{"ns=2;s=Temp", "ns=2;s=Temp2"}[i], data.NodeID)
		require.Equal(t, []discoveryFolderItem{
			{ID: root, Name: "Line", NamespaceURI: "urn:test"},
			{ID: station, Name: "Station", NamespaceURI: "urn:machine"},
		}, data.FolderPath)
		require.Equal(t, "opcua:ns=1;s=Line", event.ResourceRef)
	}
}

func TestDiscoveryRuleFolderLimitRejectsWholeScan(t *testing.T) {
	s := newFakeWatchSession()
	rule := discoveryRule()
	rule.Recursive = true
	addDiscoveryRoot(s, rule.Root)
	addChild(s, rule.Root, "ns=1;s=Temp", "Temperature", valueAttributes("Temperature", 23, time.Now()))
	for i := range maxDiscoveryRuleNodes {
		folder := ua.NewNumericNodeID(1, uint32(i))
		s.children[rule.Root] = append(s.children[rule.Root], replayReference(folder, ua.NodeClassObject, "Folder"))
	}
	points, err := scanDiscoveryPoints(context.Background(), s, 52, rule, true, nil, nil)
	require.Nil(t, points)
	require.EqualError(t, err, "SourceStream.opcuaRuleLimit")
}

func TestDiscoveryRulePointLimit(t *testing.T) {
	s := newFakeWatchSession()
	rule := discoveryRule()
	rootID, err := parseNodeID(rule.Root)
	require.NoError(t, err)
	root := &discoveryFolder{nodeID: rootID, item: discoveryFolderItem{ID: rule.Root}}
	refs := make([]*ua.ReferenceDescription, maxDiscoveryRuleNodes+1)
	for i := range refs {
		refs[i] = replayReference(ua.NewNumericNodeID(1, uint32(i)), ua.NodeClassVariable, "Temperature")
	}
	s.children[rule.Root] = refs[:maxDiscoveryRuleNodes]
	candidates, err := discoveryCandidates(context.Background(), s, root, s.namespaces, rule)
	require.NoError(t, err)
	require.Len(t, candidates, maxDiscoveryRuleNodes)
	s.children[rule.Root] = refs
	candidates, err = discoveryCandidates(context.Background(), s, root, s.namespaces, rule)
	require.Nil(t, candidates)
	require.EqualError(t, err, "SourceStream.opcuaRuleLimit")
}

func TestDiscoveryWatchApprovalList(t *testing.T) {
	session := newFakeWatchSession()
	addDiscoveryRoot(session, "ns=1;s=Line")
	stamp := time.Now()
	addChild(session, "ns=1;s=Line", "ns=1;s=Temp1", "Temp1", valueAttributes("Temp1", 21.5, stamp))
	addChild(session, "ns=1;s=Line", "ns=1;s=Temp2", "Temp2", valueAttributes("Temp2", 22.5, stamp))
	rule := discoveryRule()
	rule.AutoInclude = false
	key := string(mustJSON([]string{"urn:test", "s=Temp1"}))
	rule.Approved = []string{key}

	writer := newRecordingWriter()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- discoveryWatch(ctx, session, discoveryBody(rule, false), writer)
	}()
	waitForHead(t, writer)
	waitForCondition(t, "one sampled event", func() bool {
		return len(readEvents(t, writer.body())) == 1
	})
	events := readEvents(t, writer.body())
	var data struct {
		NodeID   string `json:"nodeId"`
		RecordID string `json:"recordId"`
	}
	if err := json.Unmarshal(events[0].Data, &data); err != nil {
		t.Fatalf("data: %v", err)
	}
	if data.NodeID != "ns=1;s=Temp1" {
		t.Fatalf("approved point: got %q", data.NodeID)
	}
	digest := sha256Sum([]byte(string(mustJSON([]any{int64(52), key}))))
	if data.RecordID != digest {
		t.Fatalf("recordId: got %q want %q", data.RecordID, digest)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("discoveryWatch returned %v", err)
	}
}

func TestDiscoveryWatchBatchesReads(t *testing.T) {
	session := newFakeWatchSession()
	addDiscoveryRoot(session, "ns=1;s=Line")
	stamp := time.Now()
	names := []string{}
	for i := 0; i < 40; i++ {
		id := "ns=1;s=Temp" + strconv.Itoa(i)
		names = append(names, id)
		addChild(session, "ns=1;s=Line", id, "Temp"+strconv.Itoa(i), valueAttributes("Temp"+strconv.Itoa(i), float64(i), stamp))
	}
	writer := newRecordingWriter()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- discoveryWatch(ctx, session, discoveryBody(discoveryRule(), false), writer)
	}()
	waitForCondition(t, "40 sampled events", func() bool {
		return len(readEvents(t, writer.body())) == 40
	})
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("discoveryWatch returned %v", err)
	}
	var batches []int
	session.mu.Lock()
	for _, call := range session.reads {
		if len(call) > 1 && call[0].AttributeID == ua.AttributeIDValue {
			batches = append(batches, len(call))
		}
	}
	session.mu.Unlock()
	if len(batches) != 2 || batches[0] != 32 || batches[1] != 8 {
		t.Fatalf("read batches: %v", batches)
	}
}

func TestDiscoveryWatchRescan(t *testing.T) {
	session := newFakeWatchSession()
	addDiscoveryRoot(session, "ns=1;s=Line")
	stamp := time.Now()
	addChild(session, "ns=1;s=Line", "ns=1;s=Temp1", "Temp1", valueAttributes("Temp1", 21.5, stamp))
	writer := newRecordingWriter()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- discoveryWatch(ctx, session, discoveryBody(discoveryRule(), false), writer)
	}()
	waitForHead(t, writer)
	waitForCondition(t, "first sample", func() bool {
		return len(readEvents(t, writer.body())) == 1
	})
	// A point added later joins on the next scan.
	addChild(session, "ns=1;s=Line", "ns=1;s=Temp2", "Temp2", valueAttributes("Temp2", 22.5, stamp))
	waitForCondition(t, "resampled point", func() bool {
		events := readEvents(t, writer.body())
		for _, event := range events {
			if strings.Contains(string(event.Data), "ns=1;s=Temp2") {
				return true
			}
		}
		return false
	})
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("discoveryWatch returned %v", err)
	}
}

func TestExactDiscoveryScalarTypes(t *testing.T) {
	for _, id := range []int{1, 2, 3, 4, 5, 6, 7, 8, 10, 11, 12, 13} {
		filter := "i=" + strconv.Itoa(id)
		types := discoveryScalarTypes(filter)
		require.Equal(t, []ua.TypeID{ua.TypeID(id)}, types)
		metadata := map[string]any{"dataType": "ns=0;" + filter, "valueRank": int32(-1), "sampleKind": "scalar", "sampleSchema": map[string]any{}}
		require.True(t, matchesDeclaredPoint(metadata, filter))
		require.True(t, matchesScalarPoint(metadata, types))
		metadata["sampleKind"], metadata["valueRank"] = "array", int32(1)
		require.False(t, matchesDeclaredPoint(metadata, filter))
		require.False(t, matchesScalarPoint(metadata, types))
		metadata["sampleKind"], metadata["valueRank"] = "scalar", int32(-1)
		for _, other := range []string{"ns=2;" + filter, "i=" + strconv.Itoa(id+1)} {
			metadata["dataType"] = other
			require.False(t, matchesDeclaredPoint(metadata, filter))
			require.False(t, matchesScalarPoint(metadata, types))
		}
	}
	for _, invalid := range []string{"i=0", "i=9", "i=14", "i=011", "ns=1;i=11"} {
		require.Empty(t, discoveryScalarTypes(invalid))
	}
}

func TestDiscoveryWatchDeclaredSkipsIncompatibleValues(t *testing.T) {
	session := newFakeWatchSession()
	addDiscoveryRoot(session, "ns=1;s=Line")
	stamp := time.Now()
	addChild(session, "ns=1;s=Line", "ns=1;s=TempTyped", "TempTyped", valueAttributes("TempTyped", 21.5, stamp))
	// A declared Double point whose value carries another type: the plan
	// rejects the variant and the point is skipped silently.
	addChild(session, "ns=1;s=Line", "ns=1;s=TempBad", "TempBad", stringAttributes("TempBad", "text", stamp))
	writer := newRecordingWriter()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- discoveryWatch(ctx, session, discoveryBody(discoveryRule(), true), writer)
	}()
	waitForHead(t, writer)
	waitForCondition(t, "one declared event", func() bool {
		return len(readEvents(t, writer.body())) == 1
	})
	events := readEvents(t, writer.body())
	if !strings.Contains(string(events[0].Data), `"nodeId":"ns=1;s=TempTyped"`) {
		t.Fatalf("declared event: %s", events[0].Data)
	}
	// The declared conversion keeps the bare value in place and appends the
	// Sample declaration after the unit, like the Node object spread.
	want := `{"recordId":` + recordIDPrefix(t, 52, "urn:test", "s=TempTyped") +
		`,"nodeId":"ns=1;s=TempTyped","namespaceUri":"urn:test","sampleTime":` +
		strconv.FormatInt(stamp.UnixMilli(), 10) +
		`,"value":21.5,"good":true,"statusCode":"Good","sourceTimestamp":"` +
		jsonTime(stamp) + `","serverTimestamp":"` + jsonTime(stamp) +
		`","engineeringUnit":null,"sample":{"value":21.5},`
	if !strings.HasPrefix(string(events[0].Data), want) {
		t.Fatalf("declared data:\n got %s\nwant prefix %s", events[0].Data, want)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("discoveryWatch returned %v", err)
	}
}

func recordIDPrefix(t *testing.T, sourceID int64, namespaceUri, nodeID string) string {
	t.Helper()
	key := string(mustJSON([]string{namespaceUri, nodeID}))
	return `"` + sha256Sum([]byte(string(mustJSON([]any{sourceID, key})))) + `"`
}

func sha256Sum(data []byte) string {
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}
