package opcuaruntime

import (
	"encoding/binary"
	"encoding/json"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/ua"
)

// structureDefinition records one type with its encoding id and per-field
// wire types, and publishes it in the registry the decoder reads.
func structureDefinition(structureType ua.StructureType, name string, basics []ua.TypeID, fields ...*ua.StructureField) *structureInfo {
	def := &ua.StructureDefinition{
		DefaultEncodingID: ua.NewStringNodeID(2, name),
		BaseDataType:      ua.NewNumericNodeID(0, 22),
		StructureType:     structureType,
		Fields:            fields,
	}
	info := &structureInfo{
		dataTypeID: "ns=2;s=" + name,
		encodingID: "ns=2;s=" + name,
		definition: def,
	}
	info.basicMu.Lock()
	info.basics = append(info.basics, basics...)
	info.basicMu.Unlock()
	structureInfos.mu.Lock()
	structureInfos.byEncoding[info.encodingID] = info
	structureInfos.byDataType[info.dataTypeID] = info
	structureInfos.mu.Unlock()
	return info
}

func testFieldOf(name string, basic ua.TypeID, rank int32) *ua.StructureField {
	return &ua.StructureField{Name: name, DataType: ua.NewNumericNodeID(0, uint32(basic)), ValueRank: rank}
}

func testOptionalFieldOf(name string, basic ua.TypeID, rank int32) *ua.StructureField {
	field := testFieldOf(name, basic, rank)
	field.IsOptional = true
	return field
}

// Builders for structure bodies.

func appendBodyString(b []byte, s string) []byte {
	b = binary.LittleEndian.AppendUint32(b, uint32(len(s)))
	return append(b, s...)
}

func appendBodyDateTime(b []byte, t time.Time) []byte {
	ticks := uint64(t.UnixMilli()+epochOffsetMS) * 10000
	return binary.LittleEndian.AppendUint64(b, ticks)
}

var guidBytes = func(text string) []byte {
	hex := func(s string) uint64 {
		var v uint64
		for i := 0; i < len(s); i++ {
			var d uint64
			switch c := s[i]; {
			case c >= '0' && c <= '9':
				d = uint64(c - '0')
			case c >= 'a' && c <= 'f':
				d = uint64(c-'a') + 10
			case c >= 'A' && c <= 'F':
				d = uint64(c-'A') + 10
			default:
				panic("bad guid digit")
			}
			v = v<<4 | d
		}
		return v
	}
	out := make([]byte, 16)
	binary.LittleEndian.PutUint32(out, uint32(hex(text[0:8])))
	binary.LittleEndian.PutUint16(out[4:], uint16(hex(text[9:13])))
	binary.LittleEndian.PutUint16(out[6:], uint16(hex(text[14:18])))
	// Data4 spans the last two dashed groups, skipping the dashes at 23
	// and 27.
	offsets := [8]int{19, 21, 24, 26, 28, 30, 32, 34}
	for i, at := range offsets {
		out[8+i] = byte(hex(text[at : at+2]))
	}
	return out
}

func decodeOne(t *testing.T, info *structureInfo, body []byte) *decodedObject {
	t.Helper()
	object, err := decodeStructureBody(body, info)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	return object
}

func memberJSON(t *testing.T, object *decodedObject, name string) any {
	t.Helper()
	value, ok := object.member(name)
	if !ok {
		t.Fatalf("member %q missing", name)
	}
	if value == nil {
		return nil
	}
	rendered := string(appendDecodedJSON(nil, value))
	var decoded any
	if err := json.Unmarshal([]byte(rendered), &decoded); err != nil {
		t.Fatalf("member %q renders invalid JSON %q: %v", name, rendered, err)
	}
	return decoded
}

