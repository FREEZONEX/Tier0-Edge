package opcuaruntime

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"backend/internal/domain/sourcestream"
	"backend/internal/streamexec"
	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/ua"
	"github.com/stretchr/testify/require"
)

// sessionReplay answers session calls from scripted queues in request order
// and records every request it received.
type sessionReplay struct {
	readQ        answerQueue[[]*ua.DataValue]
	browseQ      answerQueue[*ua.BrowseResult]
	nextQ        answerQueue[*ua.BrowseResult]
	writeQ       answerQueue[ua.StatusCode]
	callQ        answerQueue[*ua.CallMethodResult]
	namespaces   []string
	namespaceErr error

	reads          [][]*ua.ReadValueID
	browses        []*ua.BrowseDescription
	browseNexts    []replayedBrowseNext
	writes         []*ua.WriteValue
	calls          []*ua.CallMethodRequest
	namespaceReads int
	subscribes     int
}

// replayedBrowseNext records one continuation point call.
type replayedBrowseNext struct {
	point   []byte
	release bool
}

// answer is one scripted reply; the queues replay them in request order.
type answer[T any] struct {
	value T
	err   error
}

// answerQueue replays scripted answers; a pop past the end is a scripting bug.
type answerQueue[T any] struct {
	answers []answer[T]
}

func (q *answerQueue[T]) push(value T) {
	q.answers = append(q.answers, answer[T]{value: value})
}

func (q *answerQueue[T]) fail(err error) {
	q.answers = append(q.answers, answer[T]{err: err})
}

func (q *answerQueue[T]) pop() (T, error) {
	if len(q.answers) == 0 {
		panic("sessionReplay: scripted answers exhausted")
	}
	a := q.answers[0]
	q.answers = q.answers[1:]
	return a.value, a.err
}

func newSessionReplay(namespaces []string) *sessionReplay {
	return &sessionReplay{namespaces: namespaces}
}

func (s *sessionReplay) Read(ctx context.Context, nodes ...*ua.ReadValueID) ([]*ua.DataValue, error) {
	s.reads = append(s.reads, nodes)
	return s.readQ.pop()
}

func (s *sessionReplay) Browse(ctx context.Context, description *ua.BrowseDescription) (*ua.BrowseResult, error) {
	s.browses = append(s.browses, description)
	return s.browseQ.pop()
}

func (s *sessionReplay) BrowseNext(ctx context.Context, point []byte, release bool) (*ua.BrowseResult, error) {
	s.browseNexts = append(s.browseNexts, replayedBrowseNext{point: point, release: release})
	return s.nextQ.pop()
}

func (s *sessionReplay) Write(ctx context.Context, value *ua.WriteValue) (ua.StatusCode, error) {
	s.writes = append(s.writes, value)
	return s.writeQ.pop()
}

func (s *sessionReplay) Call(ctx context.Context, request *ua.CallMethodRequest) (*ua.CallMethodResult, error) {
	s.calls = append(s.calls, request)
	return s.callQ.pop()
}

func (s *sessionReplay) NamespaceArray(ctx context.Context) ([]string, error) {
	s.namespaceReads++
	return s.namespaces, s.namespaceErr
}

func (s *sessionReplay) Subscribe(ctx context.Context, params *opcua.SubscriptionParameters, notify chan<- *opcua.PublishNotificationData) (subscription, error) {
	s.subscribes++
	return nil, nil
}

// replayValue wraps a Go value as a Good DataValue, the shape a scripted
// attribute read carries.
func replayValue(v any) *ua.DataValue {
	variant, err := ua.NewVariant(v)
	if err != nil {
		panic(err)
	}
	return &ua.DataValue{Value: variant, Status: ua.StatusOK}
}

// replayStatus scripts an attribute that carries only a status.
func replayStatus(status ua.StatusCode) *ua.DataValue {
	return &ua.DataValue{Status: status}
}

// describedNode is the attribute read response describe consumes for one
// node: display name, node class, user access level, data type, value rank
// and, when a type description is requested, the array dimensions.
type describedNode struct {
	name     *ua.DataValue
	class    *ua.DataValue
	access   *ua.DataValue
	dataType *ua.DataValue
	rank     *ua.DataValue
	dims     *ua.DataValue
}

// describedVariableNode scripts a readable variable with a display name and
// a Double data type.
func describedVariableNode() *describedNode {
	return &describedNode{
		name:     replayValue(ua.NewLocalizedText("Tank Level")),
		class:    replayValue(int32(ua.NodeClassVariable)),
		access:   replayValue(byte(1)),
		dataType: replayValue(ua.NewNumericNodeID(0, 11)),
		rank:     replayValue(int32(-1)),
		dims:     replayValue([]uint32{}),
	}
}

