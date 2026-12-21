package opcuaruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"strconv"
	"sync"
	"time"
	"weak"

	"backend/internal/domain/sourcestream"
	"github.com/gopcua/opcua/ua"
)

// This file ports runtime/source-opcua/sample-schema.mjs: it derives the
// Sample schema a point's declared data type implies and converts values
// against that declaration. Structure values are decoded by structure.go,
// which the resolver feeds definitions and wire types.

var errUnsupportedSample = errors.New("opcua: unsupported sample schema")

// primitives maps the built-in data types the Sample types can carry to
// their JSON Schema names; formats adds the format keyword where it applies.
var samplePrimitives = map[ua.TypeID]string{
	ua.TypeIDBoolean:  "boolean",
	ua.TypeIDSByte:    "integer",
	ua.TypeIDByte:     "integer",
	ua.TypeIDInt16:    "integer",
	ua.TypeIDUint16:   "integer",
	ua.TypeIDInt32:    "integer",
	ua.TypeIDUint32:   "integer",
	ua.TypeIDFloat:    "number",
	ua.TypeIDDouble:   "number",
	ua.TypeIDString:   "string",
	ua.TypeIDDateTime: "string",
}

var sampleFormats = map[ua.TypeID]string{
	ua.TypeIDInt32:    "int32",
	ua.TypeIDFloat:    "float",
	ua.TypeIDDouble:   "double",
	ua.TypeIDDateTime: "date-time",
}

// enumerationType is the node id of the abstract Enumeration data type,
// whose values travel as Int32.
const sampleEnumerationNodeID = 29

// Limits mirrored from sample-schema.mjs.
const (
	sampleMaxDepth           = 8
	sampleMaxFields          = 512
	sampleMaxStructureFields = 128
	sampleMaxNameBytes       = 512
	sampleMaxPrimitiveLevels = 16
	sampleConvertBudget      = 100000
	sampleArrayLimit         = 100000
)

// samplePlan is the conversion plan one data type resolved to.
type samplePlan struct {
	kind   string // "scalar", "array" or "structure"
	typ    ua.TypeID
	schema any // JSON Schema for the plan's own value
	// scalar plans
	schemaType string // the JSON Schema type keyword: boolean, string, integer or number
	// array plans
	element *samplePlan
	// structure plans
	key    string // data type node id, the identity values are matched against
	fields []sampleField
}

type sampleField struct {
	name     string // original UA field name
	member   string // node-opcua's spelling of the same name
	optional bool
	plan     *samplePlan
}

// sampleBudget bounds the conversion work per value.
type sampleBudget int

// newTypeResolver returns a resolver with one cache per browse or discovery
// scan: repeated points can share a declaration, and the next scan can
// observe changes to the server's address space.
func newTypeResolver(s session) typeResolver {
	return (&sampleResolver{
		sess:        s,
		definitions: map[string]any{},
		bases:       map[string]*ua.NodeID{},
	}).resolveResource
}

// sampleResolver caches the DataTypeDefinition reads and HasSubtype walks of
// one scan.
type sampleResolver struct {
	sess session
	mu   sync.Mutex
	// definitions caches one DataTypeDefinition attribute value per data type
	// node id; a nil entry is a failed read, like node-opcua's null.
	definitions map[string]any
	// bases caches the inverse HasSubtype parent per data type node id.
	bases map[string]*ua.NodeID
}

// resolveResource completes a readable resource with its declared Sample
// schema.
func (r *sampleResolver) resolveResource(ctx context.Context, resource *sourcestream.NativeResource) error {
	metadata := resource.Metadata
	dataType, _ := metadata["dataType"].(string)
	rank, rankOK := metadata["valueRank"].(int32)
	// An array is nested under the point's "value" property. A scalar
	// structure starts directly at the Sample root.
	depth := 0
	if rankOK && rank == 1 {
		depth = 1
	}
	id, err := parseNodeID(dataType)
	if err != nil {
		id = nil
	}
	budget := sampleBudget(0)
	plan, err := r.resolve(ctx, id, rank, rankOK, depth, map[string]bool{}, &budget)
	if err != nil {
		if errors.Is(err, errUnsupportedSample) {
			metadata["sampleSchemaStatus"] = "unsupported"
			return nil
		}
		return err
	}
	if plan.kind == "structure" {
		metadata["sampleSchema"] = plan.schema
	} else {
		metadata["sampleSchema"] = valueObjectSchema(plan.schema)
	}
	metadata["sampleKind"] = plan.kind
	bindSamplePlan(resource, plan)
	return nil
}

