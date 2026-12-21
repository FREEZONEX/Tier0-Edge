package opcuaruntime

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"backend/internal/domain/sourcestream"
	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/ua"
)

// scriptedSession answers DataTypeDefinition reads and inverse HasSubtype
// browses from in-memory tables, the way the Node test mocked its session.
type scriptedSession struct {
	mu          sync.Mutex
	definitions map[string]any
	browse      map[string][]*ua.ReferenceDescription
	reads       map[string]int
}

func newScriptedSession() *scriptedSession {
	return &scriptedSession{
		definitions: map[string]any{},
		browse:      map[string][]*ua.ReferenceDescription{},
		reads:       map[string]int{},
	}
}

func (s *scriptedSession) Read(ctx context.Context, nodes ...*ua.ReadValueID) ([]*ua.DataValue, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*ua.DataValue, 0, len(nodes))
	for _, node := range nodes {
		if node.AttributeID != ua.AttributeIDDataTypeDefinition {
			out = append(out, &ua.DataValue{Status: ua.StatusBadAttributeIDInvalid})
			continue
		}
		key := nodeIDString(node.NodeID)
		s.reads[key]++
		value := &ua.DataValue{Status: ua.StatusOK}
		if def, ok := s.definitions[key]; ok && def != nil {
			value.Value = definitionVariant(def)
		}
		out = append(out, value)
	}
	return out, nil
}

func (s *scriptedSession) Browse(ctx context.Context, description *ua.BrowseDescription) (*ua.BrowseResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return &ua.BrowseResult{StatusCode: ua.StatusOK, References: s.browse[nodeIDString(description.NodeID)]}, nil
}

func (s *scriptedSession) BrowseNext(ctx context.Context, point []byte, release bool) (*ua.BrowseResult, error) {
	return &ua.BrowseResult{StatusCode: ua.StatusOK}, nil
}

func (s *scriptedSession) Write(ctx context.Context, value *ua.WriteValue) (ua.StatusCode, error) {
	return ua.StatusBadNotWritable, nil
}

func (s *scriptedSession) Call(ctx context.Context, request *ua.CallMethodRequest) (*ua.CallMethodResult, error) {
	return nil, errors.New("not implemented")
}

func (s *scriptedSession) NamespaceArray(ctx context.Context) ([]string, error) {
	return nil, errors.New("not implemented")
}

func (s *scriptedSession) Subscribe(ctx context.Context, params *opcua.SubscriptionParameters, notify chan<- *opcua.PublishNotificationData) (subscription, error) {
	return nil, errors.New("not implemented")
}

// definitionVariant wraps one definition the way the DataTypeDefinition
// attribute carries it: an extension object value.
func definitionVariant(def any) *ua.Variant {
	ext := &ua.ExtensionObject{
		TypeID:       &ua.ExpandedNodeID{NodeID: ua.NewNumericNodeID(0, 122)},
		EncodingMask: ua.ExtensionObjectBinary,
		Value:        def,
	}
	variant, err := ua.NewVariant(ext)
	if err != nil {
		panic(err)
	}
	return variant
}

// testField mirrors the Node test's field() helper.
type testField struct {
	name     string
	dataType string // node id spelling; empty means the numeric built-in
	number   uint32 // built-in number when dataType is empty
	rank     int32
	optional bool
}

func (f testField) nodeID() *ua.NodeID {
	if f.dataType == "" {
		return ua.NewNumericNodeID(0, f.number)
	}
	id, err := parseNodeID(f.dataType)
	if err != nil {
		panic(err)
	}
	return id
}

// testDefinition is one scripted StructureDefinition.
type testDefinition struct {
	structureType uint32
	encoding      string // binary encoding node id spelling
	fields        []testField
}

func (d *testDefinition) structureDefinition() *ua.StructureDefinition {
	id, err := parseNodeID(d.encoding)
	if err != nil {
		panic(err)
	}
	def := &ua.StructureDefinition{
		DefaultEncodingID: id,
		BaseDataType:      ua.NewNumericNodeID(0, 22),
		StructureType:     ua.StructureType(d.structureType),
	}
	for _, field := range d.fields {
		rank := field.rank
		if rank == 0 {
			rank = -1 // the Node test helper's default scalar rank
		}
		def.Fields = append(def.Fields, &ua.StructureField{
			Name:       field.name,
			DataType:   field.nodeID(),
			ValueRank:  rank,
			IsOptional: field.optional,
		})
	}
	return def
}

func mustTestNodeID(t *testing.T, text string) *ua.NodeID {
	t.Helper()
	id, err := parseNodeID(text)
	if err != nil {
		t.Fatalf("parse %q: %v", text, err)
	}
	return id
}

// resolveWith runs a fresh resolver over one point description.
func resolveWith(t *testing.T, s *scriptedSession, dataType string, rank int32) *sourcestream.NativeResource {
	t.Helper()
	resolver := newTypeResolver(s)
	resource := &sourcestream.NativeResource{
		Name:     "Pump",
		Metadata: map[string]any{"dataType": dataType, "valueRank": rank},
	}
	if err := resolver(context.Background(), resource); err != nil {
		t.Fatalf("resolve %s rank %d: %v", dataType, rank, err)
	}
	return resource
}

