package opcuaruntime

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/gopcua/opcua/ua"
)

// jsonValue converts a Variant's value to the JSON form node-opcua produced:
// what JSON.stringify(variant.value) emits for the wire-decoded value that
// server.mjs forwards as the `value` field. The result is pre-encoded, so a
// caller serializing it without HTML escaping (an Encoder with
// SetEscapeHTML(false), the way the response payload is written) reproduces it
// byte for byte: Go maps would shuffle the keys of object values, the default
// json.Marshal HTML-escapes strings and rejects NaN, and the wire shapes
// (Int64 pairs, typed numeric arrays) have no Go equivalent.
func jsonValue(v *ua.Variant) any {
	return json.RawMessage(appendJSONVariant(nil, v, false))
}

// wireTime returns the JSON form of a DataValue timestamp: an ISO string when
// the field is present, JSON null when the server did not send one (node-opcua
// decodes the absent field as null, and stringify emits it verbatim). A zero
// time with the field present is the OPC UA epoch: a tick count of zero.
func wireTime(t time.Time, present bool) any {
	if !present {
		return nil
	}
	return jsonTime(t)
}

// opcuaEpoch is tick 0 of the OPC UA dateTime, the value node-opcua emits for
// a zero tick count.
var opcuaEpoch = time.Date(1601, 1, 1, 0, 0, 0, 0, time.UTC)

func jsonTime(t time.Time) string {
	if t.IsZero() {
		t = opcuaEpoch
	}
	return t.UTC().Format("2006-01-02T15:04:05.000Z07:00")
}

// appendJSONVariant renders one variant. asField wraps it in the
// {dataType,arrayType,value,dimensions} object node-opcua emits for a nested
// variant; a bare value is the value itself.
func appendJSONVariant(dst []byte, v *ua.Variant, asField bool) []byte {
	if v == nil || v.Type() == ua.TypeIDNull {
		if asField {
			// stringify skips a null value: only dataType and arrayType remain.
			return append(dst, `{"dataType":"Null","arrayType":"Scalar"}`...)
		}
		return append(dst, "null"...)
	}
	if !asField {
		switch {
		case v.Has(ua.VariantArrayDimensions):
			return appendJSONMatrix(dst, v)
		case v.Has(ua.VariantArrayValues):
			return appendJSONArray(dst, v)
		default:
			return appendJSONScalar(dst, v.Type(), v.Value())
		}
	}
	dst = append(dst, `{"dataType":`...)
	dst = appendJSONString(dst, dataTypeNames[v.Type()])
	switch {
	case v.Has(ua.VariantArrayDimensions):
		dst = append(dst, `,"arrayType":"Matrix","value":`...)
		dst = appendJSONMatrix(dst, v)
		dst = append(dst, `,"dimensions":`...)
		dst = appendJSONInt32Slice(dst, v.ArrayDimensions())
	case v.Has(ua.VariantArrayValues):
		dst = append(dst, `,"arrayType":"Array","value":`...)
		dst = appendJSONArray(dst, v)
	default:
		dst = append(dst, `,"arrayType":"Scalar","value":`...)
		dst = appendJSONScalar(dst, v.Type(), v.Value())
	}
	return append(dst, '}')
}

// dataTypeNames spells the type ids the way node-opcua's DataType enum does.
var dataTypeNames = map[ua.TypeID]string{
	ua.TypeIDNull:            "Null",
	ua.TypeIDBoolean:         "Boolean",
	ua.TypeIDSByte:           "SByte",
	ua.TypeIDByte:            "Byte",
	ua.TypeIDInt16:           "Int16",
	ua.TypeIDUint16:          "UInt16",
	ua.TypeIDInt32:           "Int32",
	ua.TypeIDUint32:          "UInt32",
	ua.TypeIDInt64:           "Int64",
	ua.TypeIDUint64:          "UInt64",
	ua.TypeIDFloat:           "Float",
	ua.TypeIDDouble:          "Double",
	ua.TypeIDString:          "String",
	ua.TypeIDDateTime:        "DateTime",
	ua.TypeIDGUID:            "Guid",
	ua.TypeIDByteString:      "ByteString",
	ua.TypeIDXMLElement:      "XmlElement",
	ua.TypeIDNodeID:          "NodeId",
	ua.TypeIDExpandedNodeID:  "ExpandedNodeId",
	ua.TypeIDStatusCode:      "StatusCode",
	ua.TypeIDQualifiedName:   "QualifiedName",
	ua.TypeIDLocalizedText:   "LocalizedText",
	ua.TypeIDExtensionObject: "ExtensionObject",
	ua.TypeIDDataValue:       "DataValue",
	ua.TypeIDVariant:         "Variant",
	ua.TypeIDDiagnosticInfo:  "DiagnosticInfo",
}