// definitionFor reads one DataTypeDefinition attribute, cached per node id.
func (r *sampleResolver) definitionFor(ctx context.Context, id *ua.NodeID) (any, error) {
	key := nodeIDString(id)
	r.mu.Lock()
	if def, ok := r.definitions[key]; ok {
		r.mu.Unlock()
		return def, nil
	}
	r.mu.Unlock()
	values, err := r.sess.Read(ctx, &ua.ReadValueID{NodeID: id, AttributeID: ua.AttributeIDDataTypeDefinition})
	if err != nil {
		return nil, err
	}
	var def any
	if len(values) > 0 && values[0].Status == ua.StatusOK && values[0].Value != nil {
		// The attribute carries the definition as an extension object; hand
		// out the decoded definition the way node-opcua did.
		switch value := values[0].Value.Value().(type) {
		case *ua.ExtensionObject:
			if value != nil {
				def = value.Value
			}
		default:
			def = value
		}
	}
	if structure, ok := def.(*ua.StructureDefinition); ok && structure != nil {
		registerStructureDefinition(key, structure)
	}
	r.mu.Lock()
	r.definitions[key] = def
	r.mu.Unlock()
	return def, nil
}

// primitiveBase walks the inverse HasSubtype chain of a data type to the
// built-in encoding its values use. A simple subtype can reuse its declared
// primitive encoding. Never use a base structure's fields in place of a
// missing derived structure definition.
func (r *sampleResolver) primitiveBase(ctx context.Context, id *ua.NodeID) (ua.TypeID, error) {
	for levels := 0; levels < sampleMaxPrimitiveLevels; levels++ {
		if id != nil && id.Namespace() == 0 && isNumericNodeID(id) {
			value := id.IntID()
			if _, ok := samplePrimitives[ua.TypeID(value)]; ok {
				return ua.TypeID(value), nil
			}
			if value == sampleEnumerationNodeID {
				return ua.TypeIDInt32, nil
			}
			// Abstract built-ins, 64-bit integers, and opaque wire values
			// have no lossless representation in the current Sample types.
			if value <= uint32(ua.TypeIDDiagnosticInfo) {
				break
			}
		}
		key := nodeIDString(id)
		r.mu.Lock()
		parent, cached := r.bases[key]
		r.mu.Unlock()
		if !cached {
			parent = r.browseParent(ctx, id)
			r.mu.Lock()
			r.bases[key] = parent
			r.mu.Unlock()
		}
		if parent == nil {
			break
		}
		id = parent
	}
	return 0, errUnsupportedSample
}

// browseParent resolves the single inverse HasSubtype target, or nil when
// the chain cannot be followed losslessly.
func (r *sampleResolver) browseParent(ctx context.Context, id *ua.NodeID) *ua.NodeID {
	result, err := r.sess.Browse(ctx, &ua.BrowseDescription{
		NodeID:          id,
		BrowseDirection: ua.BrowseDirectionInverse,
		ReferenceTypeID: ua.NewNumericNodeID(0, refHasSubtype),
		IncludeSubtypes: false,
		ResultMask:      0,
	})
	if err != nil {
		return nil
	}
	if len(result.ContinuationPoint) > 0 {
		// Release the server-side cursor; the reference set is unusable.
		if _, err := r.sess.BrowseNext(ctx, result.ContinuationPoint, true); err != nil {
			return nil
		}
		return nil
	}
	if result.StatusCode != ua.StatusOK || len(result.References) != 1 {
		return nil
	}
	target := result.References[0].NodeID
	if target == nil || target.NodeID == nil || target.ServerIndex != 0 || target.NamespaceURI != "" {
		return nil
	}
	return target.NodeID
}

