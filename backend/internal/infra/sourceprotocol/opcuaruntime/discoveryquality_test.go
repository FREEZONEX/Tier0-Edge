package opcuaruntime

import (
	"context"
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/gopcua/opcua/ua"
	"github.com/stretchr/testify/require"
)

func TestSubscribedDiscoveryEvent(t *testing.T) {
	s := newFakeWatchSession()
	rule := discoveryRule()
	addDiscoveryRoot(s, rule.Root)
	stamp := time.Now().Truncate(time.Millisecond)
	const id = "ns=1;s=Temp"
	addChild(s, rule.Root, id, "Temperature", valueAttributes("Temperature", 21.5, stamp))
	points, err := scanDiscoveryPoints(context.Background(), s, 52, rule, true, nil, nil)
	require.NoError(t, err)
	require.Len(t, points, 1)
	point := points[0]
	for _, tc := range []struct {
		name   string
		status ua.StatusCode
		value  any
		code   string
		sample string
		raw    string
	}{
		{"good", ua.StatusOK, 21.5, "Good", `{"value":21.5}`, "21.5"},
		{"uncertain", ua.StatusUncertain, 22.0, "Uncertain", "{}", "22"},
		{"communication failure", ua.StatusBadCommunicationError, nil, "BadCommunicationError", "{}", "null"},
		{"NaN", ua.StatusOK, math.NaN(), "BadOutOfRange", "{}", "null"},
		{"typed array infinity", ua.StatusOK, []float32{1, float32(math.Inf(-1))}, "BadOutOfRange", "{}", "null"},
		{"nested infinity", ua.StatusOK, ua.NewExtensionObject(&ua.Range{Low: 0, High: math.Inf(1)}), "BadOutOfRange", "{}", "null"},
		{"incompatible", ua.StatusOK, true, "Good", "", "true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dv := &ua.DataValue{Status: tc.status, EncodingMask: ua.DataValueStatusCode | ua.DataValueSourceTimestamp, SourceTimestamp: stamp}
			if tc.value != nil {
				dv.Value = ua.MustVariant(tc.value)
				dv.EncodingMask |= ua.DataValueValue
			}
			resourceRef := "opcua:" + rule.Root
			line := encodeSubscribedDiscoveryEvent(point, dv, true, resourceRef)
			var event watchEvent
			require.NoError(t, json.Unmarshal(line, &event))
			require.Equal(t, resourceRef, event.ResourceRef)
			var data struct {
				RecordID, NodeID, NamespaceURI, StatusCode, StatusMessage, Name, SampleSchemaStatus string
				SampleTime                                                                          int64
				Good                                                                                bool
				Value, Sample, SampleSchema                                                         json.RawMessage
				FolderPath                                                                          []discoveryFolderItem
			}
			require.NoError(t, json.Unmarshal(event.Data, &data))
			require.Equal(t, point.identity.recordID, data.RecordID)
			require.Equal(t, id, data.NodeID)
			require.Equal(t, rule.NamespaceURI, data.NamespaceURI)
			require.Equal(t, stamp.UnixMilli(), data.SampleTime)
			require.Equal(t, point.folder.path(), data.FolderPath)
			require.Equal(t, tc.code, data.StatusCode)
			require.Equal(t, tc.code == "Good", data.Good)
			require.JSONEq(t, tc.raw, string(data.Value))
			if tc.code == "BadOutOfRange" {
				require.Equal(t, "Non-finite numeric value", data.StatusMessage)
			}
			if tc.sample == "" {
				require.Equal(t, "incompatibleValue", data.SampleSchemaStatus)
				require.Empty(t, data.SampleSchema)
				return
			}
			require.JSONEq(t, tc.sample, string(data.Sample))
			require.Equal(t, "Temperature", data.Name)
			require.NotEmpty(t, data.SampleSchema)
		})
	}

	t.Run("untyped change", func(t *testing.T) {
		dv := variantDataValue(2.5)
		line := encodeSubscribedDiscoveryEvent(point, dv, false, "opcua:"+rule.Root)
		var event watchEvent
		require.NoError(t, json.Unmarshal(line, &event))
		var data map[string]any
		require.NoError(t, json.Unmarshal(event.Data, &data))
		require.Equal(t, 2.5, data["value"])
		require.Equal(t, true, data["good"])
		require.NotContains(t, data, "sample")
		require.NotContains(t, data, "sampleSchema")
	})
}