func (n *describedNode) withClass(class ua.NodeClass) *describedNode {
	n.class = replayValue(int32(class))
	return n
}

func (n *describedNode) withAccess(access byte) *describedNode {
	n.access = replayValue(byte(access))
	return n
}

// pushDescribe queues the attribute reads describe performs; the dimensions
// read joins them when the caller asked for a type description.
func (n *describedNode) pushDescribe(s *sessionReplay, withDimensions bool) {
	values := []*ua.DataValue{n.name, n.class, n.access, n.dataType, n.rank}
	if withDimensions {
		values = append(values, n.dims)
	}
	s.readQ.push(values)
}

// describedID is the node id the tests describe.
var describedID = ua.NewStringNodeID(1, "Level")

// replayReference scripts one browse reference.
func replayReference(id *ua.NodeID, class ua.NodeClass, name string) *ua.ReferenceDescription {
	return &ua.ReferenceDescription{
		NodeID:      &ua.ExpandedNodeID{NodeID: id},
		NodeClass:   class,
		BrowseName:  &ua.QualifiedName{NamespaceIndex: id.Namespace(), Name: name},
		DisplayName: ua.NewLocalizedText(name),
	}
}

// goodBrowse scripts a Good browse answer.
func goodBrowse(references ...*ua.ReferenceDescription) *ua.BrowseResult {
	return &ua.BrowseResult{StatusCode: ua.StatusOK, References: references}
}

// decodedResource renders a resource the way Backend decodes it.
func decodedResource(t *testing.T, resource *sourcestream.NativeResource) map[string]any {
	t.Helper()
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(mustJSON(resource), &decoded))
	return decoded
}

// metadataOf returns the decoded metadata map of a decoded resource.
func metadataOf(t *testing.T, decoded map[string]any) map[string]any {
	t.Helper()
	metadata, ok := decoded["metadata"].(map[string]any)
	require.True(t, ok, "metadata must decode as an object")
	return metadata
}

func TestDescribeVariableModels(t *testing.T) {
	cases := []struct {
		name   string
		access byte
		class  ua.NodeClass
		models []any
	}{
		{"readable", 1, ua.NodeClassVariable, []any{"publish", "request-reply"}},
		{"writable", 2, ua.NodeClassVariable, []any{"subscribe"}},
		{"readable and writable", 3, ua.NodeClassVariable, []any{"publish", "request-reply", "subscribe"}},
		{"method", 0, ua.NodeClassMethod, []any{"request-reply", "subscribe"}},
		{"object", 0, ua.NodeClassObject, []any{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newSessionReplay([]string{"http://opcfoundation.org/UA/", "urn:test:demo"})
			node := describedVariableNode().withClass(tc.class).withAccess(tc.access)
			node.pushDescribe(s, false)
			s.browseQ.push(goodBrowse())
			resource, err := describe(context.Background(), s, describedID, s.namespaces, nil)
			require.NoError(t, err)
			decoded := decodedResource(t, resource)
			require.Equal(t, "opcua:ns=1;s=Level", decoded["id"])
			require.Equal(t, "Tank Level", decoded["name"])
			require.Equal(t, tc.models, decoded["models"])
			metadata := metadataOf(t, decoded)
			require.Equal(t, "ns=1;s=Level", metadata["nodeId"])
			require.Equal(t, "urn:test:demo", metadata["namespaceUri"])
			require.Equal(t, float64(tc.class), metadata["nodeClass"])
			require.Equal(t, tc.class == ua.NodeClassObject, metadata["browsable"])
			require.Equal(t, "ns=0;i=11", metadata["dataType"])
			require.Equal(t, float64(-1), metadata["valueRank"])
			require.Nil(t, metadata["engineeringUnit"])
			// The attribute read carries display name, node class, access
			// level, data type and value rank, in that order.
			require.Len(t, s.reads, 1)
			attributes := []ua.AttributeID{
				ua.AttributeIDDisplayName, ua.AttributeIDNodeClass, ua.AttributeIDUserAccessLevel,
				ua.AttributeIDDataType, ua.AttributeIDValueRank,
			}
			for i, attribute := range attributes {
				require.Equal(t, attribute, s.reads[0][i].AttributeID)
				require.True(t, describedID.Equal(s.reads[0][i].NodeID))
			}
			// Only a variable browses its properties; the reference shape is
			// forward, HasProperty, subtypes included, full result mask.
			if tc.class != ua.NodeClassVariable {
				require.Empty(t, s.browses)
				return
			}
			require.Len(t, s.browses, 1)
			browse := s.browses[0]
			require.True(t, describedID.Equal(browse.NodeID))
			require.Equal(t, ua.BrowseDirectionForward, browse.BrowseDirection)
			require.True(t, browse.ReferenceTypeID.Equal(ua.NewNumericNodeID(0, refHasProperty)))
			require.True(t, browse.IncludeSubtypes)
			require.Equal(t, uint32(browseResultMask), browse.ResultMask)
		})
	}
}