func TestDecodeStructurePlain(t *testing.T) {
	info := structureDefinition(ua.StructureTypeStructure, "plain",
		[]ua.TypeID{ua.TypeIDInt32, ua.TypeIDDouble, ua.TypeIDString, ua.TypeIDBoolean},
		testFieldOf("Count", ua.TypeIDInt32, -1),
		testFieldOf("Ratio", ua.TypeIDDouble, -1),
		testFieldOf("Label", ua.TypeIDString, -1),
		testFieldOf("Flag", ua.TypeIDBoolean, -1),
	)
	body := binary.LittleEndian.AppendUint32(nil, 42)
	body = binary.LittleEndian.AppendUint64(body, math.Float64bits(1.5))
	body = appendBodyString(body, "ok")
	body = append(body, 1)
	object := decodeOne(t, info, body)
	if got := memberJSON(t, object, "Count"); got != 42.0 {
		t.Fatalf("Count = %#v", got)
	}
	if got := memberJSON(t, object, "Ratio"); got != 1.5 {
		t.Fatalf("Ratio = %#v", got)
	}
	if got := memberJSON(t, object, "Label"); got != "ok" {
		t.Fatalf("Label = %#v", got)
	}
	if got := memberJSON(t, object, "Flag"); got != true {
		t.Fatalf("Flag = %#v", got)
	}

	// A null string member stays an explicit null.
	body = binary.LittleEndian.AppendUint32(nil, 7)
	body = binary.LittleEndian.AppendUint64(body, math.Float64bits(0))
	body = binary.LittleEndian.AppendUint32(body, 0xffffffff)
	body = append(body, 0)
	object = decodeOne(t, info, body)
	if got := memberJSON(t, object, "Label"); got != nil {
		t.Fatalf("null Label = %#v", got)
	}
}

func TestDecodeStructureOptionalFields(t *testing.T) {
	info := structureDefinition(ua.StructureTypeStructureWithOptionalFields, "opt",
		[]ua.TypeID{ua.TypeIDInt32, ua.TypeIDString, ua.TypeIDDouble},
		testFieldOf("Base", ua.TypeIDInt32, -1),
		testOptionalFieldOf("Note", ua.TypeIDString, -1),
		testOptionalFieldOf("Spare", ua.TypeIDDouble, -1),
	)
	// Bit 0 set: Note present, Spare absent.
	body := binary.LittleEndian.AppendUint32(nil, 1)
	body = binary.LittleEndian.AppendUint32(body, 5)
	body = appendBodyString(body, "note")
	object := decodeOne(t, info, body)
	if _, ok := object.member("Spare"); ok {
		t.Fatal("unset optional member decoded")
	}
	if got := memberJSON(t, object, "Note"); got != "note" {
		t.Fatalf("Note = %#v", got)
	}

	// Both bits set: all fields follow in declaration order.
	body = binary.LittleEndian.AppendUint32(nil, 3)
	body = binary.LittleEndian.AppendUint32(body, 5)
	body = appendBodyString(body, "note")
	body = binary.LittleEndian.AppendUint64(body, math.Float64bits(2.25))
	object = decodeOne(t, info, body)
	if got := memberJSON(t, object, "Spare"); got != 2.25 {
		t.Fatalf("Spare = %#v", got)
	}

	// No optional bits set decodes to the base only.
	body = binary.LittleEndian.AppendUint32(nil, 0)
	body = binary.LittleEndian.AppendUint32(body, 9)
	object = decodeOne(t, info, body)
	if _, ok := object.member("Note"); ok {
		t.Fatal("Note decoded without its bit")
	}
	if got := memberJSON(t, object, "Base"); got != 9.0 {
		t.Fatalf("Base = %#v", got)
	}

	// node-opcua omits the mask entirely for an all-optional value with
	// nothing set; the decoder reads no mask when no body bytes remain.
	allOptional := structureDefinition(ua.StructureTypeStructureWithOptionalFields, "allopt",
		[]ua.TypeID{ua.TypeIDString},
		testOptionalFieldOf("Only", ua.TypeIDString, -1),
	)
	object, err := decodeStructureBody(nil, allOptional)
	if err != nil {
		t.Fatalf("empty all-optional body: %v", err)
	}
	if len(object.members) != 0 {
		t.Fatalf("members = %#v", object.members)
	}
}

