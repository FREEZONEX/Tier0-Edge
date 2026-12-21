package sourcestream

import (
	"encoding/json"
	"github.com/stretchr/testify/require"
	"testing"
	"time"
)

func TestPointOutputOverridesAndDisconnect(t *testing.T) {
	var d StreamDefinition
	d.Extensions = map[string]json.RawMessage{"pointOutput": json.RawMessage(`{
      "policy":{"mode":"change"},
      "overrides":{"[\"urn:workshop\",\"s=T\"]":{"mode":"change","deadband":"absolute","threshold":1,"maxSilenceMs":3000}}
    }`)}
	require.NoError(t, d.indexPointOutput())
	output := (ExecutionPlan{Definition: d}).NewPointOutput()
	reading := func(ns string, value any) SourceInput {
		return SourceInput{ResourceRef: "opcua:folder", ReceivedAt: 1000, Data: map[string]any{
			"namespaceUri": ns, "nodeId": "ns=4;s=T", "recordId": "temperature",
			"sourceTimestamp": "1970-01-01T00:00:00.900Z", "sampleTime": 900, "value": value,
			"good": true, "statusCode": "Good", "sample": map[string]any{"value": value},
		}}
	}
	now := time.UnixMilli(1000)
	input := reading("urn:workshop", 19)
	require.Len(t, output.Observe(input, now), 1)
	require.Empty(t, output.Observe(reading("urn:workshop", 20), now))
	require.Len(t, output.Observe(reading("urn:other", true), now), 1)
	require.Len(t, output.Observe(reading("urn:other", false), now), 1)
	refresh := output.Tick(now.Add(3 * time.Second))
	require.Len(t, refresh, 1)
	fields := refresh[0].Data.(map[string]any)
	require.Equal(t, "refresh", fields["reason"])
	require.Equal(t, 20, fields["value"])
	require.EqualValues(t, 900, fields["sampleTime"])
	require.EqualValues(t, 4000, refresh[0].ReceivedAt)
	lost := output.Disconnect(now.Add(4 * time.Second))
	require.Len(t, lost, 2)
	for _, e := range lost {
		f := e.Data.(map[string]any)
		require.Equal(t, "BadNoCommunication", f["statusCode"])
		require.Nil(t, f["value"])
		require.Empty(t, f["sample"])
		require.NotContains(t, f, "sourceTimestamp")
		require.EqualValues(t, 5000, f["sampleTime"])
	}
	require.Empty(t, output.Tick(now.Add(time.Minute)))
	require.Equal(t, reading("urn:workshop", 19), input)
	require.Len(t, output.Observe(input, now.Add(time.Minute)), 1)
}

func TestPointOutputWindowPreservesTypedSample(t *testing.T) {
	p := ExecutionPlan{Definition: StreamDefinition{pointOutput: &pointOutputConfig{Policy: pointReportPolicy{Mode: "window", Aggregation: "avg", WindowMS: 5000}}}}
	o := p.NewPointOutput()
	input := func(value float64, at int64) SourceInput {
		return SourceInput{ResourceRef: "opcua:ns=2;s=temp", ReceivedAt: at, Data: map[string]any{
			"value": value, "sample": map[string]any{"value": value}, "sampleTime": at - 7, "statusCode": "Good", "good": true,
		}}
	}
	a, b := input(2, 1000), input(7, 4000)
	require.Empty(t, o.Observe(a, time.UnixMilli(1000)))
	require.Empty(t, o.Observe(b, time.UnixMilli(4000)))
	events := o.Observe(input(9, 5000), time.UnixMilli(5000))
	require.Len(t, events, 1)
	data := events[0].Data.(map[string]any)
	require.Equal(t, json.Number("4.5"), data["value"])
	require.Equal(t, data["value"], data["sample"].(map[string]any)["value"])
	require.EqualValues(t, 3993, data["sampleTime"])
	require.EqualValues(t, 2, data["validCount"])
	require.Equal(t, input(7, 4000), b)
	once := p.NewPointOutput().process(b, time.UnixMilli(5400), true)
	require.Len(t, once, 1)
	require.Equal(t, json.Number("7"), once[0].Data.(map[string]any)["value"])
	require.Equal(t, json.Number("9"), o.Tick(time.UnixMilli(10000))[0].Data.(map[string]any)["value"])
}