func TestDescribeNullAttributeValues(t *testing.T) {
	t.Run("a null node class matches no class and reports null", func(t *testing.T) {
		s := newSessionReplay(nil)
		node := describedVariableNode()
		node.class = &ua.DataValue{Value: &ua.Variant{}, Status: ua.StatusOK}
		node.pushDescribe(s, false)
		s.browseQ.push(goodBrowse())
		resource, err := describe(context.Background(), s, describedID, nil, nil)
		require.NoError(t, err)
		decoded := decodedResource(t, resource)
		require.Empty(t, decoded["models"])
		require.False(t, metadataOf(t, decoded)["browsable"].(bool))
		require.Nil(t, metadataOf(t, decoded)["nodeClass"])
	})
	t.Run("a null value rank reports null, not zero", func(t *testing.T) {
		s := newSessionReplay(nil)
		node := describedVariableNode()
		node.rank = &ua.DataValue{Value: &ua.Variant{}, Status: ua.StatusOK}
		node.pushDescribe(s, false)
		s.browseQ.push(goodBrowse())
		resource, err := describe(context.Background(), s, describedID, nil, nil)
		require.NoError(t, err)
		require.Nil(t, metadataOf(t, decodedResource(t, resource))["valueRank"])
	})
	t.Run("a null data type value fails the way the Node dereference did", func(t *testing.T) {
		s := newSessionReplay(nil)
		node := describedVariableNode()
		node.dataType = &ua.DataValue{Value: &ua.Variant{}, Status: ua.StatusOK}
		node.pushDescribe(s, false)
		s.browseQ.push(goodBrowse())
		_, err := describe(context.Background(), s, describedID, nil, nil)
		require.Error(t, err)
		var failure *Error
		require.NotErrorAs(t, err, &failure)
	})
}

func TestDescribeNameFallsBackToID(t *testing.T) {
	s := newSessionReplay([]string{})
	node := describedVariableNode()
	node.name = replayValue(ua.NewLocalizedText(""))
	node.pushDescribe(s, false)
	s.browseQ.push(goodBrowse())
	resource, err := describe(context.Background(), s, describedID, nil, nil)
	require.NoError(t, err)
	require.Equal(t, "ns=1;s=Level", resource.Name)
}

func TestDescribeStatusFailures(t *testing.T) {
	cases := []struct {
		name   string
		twist  func(*describedNode)
		status ua.StatusCode
	}{
		{"display name", func(n *describedNode) { n.name = replayStatus(ua.StatusBadOutOfMemory) }, ua.StatusBadOutOfMemory},
		{"node class", func(n *describedNode) { n.class = replayStatus(ua.StatusBadInternalError) }, ua.StatusBadInternalError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newSessionReplay(nil)
			node := describedVariableNode()
			tc.twist(node)
			node.pushDescribe(s, false)
			_, err := describe(context.Background(), s, describedID, nil, nil)
			require.Error(t, err)
			var status ua.StatusCode
			require.ErrorAs(t, err, &status)
			require.Equal(t, statusName(tc.status), statusName(status))
		})
	}
	t.Run("display name without a value fails after the unit lookup", func(t *testing.T) {
		s := newSessionReplay(nil)
		node := describedVariableNode()
		node.name = &ua.DataValue{Status: ua.StatusOK}
		node.pushDescribe(s, false)
		s.browseQ.push(goodBrowse())
		_, err := describe(context.Background(), s, describedID, nil, nil)
		// The Node adapter dereferenced name.value.value.text after the unit
		// lookup and crashed; the property browse must have run before that.
		require.Error(t, err)
		require.Contains(t, err.Error(), "DisplayName")
		require.Len(t, s.browses, 1)
		var failure *Error
		require.NotErrorAs(t, err, &failure)
	})
}

