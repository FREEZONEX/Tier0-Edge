package opcuaruntime

import (
	"bytes"
	"encoding/json"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gopcua/opcua/ua"
	"github.com/stretchr/testify/require"
)

// variantFixture is one expected JSON.stringify(variant.value) of node-opcua
// for a value a real server sent over the wire.
type variantFixture struct {
	Cases []struct {
		Name     string `json:"name"`
		Expected string `json:"expected"`
	} `json:"cases"`
}

// variantCases builds the gopcua variant for every fixture name, shaped the
// way the gopcua decoder leaves it after the matching wire value. Wire
// encoding masks are set explicitly where the JSON contract depends on them
// (DataValue timestamps, DiagnosticInfo fields).
func variantCases(t *testing.T) map[string]*ua.Variant {
	// wireVariant decodes raw wire bytes into the variant a client would
	// have, for shapes gopcua cannot build from Go values.
	wireVariant := func(t *testing.T, raw []byte) *ua.Variant {
		var v ua.Variant
		_, err := v.Decode(raw)
		require.NoError(t, err)
		return &v
	}
	guid := func() *ua.GUID {
		id := ua.NewGUID("7e5b3f4e-1a2b-4c3d-8e9f-0a1b2c3d4e5f")
		require.NotNil(t, id)
		return id
	}
	ts2026 := time.Date(2026, 1, 15, 10, 30, 45, 123000000, time.UTC)
	ts46999 := time.Date(2026, 1, 15, 10, 30, 46, 999000000, time.UTC)
	overFloat32 := 1e40 // as a float64 it overflows into +Inf when narrowed
	diagFull := &ua.DiagnosticInfo{
		EncodingMask: ua.DiagnosticInfoSymbolicID | ua.DiagnosticInfoNamespaceURI |
			ua.DiagnosticInfoLocale | ua.DiagnosticInfoLocalizedText |
			ua.DiagnosticInfoAdditionalInfo | ua.DiagnosticInfoInnerStatusCode |
			ua.DiagnosticInfoInnerDiagnosticInfo,
		SymbolicID:          3,
		NamespaceURI:        4,
		Locale:              5,
		LocalizedText:       6,
		AdditionalInfo:      "extra",
		InnerStatusCode:     0x80ae0000,
		InnerDiagnosticInfo: &ua.DiagnosticInfo{EncodingMask: ua.DiagnosticInfoAdditionalInfo, AdditionalInfo: "y"},
	}
	unknownBody := func(ns uint16, id uint32) *ua.ExtensionObject {
		// What the decoder leaves for a structure node-opcua cannot model:
		// the type id and the binary encoding flag, but no value.
		return &ua.ExtensionObject{
			EncodingMask: ua.ExtensionObjectBinary,
			TypeID:       ua.NewExpandedNodeID(ua.NewNumericNodeID(ns, id), "", 0),
		}
	}
	dataValue := func(mask byte, value *ua.Variant, source, server time.Time) *ua.DataValue {
		dv := &ua.DataValue{Value: value, SourceTimestamp: source, ServerTimestamp: server}
		dv.EncodingMask = mask
		return dv
	}
	return map[string]*ua.Variant{
		// Boolean
		"boolean true":  ua.MustVariant(true),
		"boolean false": ua.MustVariant(false),
		"boolean array": ua.MustVariant([]bool{true, false}),
		// A null wire array decodes to an empty (Go nil) slice.
		"boolean array empty": ua.MustVariant([]bool{}),

		// Small integers. Enumerations arrive as Int32, so the int32 cases
		// cover them.
		"sbyte min":         ua.MustVariant(int8(-128)),
		"sbyte max":         ua.MustVariant(int8(127)),
		"sbyte array":       ua.MustVariant([]int8{-1, 127}),
		"byte min":          ua.MustVariant(byte(0)),
		"byte max":          ua.MustVariant(byte(255)),
		"byte array":        ua.MustVariant(ua.ByteArray{1, 2, 255}),
		"int16 min":         ua.MustVariant(int16(-32768)),
		"int16 max":         ua.MustVariant(int16(32767)),
		"int16 array":       ua.MustVariant([]int16{-32768, 32767}),
		"uint16 max":        ua.MustVariant(uint16(65535)),
		"uint16 array":      ua.MustVariant([]uint16{65535}),
		"int32 min":         ua.MustVariant(int32(math.MinInt32)),
		"int32 max":         ua.MustVariant(int32(math.MaxInt32)),
		"int32 array":       ua.MustVariant([]int32{1, -2, 3}),
		"int32 array empty": ua.MustVariant([]int32{}),
		"uint32 max":        ua.MustVariant(uint32(math.MaxUint32)),
		"uint32 array":      ua.MustVariant([]uint32{math.MaxUint32}),

		// 64-bit integers serialize as the [high32, low32] pair node-opcua
		// stores in JavaScript.
		"int64 -5":     ua.MustVariant(int64(-5)),
		"int64 2^53-1": ua.MustVariant(int64(9007199254740991)),
		"int64 max":    ua.MustVariant(int64(math.MaxInt64)),
		"int64 min":    ua.MustVariant(int64(math.MinInt64)),
		"int64 array":  ua.MustVariant([]int64{1, -1}),
		"uint64 42":    ua.MustVariant(uint64(42)),
		"uint64 max":   ua.MustVariant(uint64(math.MaxUint64)),
		"uint64 array": ua.MustVariant([]uint64{math.MaxUint64, 42}),

		// Floats carry float32 precision after the wire, so 0.1 arrives as
		// the promoted double and a narrowing overflow arrives as Inf.
		"float 1.5":             ua.MustVariant(float32(1.5)),
		"float 0.1":             ua.MustVariant(float32(0.1)),
		"float 16777217":        ua.MustVariant(float32(16777217)),
		"float max":             ua.MustVariant(float32(math.MaxFloat32)),
		"float NaN":             ua.MustVariant(float32(math.NaN())),
		"float Infinity":        ua.MustVariant(float32(math.Inf(1))),
		"float -Infinity":       ua.MustVariant(float32(math.Inf(-1))),
		"float array":           ua.MustVariant([]float32{0.1, float32(overFloat32)}),
		"double 0.1":            ua.MustVariant(0.1),
		"double 1e21":           ua.MustVariant(1e21),
		"double 1e20":           ua.MustVariant(1e20),
		"double 1e-7":           ua.MustVariant(1e-7),
		"double 1e-6":           ua.MustVariant(1e-6),
		"double 5e-324":         ua.MustVariant(5e-324),
		"double NaN":            ua.MustVariant(math.NaN()),
		"double Infinity":       ua.MustVariant(math.Inf(1)),
		"double -0":             ua.MustVariant(math.Copysign(0, -1)),
		"double array specials": ua.MustVariant([]float64{1.5, math.NaN(), math.Inf(1), math.Copysign(0, -1)}),

		// Strings. The empty cases are built from wire bytes with a zero
		// length string, because gopcua encodes a Go empty string as a null
		// string (-1) instead, which decodes to a null in node-opcua.
		"string hello":        ua.MustVariant("hello"),
		"string unicode html": ua.MustVariant("中文<script>&\""),
		"string empty":        wireVariant(t, []byte{0x0C, 0, 0, 0, 0}),
		"string array": wireVariant(t, []byte{
			0x8C, // String | array values
			2, 0, 0, 0,
			1, 0, 0, 0, 'x',
			0, 0, 0, 0,
		}),
		"string array empty": ua.MustVariant([]string{}),

		// DateTimes serialize as ISO strings with millisecond precision; a
		// zero time is the tick 0 epoch.
		"datetime 2026":       ua.MustVariant(ts2026),
		"datetime 1601 epoch": ua.MustVariant(time.Date(1601, 1, 1, 0, 0, 0, 0, time.UTC)),
		"datetime zero ticks": ua.MustVariant(time.Time{}),
		"datetime array":      ua.MustVariant([]time.Time{ts2026}),

		// GUIDs are upper cased and dashed by node-opcua, including the all
		// zero one.
		"guid":       ua.MustVariant(guid()),
		"guid zeros": ua.MustVariant(&ua.GUID{}),
		"guid array": ua.MustVariant([]*ua.GUID{guid()}),

		// ByteStrings serialize as node Buffers. The array case is built from
		// wire bytes because gopcua cannot construct a ByteString array from
		// Go slices ([]byte reads as an array of Byte).
		"bytestring abc":   ua.MustVariant([]byte("abc")),
		"bytestring empty": ua.MustVariant([]byte{}),
		"bytestring array": wireVariant(t, []byte{
			0x8F, // ByteString | array values
			2, 0, 0, 0,
			2, 0, 0, 0, 'a', 'b',
			1, 0, 0, 0, 'c',
		}),
		"bytestring array empty": ua.MustVariant([][]byte{}),

		"xmlelement":       ua.MustVariant(ua.XMLElement("<a><b>1</b></a>")),
		"xmlelement empty": wireVariant(t, []byte{0x10, 0, 0, 0, 0}),
		"xmlelement array": ua.MustVariant([]ua.XMLElement{"<a/>"}),

		// Node ids serialize as node-opcua's display text.
		"nodeid numeric":     ua.MustVariant(ua.NewFourByteNodeID(2, 85)),
		"nodeid numeric ns0": ua.MustVariant(ua.NewNumericNodeID(0, 225)),
		"nodeid string":      ua.MustVariant(ua.NewStringNodeID(0, "pump1")),
		"nodeid guid":        ua.MustVariant(ua.NewGUIDNodeID(1, "7e5b3f4e-1a2b-4c3d-8e9f-0a1b2c3d4e5f")),
		"nodeid bytestring":  ua.MustVariant(ua.NewByteStringNodeID(1, []byte("ab"))),
		"nodeid array":       ua.MustVariant([]*ua.NodeID{ua.NewFourByteNodeID(2, 85), ua.NewStringNodeID(0, "x")}),
		"nodeid array empty": ua.MustVariant([]*ua.NodeID{}),

		"expandednodeid plain":           ua.MustVariant(ua.NewExpandedNodeID(ua.NewFourByteNodeID(2, 85), "", 0)),
		"expandednodeid uri serverindex": ua.MustVariant(ua.NewExpandedNodeID(ua.NewFourByteNodeID(2, 85), "urn:test", 3)),
		"expandednodeid array":           ua.MustVariant([]*ua.ExpandedNodeID{ua.NewExpandedNodeID(ua.NewFourByteNodeID(2, 85), "", 0)}),

		// Status codes resolve through node-opcua's constant table, unknown
		// bases fall back to Bad and keep the info bits.
		"statuscode Good":                       ua.MustVariant(ua.StatusCode(0)),
		"statuscode GoodClamped":                ua.MustVariant(ua.StatusCode(0x00300000)),
		"statuscode BadNodeIDUnknown":           ua.MustVariant(ua.StatusCode(0x80ae0000)),
		"statuscode BadNodeIDUnknown info bits": ua.MustVariant(ua.StatusCode(0x80ae0010)),
		"statuscode unknown base":               ua.MustVariant(ua.StatusCode(0x00ae0000)),
		"statuscode unknown base info bits":     ua.MustVariant(ua.StatusCode(0x80ff1234)),
		"statuscode array":                      ua.MustVariant([]ua.StatusCode{0, 0x80ae0000}),

		// Qualified names and localized texts skip the fields the wire did
		// not carry; a null string decodes to empty in Go.
		"qualifiedname":           ua.MustVariant(&ua.QualifiedName{NamespaceIndex: 2, Name: "flow"}),
		"qualifiedname null name": ua.MustVariant(&ua.QualifiedName{NamespaceIndex: 0}),
		"qualifiedname array":     ua.MustVariant([]*ua.QualifiedName{{NamespaceIndex: 1, Name: "a"}}),
		"localizedtext full":      ua.MustVariant(ua.NewLocalizedTextWithLocale("温度", "zh-CN")),
		"localizedtext text only": ua.MustVariant(ua.NewLocalizedText("temp")),
		"localizedtext empty":     ua.MustVariant(&ua.LocalizedText{}),
		"localizedtext array":     ua.MustVariant([]*ua.LocalizedText{ua.NewLocalizedText("t")}),

		// Extension objects the way the standard structures reach the client.
		"extensionobject EUInformation": ua.MustVariant(ua.NewExtensionObject(&ua.EUInformation{
			NamespaceURI: "urn:eu", UnitID: 123,
			DisplayName: ua.NewLocalizedText("degC"), Description: ua.NewLocalizedText("Celsius"),
		})),
		"extensionobject EUInformation zh": ua.MustVariant(ua.NewExtensionObject(&ua.EUInformation{
			NamespaceURI: "urn:x", UnitID: -1,
			DisplayName: ua.NewLocalizedTextWithLocale("摄氏度", "zh-CN"), Description: &ua.LocalizedText{},
		})),
		"extensionobject Range": ua.MustVariant(ua.NewExtensionObject(&ua.Range{Low: -273.15, High: 1000.5})),
		"extensionobject Argument": ua.MustVariant(ua.NewExtensionObject(&ua.Argument{
			Name: "in", DataType: ua.NewNumericNodeID(0, 10), ValueRank: -1,
			Description: ua.NewLocalizedText("desc"),
		})),
		"extensionobject Argument dims": ua.MustVariant(ua.NewExtensionObject(&ua.Argument{
			Name: "in", DataType: ua.NewNumericNodeID(0, 10), ValueRank: 2,
			ArrayDimensions: []uint32{2, 3},
			Description:     ua.NewLocalizedText("desc"),
		})),
		"extensionobject unknown ns0": ua.MustVariant(unknownBody(0, 65000)),
		"extensionobject unknown ns3": ua.MustVariant(unknownBody(3, 9999)),
		"extensionobject empty":       ua.MustVariant(&ua.ExtensionObject{}),

		// Nested variants keep the {dataType,arrayType,value,dimensions}
		// object; a numeric array keeps its typed array form inside it.
		"variant nested scalar":       ua.MustVariant(ua.MustVariant(int32(7))),
		"variant nested string array": ua.MustVariant(ua.MustVariant([]string{"a", "b"})),
		"variant nested int32 array":  ua.MustVariant(ua.MustVariant([]int32{1, -2})),
		"variant nested null":         ua.MustVariant(&ua.Variant{}),
		"variant nested matrix":       ua.MustVariant(ua.MustVariant([][]float64{{1.5, 2.5}, {3.5, 4.5}})),

		// Data values. The encoding mask carries the timestamp flags, so only
		// the second fixture shows timestamp keys.
		"datavalue no timestamps": ua.MustVariant(dataValue(
			ua.DataValueValue|ua.DataValueStatusCode, ua.MustVariant(1.5), time.Time{}, time.Time{})),
		"datavalue with timestamps": ua.MustVariant(dataValue(
			ua.DataValueValue|ua.DataValueStatusCode|ua.DataValueSourceTimestamp|ua.DataValueServerTimestamp,
			ua.MustVariant(int32(3)), ts2026, ts46999)),

		// Diagnostic info. The schema default of -1 is what stringify shows
		// for an index the wire did not carry, and node-opcua never renders
		// namespaceUri.
		"diagnosticinfo empty":          ua.MustVariant(&ua.DiagnosticInfo{}),
		"diagnosticinfo namespace only": ua.MustVariant(&ua.DiagnosticInfo{EncodingMask: ua.DiagnosticInfoNamespaceURI, NamespaceURI: 7}),
		"diagnosticinfo full":           ua.MustVariant(diagFull),
		"diagnosticinfo inner empty": ua.MustVariant(&ua.DiagnosticInfo{
			EncodingMask:        ua.DiagnosticInfoInnerDiagnosticInfo,
			InnerDiagnosticInfo: &ua.DiagnosticInfo{},
		}),

		// A null variant at the top level serializes as JSON null; the nested
		// case above keeps the {dataType,arrayType} object.
		"null variant": &ua.Variant{},
	}
}