func TestDecodeStructureArrays(t *testing.T) {
	info := structureDefinition(ua.StructureTypeStructure, "arrays",
		[]ua.TypeID{ua.TypeIDInt32, ua.TypeIDDouble, ua.TypeIDString},
		testFieldOf("Nums", ua.TypeIDInt32, 1),
		testFieldOf("Vals", ua.TypeIDDouble, 1),
		testFieldOf("Tags", ua.TypeIDString, 1),
	)
	// Nums [1,2], Vals [0.5], Tags null.
	body := binary.LittleEndian.AppendUint32(nil, 2)
	body = binary.LittleEndian.AppendUint32(body, 1)
	body = binary.LittleEndian.AppendUint32(body, 2)
	body = binary.LittleEndian.AppendUint32(body, 1)
	body = binary.LittleEndian.AppendUint64(body, math.Float64bits(0.5))
	body = binary.LittleEndian.AppendUint32(body, 0xffffffff)
	object := decodeOne(t, info, body)
	if got := memberJSON(t, object, "Nums"); !reflect.DeepEqual(got, []any{1.0, 2.0}) {
		t.Fatalf("Nums = %#v", got)
	}
	if got := memberJSON(t, object, "Vals"); !reflect.DeepEqual(got, []any{0.5}) {
		t.Fatalf("Vals = %#v", got)
	}
	if got := memberJSON(t, object, "Tags"); got != nil {
		t.Fatalf("null Tags = %#v", got)
	}
}

func TestDecodeStructureAllBuiltins(t *testing.T) {
	instant := time.Date(2025, 3, 19, 12, 34, 56, 123000000, time.UTC)
	info := structureDefinition(ua.StructureTypeStructure, "builtin",
		[]ua.TypeID{
			ua.TypeIDSByte, ua.TypeIDByte, ua.TypeIDInt16, ua.TypeIDUint16,
			ua.TypeIDInt64, ua.TypeIDUint64, ua.TypeIDFloat, ua.TypeIDDateTime,
			ua.TypeIDGUID, ua.TypeIDByteString, ua.TypeIDNodeID,
			ua.TypeIDStatusCode, ua.TypeIDQualifiedName, ua.TypeIDLocalizedText,
		},
		testFieldOf("S", ua.TypeIDSByte, -1),
		testFieldOf("B", ua.TypeIDByte, -1),
		testFieldOf("I16", ua.TypeIDInt16, -1),
		testFieldOf("U16", ua.TypeIDUint16, -1),
		testFieldOf("I64", ua.TypeIDInt64, -1),
		testFieldOf("U64", ua.TypeIDUint64, -1),
		testFieldOf("F", ua.TypeIDFloat, -1),
		testFieldOf("When", ua.TypeIDDateTime, -1),
		testFieldOf("G", ua.TypeIDGUID, -1),
		testFieldOf("Blob", ua.TypeIDByteString, -1),
		testFieldOf("Ref", ua.TypeIDNodeID, -1),
		testFieldOf("Code", ua.TypeIDStatusCode, -1),
		testFieldOf("QN", ua.TypeIDQualifiedName, -1),
		testFieldOf("LT", ua.TypeIDLocalizedText, -1),
	)
	body := append([]byte(nil), 0x80, 200)
	body = binary.LittleEndian.AppendUint16(body, 0x8000)
	body = binary.LittleEndian.AppendUint16(body, 65535)
	// Int64 and UInt64 travel as little-endian 64-bit values.
	body = binary.LittleEndian.AppendUint64(body, math.MaxInt64)
	body = binary.LittleEndian.AppendUint64(body, 0xFEDCBA9876543210)
	body = binary.LittleEndian.AppendUint32(body, math.Float32bits(2.5))
	body = appendBodyDateTime(body, instant)
	body = append(body, guidBytes("C0BA71DD-2011-44DA-AB01-D0F03E2B7BC6")...)
	body = binary.LittleEndian.AppendUint32(body, 3)
	body = append(body, 1, 2, 3)
	// NodeId ns=2;i=300 in four-byte form.
	body = append(body, 0x01, 2)
	body = binary.LittleEndian.AppendUint16(body, 300)
	body = binary.LittleEndian.AppendUint32(body, 2147614720)
	// QualifiedName ns 3 "demo", LocalizedText with text only.
	body = binary.LittleEndian.AppendUint16(body, 3)
	body = appendBodyString(body, "demo")
	body = append(body, 0x02)
	body = appendBodyString(body, "hello")

	object := decodeOne(t, info, body)
	checks := []struct {
		name string
		want any
	}{
		{"S", float64(-128)},
		{"B", float64(200)},
		{"I16", float64(-32768)},
		{"U16", float64(65535)},
		{"I64", []any{float64(2147483647), float64(4294967295)}},
		{"U64", []any{float64(0xFEDCBA98), float64(0x76543210)}},
		{"F", 2.5},
		{"When", "2025-03-19T12:34:56.123Z"},
		{"G", "C0BA71DD-2011-44DA-AB01-D0F03E2B7BC6"},
		{"Blob", map[string]any{"type": "Buffer", "data": []any{1.0, 2.0, 3.0}}},
		{"Ref", "ns=2;i=300"},
		{"Code", map[string]any{"value": 2147614720.0}},
		{"QN", map[string]any{"namespaceIndex": 3.0, "name": "demo"}},
		{"LT", map[string]any{"text": "hello"}},
	}
	for _, check := range checks {
		if got := memberJSON(t, object, check.name); !reflect.DeepEqual(got, check.want) {
			t.Fatalf("%s = %#v, want %#v", check.name, got, check.want)
		}
	}
}