func readCount(t *testing.T, s *scriptedSession, id string) int {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reads[id]
}

// sampleOf extracts the "sample" member of the Extra payload.
func sampleOf(t *testing.T, s typedSample, ok bool) any {
	t.Helper()
	if !ok {
		t.Fatal("declaredSample reported false")
	}
	var extra map[string]any
	if err := json.Unmarshal(s.Extra, &extra); err != nil {
		t.Fatalf("extra: %v", err)
	}
	return extra["sample"]
}

func valueOf(t *testing.T, s typedSample) any {
	t.Helper()
	var value any
	if err := json.Unmarshal(s.Value, &value); err != nil {
		t.Fatalf("value: %v", err)
	}
	return value
}

// Encoders for the binary structure bodies the value conversion tests read.

func appendTestString(b []byte, s string) []byte {
	b = binary.LittleEndian.AppendUint32(b, uint32(len(s)))
	return append(b, s...)
}

// appendTestNodeID spells a numeric node id in its four- or six-byte wire
// form.
func appendTestNodeID(b []byte, ns uint16, id uint32) []byte {
	if ns <= 0xff && id <= 0xffff {
		b = append(b, 0x01, byte(ns))
		return binary.LittleEndian.AppendUint16(b, uint16(id))
	}
	b = append(b, 0x02)
	b = binary.LittleEndian.AppendUint16(b, ns)
	return binary.LittleEndian.AppendUint32(b, id)
}

// appendTestExtension wraps one body as an extension object value: node id of
// the binary encoding, mask, length, body.
func appendTestExtension(b []byte, ns uint16, encoding uint32, body []byte) []byte {
	b = appendTestNodeID(b, ns, encoding)
	b = append(b, ua.ExtensionObjectBinary)
	b = binary.LittleEndian.AppendUint32(b, uint32(len(body)))
	return append(b, body...)
}

func innerBody(rpm int32) []byte {
	return binary.LittleEndian.AppendUint32(nil, uint32(rpm))
}

// outerBody encodes a Reading value: optional-field mask, States array of
// inner values encoded inline (concrete structure fields carry no extension
// object frame), then the optional Comment string.
func outerBody(states [][]byte, comment string, commentPresent bool) []byte {
	var b []byte
	var mask uint32
	if commentPresent {
		mask |= 1
	}
	b = binary.LittleEndian.AppendUint32(b, mask)
	b = binary.LittleEndian.AppendUint32(b, uint32(len(states)))
	for _, state := range states {
		b = append(b, state...)
	}
	if commentPresent {
		b = appendTestString(b, comment)
	}
	return b
}

func testExtensionObject(t *testing.T, encoding string, body []byte) *ua.ExtensionObject {
	t.Helper()
	id := mustTestNodeID(t, encoding)
	return &ua.ExtensionObject{
		TypeID:       &ua.ExpandedNodeID{NodeID: id},
		EncodingMask: ua.ExtensionObjectBinary,
		Value:        &rawStructure{body: body},
	}
}

func testVariant(t *testing.T, v any) *ua.Variant {
	t.Helper()
	variant, err := ua.NewVariant(v)
	if err != nil {
		t.Fatalf("variant: %v", err)
	}
	return variant
}

func testDate(year int, month time.Month, day, hour, minute, second, ns int) time.Time {
	return time.Date(year, month, day, hour, minute, second, ns, time.UTC)
}

// variantNodeID unwraps a DataType attribute value.
func variantNodeID(value *ua.DataValue) *ua.NodeID {
	if value == nil || value.Value == nil {
		return nil
	}
	id, _ := value.Value.Value().(*ua.NodeID)
	return id
}

// parityDisplayName unwraps a DisplayName attribute value.
func parityDisplayName(value *ua.DataValue) string {
	if value == nil || value.Value == nil {
		return ""
	}
	if text, ok := value.Value.Value().(*ua.LocalizedText); ok && text != nil {
		return text.Text
	}
	return ""
}

