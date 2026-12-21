package opcuaruntime

import (
	"encoding/binary"
	"math"
	"strconv"
	"sync"
	"time"
	"unicode"

	"github.com/gopcua/opcua/ua"
)

// The ua package drops the body of extension objects it cannot decode, so a
// device's custom structures arrive empty. rawStructure is registered as a
// placeholder for those types instead: it keeps the undecoded body, and the
// decoder below turns it into values once the type's StructureDefinition is
// known. Registration happens when the type resolver reads the definition,
// which always precedes the first value read of that type in the adapter.

// rawStructure holds the binary body of an extension object the ua package
// has no type for. The encoding node id is not part of the body; callers get
// it from the enclosing ExtensionObject.
type rawStructure struct {
	body []byte
}

// Decode implements ua.BinaryDecoder, which the extension object decoder
// calls for registered placeholder types. The body is copied because the
// wire buffer it points into is reused by the connection.
func (r *rawStructure) Decode(b []byte) (int, error) {
	r.body = append([]byte(nil), b...)
	return len(b), nil
}

// fieldWire is the wire form of one structure field: a built-in type, or a
// structure-typed field decoded inline against another recorded type.
type fieldWire struct {
	basic  ua.TypeID
	inline *structureInfo
}

// structureInfo is one decoded structure type: its definition, the encoding
// id its values arrive under, and the wire form of every field. The wire
// forms are filled in by the type resolver, which can walk subtyping chains;
// a zero entry means the decoder cannot decode that field.
type structureInfo struct {
	dataTypeID string
	encodingID string
	definition *ua.StructureDefinition
	// native reports that the encoding id is owned by a type the ua package
	// decodes itself; the placeholder registration was refused there.
	native bool

	basicMu sync.Mutex
	basics  []ua.TypeID
	inlines map[int]*structureInfo
}

// setBasic records the built-in wire type of one field for the decoder.
func (s *structureInfo) setBasic(i int, t ua.TypeID) {
	if s == nil || i < 0 {
		return
	}
	s.basicMu.Lock()
	defer s.basicMu.Unlock()
	if i >= len(s.basics) {
		grown := make([]ua.TypeID, len(s.definition.Fields))
		copy(grown, s.basics)
		s.basics = grown
	}
	s.basics[i] = t
}

// setInline records that one field carries another structure type inline.
func (s *structureInfo) setInline(i int, target *structureInfo) {
	if s == nil || i < 0 || target == nil {
		return
	}
	s.basicMu.Lock()
	defer s.basicMu.Unlock()
	if s.inlines == nil {
		s.inlines = map[int]*structureInfo{}
	}
	s.inlines[i] = target
}

// wire returns the wire form of one field; a zero basic type and no inline
// target means the field cannot be decoded.
func (s *structureInfo) wire(i int) fieldWire {
	if s == nil {
		return fieldWire{}
	}
	s.basicMu.Lock()
	defer s.basicMu.Unlock()
	w := fieldWire{}
	if i < len(s.basics) {
		w.basic = s.basics[i]
	}
	w.inline = s.inlines[i]
	return w
}

// structureInfos maps encoding and data type ids to the structure types they
// name. Entries accumulate for the process lifetime, mirroring the ua
// package's own extension object registry.
var structureInfos = struct {
	mu         sync.RWMutex
	byEncoding map[string]*structureInfo
	byDataType map[string]*structureInfo
}{byEncoding: map[string]*structureInfo{}, byDataType: map[string]*structureInfo{}}

func structureInfoByEncoding(key string) *structureInfo {
	structureInfos.mu.RLock()
	defer structureInfos.mu.RUnlock()
	return structureInfos.byEncoding[key]
}

func structureInfoByDataType(key string) *structureInfo {
	structureInfos.mu.RLock()
	defer structureInfos.mu.RUnlock()
	return structureInfos.byDataType[key]
}