// marshalJSONValue serializes the pre-encoded value the way the response
// payload writes it. json.Marshal cannot serve here: its default HTML escaping
// rewrites <, > and & inside the pre-encoded strings and would break the byte
// identity with JSON.stringify no matter what jsonValue returns.
func marshalJSONValue(t *testing.T, v any) string {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	require.NoError(t, enc.Encode(v))
	return strings.TrimRight(buf.String(), "\n")
}

func TestJSONValue(t *testing.T) {
	data, err := os.ReadFile("testdata/jsonvalue.json")
	require.NoError(t, err)
	var fixture variantFixture
	require.NoError(t, json.Unmarshal(data, &fixture))

	built := variantCases(t)
	for _, c := range fixture.Cases {
		v, ok := built[c.Name]
		if !ok {
			t.Fatalf("fixture case %q has no constructor", c.Name)
		}
		got := marshalJSONValue(t, jsonValue(v))
		require.Equal(t, c.Expected, got, "case %q", c.Name)
	}
}

// TestJSONValueCaseParity keeps the fixture and the constructors aligned: a
// case added to one side without the other fails here.
func TestJSONValueCaseParity(t *testing.T) {
	data, err := os.ReadFile("testdata/jsonvalue.json")
	require.NoError(t, err)
	var fixture variantFixture
	require.NoError(t, json.Unmarshal(data, &fixture))

	built := variantCases(t)
	seen := make(map[string]bool, len(fixture.Cases))
	for _, c := range fixture.Cases {
		require.False(t, seen[c.Name], "duplicate fixture case %q", c.Name)
		seen[c.Name] = true
		_, ok := built[c.Name]
		require.True(t, ok, "fixture case %q has no constructor", c.Name)
	}
	for name := range built {
		require.Contains(t, seen, name, "constructor %q is not covered by the fixture", name)
	}
}