func appendJSONScalar(dst []byte, t ua.TypeID, val any) []byte {
	switch t {
	case ua.TypeIDBoolean:
		return strconv.AppendBool(dst, val.(bool))
	case ua.TypeIDSByte:
		return strconv.AppendInt(dst, int64(val.(int8)), 10)
	case ua.TypeIDByte:
		return strconv.AppendUint(dst, uint64(val.(byte)), 10)
	case ua.TypeIDInt16:
		return strconv.AppendInt(dst, int64(val.(int16)), 10)
	case ua.TypeIDUint16:
		return strconv.AppendUint(dst, uint64(val.(uint16)), 10)
	case ua.TypeIDInt32:
		return strconv.AppendInt(dst, int64(val.(int32)), 10)
	case ua.TypeIDUint32:
		return strconv.AppendUint(dst, uint64(val.(uint32)), 10)
	case ua.TypeIDInt64:
		return appendJSONInt64(dst, val.(int64))
	case ua.TypeIDUint64:
		return appendJSONUInt64(dst, val.(uint64))
	case ua.TypeIDFloat:
		// Promote before formatting: encoding/json on a float32 would round the
		// way Go spells a float32, not the way V8 spells the promoted double.
		return appendJSONNumber(dst, float64(val.(float32)))
	case ua.TypeIDDouble:
		return appendJSONNumber(dst, val.(float64))
	case ua.TypeIDString:
		return appendJSONString(dst, val.(string))
	case ua.TypeIDXMLElement:
		return appendJSONString(dst, string(val.(ua.XMLElement)))
	case ua.TypeIDDateTime:
		return appendJSONString(dst, jsonTime(val.(time.Time)))
	case ua.TypeIDGUID:
		return appendJSONString(dst, guidJSON(val.(*ua.GUID)))
	case ua.TypeIDByteString:
		return appendJSONByteString(dst, val.([]byte))
	case ua.TypeIDNodeID:
		return appendJSONString(dst, nodeIDString(val.(*ua.NodeID)))
	case ua.TypeIDExpandedNodeID:
		return appendJSONString(dst, expandedNodeIDString(val.(*ua.ExpandedNodeID)))
	case ua.TypeIDStatusCode:
		return appendJSONStatusCode(dst, val.(ua.StatusCode))
	case ua.TypeIDQualifiedName:
		return appendJSONQualifiedName(dst, val.(*ua.QualifiedName))
	case ua.TypeIDLocalizedText:
		return appendJSONLocalizedText(dst, val.(*ua.LocalizedText))
	case ua.TypeIDExtensionObject:
		return appendJSONExtensionObject(dst, val.(*ua.ExtensionObject))
	case ua.TypeIDDataValue:
		return appendJSONDataValue(dst, val.(*ua.DataValue))
	case ua.TypeIDVariant:
		return appendJSONVariant(dst, val.(*ua.Variant), true)
	case ua.TypeIDDiagnosticInfo:
		return appendJSONDiagnosticInfo(dst, val.(*ua.DiagnosticInfo))
	default:
		return append(dst, "null"...)
	}
}

// appendJSONNumber spells a double the way V8 does. encoding/json already
// matches ES6 Number::toString (same fixed/exponential switch points, same
// shortest representation); NaN and the infinities serialize as null because
// stringify emits JSON's null for them.
func appendJSONNumber(dst []byte, f float64) []byte {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return append(dst, "null"...)
	}
	if f == 0 {
		f = 0 // stringify spells -0 as 0
	}
	b, err := json.Marshal(f)
	if err != nil {
		return append(dst, "null"...)
	}
	return append(dst, b...)
}

// appendJSONInt64 spells an Int64 the way node-opcua stores it: a JS array of
// the high and low 32-bit words.
func appendJSONInt64(dst []byte, v int64) []byte {
	dst = append(dst, '[')
	dst = strconv.AppendUint(dst, uint64(uint32(v>>32)), 10)
	dst = append(dst, ',')
	dst = strconv.AppendUint(dst, uint64(uint32(v)), 10)
	return append(dst, ']')
}