func TestDecodeStructureNested(t *testing.T) {
	structureDefinition(ua.StructureTypeStructure, "point",
		[]ua.TypeID{ua.TypeIDDouble, ua.TypeIDDouble},
		testFieldOf("Low", ua.TypeIDDouble, -1),
		testFieldOf("High", ua.TypeIDDouble, -1),
	)
	outer := structureDefinition(ua.StructureTypeStructure, "holder",
		[]ua.TypeID{ua.TypeIDExtensionObject, ua.TypeIDInt32},
		testFieldOf("Range", ua.TypeIDExtensionObject, -1),
		testFieldOf("Scale", ua.TypeIDInt32, -1),
	)
	innerBody := binary.LittleEndian.AppendUint64(nil, math.Float64bits(1))
	innerBody = binary.LittleEndian.AppendUint64(innerBody, math.Float64bits(9))
	// Nested extension object: Range's binary encoding id i=8865 in
	// four-byte form, mask, length, body.
	nested := appendTestExtension(nil, 0, id.Range_Encoding_DefaultBinary, innerBody)
	body := append(nested, 7, 0, 0, 0)
	object := decodeOne(t, outer, body)
	ext, ok := object.member("Range")
	if !ok {
		t.Fatal("Range member missing")
	}
	rendered := string(appendDecodedJSON(nil, ext))
	var decoded any
	if err := json.Unmarshal([]byte(rendered), &decoded); err != nil {
		t.Fatalf("Range JSON: %v", err)
	}
	if !reflect.DeepEqual(decoded, map[string]any{"low": 1.0, "high": 9.0}) {
		t.Fatalf("Range = %#v", decoded)
	}
	if got := memberJSON(t, object, "Scale"); got != 7.0 {
		t.Fatalf("Scale = %#v", got)
	}
}

func TestDecodeStructureTruncated(t *testing.T) {
	info := structureDefinition(ua.StructureTypeStructure, "trunc",
		[]ua.TypeID{ua.TypeIDInt32, ua.TypeIDString},
		testFieldOf("Count", ua.TypeIDInt32, -1),
		testFieldOf("Label", ua.TypeIDString, -1),
	)
	// Int32 present, string length prefix naming more bytes than remain.
	body := binary.LittleEndian.AppendUint32(nil, 1)
	body = binary.LittleEndian.AppendUint32(body, 200)
	if _, err := decodeStructureBody(body, info); err == nil {
		t.Fatal("truncated body accepted")
	}
	// Array length beyond the remaining bytes.
	arrays := structureDefinition(ua.StructureTypeStructure, "truncarr",
		[]ua.TypeID{ua.TypeIDInt32},
		testFieldOf("Nums", ua.TypeIDInt32, 1),
	)
	arr := binary.LittleEndian.AppendUint32(nil, 100)
	arr = binary.LittleEndian.AppendUint32(arr, 1)
	if _, err := decodeStructureBody(arr, arrays); err == nil {
		t.Fatal("oversized array accepted")
	}
	// A field whose wire type the resolver never determined.
	unknown := structureDefinition(ua.StructureTypeStructure, "unknown",
		[]ua.TypeID{0},
		testFieldOf("Mystery", 0, -1),
	)
	if _, err := decodeStructureBody(nil, unknown); err == nil {
		t.Fatal("unknown field type accepted")
	}
}