// resolve builds the plan for one data type at one array rank.
func (r *sampleResolver) resolve(ctx context.Context, id *ua.NodeID, rank int32, rankOK bool, depth int, parents map[string]bool, budget *sampleBudget) (*samplePlan, error) {
	*budget++
	if id == nil || !rankOK || (rank != -1 && rank != 1) || depth > sampleMaxDepth || *budget > sampleMaxFields {
		return nil, errUnsupportedSample
	}
	if rank == 1 {
		element, err := r.resolve(ctx, id, -1, true, depth+1, parents, budget)
		if err != nil {
			return nil, err
		}
		return &samplePlan{kind: "array", typ: element.typ, element: element,
			schema: map[string]any{"type": "array", "items": element.schema}}, nil
	}
	if id.Namespace() == 0 && isNumericNodeID(id) {
		// Only scalar Int64 points have a numeric acquisition mapping. Keep
		// arrays and structure members on their existing declaration contract.
		if id.IntID() == uint32(ua.TypeIDInt64) && depth == 0 {
			return &samplePlan{kind: "scalar", typ: ua.TypeIDInt64, schemaType: "integer",
				schema: map[string]any{"type": "integer"}}, nil
		}
		builtIn := ua.TypeID(id.IntID())
		if _, ok := samplePrimitives[builtIn]; ok {
			return scalarPlan(builtIn), nil
		}
		if builtIn <= ua.TypeIDDiagnosticInfo {
			return nil, errUnsupportedSample
		}
	}
	key := nodeIDString(id)
	if parents[key] {
		return nil, errUnsupportedSample
	}
	definition, err := r.definitionFor(ctx, id)
	if err != nil {
		return nil, err
	}
	structure, ok := definition.(*ua.StructureDefinition)
	if !ok || structure == nil {
		primitive, err := r.primitiveBase(ctx, id)
		if err != nil {
			return nil, err
		}
		return scalarPlan(primitive), nil
	}
	// OPC UA Structure and StructureWithOptionalFields declare concrete
	// fields. Unions and structures that allow field subtyping need another
	// mapping.
	if structure.StructureType > ua.StructureTypeStructureWithOptionalFields ||
		len(structure.Fields) == 0 || len(structure.Fields) > sampleMaxStructureFields {
		return nil, errUnsupportedSample
	}
	info := structureInfoByDataType(key)
	fields := make([]sampleField, 0, len(structure.Fields))
	names := map[string]bool{}
	ancestry := map[string]bool{}
	for k := range parents {
		ancestry[k] = true
	}
	ancestry[key] = true
	invalid := false
	for i, field := range structure.Fields {
		if !validSampleMember(field.Name, depth == 0) {
			invalid = true
			info.setInline(i, guessInline(field.DataType))
			info.setBasic(i, r.guessBasicType(ctx, field.DataType))
			continue
		}
		member := lowerFirstLetter(field.Name)
		if names[member] || member == "constructor" || member == "__proto__" || member == "schema" ||
			(field.IsOptional && structure.StructureType != ua.StructureTypeStructureWithOptionalFields) {
			invalid = true
			info.setInline(i, guessInline(field.DataType))
			info.setBasic(i, r.guessBasicType(ctx, field.DataType))
			continue
		}
		names[member] = true
		plan, err := r.resolve(ctx, field.DataType, field.ValueRank, true, depth+1, ancestry, budget)
		if err != nil {
			if errors.Is(err, errUnsupportedSample) {
				// Keep decoding usable for jsonValue even though the schema
				// is unsupported from this field on.
				info.setInline(i, guessInline(field.DataType))
				info.setBasic(i, r.guessBasicType(ctx, field.DataType))
				invalid = true
				continue
			}
			return nil, err
		}
		recordPlanWire(info, i, plan)
		fields = append(fields, sampleField{name: field.Name, member: member,
			optional: field.IsOptional, plan: plan})
	}
	if invalid {
		return nil, errUnsupportedSample
	}
	properties := map[string]any{}
	required := []any{}
	for _, field := range fields {
		properties[field.name] = field.plan.schema
		if !field.optional {
			required = append(required, field.name)
		}
	}
	return &samplePlan{kind: "structure", typ: ua.TypeIDExtensionObject, key: key, fields: fields,
		schema: map[string]any{"type": "object", "properties": properties,
			"required": required, "additionalProperties": false}}, nil
}