func TestDescribeEngineeringUnit(t *testing.T) {
	celsius := &ua.EUInformation{
		UnitID:       4408652,
		NamespaceURI: "http://www.opcfoundation.org/UA/units/un/cefact",
		DisplayName:  ua.NewLocalizedText("°C"),
	}
	extension := func(body any) *ua.DataValue {
		return replayValue(&ua.ExtensionObject{
			EncodingMask: ua.ExtensionObjectBinary,
			Value:        body,
		})
	}
	unitProperty := replayReference(ua.NewStringNodeID(1, "Unit"), ua.NodeClassVariable, "Unit")
	unitsProperty := replayReference(ua.NewStringNodeID(1, "EngineeringUnits"), ua.NodeClassVariable, "EngineeringUnits")
	cases := []struct {
		name       string
		references []*ua.ReferenceDescription
		unitRead   *ua.DataValue
		expected   map[string]any
	}{
		{
			name:       "standard unit",
			references: []*ua.ReferenceDescription{unitsProperty},
			unitRead:   extension(celsius),
			expected: map[string]any{
				"unitId": float64(4408652), "namespaceUri": celsius.NamespaceURI,
				"symbol": "°C", "description": nil,
			},
		},
		{
			name:       "standard unit wins over a vendor label",
			references: []*ua.ReferenceDescription{unitProperty, unitsProperty},
			unitRead:   extension(celsius),
			expected: map[string]any{
				"unitId": float64(4408652), "namespaceUri": celsius.NamespaceURI,
				"symbol": "°C", "description": nil,
			},
		},
		{
			name:       "vendor label",
			references: []*ua.ReferenceDescription{unitProperty},
			unitRead:   replayValue(" rpm "),
			expected: map[string]any{
				"unitId": nil, "namespaceUri": nil, "symbol": "rpm", "description": nil,
				"sourceProperty": "Unit", "sourceNodeId": "ns=1;s=Unit",
			},
		},
		{
			name:       "vendor localized text",
			references: []*ua.ReferenceDescription{unitProperty},
			unitRead:   replayValue(ua.NewLocalizedText("%")),
			expected: map[string]any{
				"unitId": nil, "namespaceUri": nil, "symbol": "%", "description": nil,
				"sourceProperty": "Unit", "sourceNodeId": "ns=1;s=Unit",
			},
		},
		{name: "vendor label oversized", references: []*ua.ReferenceDescription{unitProperty}, unitRead: replayValue(strings.Repeat("x", 257))},
		{name: "vendor label with control character", references: []*ua.ReferenceDescription{unitProperty}, unitRead: replayValue("rpm\n")},
		{name: "vendor label of the wrong type", references: []*ua.ReferenceDescription{unitProperty}, unitRead: replayValue(float64(12))},
		{name: "vendor label with bad quality", references: []*ua.ReferenceDescription{unitProperty}, unitRead: replayStatus(ua.StatusBadSensorFailure)},
		{name: "no unit property", references: nil},
		{
			name:       "property carrying something else",
			references: []*ua.ReferenceDescription{unitsProperty},
			unitRead:   replayValue("not a structure"),
			expected: map[string]any{
				"symbol": nil, "description": nil,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newSessionReplay([]string{})
			node := describedVariableNode()
			node.pushDescribe(s, false)
			s.browseQ.push(goodBrowse(tc.references...))
			if tc.unitRead != nil {
				s.readQ.push([]*ua.DataValue{tc.unitRead})
			}
			resource, err := describe(context.Background(), s, describedID, nil, nil)
			require.NoError(t, err)
			unit := metadataOf(t, decodedResource(t, resource))["engineeringUnit"]
			if tc.expected == nil {
				require.Nil(t, unit)
				return
			}
			require.NotNil(t, unit)
			require.Equal(t, tc.expected, unit)
		})
	}
}

func TestDescribePropertyBrowseLimit(t *testing.T) {
	s := newSessionReplay(nil)
	node := describedVariableNode()
	node.pushDescribe(s, false)
	point := []byte{7, 7}
	s.browseQ.push(&ua.BrowseResult{StatusCode: ua.StatusOK, ContinuationPoint: point})
	s.nextQ.push(&ua.BrowseResult{StatusCode: ua.StatusOK})
	_, err := describe(context.Background(), s, describedID, nil, nil)
	require.Error(t, err)
	var failure *Error
	require.ErrorAs(t, err, &failure)
	require.Equal(t, codeDiscoveryLimit, failure.Code)
	require.Equal(t, []replayedBrowseNext{{point: point, release: true}}, s.browseNexts)
}