func TestWireTime(t *testing.T) {
	cases := []struct {
		name    string
		time    time.Time
		present bool
		want    any
	}{
		{
			name:    "absent timestamp is null",
			time:    time.Time{},
			present: false,
			want:    nil,
		},
		{
			name:    "present timestamp serializes with millisecond precision",
			time:    time.Date(2026, 1, 15, 10, 30, 45, 123000000, time.UTC),
			present: true,
			want:    "2026-01-15T10:30:45.123Z",
		},
		{
			name:    "a zero present time is the OPC UA epoch",
			time:    time.Time{},
			present: true,
			want:    "1601-01-01T00:00:00.000Z",
		},
		{
			name:    "the OPC UA epoch serializes verbatim",
			time:    time.Date(1601, 1, 1, 0, 0, 0, 0, time.UTC),
			present: true,
			want:    "1601-01-01T00:00:00.000Z",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := wireTime(c.time, c.present)
			if c.want == nil {
				require.Nil(t, got)
			} else {
				require.Equal(t, c.want, got)
			}
			// The value must survive a json.Marshal, which is how the
			// DataValue fields reach the wire payload.
			encoded, err := json.Marshal(map[string]any{"t": wireTime(c.time, c.present)})
			require.NoError(t, err)
			want, err := json.Marshal(map[string]any{"t": c.want})
			require.NoError(t, err)
			require.JSONEq(t, string(want), string(encoded))
		})
	}
}

func TestJSONValueMarshalStability(t *testing.T) {
	// The pre-encoded form must survive a caller's serialization untouched,
	// including strings encoding/json would otherwise HTML-escape.
	v := ua.MustVariant(ua.XMLElement("<a x=\"1\" y='2'>&amp;</a>"))
	got := marshalJSONValue(t, map[string]any{"value": jsonValue(v)})
	require.Equal(t, `{"value":"<a x=\"1\" y='2'>&amp;</a>"}`, got)
}