// guessInline reports the recorded structure type a field of this data type
// carries inline, if any.
func guessInline(id *ua.NodeID) *structureInfo {
	if id == nil {
		return nil
	}
	if info := structureInfoByDataType(nodeIDString(id)); info != nil {
		return info
	}
	return nil
}

// guessBasicType determines a field's built-in wire type without a plan, so
// structure values still decode for jsonValue after the schema turned
// unsupported.
func (r *sampleResolver) guessBasicType(ctx context.Context, id *ua.NodeID) ua.TypeID {
	if id != nil && id.Namespace() == 0 && isNumericNodeID(id) {
		value := id.IntID()
		if value >= uint32(ua.TypeIDBoolean) && value <= uint32(ua.TypeIDDiagnosticInfo) {
			return ua.TypeID(value)
		}
		if value == sampleEnumerationNodeID {
			return ua.TypeIDInt32
		}
	}
	if primitive, err := r.primitiveBase(ctx, id); err == nil {
		return primitive
	}
	return 0
}

// recordPlanWire records the wire form one field plan decodes as. Concrete
// structure fields carry their members inline; the built-in ExtensionObject
// type is reserved for fields declared with an abstract Structure type.
func recordPlanWire(info *structureInfo, i int, plan *samplePlan) {
	if plan.kind == "structure" {
		info.setInline(i, structureInfoByDataType(plan.key))
		return
	}
	if plan.kind == "array" && plan.element.kind == "structure" {
		info.setInline(i, structureInfoByDataType(plan.element.key))
		return
	}
	info.setBasic(i, planBasicType(plan))
}

// planWire is the wire form one plan's values decode as. Concrete structure
// fields carry their members inline; the built-in ExtensionObject type is
// reserved for fields declared with an abstract Structure type.
func planWire(plan *samplePlan) fieldWire {
	if plan.kind == "structure" {
		return fieldWire{inline: structureInfoByDataType(plan.key)}
	}
	if plan.kind == "array" && plan.element.kind == "structure" {
		return fieldWire{inline: structureInfoByDataType(plan.element.key)}
	}
	return fieldWire{basic: planBasicType(plan)}
}

// planBasicType is the built-in type one scalar or array plan decodes as.
func planBasicType(plan *samplePlan) ua.TypeID {
	if plan.kind == "array" {
		return planBasicType(plan.element)
	}
	return plan.typ
}

func isNumericNodeID(id *ua.NodeID) bool {
	switch id.Type() {
	case ua.NodeIDTypeTwoByte, ua.NodeIDTypeFourByte, ua.NodeIDTypeNumeric:
		return true
	}
	return false
}

func scalarPlan(t ua.TypeID) *samplePlan {
	schemaType := samplePrimitives[t]
	schema := map[string]any{"type": schemaType}
	if format, ok := sampleFormats[t]; ok {
		schema["format"] = format
	}
	return &samplePlan{kind: "scalar", typ: t, schema: schema, schemaType: schemaType}
}

// valueObjectSchema wraps a scalar or array schema in the object the Sample
// root carries.
func valueObjectSchema(schema any) map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{"value": schema},
		"required": []any{"value"}, "additionalProperties": false}
}

// validSampleMember mirrors validMember: the original field names become
// Sample object keys, so path separators, control characters, JS traps and
// the record's own reserved keys are rejected.
func validSampleMember(name string, topLevel bool) bool {
	if name == "" || escapedNameBytes(name) > sampleMaxNameBytes {
		return false
	}
	if name[0] == '$' {
		return false
	}
	for _, r := range name {
		if r <= 0x1f || r == 0x7f || r >= 0x80 && r <= 0x9f {
			return false
		}
	}
	switch name {
	case "__proto__", "prototype", "constructor":
		return false
	case "_id", "_meta":
		return !topLevel
	}
	return true
}

// escapedNameBytes counts the UTF-8 bytes of the name with '.' and '\'
// backslash-escaped, the length Buffer.byteLength reported.
func escapedNameBytes(name string) int {
	n := len(name)
	for i := 0; i < len(name); i++ {
		if name[i] == '.' || name[i] == '\\' {
			n++
		}
	}
	return n
}