func TestSampleSchemaTypeDefinitions(t *testing.T) {
	outerID, innerID := "ns=2;s=Reading", "ns=2;s=State"
	session := newScriptedSession()
	session.definitions[outerID] = (&testDefinition{
		structureType: 1, encoding: "ns=2;i=5001",
		fields: []testField{
			{name: "States", dataType: innerID, rank: 1},
			{name: "Comment", number: 12, optional: true},
		},
	}).structureDefinition()
	session.definitions[innerID] = (&testDefinition{
		structureType: 0, encoding: "ns=2;i=5002",
		fields: []testField{{name: "RPM", number: 6}},
	}).structureDefinition()

	resource := resolveWith(t, session, outerID, -1)
	if kind := resource.Metadata["sampleKind"]; kind != "structure" {
		t.Fatalf("sampleKind = %v", kind)
	}
	schema, _ := resource.Metadata["sampleSchema"].(map[string]any)
	if schema == nil {
		t.Fatal("sampleSchema missing")
	}
	if required, ok := schema["required"].([]any); !ok || !reflect.DeepEqual(required, []any{"States"}) {
		t.Fatalf("required = %#v", schema["required"])
	}
	properties := schema["properties"].(map[string]any)
	states := properties["States"].(map[string]any)
	rpm := states["items"].(map[string]any)["properties"].(map[string]any)["RPM"].(map[string]any)
	want := map[string]any{"type": "integer", "format": "int32"}
	if !reflect.DeepEqual(rpm, want) {
		t.Fatalf("RPM schema = %#v", rpm)
	}

	// The encoded value converts to an object keyed by the original field
	// names, and the plan cache shares the inner definition read.
	reading := testExtensionObject(t, "ns=2;i=5001", outerBody([][]byte{innerBody(1200)}, "", false))
	sample, ok := declaredSample(resource, testVariant(t, reading))
	if !ok {
		t.Fatal("declaredSample reported false")
	}
	wantSample := any(map[string]any{"States": []any{map[string]any{"RPM": 1200.0}}})
	if got := sampleOf(t, sample, ok); !reflect.DeepEqual(got, wantSample) {
		t.Fatalf("sample = %#v", got)
	}
	if !reflect.DeepEqual(valueOf(t, sample), sampleOf(t, sample, true)) {
		t.Fatal("value differs from sample for a structure")
	}

	// An optional field the value carries appears under its original name.
	withComment := testExtensionObject(t, "ns=2;i=5001", outerBody([][]byte{innerBody(1200)}, "Ready", true))
	sample, ok = declaredSample(resource, testVariant(t, withComment))
	if !ok {
		t.Fatal("optional field rejected")
	}
	if comment := sampleOf(t, sample, ok).(map[string]any)["Comment"]; comment != "Ready" {
		t.Fatalf("Comment = %#v", comment)
	}

	// A truncated inner member makes the value undecodable and incompatible.
	mismatchedBody := binary.LittleEndian.AppendUint32(nil, 0)
	mismatchedBody = binary.LittleEndian.AppendUint32(mismatchedBody, 1)
	mismatchedBody = append(mismatchedBody, 1, 2)
	mismatched := testExtensionObject(t, "ns=2;i=5001", mismatchedBody)
	if _, ok := declaredSample(resource, testVariant(t, mismatched)); ok {
		t.Fatal("undecodable member accepted")
	}
	if count := readCount(t, session, innerID); count != 1 {
		t.Fatalf("inner definition read %d times", count)
	}
	if count := readCount(t, session, outerID); count != 1 {
		t.Fatalf("outer definition read %d times", count)
	}

	// Unsupported declarations land in sampleSchemaStatus.
	huge := &testDefinition{structureType: 0, encoding: "ns=2;i=5103"}
	for i := 0; i < 129; i++ {
		huge.fields = append(huge.fields, testField{name: "F" + strconv.Itoa(i), number: 11})
	}
	invalids := []struct {
		id  string
		def any
	}{
		{"ns=2;s=Recursive", (&testDefinition{structureType: 0, encoding: "ns=2;i=5101",
			fields: []testField{{name: "Child", dataType: "ns=2;s=Recursive"}}}).structureDefinition()},
		{"ns=2;s=Collision", (&testDefinition{structureType: 0, encoding: "ns=2;i=5102",
			fields: []testField{{name: "Value", number: 11}, {name: "value", number: 11}}}).structureDefinition()},
		{"ns=2;s=Huge", huge.structureDefinition()},
		{"ns=2;s=Reserved", (&testDefinition{structureType: 0, encoding: "ns=2;i=5104",
			fields: []testField{{name: "_id", number: 11}}}).structureDefinition()},
		{"ns=2;s=Union", (&testDefinition{structureType: 2, encoding: "ns=2;i=5105",
			fields: []testField{{name: "F", number: 11}}}).structureDefinition()},
		{"ns=2;s=Legacy", nil},
		{"ns=0;s=11", nil},
	}
	for _, invalid := range invalids {
		session.definitions[invalid.id] = invalid.def
		resource := resolveWith(t, session, invalid.id, -1)
		if status := resource.Metadata["sampleSchemaStatus"]; status != "unsupported" {
			t.Fatalf("%s: sampleSchemaStatus = %v", invalid.id, status)
		}
		if _, has := resource.Metadata["sampleKind"]; has {
			t.Fatalf("%s: sampleKind set", invalid.id)
		}
	}

	// Built-in scalars and arrays map onto the Sample types.
	double := resolveWith(t, session, "ns=0;i=11", -1)
	if kind := double.Metadata["sampleKind"]; kind != "scalar" {
		t.Fatalf("double sampleKind = %v", kind)
	}
	value := double.Metadata["sampleSchema"].(map[string]any)["properties"].(map[string]any)["value"]
	if !reflect.DeepEqual(value, map[string]any{"type": "number", "format": "double"}) {
		t.Fatalf("double value schema = %#v", value)
	}

	date := resolveWith(t, session, "ns=0;i=13", -1)
	value = date.Metadata["sampleSchema"].(map[string]any)["properties"].(map[string]any)["value"]
	if !reflect.DeepEqual(value, map[string]any{"type": "string", "format": "date-time"}) {
		t.Fatalf("date value schema = %#v", value)
	}
	instant := testDate(2025, 3, 19, 12, 34, 56, 123000000)
	sample, ok = declaredSample(date, testVariant(t, instant))
	if !ok {
		t.Fatal("date declaredSample reported false")
	}
	wantSample = any(map[string]any{"value": "2025-03-19T12:34:56.123Z"})
	if got := sampleOf(t, sample, ok); !reflect.DeepEqual(got, wantSample) {
		t.Fatalf("date sample = %#v", got)
	}

	if status := resolveWith(t, session, "ns=0;i=9", -1).Metadata["sampleSchemaStatus"]; status != "unsupported" {
		t.Fatalf("uint64 sampleSchemaStatus = %v", status)
	}
	if status := resolveWith(t, session, "ns=0;i=11", 2).Metadata["sampleSchemaStatus"]; status != "unsupported" {
		t.Fatalf("matrix rank sampleSchemaStatus = %v", status)
	}
}