func appendJSONUInt64(dst []byte, v uint64) []byte {
	dst = append(dst, '[')
	dst = strconv.AppendUint(dst, v>>32, 10)
	dst = append(dst, ',')
	dst = strconv.AppendUint(dst, uint64(uint32(v)), 10)
	return append(dst, ']')
}

const jsonHexDigits = "0123456789abcdef"

// appendJSONString escapes like JSON.stringify: the five named control
// characters keep their short form, other C0 bytes use \u00xx, and everything
// else (HTML delimiters and non-ASCII runes included) passes through.
func appendJSONString(dst []byte, s string) []byte {
	dst = append(dst, '"')
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '"':
			dst = append(dst, '\\', '"')
		case c == '\\':
			dst = append(dst, '\\', '\\')
		case c == '\b':
			dst = append(dst, '\\', 'b')
		case c == '\f':
			dst = append(dst, '\\', 'f')
		case c == '\n':
			dst = append(dst, '\\', 'n')
		case c == '\r':
			dst = append(dst, '\\', 'r')
		case c == '\t':
			dst = append(dst, '\\', 't')
		case c < 0x20:
			dst = append(dst, '\\', 'u', '0', '0', jsonHexDigits[c>>4], jsonHexDigits[c&0xf])
		default:
			dst = append(dst, c)
		}
	}
	return append(dst, '"')
}

// guidJSON spells a GUID the way node-opcua does: upper case and dashed.
func guidJSON(g *ua.GUID) string {
	if g == nil || len(g.Data4) < 8 {
		return nullGUID
	}
	return fmt.Sprintf("%08X-%04X-%04X-%04X-%012X",
		g.Data1, g.Data2, g.Data3,
		binary.BigEndian.Uint16(g.Data4[:2]), g.Data4[2:])
}

func appendJSONByteString(dst []byte, b []byte) []byte {
	if b == nil {
		return append(dst, "null"...)
	}
	dst = append(dst, `{"type":"Buffer","data":[`...)
	for i, c := range b {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = strconv.AppendUint(dst, uint64(c), 10)
	}
	return append(dst, ']', '}')
}

// expandedNodeIDString appends node-opcua's namespaceUri and serverIndex
// sections, which it only emits when non-empty and non-zero.
func expandedNodeIDString(e *ua.ExpandedNodeID) string {
	if e == nil {
		return ""
	}
	s := nodeIDString(e.NodeID)
	if e.NamespaceURI != "" {
		s += ";namespaceUri:" + e.NamespaceURI
	}
	if e.ServerIndex != 0 {
		s += ";serverIndex:" + strconv.FormatUint(uint64(e.ServerIndex), 10)
	}
	return s
}

// statusCodeValue resolves the number stringify reports for a wire status
// code. node-opcua looks the base code up in its constant table and falls back
// to Bad for unknown ones, keeping the low info bits either way.
func statusCodeValue(status ua.StatusCode) uint32 {
	v := uint32(status)
	if _, ok := statusNames[ua.StatusCode(v&statusCodeBaseMask)]; ok {
		return v
	}
	return uint32(0x80000000) | v&statusCodeInfoMask
}

func appendJSONStatusCode(dst []byte, s ua.StatusCode) []byte {
	dst = append(dst, `{"value":`...)
	dst = strconv.AppendUint(dst, uint64(statusCodeValue(s)), 10)
	return append(dst, '}')
}

func appendJSONQualifiedName(dst []byte, q *ua.QualifiedName) []byte {
	dst = append(dst, `{"namespaceIndex":`...)
	ns := uint64(0)
	var name string
	if q != nil {
		ns = uint64(q.NamespaceIndex)
		name = q.Name
	}
	dst = strconv.AppendUint(dst, ns, 10)
	if name != "" {
		dst = append(dst, `,"name":`...)
		dst = appendJSONString(dst, name)
	}
	return append(dst, '}')
}

func appendJSONLocalizedText(dst []byte, l *ua.LocalizedText) []byte {
	dst = append(dst, '{')
	if l != nil {
		if l.Locale != "" {
			dst = append(dst, `"locale":`...)
			dst = appendJSONString(dst, l.Locale)
			if l.Text != "" {
				dst = append(dst, ',')
			}
		}
		if l.Text != "" {
			dst = append(dst, `"text":`...)
			dst = appendJSONString(dst, l.Text)
		}
	}
	return append(dst, '}')
}