// registerStructureDefinition records a structure definition the resolver
// read and registers the body placeholder under the type's binary encoding
// id, so subsequent values of the type decode instead of being dropped.
func registerStructureDefinition(dataTypeID string, definition *ua.StructureDefinition) {
	if definition == nil {
		return
	}
	encoding := nodeIDString(definition.DefaultEncodingID)
	info := &structureInfo{
		dataTypeID: dataTypeID,
		encodingID: encoding,
		definition: definition,
		native:     !registerRawStructure(definition.DefaultEncodingID),
	}
	structureInfos.mu.Lock()
	defer structureInfos.mu.Unlock()
	if encoding != "" {
		structureInfos.byEncoding[encoding] = info
	}
	structureInfos.byDataType[dataTypeID] = info
}

// registerRawStructure registers the placeholder under one encoding id. A
// panic means a type the ua package decodes natively owns the id already;
// that decoder is preferable to the placeholder, so the panic is reported as
// a refusal instead.
func registerRawStructure(id *ua.NodeID) (registered bool) {
	if id == nil {
		return false
	}
	defer func() {
		if recover() != nil {
			registered = false
		}
	}()
	ua.RegisterExtensionObject(id, new(rawStructure))
	return true
}

// decodedObject is one decoded structure instance: members in declaration
// order with their original field names. A member is absent when an optional
// field was not sent; a nil value is the JS null an explicit null member
// decodes to.
type decodedObject struct {
	members []decodedMember
}

type decodedMember struct {
	name  string
	value any
}

// member looks a member up by original field name.
func (o *decodedObject) member(name string) (any, bool) {
	for i := range o.members {
		if o.members[i].name == name {
			return o.members[i].value, true
		}
	}
	return nil, false
}

// inlineValue is a structure-typed field decoded in place. Concrete
// structure fields carry no extension object frame on the wire; node-opcua
// encodes them as their own fields, and so does this decoder.
type inlineValue struct {
	info   *structureInfo
	object *decodedObject
}

// errUndecodedField marks a field whose wire type the resolver never
// determined; the whole body is treated as undecodable.
var errUndecodedField = errorString("opcua: structure field type not resolved")

type errorString string

func (e errorString) Error() string { return string(e) }

// decodeStructureBody decodes one raw extension object body against a
// recorded definition.
func decodeStructureBody(body []byte, info *structureInfo) (*decodedObject, error) {
	return decodeStructure(&bodyReader{b: body}, info)
}

// decodeStructure decodes one structure from a shared reader. Structures of
// type 0 encode every field in order; type 1 prefixes them with a bitmask of
// the optional fields, which node-opcua writes as a single UInt32 and omits
// entirely when the structure has only optional fields and none are set, so
// the mask is read only while body bytes remain.
func decodeStructure(r *bodyReader, info *structureInfo) (*decodedObject, error) {
	definition := info.definition
	var mask uint32
	if definition.StructureType != ua.StructureTypeUnion && hasOptionalFields(definition) && r.remaining() > 0 {
		mask = r.u32()
	}
	out := &decodedObject{}
	optional := 0
	for i, field := range definition.Fields {
		if field.IsOptional {
			set := mask&(1<<uint(optional)) != 0
			optional++
			if !set {
				continue
			}
		}
		wire := info.wire(i)
		var (
			value any
			err   error
		)
		switch {
		case wire.inline != nil && field.ValueRank >= 1:
			value, err = r.inlineArray(wire.inline)
		case wire.inline != nil:
			value, err = r.inline(wire.inline)
		case field.ValueRank >= 1:
			value, err = r.array(wire.basic)
		default:
			value, err = r.scalar(wire.basic)
		}
		if err != nil {
			return nil, err
		}
		out.members = append(out.members, decodedMember{name: field.Name, value: value})
	}
	return out, nil
}

// hasOptionalFields reports whether any field is optional, the condition
// node-opcua uses to decide that a bitmask precedes the fields.
func hasOptionalFields(definition *ua.StructureDefinition) bool {
	for _, field := range definition.Fields {
		if field.IsOptional {
			return true
		}
	}
	return false
}