func TestScalarInt64Acquisition(t *testing.T) {
	resource := resolveWith(t, newScriptedSession(), "ns=0;i=8", -1)
	resource.Metadata["nodeId"] = "ns=2;s=SpeedRpm"
	point := &discoveredPoint{resource: resource, identity: &pointIdentityResult{recordID: "speed"}}
	for _, n := range []int64{1500, -maxSafeInteger, maxSafeInteger, -maxSafeInteger - 1, maxSafeInteger + 1, 1<<63 - 1, -1 << 63} {
		dv := &ua.DataValue{Value: testVariant(t, n)}
		for _, typed := range []bool{true, false} {
			poll, emit, err := encodeDiscoveryEvent(point, dv, typed, nil, "opcua:s=SpeedRpm", 1)
			if err != nil || !emit {
				t.Fatalf("poll %d: emit=%v err=%v", n, emit, err)
			}
			for _, line := range []json.RawMessage{poll, encodeSubscribedDiscoveryEvent(point, dv, typed, "opcua:s=SpeedRpm"),
				encodeWatchEvent(&watchItem{resource: resource, identity: point.identity, typed: typed}, dv)} {
				var event struct {
					Data struct {
						NodeID, StatusCode, StatusMessage string
						Value, Sample                     json.RawMessage
					}
				}
				if err := json.Unmarshal(line, &event); err != nil {
					t.Fatal(err)
				}
				data := event.Data
				if data.NodeID != "ns=2;s=SpeedRpm" {
					t.Fatalf("missing point identity: %s", line)
				}
				if n < -maxSafeInteger || n > maxSafeInteger {
					if data.StatusCode != "BadOutOfRange" || !strings.Contains(data.StatusMessage, "safe integer") ||
						string(data.Value) != "null" || (typed && string(data.Sample) != "{}") {
						t.Fatalf("unsafe %d: %s", n, line)
					}
				} else if want := strconv.FormatInt(n, 10); data.StatusCode != "Good" || string(data.Value) != want ||
					(typed && string(data.Sample) != `{"value":`+want+"}") {
					t.Fatalf("safe %d: %s", n, line)
				}
			}
		}
	}
}

func TestSampleSchemaMemberNameRules(t *testing.T) {
	longName := strings.Repeat("Long", 128) // 512 bytes
	cases := []struct {
		name  string
		field testField
		valid bool
	}{
		{"dollar", testField{name: "$amount", number: 11}, false},
		{"control", testField{name: "a\x01b", number: 11}, false},
		{"proto", testField{name: "__proto__", number: 11}, false},
		{"prototype", testField{name: "prototype", number: 11}, false},
		{"constructor", testField{name: "constructor", number: 11}, false},
		{"reservedTopLevel", testField{name: "_meta", number: 11}, false},
		{"longOK", testField{name: longName, number: 11}, true},
		{"tooLong", testField{name: longName + "x", number: 11}, false},
		{"escapedOK", testField{name: "a.b\\c", number: 11}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id := "ns=2;s=" + tc.name
			session := newScriptedSession()
			session.definitions[id] = (&testDefinition{structureType: 0, encoding: "ns=2;i=5201",
				fields: []testField{tc.field}}).structureDefinition()
			resource := resolveWith(t, session, id, -1)
			if tc.valid {
				if kind := resource.Metadata["sampleKind"]; kind != "structure" {
					t.Fatalf("sampleKind = %v", kind)
				}
			} else if status := resource.Metadata["sampleSchemaStatus"]; status != "unsupported" {
				t.Fatalf("sampleSchemaStatus = %v", status)
			}
		})
	}

	// _id and _meta are only reserved at the Sample root; a nested structure
	// may declare them.
	session := newScriptedSession()
	session.definitions["ns=2;s=NestedMeta"] = (&testDefinition{structureType: 0, encoding: "ns=2;i=5202",
		fields: []testField{{name: "_id", number: 6}}}).structureDefinition()
	session.definitions["ns=2;s=MetaHolder"] = (&testDefinition{structureType: 0, encoding: "ns=2;i=5203",
		fields: []testField{{name: "Child", dataType: "ns=2;s=NestedMeta"}}}).structureDefinition()
	resource := resolveWith(t, session, "ns=2;s=MetaHolder", -1)
	if kind := resource.Metadata["sampleKind"]; kind != "structure" {
		t.Fatalf("nested _id sampleKind = %v", kind)
	}

	// Optional fields on a plain structure are rejected.
	session = newScriptedSession()
	session.definitions["ns=2;s=OptionalPlain"] = (&testDefinition{structureType: 0, encoding: "ns=2;i=5204",
		fields: []testField{{name: "Flag", number: 1, optional: true}}}).structureDefinition()
	if status := resolveWith(t, session, "ns=2;s=OptionalPlain", -1).Metadata["sampleSchemaStatus"]; status != "unsupported" {
		t.Fatal("optional field on plain structure accepted")
	}
}