// appendJSONExtensionObject renders the structures the adapter meets in
// practice. node-opcua renders an unmodeled body through an empty schema, so
// stringify produces an empty object for it; a body with no encoding at all
// is null.
func appendJSONExtensionObject(dst []byte, e *ua.ExtensionObject) []byte {
	if e == nil || e.EncodingMask == ua.ExtensionObjectEmpty {
		return append(dst, "null"...)
	}
	switch val := e.Value.(type) {
	case *ua.EUInformation:
		if val == nil {
			break
		}
		dst = append(dst, `{"namespaceUri":`...)
		dst = appendJSONString(dst, val.NamespaceURI)
		dst = append(dst, `,"unitId":`...)
		dst = strconv.AppendInt(dst, int64(val.UnitID), 10)
		dst = append(dst, `,"displayName":`...)
		dst = appendJSONLocalizedText(dst, val.DisplayName)
		dst = append(dst, `,"description":`...)
		dst = appendJSONLocalizedText(dst, val.Description)
		return append(dst, '}')
	case *ua.Range:
		if val == nil {
			break
		}
		dst = append(dst, `{"low":`...)
		dst = appendJSONNumber(dst, val.Low)
		dst = append(dst, `,"high":`...)
		dst = appendJSONNumber(dst, val.High)
		return append(dst, '}')
	case *ua.Argument:
		if val == nil {
			break
		}
		dst = append(dst, `{"name":`...)
		dst = appendJSONString(dst, val.Name)
		dst = append(dst, `,"dataType":`...)
		if val.DataType == nil {
			dst = append(dst, "null"...)
		} else {
			dst = appendJSONString(dst, nodeIDString(val.DataType))
		}
		dst = append(dst, `,"valueRank":`...)
		dst = strconv.AppendInt(dst, int64(val.ValueRank), 10)
		if len(val.ArrayDimensions) > 0 {
			dst = append(dst, `,"arrayDimensions":[`...)
			for i, d := range val.ArrayDimensions {
				if i > 0 {
					dst = append(dst, ',')
				}
				dst = strconv.AppendUint(dst, uint64(d), 10)
			}
			dst = append(dst, ']')
		}
		dst = append(dst, `,"description":`...)
		dst = appendJSONLocalizedText(dst, val.Description)
		return append(dst, '}')
	case *ua.XMLElement:
		if val == nil {
			break
		}
		return appendJSONString(dst, string(*val))
	case *rawStructure:
		// A device structure the ua package cannot decode: render it from
		// its StructureDefinition the way node-opcua's dynamic decoder
		// would, or keep the empty object for types without a definition.
		if val == nil {
			break
		}
		if body, ok := decodedStructureJSON(val, e); ok {
			return append(dst, body...)
		}
	}
	// An unmodeled structure keeps only its opaque body, whose schema fields
	// stringify to nothing.
	return append(dst, '{', '}')
}

func appendJSONDataValue(dst []byte, d *ua.DataValue) []byte {
	if d == nil {
		return append(dst, "null"...)
	}
	dst = append(dst, `{"value":`...)
	dst = appendJSONVariant(dst, d.Value, true)
	dst = append(dst, `,"statusCode":{"value":`...)
	dst = strconv.AppendUint(dst, uint64(statusCodeValue(d.Status)), 10)
	dst = append(dst, '}')
	if d.Has(ua.DataValueSourceTimestamp) {
		dst = append(dst, `,"sourceTimestamp":`...)
		dst = appendJSONString(dst, jsonTime(d.SourceTimestamp))
	}
	dst = append(dst, `,"sourcePicoseconds":`...)
	dst = strconv.AppendUint(dst, uint64(d.SourcePicoseconds), 10)
	if d.Has(ua.DataValueServerTimestamp) {
		dst = append(dst, `,"serverTimestamp":`...)
		dst = appendJSONString(dst, jsonTime(d.ServerTimestamp))
	}
	dst = append(dst, `,"serverPicoseconds":`...)
	dst = strconv.AppendUint(dst, uint64(d.ServerPicoseconds), 10)
	return append(dst, '}')
}