// bodyReader walks one structure body.
type bodyReader struct {
	b   []byte
	pos int
}

func (r *bodyReader) remaining() int { return len(r.b) - r.pos }

func (r *bodyReader) u8() byte {
	if r.remaining() < 1 {
		r.pos = len(r.b) + 1
		return 0
	}
	c := r.b[r.pos]
	r.pos++
	return c
}

func (r *bodyReader) u16() uint16 {
	if r.remaining() < 2 {
		r.pos = len(r.b) + 1
		return 0
	}
	v := binary.LittleEndian.Uint16(r.b[r.pos:])
	r.pos += 2
	return v
}

func (r *bodyReader) u32() uint32 {
	if r.remaining() < 4 {
		r.pos = len(r.b) + 1
		return 0
	}
	v := binary.LittleEndian.Uint32(r.b[r.pos:])
	r.pos += 4
	return v
}

func (r *bodyReader) u64() uint64 {
	if r.remaining() < 8 {
		r.pos = len(r.b) + 1
		return 0
	}
	v := binary.LittleEndian.Uint64(r.b[r.pos:])
	r.pos += 8
	return v
}

func (r *bodyReader) f32() float32 { return math.Float32frombits(r.u32()) }

func (r *bodyReader) f64() float64 { return math.Float64frombits(r.u64()) }

// fail marks the reader broken after a truncated or malformed read.
func (r *bodyReader) fail() { r.pos = len(r.b) + 1 }

func (r *bodyReader) err() error {
	if r.pos > len(r.b) {
		return errorString("opcua: truncated structure body")
	}
	return nil
}

// decodeLib decodes one value with the ua package's own decoder, keeping the
// wire interpretation identical to the rest of the adapter. Values the
// package has no Decode method for go through its reflection decoder.
func decodeLib(r *bodyReader, v any) {
	n, err := ua.Decode(r.b[r.pos:], v)
	if err != nil {
		r.fail()
	} else {
		r.pos += n
	}
}

// text reads one length-prefixed UTF-8 string. A length of -1 is the null
// string node-opcua decodes; has reports whether a value exists.
func (r *bodyReader) text() (s string, has bool) {
	n := r.u32()
	if n == 0xffffffff {
		return "", false
	}
	if uint64(n) > uint64(r.remaining()) {
		r.fail()
		return "", false
	}
	s = string(r.b[r.pos : r.pos+int(n)])
	r.pos += int(n)
	return s, true
}

// blob reads one length-prefixed byte string; -1 is null, 0 the empty value.
func (r *bodyReader) blob() []byte {
	n := r.u32()
	if n == 0xffffffff {
		return nil
	}
	if uint64(n) > uint64(r.remaining()) {
		r.fail()
		return nil
	}
	b := make([]byte, n)
	copy(b, r.b[r.pos:int(r.pos)+int(n)])
	r.pos += int(n)
	return b
}

// guidText decodes the 16 wire bytes the way node-opcua spells them: upper
// case and dashed.
func (r *bodyReader) guidText() string {
	if r.remaining() < 16 {
		r.fail()
		return nullGUID
	}
	b := r.b[r.pos : r.pos+16]
	r.pos += 16
	data4 := make([]byte, 8)
	copy(data4, b[8:])
	g := &ua.GUID{Data1: binary.LittleEndian.Uint32(b), Data2: binary.LittleEndian.Uint16(b[4:]), Data3: binary.LittleEndian.Uint16(b[6:]), Data4: data4}
	return guidJSON(g)
}

// nodeID decodes one node id with the ua package's own decoder.
func (r *bodyReader) nodeID() *ua.NodeID {
	id := new(ua.NodeID)
	decodeLib(r, id)
	return id
}