// The resource-to-plan binding mirrors sample-schema.mjs's WeakMap. Plans
// are bound when the resolver describes a resource and looked up per value.
// The keys are weak pointers, so a resource a scan dropped no longer keeps
// its plan alive; every few insertions the binding sweeps the entries those
// resources left behind, which keeps the table bounded under repeated
// re-describing subscriptions.
var boundSamplePlans = struct {
	mu    sync.RWMutex
	binds int
	m     map[weak.Pointer[sourcestream.NativeResource]]*samplePlan
}{m: map[weak.Pointer[sourcestream.NativeResource]]*samplePlan{}}

// samplePlanSweepInterval is how many bindings separate one sweep of the
// entries whose resources the garbage collector has reclaimed.
const samplePlanSweepInterval = 64

func bindSamplePlan(resource *sourcestream.NativeResource, plan *samplePlan) {
	if resource == nil {
		return
	}
	key := weak.Make(resource)
	boundSamplePlans.mu.Lock()
	defer boundSamplePlans.mu.Unlock()
	boundSamplePlans.m[key] = plan
	boundSamplePlans.binds++
	if boundSamplePlans.binds%samplePlanSweepInterval == 0 {
		sweepSamplePlansLocked()
	}
}

// samplePlanSweep drops the bindings of resources the garbage collector has
// reclaimed. Weak keys keep neither the resource nor its plan alive, so
// their entries otherwise accumulate.
func samplePlanSweep() {
	boundSamplePlans.mu.Lock()
	defer boundSamplePlans.mu.Unlock()
	sweepSamplePlansLocked()
}

// sweepSamplePlansLocked drops the dead entries; the caller holds the mutex.
func sweepSamplePlansLocked() {
	for key := range boundSamplePlans.m {
		if key.Value() == nil {
			delete(boundSamplePlans.m, key)
		}
	}
}

func samplePlanOf(resource *sourcestream.NativeResource) *samplePlan {
	if resource == nil {
		return nil
	}
	key := weak.Make(resource)
	boundSamplePlans.mu.RLock()
	defer boundSamplePlans.mu.RUnlock()
	return boundSamplePlans.m[key]
}

// typedSample is the typed Sample fields of a readable point. It is the
// return type of declaredSample.
type typedSample struct {
	Value json.RawMessage // the converted value; replaces data.value
	Extra json.RawMessage // "sample", "sampleSchema", "name", "dataType", "valueRank", in this order
}

// declaredSample converts a point's value according to its declared plan.
// It reports false when the value does not match the plan.
func declaredSample(resource *sourcestream.NativeResource, v *ua.Variant) (typedSample, bool) {
	plan := samplePlanOf(resource)
	if plan == nil || v == nil {
		return typedSample{}, false
	}
	// The variant's array shape must match the plan, and its data type the
	// plan's; a Matrix shape matches neither.
	array := plan.kind == "array"
	if v.Has(ua.VariantArrayValues) != array || v.Has(ua.VariantArrayDimensions) {
		return typedSample{}, false
	}
	if v.Type() != plan.typ {
		return typedSample{}, false
	}
	budget := sampleBudget(0)
	value, ok := convertPlan(plan, v.Value(), &budget)
	if !ok {
		return typedSample{}, false
	}
	// A scalar or array Sample nests the value under "value"; a structure
	// starts directly at the Sample root.
	if plan.kind != "structure" {
		value = append(append([]byte(`{"value":`), value...), '}')
	}
	return typedSample{Value: json.RawMessage(value), Extra: sampleExtra(resource, value)}, true
}

// sampleExtra spells the typed fields the watch events carry alongside the
// value.
func sampleExtra(resource *sourcestream.NativeResource, value []byte) []byte {
	var out bytes.Buffer
	out.WriteString(`{"sample":`)
	out.Write(value)
	if schema, ok := resource.Metadata["sampleSchema"]; ok && schema != nil {
		out.WriteString(`,"sampleSchema":`)
		out.Write(mustJSON(schema))
	}
	out.WriteString(`,"name":`)
	out.Write(appendJSONString(nil, resource.Name))
	out.WriteString(`,"dataType":`)
	out.Write(metadataJSON(resource.Metadata["dataType"]))
	out.WriteString(`,"valueRank":`)
	out.Write(metadataJSON(resource.Metadata["valueRank"]))
	out.WriteByte('}')
	return out.Bytes()
}