func TestSampleSchemaLimits(t *testing.T) {
	t.Run("depth", func(t *testing.T) {
		session := newScriptedSession()
		for i := 1; i <= 9; i++ {
			id := "ns=2;s=Deep" + strconv.Itoa(i)
			def := &testDefinition{structureType: 0, encoding: "ns=2;i=53" + strconv.Itoa(i)}
			if i < 9 {
				def.fields = []testField{{name: "Child", dataType: "ns=2;s=Deep" + strconv.Itoa(i+1)}}
			} else {
				def.fields = []testField{{name: "Leaf", number: 6}}
			}
			session.definitions[id] = def.structureDefinition()
		}
		if status := resolveWith(t, session, "ns=2;s=Deep1", -1).Metadata["sampleSchemaStatus"]; status != "unsupported" {
			t.Fatal("deep chain accepted")
		}
	})
	t.Run("budget", func(t *testing.T) {
		session := newScriptedSession()
		for j, seed := range []string{"A", "B"} {
			wide := &testDefinition{structureType: 0, encoding: "ns=2;i=54" + strconv.Itoa(j+1)}
			for i := 0; i < 300; i++ {
				wide.fields = append(wide.fields, testField{name: seed + strconv.Itoa(i), number: 6})
			}
			session.definitions["ns=2;s=Wide"+seed] = wide.structureDefinition()
		}
		session.definitions["ns=2;s=TwoWide"] = (&testDefinition{structureType: 0, encoding: "ns=2;i=5403",
			fields: []testField{
				{name: "A", dataType: "ns=2;s=WideA"},
				{name: "B", dataType: "ns=2;s=WideB"},
			}}).structureDefinition()
		if status := resolveWith(t, session, "ns=2;s=TwoWide", -1).Metadata["sampleSchemaStatus"]; status != "unsupported" {
			t.Fatal("field budget exceeded without unsupported")
		}
	})
	t.Run("primitiveLevels", func(t *testing.T) {
		session := newScriptedSession()
		// A subtype chain longer than the primitive walk gives up on.
		previous := "ns=0;i=11"
		for i := 1; i <= 20; i++ {
			id := "ns=2;s=Chain" + strconv.Itoa(i)
			session.definitions[id] = nil
			session.browse[nodeIDString(mustTestNodeID(t, id))] = []*ua.ReferenceDescription{{
				NodeID: &ua.ExpandedNodeID{NodeID: mustTestNodeID(t, previous)},
			}}
			previous = id
		}
		if status := resolveWith(t, session, "ns=2;s=Chain20", -1).Metadata["sampleSchemaStatus"]; status != "unsupported" {
			t.Fatal("long primitive chain accepted")
		}
	})
	t.Run("durationSubtype", func(t *testing.T) {
		session := newScriptedSession()
		session.definitions["ns=0;i=290"] = nil
		session.browse[nodeIDString(mustTestNodeID(t, "ns=0;i=290"))] = []*ua.ReferenceDescription{{
			NodeID: &ua.ExpandedNodeID{NodeID: ua.NewNumericNodeID(0, 11)},
		}}
		resource := resolveWith(t, session, "ns=0;i=290", -1)
		if kind := resource.Metadata["sampleKind"]; kind != "scalar" {
			t.Fatalf("duration sampleKind = %v", kind)
		}
		value := resource.Metadata["sampleSchema"].(map[string]any)["properties"].(map[string]any)["value"]
		if !reflect.DeepEqual(value, map[string]any{"type": "number", "format": "double"}) {
			t.Fatalf("duration schema = %#v", value)
		}
	})
}

func TestSampleSchemaTopLevelArray(t *testing.T) {
	session := newScriptedSession()
	resource := resolveWith(t, session, "ns=0;i=11", 1)
	if kind := resource.Metadata["sampleKind"]; kind != "array" {
		t.Fatalf("sampleKind = %v", kind)
	}
	schema := resource.Metadata["sampleSchema"].(map[string]any)
	if schema["type"] != "object" || !reflect.DeepEqual(schema["required"], []any{"value"}) {
		t.Fatalf("array schema = %#v", schema)
	}
	items := schema["properties"].(map[string]any)["value"].(map[string]any)["items"]
	if !reflect.DeepEqual(items, map[string]any{"type": "number", "format": "double"}) {
		t.Fatalf("array items = %#v", items)
	}
	if _, ok := declaredSample(resource, testVariant(t, 12.5)); ok {
		t.Fatal("scalar value accepted for array plan")
	}
	sample, ok := declaredSample(resource, testVariant(t, []float64{1, 2.5, -3}))
	if !ok {
		t.Fatal("array value rejected")
	}
	want := any(map[string]any{"value": []any{1.0, 2.5, -3.0}})
	if got := sampleOf(t, sample, ok); !reflect.DeepEqual(got, want) {
		t.Fatalf("array sample = %#v", got)
	}
	// A matrix shape matches neither kind.
	if _, ok := declaredSample(resource, testVariant(t, [][]float64{{1}})); ok {
		t.Fatal("matrix value accepted")
	}
	// The per-array element cap is a hard limit.
	if _, ok := declaredSample(resource, testVariant(t, make([]float64, sampleArrayLimit+1))); ok {
		t.Fatal("oversized array accepted")
	}
	// The conversion budget counts every element; exactly 100000 calls
	// overflow, one less passes.
	if _, ok := declaredSample(resource, testVariant(t, make([]float64, sampleConvertBudget-1))); !ok {
		t.Fatal("largest convertible array rejected")
	}
	if _, ok := declaredSample(resource, testVariant(t, make([]float64, sampleConvertBudget))); ok {
		t.Fatal("array beyond the conversion budget accepted")
	}
}

