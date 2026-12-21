package sourcestream

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPointOutputModbusEncodings(t *testing.T) {
	// A range may back several independent logical points. Start at word 1.
	index := 1
	for _, tc := range []struct {
		encoding string
		words    []uint16
		want     float64
	}{
		{"", []uint16{111, 65535}, 65535},
		{"uint16", []uint16{111, 65535}, 65535},
		{"int16", []uint16{111, 65535}, -1},
		{"uint32-be", []uint16{111, 0xf001, 0x0002}, 0xf0010002},
		{"uint32-le", []uint16{111, 0x0002, 0xf001}, 0xf0010002},
		{"int32-be", []uint16{111, 0xffff, 0xfffe}, -2},
		{"int32-le", []uint16{111, 0xfffe, 0xffff}, -2},
		{"float32-be", []uint16{111, 0xc020, 0}, -2.5},
		{"float32-le", []uint16{111, 0, 0xc020}, -2.5},
	} {
		tag := pointOutputTag{TagCode: "pressure", ResourceRef: "modbus:range", ElementIndex: &index, DataType: "number", ModbusEncoding: tc.encoding}
		require.NoError(t, tag.validate())
		var remote []any
		raw, err := json.Marshal(tc.words)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(raw, &remote))
		for _, data := range []any{tc.words, map[string]any{"values": remote, "unitId": 7}} {
			r := tag.reading(SourceInput{ResourceRef: tag.ResourceRef, Data: data, ReceivedAt: 1001})
			require.Equal(t, pointReading{Value: tc.want, Quality: "Good", SampleTime: 1001}, r, tc.encoding)
		}
	}
	tag := pointOutputTag{TagCode: "motor", ResourceRef: "modbus:coils", DataType: "boolean"}
	r := tag.reading(SourceInput{ResourceRef: tag.ResourceRef, Data: map[string]any{"values": []bool{false, true}}})
	require.Equal(t, false, r.Value)
}

func TestPointOutputEngineeringConversion(t *testing.T) {
	scale, offset := 0.5, -20.0
	tag := pointOutputTag{TagCode: "temperature", ResourceRef: "bacnet:temp", DataType: "integer", Scale: &scale, Offset: &offset}
	require.NoError(t, tag.validate())
	// JavaScript Math.round(-1.5) rounds toward positive infinity.
	r := tag.reading(SourceInput{ResourceRef: tag.ResourceRef, Data: 37.0, ReceivedAt: 1234})
	require.Equal(t, pointReading{Value: int64(-1), Quality: "Good", SampleTime: 1234}, r)
	tag.ResourceRef = "s7:temp"
	tag.DataType = "number"
	r = tag.reading(SourceInput{ResourceRef: tag.ResourceRef, Data: map[string]any{"value": json.Number("41")}})
	require.Equal(t, 0.5, r.Value)
	for _, tc := range []struct {
		kind      string
		raw, want any
	}{
		{"boolean", "true", true}, {"boolean", "0", false}, {"boolean", false, false}, {"boolean", 1.0, true},
		{"string", true, "true"}, {"string", 1e-6, "0.000001"}, {"string", "", ""},
		{"number", " 42.2 ", 42.2}, {"number", true, 1.0}, {"integer", 2.5, int64(3)},
	} {
		tag := pointOutputTag{TagCode: "v", ResourceRef: "s7:value", DataType: tc.kind}
		r := tag.reading(SourceInput{ResourceRef: tag.ResourceRef, Data: tc.raw, ReceivedAt: 1234})
		require.Equal(t, pointReading{Value: tc.want, Quality: "Good", SampleTime: 1234}, r)
	}
}