// metadataJSON renders one metadata entry the way JSON.stringify would:
// null for a missing value.
func metadataJSON(v any) []byte {
	switch x := v.(type) {
	case nil:
		return []byte("null")
	case string:
		return appendJSONString(nil, x)
	case int32:
		return strconv.AppendInt(nil, int64(x), 10)
	case int:
		return strconv.AppendInt(nil, int64(x), 10)
	}
	return mustJSON(v)
}

// convertPlan renders one value against its plan; the output is the JSON
// node-opcua's converted Sample would stringify to.
func convertPlan(plan *samplePlan, raw any, budget *sampleBudget) ([]byte, bool) {
	*budget++
	if *budget > sampleConvertBudget {
		return nil, false
	}
	switch plan.kind {
	case "array":
		return convertArray(plan, raw, budget)
	case "structure":
		return convertStructure(plan, raw, budget)
	}
	return convertScalar(plan, raw)
}

// convertArray renders a plan array as a JSON array. The wire's typed arrays
// and the decoder's plain slices both walk as slices.
func convertArray(plan *samplePlan, raw any, budget *sampleBudget) ([]byte, bool) {
	slice := reflect.ValueOf(raw)
	if !slice.IsValid() || slice.Kind() != reflect.Slice {
		return nil, false
	}
	if slice.Len() > sampleArrayLimit {
		return nil, false
	}
	out := make([]byte, 0, 2+slice.Len()*8)
	out = append(out, '[')
	for i := 0; i < slice.Len(); i++ {
		item, ok := convertPlan(plan.element, slice.Index(i).Interface(), budget)
		if !ok {
			return nil, false
		}
		if i > 0 {
			out = append(out, ',')
		}
		out = append(out, item...)
	}
	return append(out, ']'), true
}

// convertStructure renders a structure as an object keyed by the original UA
// field names. Optional fields the value left out are skipped.
func convertStructure(plan *samplePlan, raw any, budget *sampleBudget) ([]byte, bool) {
	switch value := raw.(type) {
	case *ua.ExtensionObject:
		if value == nil {
			return nil, false
		}
		switch body := value.Value.(type) {
		case *rawStructure:
			return convertDecodedStructure(plan, value, body, budget)
		case nil:
			return nil, false
		default:
			return convertNativeStructure(plan, body, budget)
		}
	case *inlineValue:
		if value == nil || value.info == nil || value.info.dataTypeID != plan.key {
			return nil, false
		}
		return convertMembers(plan, value.object, budget)
	case nil:
		return nil, false
	default:
		return nil, false
	}
}

// convertDecodedStructure checks the value's type against the plan through
// the structure registry, the way node-opcua checked schema.dataTypeNodeId.
func convertDecodedStructure(plan *samplePlan, ext *ua.ExtensionObject, raw *rawStructure, budget *sampleBudget) ([]byte, bool) {
	if raw == nil || ext.TypeID == nil || ext.TypeID.NodeID == nil {
		return nil, false
	}
	info := structureInfoByEncoding(nodeIDString(ext.TypeID.NodeID))
	if info == nil || info.native || info.dataTypeID != plan.key {
		return nil, false
	}
	decoded, err := decodeStructureBody(raw.body, info)
	if err != nil {
		return nil, false
	}
	return convertMembers(plan, decoded, budget)
}

// convertMembers renders a decoded structure as an object keyed by the
// original UA field names; optional fields the value left out are skipped.
func convertMembers(plan *samplePlan, decoded *decodedObject, budget *sampleBudget) ([]byte, bool) {
	out := make([]byte, 0, 64)
	out = append(out, '{')
	first := true
	for _, field := range plan.fields {
		member, present := decoded.member(field.name)
		if !present {
			if field.optional {
				continue
			}
			return nil, false
		}
		item, ok := convertPlan(field.plan, member, budget)
		if !ok {
			return nil, false
		}
		if !first {
			out = append(out, ',')
		}
		first = false
		out = appendJSONString(out, field.name)
		out = append(out, ':')
		out = append(out, item...)
	}
	return append(out, '}'), true
}