func TestDecodeStructureJSONNullsAndOrder(t *testing.T) {
	info := structureDefinition(ua.StructureTypeStructure, "order",
		[]ua.TypeID{ua.TypeIDString, ua.TypeIDInt32, ua.TypeIDString},
		testFieldOf("Zulu", ua.TypeIDString, -1),
		testFieldOf("Alpha", ua.TypeIDInt32, -1),
		testFieldOf("Mike", ua.TypeIDString, -1),
	)
	body := appendBodyString(nil, "last")
	body = binary.LittleEndian.AppendUint32(body, 1)
	body = binary.LittleEndian.AppendUint32(body, 0xffffffff)
	object := decodeOne(t, info, body)
	// The same rendering decodedStructureJSON performs: declaration order,
	// node-opcua member spelling, explicit nulls kept.
	out := make([]byte, 0, 64)
	out = append(out, '{')
	for i, member := range object.members {
		if i > 0 {
			out = append(out, ',')
		}
		out = appendJSONString(out, lowerFirstLetter(member.name))
		out = append(out, ':')
		out = appendDecodedJSON(out, member.value)
	}
	out = append(out, '}')
	if string(out) != `{"zulu":"last","alpha":1,"mike":null}` {
		t.Fatalf("rendered = %s", out)
	}
}

func TestRegisterRawStructure(t *testing.T) {
	// A fresh id registers; re-registering is a no-op; an id the ua package
	// owns natively is refused.
	free := ua.NewNumericNodeID(9, 4242)
	if !registerRawStructure(free) {
		t.Fatal("fresh id refused")
	}
	if !registerRawStructure(free) {
		t.Fatal("re-registration refused")
	}
	if registerRawStructure(ua.NewNumericNodeID(0, id.Range_Encoding_DefaultBinary)) { // Range
		t.Fatal("native-owned id accepted")
	}
	// Values of the registered id keep their body.
	wire := appendTestExtension(nil, 9, 4242, []byte{1, 2, 3})
	ext := new(ua.ExtensionObject)
	if _, err := ext.Decode(wire); err != nil {
		t.Fatalf("decode: %v", err)
	}
	raw, ok := ext.Value.(*rawStructure)
	if !ok {
		t.Fatalf("value type %T", ext.Value)
	}
	if !reflect.DeepEqual(raw.body, []byte{1, 2, 3}) {
		t.Fatalf("body = %#v", raw.body)
	}
	// A natively owned id decodes to its own type.
	native := appendTestExtension(nil, 0, id.Range_Encoding_DefaultBinary, func() []byte {
		b := binary.LittleEndian.AppendUint64(nil, math.Float64bits(-5))
		return binary.LittleEndian.AppendUint64(b, math.Float64bits(32))
	}())
	ext = new(ua.ExtensionObject)
	if _, err := ext.Decode(native); err != nil {
		t.Fatalf("native decode: %v", err)
	}
	if _, ok := ext.Value.(*ua.Range); !ok {
		t.Fatalf("native value type %T", ext.Value)
	}
	if registerRawStructure(nil) {
		t.Fatal("nil id accepted")
	}
}

func TestLowerFirstLetter(t *testing.T) {
	cases := map[string]string{
		"Pressure":    "pressure",
		"RPM":         "RPM",
		"HTTPPort":    "htTPPort",
		"Foo_Bar":     "foo_bar",
		"AB_CD":       "AB_CD",
		"_id":         "_id",
		"":            "",
		"X":           "x",
		"PressureURL": "pressureURL",
	}
	for in, want := range cases {
		if got := lowerFirstLetter(in); got != want {
			t.Fatalf("lowerFirstLetter(%q) = %q, want %q", in, got, want)
		}
	}
}