// scalar decodes one field value of a built-in type. The returned any mirrors
// the JS value node-opcua's dynamic decoder would hold; nil is the null a
// -1 length decodes to for the string-like types.
func (r *bodyReader) scalar(t ua.TypeID) (any, error) {
	switch t {
	case ua.TypeIDBoolean:
		return r.u8() != 0, r.err()
	case ua.TypeIDSByte:
		return int8(r.u8()), r.err()
	case ua.TypeIDByte:
		return r.u8(), r.err()
	case ua.TypeIDInt16:
		return int16(r.u16()), r.err()
	case ua.TypeIDUint16:
		return r.u16(), r.err()
	case ua.TypeIDInt32:
		return int32(r.u32()), r.err()
	case ua.TypeIDUint32:
		return r.u32(), r.err()
	case ua.TypeIDInt64:
		return int64(r.u64()), r.err()
	case ua.TypeIDUint64:
		return r.u64(), r.err()
	case ua.TypeIDFloat:
		return r.f32(), r.err()
	case ua.TypeIDDouble:
		return r.f64(), r.err()
	case ua.TypeIDString, ua.TypeIDXMLElement:
		s, has := r.text()
		if !has {
			return nil, r.err()
		}
		if t == ua.TypeIDXMLElement {
			return ua.XMLElement(s), r.err()
		}
		return s, r.err()
	case ua.TypeIDDateTime:
		// Ticks are 100ns units from the 1601 epoch; node-opcua reads the two
		// words as unsigned, so a sign bit yields a late date, not an error.
		ticks := r.u64()
		return ticksTime(ticks), r.err()
	case ua.TypeIDGUID:
		return r.guidText(), r.err()
	case ua.TypeIDByteString:
		return r.blob(), r.err()
	case ua.TypeIDNodeID:
		return r.nodeID(), r.err()
	case ua.TypeIDExpandedNodeID:
		return r.expandedNodeID(), r.err()
	case ua.TypeIDStatusCode:
		return ua.StatusCode(r.u32()), r.err()
	case ua.TypeIDQualifiedName:
		qn := new(ua.QualifiedName)
		decodeLib(r, qn)
		return qn, r.err()
	case ua.TypeIDLocalizedText:
		lt := new(ua.LocalizedText)
		decodeLib(r, lt)
		return lt, r.err()
	case ua.TypeIDExtensionObject:
		return r.extensionObject(), r.err()
	case ua.TypeIDDataValue:
		dv := new(ua.DataValue)
		decodeLib(r, dv)
		return dv, r.err()
	case ua.TypeIDVariant:
		variant := new(ua.Variant)
		decodeLib(r, variant)
		return variant, r.err()
	case ua.TypeIDDiagnosticInfo:
		di := new(ua.DiagnosticInfo)
		decodeLib(r, di)
		return di, r.err()
	default:
		return nil, errorString("opcua: unknown structure field type")
	}
}