// convertNativeStructure reads a structure the ua package decoded itself
// (Range and the other standard types) through its exported fields. Only
// field-complete structure types apply; optional-field masks have no native
// decoder.
func convertNativeStructure(plan *samplePlan, value any, budget *sampleBudget) ([]byte, bool) {
	info := structureInfoByDataType(plan.key)
	if info == nil || !info.native || info.definition == nil ||
		info.definition.StructureType != ua.StructureTypeStructure {
		return nil, false
	}
	object := reflect.ValueOf(value)
	if !object.IsValid() || object.Kind() != reflect.Ptr || object.IsNil() || object.Elem().Kind() != reflect.Struct {
		return nil, false
	}
	object = object.Elem()
	out := make([]byte, 0, 64)
	out = append(out, '{')
	first := true
	for _, field := range plan.fields {
		member := object.FieldByName(field.name)
		if !member.IsValid() || !member.CanInterface() {
			return nil, false
		}
		item, ok := convertPlan(field.plan, member.Interface(), budget)
		if !ok {
			return nil, false
		}
		if !first {
			out = append(out, ',')
		}
		first = false
		out = appendJSONString(out, field.name)
		out = append(out, ':')
		out = append(out, item...)
	}
	return append(out, '}'), true
}

// maxSafeInteger is Number.MAX_SAFE_INTEGER, the range Number.isSafeInteger
// accepts.
const maxSafeInteger = int64(9007199254740991)

// convertScalar renders one scalar after a strict type check. DateTime
// values become ISO strings; every other value must carry the Go type the
// wire decode produces for the planned built-in.
func convertScalar(plan *samplePlan, raw any) ([]byte, bool) {
	if plan.typ == ua.TypeIDDateTime {
		t, ok := raw.(time.Time)
		if !ok {
			return nil, false
		}
		return appendJSONString(nil, jsonTime(t)), true
	}
	switch plan.schemaType {
	case "boolean":
		if b, ok := raw.(bool); ok {
			return strconv.AppendBool(nil, b), true
		}
	case "string":
		if s, ok := raw.(string); ok {
			return appendJSONString(nil, s), true
		}
	case "integer":
		if v, ok := safeInteger(raw); ok {
			if v.uint {
				return strconv.AppendUint(nil, v.u, 10), true
			}
			return strconv.AppendInt(nil, v.i, 10), true
		}
	case "number":
		switch f := raw.(type) {
		case float32:
			return appendJSONNumber(nil, float64(f)), true
		case float64:
			if !math.IsNaN(f) && !math.IsInf(f, 0) {
				return appendJSONNumber(nil, f), true
			}
		}
	}
	return nil, false
}

type safeIntegerValue struct {
	i    int64
	u    uint64
	uint bool
}

// safeInteger accepts any Go integer kind whose value JS would call a safe
// integer; enumeration members of native structures decode to named UInt32
// types.
func safeInteger(raw any) (safeIntegerValue, bool) {
	switch v := raw.(type) {
	case int8:
		return safeIntegerValue{i: int64(v)}, true
	case int16:
		return safeIntegerValue{i: int64(v)}, true
	case int32:
		return safeIntegerValue{i: int64(v)}, true
	case int64:
		return safeIntegerValue{i: v}, v >= -maxSafeInteger && v <= maxSafeInteger
	case int:
		return safeIntegerValue{i: int64(v)}, true
	case byte:
		return safeIntegerValue{u: uint64(v), uint: true}, true
	case uint16:
		return safeIntegerValue{u: uint64(v), uint: true}, true
	case uint32:
		return safeIntegerValue{u: uint64(v), uint: true}, true
	case uint64:
		return safeIntegerValue{u: v, uint: true}, v <= uint64(maxSafeInteger)
	case uint:
		return safeIntegerValue{u: uint64(v), uint: true}, true
	}
	return safeIntegerValue{}, false
}