func TestDeclaredSamplePlanBinding(t *testing.T) {
	session := newScriptedSession()
	resource := resolveWith(t, session, "ns=0;i=11", -1)
	// Without a bound plan nothing converts.
	other := &sourcestream.NativeResource{Metadata: map[string]any{"dataType": "ns=0;i=11", "valueRank": int32(-1)}}
	if _, ok := declaredSample(other, testVariant(t, 12.5)); ok {
		t.Fatal("unresolved resource converted")
	}
	// A value of the wrong built-in type is incompatible.
	if _, ok := declaredSample(resource, testVariant(t, int32(12))); ok {
		t.Fatal("int32 value accepted for double plan")
	}
	if _, ok := declaredSample(resource, testVariant(t, "text")); ok {
		t.Fatal("string value accepted for double plan")
	}
	sample, ok := declaredSample(resource, testVariant(t, 12.5))
	if !ok {
		t.Fatal("double value rejected")
	}
	want := any(map[string]any{"value": 12.5})
	if got := sampleOf(t, sample, ok); !reflect.DeepEqual(got, want) {
		t.Fatalf("scalar sample = %#v", got)
	}
	var extra map[string]any
	if err := json.Unmarshal(sample.Extra, &extra); err != nil {
		t.Fatalf("extra: %v", err)
	}
	if len(extra) != 5 {
		t.Fatalf("extra keys = %#v", extra)
	}
	if extra["name"] != "Pump" || extra["dataType"] != "ns=0;i=11" || extra["valueRank"] != -1.0 {
		t.Fatalf("extra identity = %#v", extra)
	}
	if _, ok := extra["sampleSchema"]; !ok {
		t.Fatal("sampleSchema missing from extra")
	}
	if _, ok := declaredSample(resource, nil); ok {
		t.Fatal("nil variant accepted")
	}
}

func TestSampleExtraOmitsAbsentSchema(t *testing.T) {
	resource := &sourcestream.NativeResource{Name: "Raw", Metadata: map[string]any{
		"dataType": "ns=2;s=Raw", "valueRank": nil,
	}}
	bindSamplePlan(resource, scalarPlan(ua.TypeIDDouble))
	sample, ok := declaredSample(resource, testVariant(t, 1.5))
	if !ok {
		t.Fatal("declaredSample reported false")
	}
	text := string(sample.Extra)
	if strings.Contains(text, "sampleSchema") {
		t.Fatalf("extra carries absent schema: %s", text)
	}
	if !strings.Contains(text, `"valueRank":null`) || !strings.Contains(text, `"dataType":"ns=2;s=Raw"`) {
		t.Fatalf("extra identity wrong: %s", text)
	}
}

// parityConnection adapts one gopcua client to the session surface the
// resolver needs, without depending on the adapter's own connection type.
type parityConnection struct {
	client *opcua.Client
}

func (c *parityConnection) Read(ctx context.Context, nodes ...*ua.ReadValueID) ([]*ua.DataValue, error) {
	res, err := c.client.Read(ctx, &ua.ReadRequest{NodesToRead: nodes})
	if err != nil {
		return nil, err
	}
	return res.Results, nil
}

func (c *parityConnection) Browse(ctx context.Context, description *ua.BrowseDescription) (*ua.BrowseResult, error) {
	res, err := c.client.Browse(ctx, &ua.BrowseRequest{NodesToBrowse: []*ua.BrowseDescription{description}})
	if err != nil {
		return nil, err
	}
	if len(res.Results) != 1 {
		return nil, errors.New("opcua: expected one browse result")
	}
	return res.Results[0], nil
}

func (c *parityConnection) BrowseNext(ctx context.Context, point []byte, release bool) (*ua.BrowseResult, error) {
	res, err := c.client.BrowseNext(ctx, &ua.BrowseNextRequest{ContinuationPoints: [][]byte{point}, ReleaseContinuationPoints: release})
	if err != nil {
		return nil, err
	}
	if len(res.Results) != 1 {
		return nil, errors.New("opcua: expected one browse result")
	}
	return res.Results[0], nil
}

func (c *parityConnection) Write(ctx context.Context, value *ua.WriteValue) (ua.StatusCode, error) {
	return ua.StatusBadNotWritable, errors.New("not supported")
}