// appendJSONDiagnosticInfo renders node-opcua's schema fields: symbolicId,
// locale and localizedText always appear (stringify reports their -1
// defaults), namespaceUri never does because node-opcua reads the instance
// field under a different spelling than its schema declares, additionalInfo
// and the inner diagnostic appear only when the wire carried them, and the
// inner status code always appears, as Good when absent.
func appendJSONDiagnosticInfo(dst []byte, d *ua.DiagnosticInfo) []byte {
	if d == nil {
		return append(dst, "null"...)
	}
	dst = append(dst, `{"symbolicId":`...)
	dst = appendJSONTableIndex(dst, d.Has(ua.DiagnosticInfoSymbolicID), d.SymbolicID)
	dst = append(dst, `,"locale":`...)
	dst = appendJSONTableIndex(dst, d.Has(ua.DiagnosticInfoLocale), d.Locale)
	dst = append(dst, `,"localizedText":`...)
	dst = appendJSONTableIndex(dst, d.Has(ua.DiagnosticInfoLocalizedText), d.LocalizedText)
	if d.Has(ua.DiagnosticInfoAdditionalInfo) && d.AdditionalInfo != "" {
		dst = append(dst, `,"additionalInfo":`...)
		dst = appendJSONString(dst, d.AdditionalInfo)
	}
	dst = append(dst, `,"innerStatusCode":`...)
	dst = appendJSONStatusCode(dst, d.InnerStatusCode)
	if d.Has(ua.DiagnosticInfoInnerDiagnosticInfo) {
		dst = append(dst, `,"innerDiagnosticInfo":`...)
		dst = appendJSONDiagnosticInfo(dst, d.InnerDiagnosticInfo)
	}
	return append(dst, '}')
}

// appendJSONTableIndex reports -1, the default stringify shows, for a string
// table index the wire did not carry.
func appendJSONTableIndex(dst []byte, present bool, v int32) []byte {
	if !present {
		return strconv.AppendInt(dst, -1, 10)
	}
	return strconv.AppendInt(dst, int64(v), 10)
}

// appendJSONArray renders a one-dimensional array. Boolean, the 64-bit and the
// structured types decode as plain JS arrays; every remaining numeric type
// decodes into a JS typed array, which stringify renders as an {"0":..} object
// instead of a JSON array.
func appendJSONArray(dst []byte, v *ua.Variant) []byte {
	switch v.Type() {
	case ua.TypeIDSByte:
		return appendNumericObjectArray(dst, v, func(dst []byte, x int8) []byte {
			return strconv.AppendInt(dst, int64(x), 10)
		})
	case ua.TypeIDByte:
		// A Byte array decodes as the named []byte alias, not as a plain slice.
		var elems []byte
		if arr, ok := v.Value().(ua.ByteArray); ok {
			elems = arr
		}
		dst = append(dst, '{')
		for i, x := range elems {
			dst = append(dst, '"')
			dst = strconv.AppendInt(dst, int64(i), 10)
			dst = append(dst, '"', ':')
			dst = strconv.AppendUint(dst, uint64(x), 10)
			dst = append(dst, ',')
		}
		if len(elems) > 0 {
			dst = dst[:len(dst)-1]
		}
		return append(dst, '}')
	case ua.TypeIDInt16:
		return appendNumericObjectArray(dst, v, func(dst []byte, x int16) []byte {
			return strconv.AppendInt(dst, int64(x), 10)
		})
	case ua.TypeIDUint16:
		return appendNumericObjectArray(dst, v, func(dst []byte, x uint16) []byte {
			return strconv.AppendUint(dst, uint64(x), 10)
		})
	case ua.TypeIDInt32:
		return appendNumericObjectArray(dst, v, func(dst []byte, x int32) []byte {
			return strconv.AppendInt(dst, int64(x), 10)
		})
	case ua.TypeIDUint32:
		return appendNumericObjectArray(dst, v, func(dst []byte, x uint32) []byte {
			return strconv.AppendUint(dst, uint64(x), 10)
		})
	case ua.TypeIDFloat:
		return appendNumericObjectArray(dst, v, func(dst []byte, x float32) []byte {
			return appendJSONNumber(dst, float64(x))
		})
	case ua.TypeIDDouble:
		return appendNumericObjectArray(dst, v, appendJSONNumber)
	default:
		return appendJSONPlainArray(dst, v)
	}
}