// recordedResolver records the resources the type description saw.
type recordedResolver struct {
	resources []*sourcestream.NativeResource
	err       error
}

func (r *recordedResolver) resolve(ctx context.Context, resource *sourcestream.NativeResource) error {
	if r.err != nil {
		return r.err
	}
	r.resources = append(r.resources, resource)
	return nil
}

func TestDescribeArrayDimensionsAndResolver(t *testing.T) {
	t.Run("readable node gains dimensions and a type description", func(t *testing.T) {
		s := newSessionReplay([]string{})
		node := describedVariableNode().withAccess(3)
		node.dims = replayValue([]uint32{2, 3})
		node.pushDescribe(s, true)
		s.browseQ.push(goodBrowse())
		resolver := &recordedResolver{}
		resource, err := describe(context.Background(), s, describedID, nil, resolver.resolve)
		require.NoError(t, err)
		metadata := metadataOf(t, decodedResource(t, resource))
		require.Equal(t, []any{float64(2), float64(3)}, metadata["arrayDimensions"])
		require.Len(t, resolver.resources, 1)
		require.Equal(t, resource.ID, resolver.resources[0].ID)
	})
	t.Run("empty dimensions still publish an empty array", func(t *testing.T) {
		s := newSessionReplay([]string{})
		node := describedVariableNode()
		node.dims = replayValue([]uint32{})
		node.pushDescribe(s, true)
		s.browseQ.push(goodBrowse())
		resource, err := describe(context.Background(), s, describedID, nil, (&recordedResolver{}).resolve)
		require.NoError(t, err)
		require.Equal(t, []any{}, metadataOf(t, decodedResource(t, resource))["arrayDimensions"])
	})
	t.Run("failed dimensions read stays absent", func(t *testing.T) {
		s := newSessionReplay([]string{})
		node := describedVariableNode()
		node.dims = replayStatus(ua.StatusBadAttributeIDInvalid)
		node.pushDescribe(s, true)
		s.browseQ.push(goodBrowse())
		_, err := describe(context.Background(), s, describedID, nil, (&recordedResolver{}).resolve)
		require.NoError(t, err)
	})
	t.Run("a node without the publish model keeps the type description away", func(t *testing.T) {
		s := newSessionReplay([]string{})
		node := describedVariableNode().withAccess(0)
		node.dims = replayValue([]uint32{2, 3})
		node.pushDescribe(s, true)
		s.browseQ.push(goodBrowse())
		resolver := &recordedResolver{}
		resource, err := describe(context.Background(), s, describedID, nil, resolver.resolve)
		require.NoError(t, err)
		require.Empty(t, resolver.resources)
		require.NotContains(t, metadataOf(t, decodedResource(t, resource)), "arrayDimensions")
	})
}