func (c *parityConnection) Call(ctx context.Context, request *ua.CallMethodRequest) (*ua.CallMethodResult, error) {
	return nil, errors.New("not supported")
}

func (c *parityConnection) NamespaceArray(ctx context.Context) ([]string, error) {
	return c.client.NamespaceArray(ctx)
}

func (c *parityConnection) Subscribe(ctx context.Context, params *opcua.SubscriptionParameters, notify chan<- *opcua.PublishNotificationData) (subscription, error) {
	return nil, errors.New("not supported")
}

// parityRecord is the per-point comparison payload both implementations
// produce: the typed fields of the watch events plus the raw value JSON the
// data channel would carry.
type parityRecord struct {
	Name               string         `json:"name"`
	SampleKind         any            `json:"sampleKind"`
	SampleSchema       any            `json:"sampleSchema"`
	SampleSchemaStatus any            `json:"sampleSchemaStatus"`
	SampleOK           bool           `json:"sampleOk"`
	Sample             any            `json:"sample"`
	Value              any            `json:"value"`
	Extra              map[string]any `json:"extra"`
	ValueJSON          any            `json:"valueJSON"`
}

// TestSampleSchemaParity compares the Go resolver and converter against the
// Node implementation on a live node-opcua server. Start the server from
// testdata/sampleschema_parity_server.mjs and point
// SAMPLESCHEMA_PARITY_ENDPOINT and SAMPLESCHEMA_PARITY_IDS (a JSON array of
// node id spellings) at it; without them the test skips.
func TestSampleSchemaParity(t *testing.T) {
	endpoint := os.Getenv("SAMPLESCHEMA_PARITY_ENDPOINT")
	ids := os.Getenv("SAMPLESCHEMA_PARITY_IDS")
	if endpoint == "" || ids == "" {
		t.Skip("SAMPLESCHEMA_PARITY_ENDPOINT/SAMPLESCHEMA_PARITY_IDS not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// The Node side of the comparison.
	expect := exec.CommandContext(ctx, "node",
		filepath.Join("testdata", "sampleschema_parity_expect.mjs"), endpoint, ids)
	expect.Stderr = os.Stderr
	out, err := expect.Output()
	if err != nil {
		t.Fatalf("node expect script: %v", err)
	}
	var nodeRecords []map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(out), &nodeRecords); err != nil {
		t.Fatalf("node expect output: %v", err)
	}

	// The Go side: describe each point, resolve its schema, convert its
	// value and render the raw value JSON.
	client, err := opcua.NewClient(endpoint,
		opcua.SecurityPolicy("None"), opcua.SecurityModeString("None"),
		opcua.AuthAnonymous(), opcua.AutoReconnect(false))
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer client.Close(ctx)
	conn := &parityConnection{client: client}

	var idTexts []string
	if err := json.Unmarshal([]byte(ids), &idTexts); err != nil {
		t.Fatalf("ids: %v", err)
	}
	resolve := newTypeResolver(conn)
	goRecords := map[string]parityRecord{}
	for _, idText := range idTexts {
		id, err := parseNodeID(idText)
		if err != nil {
			t.Fatalf("parse %s: %v", idText, err)
		}
		values, err := conn.Read(ctx,
			&ua.ReadValueID{NodeID: id, AttributeID: ua.AttributeIDDisplayName},
			&ua.ReadValueID{NodeID: id, AttributeID: ua.AttributeIDDataType},
			&ua.ReadValueID{NodeID: id, AttributeID: ua.AttributeIDValueRank})
		if err != nil {
			t.Fatalf("read %s: %v", idText, err)
		}
		name := parityDisplayName(values[0])
		if name == "" {
			name = nodeIDString(id)
		}
		resource := &sourcestream.NativeResource{
			Name: name,
			Metadata: map[string]any{
				"dataType":  nodeIDString(variantNodeID(values[1])),
				"valueRank": valueRankOf(values[2]),
			},
		}
		if err := resolve(ctx, resource); err != nil {
			t.Fatalf("resolve %s: %v", idText, err)
		}
		// The value read follows the resolution, the way the adapter reads
		// values only after the type placeholders are registered.
		value, err := conn.Read(ctx, &ua.ReadValueID{NodeID: id, AttributeID: ua.AttributeIDValue})
		if err != nil {
			t.Fatalf("read value %s: %v", idText, err)
		}
		values = append(values, value[0])
		record := parityRecord{
			Name:               name,
			SampleKind:         resource.Metadata["sampleKind"],
			SampleSchema:       resource.Metadata["sampleSchema"],
			SampleSchemaStatus: resource.Metadata["sampleSchemaStatus"],
		}
		sample, ok := declaredSample(resource, values[3].Value)
		record.SampleOK = ok
		if ok {
			var extra map[string]any
			if err := json.Unmarshal(sample.Extra, &extra); err != nil {
				t.Fatalf("extra %s: %v", idText, err)
			}
			var value any
			if err := json.Unmarshal(sample.Value, &value); err != nil {
				t.Fatalf("value %s: %v", idText, err)
			}
			record.Sample = extra["sample"]
			record.Value = value
			record.Extra = extra
		}
		if values[3].Value != nil {
			raw, ok := jsonValue(values[3].Value).(json.RawMessage)
			if !ok {
				t.Fatalf("valueJSON %s: unexpected renderer output", idText)
			}
			if err := json.Unmarshal(raw, &record.ValueJSON); err != nil {
				t.Fatalf("valueJSON %s: %v", idText, err)
			}
		}
		goRecords[name] = record
	}

	if len(goRecords) != len(nodeRecords) {
		t.Fatalf("record count %d != %d", len(goRecords), len(nodeRecords))
	}
	for _, nodeRecord := range nodeRecords {
		name, _ := nodeRecord["name"].(string)
		record, ok := goRecords[name]
		if !ok {
			t.Fatalf("point %q missing on the Go side", name)
		}
		normalizeNodeRecord(nodeRecord)
		want, err := json.Marshal(nodeRecord)
		if err != nil {
			t.Fatalf("%s: node record: %v", name, err)
		}
		var normalized map[string]any
		if err := json.Unmarshal(want, &normalized); err != nil {
			t.Fatalf("%s: node record decode: %v", name, err)
		}
		got, err := json.Marshal(record)
		if err != nil {
			t.Fatalf("%s: go record: %v", name, err)
		}
		var gotAny map[string]any
		if err := json.Unmarshal(got, &gotAny); err != nil {
			t.Fatalf("%s: go record decode: %v", name, err)
		}
		if !reflect.DeepEqual(gotAny, normalized) {
			t.Errorf("%s:\n  go:   %s\n  node: %s", name, got, want)
		}
	}
}

// normalizeNodeRecord aligns the Node record's spellings with the Go ones:
// describe.go spells node ids with an explicit ns=0 namespace; the Go
// converter returns the value wrapped as {"value":...} and its Extra carries
// five keys while the Node object also has the bare value; and the Node
// record carries the raw value JSON as a string.
func normalizeNodeRecord(record map[string]any) {
	if extra, ok := record["extra"].(map[string]any); ok {
		if dataType, ok := extra["dataType"].(string); ok && !strings.HasPrefix(dataType, "ns=") {
			extra["dataType"] = "ns=0;" + dataType
		}
		delete(extra, "value")
	}
	if sample, ok := record["sample"]; ok {
		record["value"] = sample
	}
	if text, ok := record["valueJSON"].(string); ok {
		var value any
		if err := json.Unmarshal([]byte(text), &value); err == nil {
			record["valueJSON"] = value
		}
	}
}

// boundSamplePlanCount reports the size of the plan binding table.
func boundSamplePlanCount() int {
	boundSamplePlans.mu.RLock()
	defer boundSamplePlans.mu.RUnlock()
	return len(boundSamplePlans.m)
}

// deadSamplePlanKeys reports how many table entries point at resources the
// garbage collector has reclaimed.
func deadSamplePlanKeys() int {
	boundSamplePlans.mu.RLock()
	defer boundSamplePlans.mu.RUnlock()
	dead := 0
	for key := range boundSamplePlans.m {
		if key.Value() == nil {
			dead++
		}
	}
	return dead
}

// TestSamplePlanBindingSweep proves the resource-to-plan table does not
// accumulate entries for resources a scan dropped: weak keys stop keeping
// the resources alive, and a sweep after collection drops their entries,
// leaving only the bindings that are still live.
func TestSamplePlanBindingSweep(t *testing.T) {
	for i := 0; i < 300; i++ {
		resource := &sourcestream.NativeResource{
			ID:       "opcua:ns=2;s=sweep" + strconv.Itoa(i),
			Name:     "sweep",
			Models:   []sourcestream.AccessModel{sourcestream.Publish},
			Metadata: map[string]any{"dataType": "ns=0;i=11", "valueRank": int32(-1)},
		}
		bindSamplePlan(resource, scalarPlan(ua.TypeIDDouble))
		// The resource leaves scope here; nothing keeps it reachable but the
		// weak table key.
	}
	// One binding stays live for the whole test, so the sweep has something
	// defined to leave behind.
	kept := &sourcestream.NativeResource{
		ID:       "opcua:ns=2;s=sweep-kept",
		Name:     "sweep",
		Models:   []sourcestream.AccessModel{sourcestream.Publish},
		Metadata: map[string]any{"dataType": "ns=0;i=11", "valueRank": int32(-1)},
	}
	bindSamplePlan(kept, scalarPlan(ua.TypeIDDouble))

	// The dropped resources became unreachable when their loop iterations
	// ended; collection may need a few cycles because runtime.GC does not
	// promise finished sweeping on return.
	for i := 0; i < 10 && deadSamplePlanKeys() < 300; i++ {
		runtime.GC()
	}
	if dead := deadSamplePlanKeys(); dead < 300 {
		t.Fatalf("only %d dropped resources were collected", dead)
	}

	samplePlanSweep()
	if after := boundSamplePlanCount(); after != 1 {
		t.Fatalf("table holds %d entries after the sweep, want only the live binding", after)
	}
	if dead := deadSamplePlanKeys(); dead != 0 {
		t.Fatalf("sweep left %d dead entries", dead)
	}
	// Keep the live resource reachable until after the assertions, or the
	// compiler lets the sweep of a later collection take its entry.
	runtime.KeepAlive(kept)
}