// appendNumericObjectArray renders {"i":el,...}; an empty or nil slice yields
// the empty typed array form stringify produces.
func appendNumericObjectArray[E any](dst []byte, v *ua.Variant, element func([]byte, E) []byte) []byte {
	dst = append(dst, '{')
	elems, _ := v.Value().([]E)
	for i, x := range elems {
		dst = append(dst, '"')
		dst = strconv.AppendInt(dst, int64(i), 10)
		dst = append(dst, '"', ':')
		dst = element(dst, x)
		dst = append(dst, ',')
	}
	if len(elems) > 0 {
		dst = dst[:len(dst)-1]
	}
	return append(dst, '}')
}

func appendJSONPlainArray(dst []byte, v *ua.Variant) []byte {
	dst = append(dst, '[')
	first := true
	sep := func() {
		if !first {
			dst = append(dst, ',')
		}
		first = false
	}
	switch elems := v.Value().(type) {
	case nil:
		return append(dst, "[]"...)
	case []bool:
		for _, x := range elems {
			sep()
			dst = appendJSONScalar(dst, ua.TypeIDBoolean, x)
		}
	case []int64:
		for _, x := range elems {
			sep()
			dst = appendJSONInt64(dst, x)
		}
	case []uint64:
		for _, x := range elems {
			sep()
			dst = appendJSONUInt64(dst, x)
		}
	case []string:
		for _, x := range elems {
			sep()
			dst = appendJSONString(dst, x)
		}
	case []time.Time:
		for _, x := range elems {
			sep()
			dst = appendJSONString(dst, jsonTime(x))
		}
	case []*ua.GUID:
		for _, x := range elems {
			sep()
			dst = appendJSONString(dst, guidJSON(x))
		}
	case [][]byte:
		for _, x := range elems {
			sep()
			dst = appendJSONByteString(dst, x)
		}
	case []ua.XMLElement:
		for _, x := range elems {
			sep()
			dst = appendJSONString(dst, string(x))
		}
	case []*ua.NodeID:
		for _, x := range elems {
			sep()
			dst = appendJSONString(dst, nodeIDString(x))
		}
	case []*ua.ExpandedNodeID:
		for _, x := range elems {
			sep()
			dst = appendJSONString(dst, expandedNodeIDString(x))
		}
	case []ua.StatusCode:
		for _, x := range elems {
			sep()
			dst = appendJSONStatusCode(dst, x)
		}
	case []*ua.QualifiedName:
		for _, x := range elems {
			sep()
			dst = appendJSONQualifiedName(dst, x)
		}
	case []*ua.LocalizedText:
		for _, x := range elems {
			sep()
			dst = appendJSONLocalizedText(dst, x)
		}
	case []*ua.ExtensionObject:
		for _, x := range elems {
			sep()
			dst = appendJSONExtensionObject(dst, x)
		}
	case []*ua.DataValue:
		for _, x := range elems {
			sep()
			dst = appendJSONDataValue(dst, x)
		}
	case []*ua.Variant:
		for _, x := range elems {
			sep()
			dst = appendJSONVariant(dst, x, true)
		}
	case []*ua.DiagnosticInfo:
		for _, x := range elems {
			sep()
			dst = appendJSONDiagnosticInfo(dst, x)
		}
	}
	return append(dst, ']')
}

// appendJSONMatrix flattens a multi-dimensional array into the {"0":..}
// object stringify produces for the JS typed array that backs it. The
// dimensions only appear in the object node-opcua emits for a nested variant.
func appendJSONMatrix(dst []byte, v *ua.Variant) []byte {
	var body []byte
	i := 0
	flatten(v.Value(), func(x any) {
		if i > 0 {
			body = append(body, ',')
		}
		body = append(body, '"')
		body = strconv.AppendInt(body, int64(i), 10)
		body = append(body, '"', ':')
		body = appendJSONLeaf(body, x)
		i++
	})
	dst = append(dst, '{')
	dst = append(dst, body...)
	return append(dst, '}')
}