func TestDiscoverBrowsesHierarchicalAndContinues(t *testing.T) {
	t.Run("empty parent browses the objects folder", func(t *testing.T) {
		s := newSessionReplay([]string{"http://opcfoundation.org/UA/"})
		s.browseQ.push(goodBrowse())
		_, err := discover(context.Background(), s, "", nil)
		require.NoError(t, err)
		require.Equal(t, 1, s.namespaceReads)
		require.Len(t, s.browses, 1)
		require.True(t, s.browses[0].NodeID.Equal(ua.NewNumericNodeID(0, 85)))
	})
	t.Run("the opcua prefix is stripped and the result follows continuation points", func(t *testing.T) {
		s := newSessionReplay([]string{"http://opcfoundation.org/UA/", "urn:test:demo"})
		parent := ua.NewStringNodeID(1, "Device")
		first := []byte{1, 2}
		s.browseQ.push(&ua.BrowseResult{StatusCode: ua.StatusOK, ContinuationPoint: first, References: []*ua.ReferenceDescription{
			replayReference(ua.NewStringNodeID(1, "Level"), ua.NodeClassVariable, "Level"),
			replayReference(ua.NewStringNodeID(1, "Reset"), ua.NodeClassMethod, "Reset"),
		}})
		for _, reference := range s.browseQ.answers[0].value.References {
			node := describedVariableNode().withClass(reference.NodeClass)
			node.pushDescribe(s, false)
			s.browseQ.push(goodBrowse())
		}
		s.nextQ.push(goodBrowse(replayReference(ua.NewStringNodeID(1, "Second"), ua.NodeClassObject, "Second")))
		node := describedVariableNode().withClass(ua.NodeClassObject)
		node.pushDescribe(s, false)
		resources, err := discover(context.Background(), s, "opcua:ns=1;s=Device", nil)
		require.NoError(t, err)
		require.Len(t, resources, 3)
		require.Equal(t, []string{"opcua:ns=1;s=Level", "opcua:ns=1;s=Reset", "opcua:ns=1;s=Second"},
			[]string{resources[0].ID, resources[1].ID, resources[2].ID})
		require.Equal(t, []replayedBrowseNext{{point: first, release: false}}, s.browseNexts)
		require.Len(t, s.browses, 2)
		browse := s.browses[0]
		require.True(t, parent.Equal(browse.NodeID))
		require.Equal(t, ua.BrowseDirectionForward, browse.BrowseDirection)
		require.True(t, browse.ReferenceTypeID.Equal(ua.NewNumericNodeID(0, refHierarchicalReferences)))
		require.True(t, browse.IncludeSubtypes)
		require.Equal(t, uint32(browseResultMask), browse.ResultMask)
	})
	t.Run("references to other servers and namespace URIs are skipped", func(t *testing.T) {
		s := newSessionReplay([]string{})
		remote := replayReference(ua.NewStringNodeID(1, "Remote"), ua.NodeClassObject, "Remote")
		remote.NodeID.ServerIndex = 2
		aliased := replayReference(ua.NewStringNodeID(1, "Aliased"), ua.NodeClassObject, "Aliased")
		aliased.NodeID.NamespaceURI = "urn:other:server"
		s.browseQ.push(goodBrowse(remote, aliased, replayReference(ua.NewStringNodeID(1, "Local"), ua.NodeClassObject, "Local")))
		describedVariableNode().withClass(ua.NodeClassObject).pushDescribe(s, false)
		resources, err := discover(context.Background(), s, "opcua:ns=1;s=Device", nil)
		require.NoError(t, err)
		require.Len(t, resources, 1)
		require.Equal(t, "opcua:ns=1;s=Local", resources[0].ID)
	})
	t.Run("a bad browse status fails with its own name", func(t *testing.T) {
		s := newSessionReplay([]string{})
		s.browseQ.push(&ua.BrowseResult{StatusCode: ua.StatusBadOutOfMemory})
		_, err := discover(context.Background(), s, "opcua:ns=1;s=Device", nil)
		require.Error(t, err)
		var status ua.StatusCode
		require.ErrorAs(t, err, &status)
		require.Equal(t, "BadOutOfMemory", statusName(status))
	})
	t.Run("a failed namespace array read fails", func(t *testing.T) {
		s := newSessionReplay(nil)
		s.namespaceErr = errors.New("transport lost")
		_, err := discover(context.Background(), s, "", nil)
		require.Error(t, err)
	})
}

func TestDiscoverReleasesContinuationOnDescribeError(t *testing.T) {
	s := newSessionReplay([]string{})
	references := []*ua.ReferenceDescription{replayReference(ua.NewStringNodeID(1, "Node"), ua.NodeClassObject, "Node")}
	s.browseQ.push(&ua.BrowseResult{StatusCode: ua.StatusOK, ContinuationPoint: []byte{9}, References: references})
	s.readQ.fail(ua.StatusBadTimeout)
	s.nextQ.push(&ua.BrowseResult{StatusCode: ua.StatusOK})
	_, err := discover(context.Background(), s, "opcua:ns=1;s=Device", nil)
	require.ErrorIs(t, err, ua.StatusBadTimeout)
	require.Equal(t, []replayedBrowseNext{{point: []byte{9}, release: true}}, s.browseNexts)
}

func TestDiscoverLimitsEncodedBytesAndReleasesContinuation(t *testing.T) {
	s := newSessionReplay([]string{})
	ref := replayReference(ua.NewStringNodeID(1, "LargeName"), ua.NodeClassObject, "LargeName")
	s.browseQ.push(&ua.BrowseResult{StatusCode: ua.StatusOK, References: []*ua.ReferenceDescription{ref}, ContinuationPoint: []byte{7}})
	node := describedVariableNode().withClass(ua.NodeClassObject)
	node.name = replayValue(ua.NewLocalizedText(strings.Repeat("x", streamexec.MaxExchangeBytes)))
	node.pushDescribe(s, false)
	s.nextQ.push(goodBrowse())
	_, err := discover(context.Background(), s, "", nil)
	require.EqualError(t, err, codeFolderPreviewLimit)
	require.Equal(t, []replayedBrowseNext{{point: []byte{7}, release: true}}, s.browseNexts)
}