func TestPointOutputInvalidDataNeverBecomesZero(t *testing.T) {
	tag := pointOutputTag{TagCode: "temp", ResourceRef: "modbus:range", DataType: "number", ModbusEncoding: "float32-be"}
	assertBad := func(value any) {
		t.Helper()
		r := tag.reading(SourceInput{ResourceRef: tag.ResourceRef, Data: value, ReceivedAt: 1234})
		require.Equal(t, pointReading{Quality: "BadNoData", SampleTime: 1234}, r)
	}
	for _, data := range []any{nil, []uint16{0}, []uint16{0x7fc0, 0}, []uint16{0x7f80, 0}, []any{true, false}, []any{65536, 0}, []any{0, 0.5}, []any{nil, 1}} {
		assertBad(data)
	}
	tag = pointOutputTag{TagCode: "temp", ResourceRef: "s7:temp", DataType: "integer"}
	for _, data := range []any{"", "  ", "1_2", "NaN", math.Inf(1), 1 << 53, nil, map[string]any{"x": 10}} {
		assertBad(data)
	}
	tag.DataType = "boolean"
	assertBad(2)
	assertBad("TRUE")
	tag.DataType = "number"
	scale := math.MaxFloat64
	tag.Scale = &scale
	assertBad(2)
}

func TestPointOutputTagCompatibility(t *testing.T) {
	tag := pointOutputTag{TagCode: "t", ResourceRef: "s7:db", DataType: "number"}
	deadband := pointReportPolicy{Mode: "change", Deadband: "absolute", Threshold: 0.2}
	window := pointReportPolicy{Mode: "window", WindowMS: 1000, Aggregation: "avg"}
	require.NoError(t, tag.validatePolicy(window))
	tag.DataType = "integer"
	require.Error(t, tag.validatePolicy(window))
	require.NoError(t, tag.validatePolicy(deadband))
	for _, aggregation := range []string{"min", "max", "count", "last"} {
		window.Aggregation = aggregation
		require.NoError(t, tag.validatePolicy(window))
	}
	for _, kind := range []string{"boolean", "string"} {
		tag.DataType = kind
		require.Error(t, tag.validatePolicy(deadband))
		require.NoError(t, tag.validatePolicy(pointReportPolicy{Mode: "change"}))
		window.Aggregation = "last"
		require.NoError(t, tag.validatePolicy(window))
		window.Aggregation = "count"
		require.Error(t, tag.validatePolicy(window))
	}
	negative, zero := -1, 0.0
	for _, mutate := range []func(*pointOutputTag){
		func(tag *pointOutputTag) { tag.TagCode = "invalid id" },
		func(tag *pointOutputTag) { tag.ResourceRef = "mqtt:topic" },
		func(tag *pointOutputTag) { tag.JSONPath = "$.value" },
		func(tag *pointOutputTag) { tag.DataType = "object" },
		func(tag *pointOutputTag) { tag.Scale = &zero },
		func(tag *pointOutputTag) { tag.ModbusEncoding = "int16" },
		func(tag *pointOutputTag) { tag.ResourceRef = "modbus:x"; tag.ModbusEncoding = "float64" },
		func(tag *pointOutputTag) { tag.ResourceRef = "modbus:x"; tag.ElementIndex = &negative },
	} {
		bad := tag
		mutate(&bad)
		require.Error(t, bad.validate(), "%+v", bad)
	}
}

func TestPointOutputDeadbandUsesScaledDecimalBoundary(t *testing.T) {
	scale := 0.1
	tag := pointOutputTag{TagCode: "temp", ResourceRef: "modbus:temp", DataType: "number", Scale: &scale}
	policy := pointReportPolicy{Mode: "change", Deadband: "absolute", Threshold: 0.1}
	for _, start := range []uint16{2, 210} {
		var state pointReportState
		read := func(word uint16) []pointReading {
			r := tag.reading(SourceInput{ResourceRef: tag.ResourceRef, Data: []uint16{word}})
			return state.observe(policy, r, time.UnixMilli(1000))
		}
		require.Len(t, read(start), 1)
		require.Empty(t, read(start+1))
		require.Len(t, read(start+2), 1)
	}
}