// flatten walks nested slices depth first, leaf first order matching the
// flattened wire order.
func flatten(v any, leaf func(any)) {
	switch elems := v.(type) {
	case []any:
		for _, x := range elems {
			flatten(x, leaf)
		}
	case []float32:
		for _, x := range elems {
			leaf(x)
		}
	case [][]float32:
		for _, x := range elems {
			flatten(x, leaf)
		}
	case []float64:
		for _, x := range elems {
			leaf(x)
		}
	case [][]float64:
		for _, x := range elems {
			flatten(x, leaf)
		}
	case []int8:
		for _, x := range elems {
			leaf(x)
		}
	case [][]int8:
		for _, x := range elems {
			flatten(x, leaf)
		}
	case ua.ByteArray:
		for _, x := range elems {
			leaf(x)
		}
	case []ua.ByteArray:
		for _, x := range elems {
			flatten(x, leaf)
		}
	case []byte:
		for _, x := range elems {
			leaf(x)
		}
	case [][]byte:
		for _, x := range elems {
			flatten(x, leaf)
		}
	case []int16:
		for _, x := range elems {
			leaf(x)
		}
	case [][]int16:
		for _, x := range elems {
			flatten(x, leaf)
		}
	case []uint16:
		for _, x := range elems {
			leaf(x)
		}
	case [][]uint16:
		for _, x := range elems {
			flatten(x, leaf)
		}
	case []int32:
		for _, x := range elems {
			leaf(x)
		}
	case [][]int32:
		for _, x := range elems {
			flatten(x, leaf)
		}
	case []uint32:
		for _, x := range elems {
			leaf(x)
		}
	case [][]uint32:
		for _, x := range elems {
			flatten(x, leaf)
		}
	case []int64:
		for _, x := range elems {
			leaf(x)
		}
	case [][]int64:
		for _, x := range elems {
			flatten(x, leaf)
		}
	case []uint64:
		for _, x := range elems {
			leaf(x)
		}
	case [][]uint64:
		for _, x := range elems {
			flatten(x, leaf)
		}
	case []bool:
		for _, x := range elems {
			leaf(x)
		}
	case [][]bool:
		for _, x := range elems {
			flatten(x, leaf)
		}
	case []string:
		for _, x := range elems {
			leaf(x)
		}
	case []time.Time:
		for _, x := range elems {
			leaf(x)
		}
	case [][]time.Time:
		for _, x := range elems {
			flatten(x, leaf)
		}
	case []*ua.GUID:
		for _, x := range elems {
			leaf(x)
		}
	case [][]*ua.GUID:
		for _, x := range elems {
			flatten(x, leaf)
		}
	case []ua.XMLElement:
		for _, x := range elems {
			leaf(x)
		}
	case [][]ua.XMLElement:
		for _, x := range elems {
			flatten(x, leaf)
		}
	case []*ua.NodeID:
		for _, x := range elems {
			leaf(x)
		}
	case [][]*ua.NodeID:
		for _, x := range elems {
			flatten(x, leaf)
		}
	case []*ua.ExpandedNodeID:
		for _, x := range elems {
			leaf(x)
		}
	case [][]*ua.ExpandedNodeID:
		for _, x := range elems {
			flatten(x, leaf)
		}
	case []ua.StatusCode:
		for _, x := range elems {
			leaf(x)
		}
	case [][]ua.StatusCode:
		for _, x := range elems {
			flatten(x, leaf)
		}
	case []*ua.QualifiedName:
		for _, x := range elems {
			leaf(x)
		}
	case [][]*ua.QualifiedName:
		for _, x := range elems {
			flatten(x, leaf)
		}
	case []*ua.LocalizedText:
		for _, x := range elems {
			leaf(x)
		}
	case [][]*ua.LocalizedText:
		for _, x := range elems {
			flatten(x, leaf)
		}
	case [][]string:
		for _, x := range elems {
			flatten(x, leaf)
		}
	}
}

// appendJSONLeaf renders one flattened matrix element by its Go type.
func appendJSONLeaf(dst []byte, v any) []byte {
	switch x := v.(type) {
	case float32:
		return appendJSONNumber(dst, float64(x))
	case float64:
		return appendJSONNumber(dst, x)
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
	case bool:
		return strconv.AppendBool(dst, x)
	case ua.XMLElement:
		return appendJSONString(dst, string(x))
	case string:
		return appendJSONString(dst, x)
	case time.Time:
		return appendJSONString(dst, jsonTime(x))
	case *ua.GUID:
		return appendJSONString(dst, guidJSON(x))
	}
	return append(dst, "null"...)
}

func appendJSONInt32Slice(dst []byte, dims []int32) []byte {
	dst = append(dst, '[')
	for i, d := range dims {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = strconv.AppendInt(dst, int64(d), 10)
	}
	return append(dst, ']')
}