// array decodes one field array; a -1 length is the null array node-opcua
// stores as an explicit null member.
func (r *bodyReader) array(t ua.TypeID) (any, error) {
	n := r.u32()
	if n == 0xffffffff {
		return nil, r.err()
	}
	if uint64(n) > uint64(r.remaining()) {
		r.fail()
		return nil, errorString("opcua: truncated structure body")
	}
	out := make([]any, n)
	for i := range out {
		v, err := r.scalar(t)
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, r.err()
}

// inline decodes one structure-typed field in place, against the recorded
// definition of its type.
func (r *bodyReader) inline(info *structureInfo) (any, error) {
	object, err := decodeStructure(r, info)
	if err != nil {
		return nil, err
	}
	return &inlineValue{info: info, object: object}, r.err()
}

// inlineArray decodes an array of inline structures; a -1 length is the null
// array node-opcua stores as an explicit null member.
func (r *bodyReader) inlineArray(info *structureInfo) (any, error) {
	n := r.u32()
	if n == 0xffffffff {
		return nil, r.err()
	}
	if uint64(n) > uint64(r.remaining()) {
		r.fail()
		return nil, errorString("opcua: truncated structure body")
	}
	out := make([]any, n)
	for i := range out {
		v, err := r.inline(info)
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, r.err()
}

func (r *bodyReader) expandedNodeID() *ua.ExpandedNodeID {
	e := new(ua.ExpandedNodeID)
	decodeLib(r, e)
	return e
}

// extensionObject decodes one nested extension object through the ua
// package's own decoder, so native types decode as themselves, placeholder
// types keep their body, and unknown ones stay empty the way jsonValue has
// always rendered them.
func (r *bodyReader) extensionObject() any {
	typeID := r.nodeID()
	mask := r.u8()
	if mask == ua.ExtensionObjectEmpty {
		return nil
	}
	length := r.u32()
	if length == 0 || length == 0xffffffff {
		return nil
	}
	if uint64(length) > uint64(r.remaining()) {
		r.fail()
		return nil
	}
	body := r.b[r.pos : r.pos+int(length)]
	r.pos += int(length)
	// Re-spell the frame the way the ua package writes it and let its decoder
	// pick the native type or the registered placeholder.
	wire := make([]byte, 0, len(body)+64)
	if id, err := ua.NewExpandedNodeID(typeID, "", 0).Encode(); err == nil {
		wire = append(wire, id...)
	} else {
		wire = append(wire, 0x00, 0x00)
	}
	wire = append(wire, mask)
	wire = binary.LittleEndian.AppendUint32(wire, length)
	wire = append(wire, body...)
	e := new(ua.ExtensionObject)
	if _, err := e.Decode(wire); err != nil {
		return nil
	}
	return e
}

// epochOffsetMS is the distance the OPC UA dateTime epoch (1601-01-01) sits
// before the Unix epoch, in milliseconds.
const epochOffsetMS = int64(11644473600000)

// ticksTime converts an OPC UA dateTime tick count the way node-opcua's
// decoder does: ms precision, sub-millisecond units dropped.
func ticksTime(ticks uint64) time.Time {
	ms := int64(ticks/10000) - epochOffsetMS
	return time.Unix(ms/1000, (ms%1000)*int64(time.Millisecond)).UTC()
}

// lowerFirstLetter ports node-opcua's member spelling of dynamic structures:
// an all-uppercase word stays unchanged, underscore-separated segments are
// processed separately, otherwise the first letter (or first two, when the
// third character keeps the acronym reading) is lowercased.
func lowerFirstLetter(str string) string {
	runes := []rune(str)
	if len(runes) == 0 {
		return str
	}
	if len(runes) >= 2 && countUpperRunes(runes) == countAlphaRunes(runes) {
		return str
	}
	if indexByteRunes(runes, '_') >= 0 {
		parts := splitRunes(runes, '_')
		for i := range parts {
			parts[i] = lowerFirstLetter(parts[i])
		}
		return joinRunes(parts, '_')
	}
	if len(runes) > 3 && isUpperRune(runes[1]) && isUpperRune(runes[2]) {
		return string(unicode.ToLower(runes[0])) + string(unicode.ToLower(runes[1])) + string(runes[2:])
	}
	return string(unicode.ToLower(runes[0])) + string(runes[1:])
}

func isUpperRune(r rune) bool { return r >= 'A' && r <= 'Z' }

func isAlphaRune(r rune) bool { return isUpperRune(r) || r >= 'a' && r <= 'z' }

func countUpperRunes(runes []rune) int {
	n := 0
	for _, r := range runes {
		if isUpperRune(r) {
			n++
		}
	}
	return n
}

func countAlphaRunes(runes []rune) int {
	n := 0
	for _, r := range runes {
		if isAlphaRune(r) {
			n++
		}
	}
	return n
}

func indexByteRunes(runes []rune, b byte) int {
	for i, r := range runes {
		if r == rune(b) {
			return i
		}
	}
	return -1
}

func splitRunes(runes []rune, sep byte) []string {
	var out []string
	start := 0
	for i, r := range runes {
		if r == rune(sep) {
			out = append(out, string(runes[start:i]))
			start = i + 1
		}
	}
	return append(out, string(runes[start:]))
}

func joinRunes(parts []string, sep byte) string {
	out := ""
	for i, p := range parts {
		if i > 0 {
			out += string(sep)
		}
		out += p
	}
	return out
}

// appendDecodedJSON renders one decoded structure member the way
// JSON.stringify of node-opcua's decoded value would.
func appendDecodedJSON(dst []byte, v any) []byte {
	switch x := v.(type) {
	case nil:
		return append(dst, "null"...)
	case bool:
		return strconv.AppendBool(dst, x)
	case int8:
		return strconv.AppendInt(dst, int64(x), 10)
	case byte:
		return strconv.AppendUint(dst, uint64(x), 10)
	case int16:
		return strconv.AppendInt(dst, int64(x), 10)
	case uint16:
		return strconv.AppendUint(dst, uint64(x), 10)
	case int32:
		return strconv.AppendInt(dst, int64(x), 10)
	case uint32:
		return strconv.AppendUint(dst, uint64(x), 10)
	case int64:
		return appendJSONInt64(dst, x)
	case uint64:
		return appendJSONUInt64(dst, x)
	case float32:
		return appendJSONNumber(dst, float64(x))
	case float64:
		return appendJSONNumber(dst, x)
	case string:
		return appendJSONString(dst, x)
	case ua.XMLElement:
		return appendJSONString(dst, string(x))
	case time.Time:
		return appendJSONString(dst, jsonTime(x))
	case ua.StatusCode:
		return appendJSONStatusCode(dst, x)
	case []byte:
		return appendJSONByteString(dst, x)
	case []any:
		dst = append(dst, '[')
		for i, e := range x {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = appendDecodedJSON(dst, e)
		}
		return append(dst, ']')
	case *ua.NodeID:
		return appendJSONString(dst, nodeIDString(x))
	case *ua.ExpandedNodeID:
		return appendJSONString(dst, expandedNodeIDString(x))
	case *ua.QualifiedName:
		return appendJSONQualifiedName(dst, x)
	case *ua.LocalizedText:
		return appendJSONLocalizedText(dst, x)
	case *ua.DataValue:
		return appendJSONDataValue(dst, x)
	case *ua.Variant:
		return appendJSONVariant(dst, x, true)
	case *ua.DiagnosticInfo:
		return appendJSONDiagnosticInfo(dst, x)
	case *ua.ExtensionObject:
		return appendJSONExtensionObject(dst, x)
	case *inlineValue:
		if x == nil || x.object == nil {
			return append(dst, "null"...)
		}
		dst = append(dst, '{')
		first := true
		for _, member := range x.object.members {
			// Members of a standard type the ua package models natively are
			// stringified through its schema, which drops null fields;
			// dynamic members keep them.
			if member.value == nil && x.info != nil && x.info.native {
				continue
			}
			if !first {
				dst = append(dst, ',')
			}
			first = false
			dst = appendJSONString(dst, lowerFirstLetter(member.name))
			dst = append(dst, ':')
			dst = appendDecodedJSON(dst, member.value)
		}
		return append(dst, '}')
	}
	return append(dst, "null"...)
}

// decodedStructureJSON renders one raw structure body against the
// definition its encoding id names. Members carry node-opcua's spelling of
// the original field names in declaration order; a member the value left
// out (an unset optional field) disappears, an explicit null stays null.
func decodedStructureJSON(raw *rawStructure, e *ua.ExtensionObject) ([]byte, bool) {
	if e == nil || e.TypeID == nil || e.TypeID.NodeID == nil {
		return nil, false
	}
	info := structureInfoByEncoding(nodeIDString(e.TypeID.NodeID))
	if info == nil || info.native {
		return nil, false
	}
	decoded, err := decodeStructureBody(raw.body, info)
	if err != nil {
		return nil, false
	}
	out := make([]byte, 0, 64)
	out = append(out, '{')
	for i, member := range decoded.members {
		if i > 0 {
			out = append(out, ',')
		}
		out = appendJSONString(out, lowerFirstLetter(member.name))
		out = append(out, ':')
		out = appendDecodedJSON(out, member.value)
	}
	return append(out, '}'), true
}
