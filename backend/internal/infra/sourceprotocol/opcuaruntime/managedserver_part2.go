package opcuaruntime

import (
	"errors"
	"sort"
	"sync"

	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/server"
	"github.com/gopcua/opcua/ua"
)

// managedNamespace is a namespace whose node set changes at runtime: Sources
// are leased and withdrawn while remote clients are connected, so nodes are
// added and removed and Browse comes from a reference table the server owns.
type managedNamespace struct {
	mu      sync.RWMutex
	id      uint16
	nodes   map[string]*server.Node
	refs    map[string][]*ua.ReferenceDescription
	objects *server.Node
	root    *server.Node
}

func newManagedNamespace() *managedNamespace {
	objects := server.NewFolderNode(ua.NewNumericNodeID(0, id.ObjectsFolder), "Objects")
	root := server.NewFolderNode(ua.NewNumericNodeID(0, id.RootFolder), "Root")
	return &managedNamespace{
		nodes: map[string]*server.Node{}, refs: map[string][]*ua.ReferenceDescription{},
		objects: objects, root: root,
	}
}

func (ns *managedNamespace) Name() string { return "urn:tier0:source-resources" }

func (ns *managedNamespace) ID() uint16      { return ns.id }
func (ns *managedNamespace) SetID(id uint16) { ns.id = id }

func (ns *managedNamespace) Root() *server.Node    { return ns.root }
func (ns *managedNamespace) Objects() *server.Node { return ns.objects }

func (ns *managedNamespace) AddNode(node *server.Node) *server.Node {
	ns.mu.Lock()
	defer ns.mu.Unlock()
	ns.nodes[node.ID().String()] = node
	return node
}

func (ns *managedNamespace) Node(nodeID *ua.NodeID) *server.Node {
	ns.mu.RLock()
	defer ns.mu.RUnlock()
	return ns.nodes[nodeID.String()]
}

// addReference records a forward reference from parent to child and returns the
// child node.
func (ns *managedNamespace) addReference(parent *ua.NodeID, child *server.Node, referenceType uint32) {
	ns.mu.Lock()
	defer ns.mu.Unlock()
	name := child.ID().String()
	if display, err := child.Attribute(ua.AttributeIDDisplayName); err == nil {
		if text := display.Value.Value.Value(); text != nil {
			if localized, ok := text.(*ua.LocalizedText); ok && localized.Text != "" {
				name = localized.Text
			}
		}
	}
	ns.refs[parent.String()] = append(ns.refs[parent.String()], &ua.ReferenceDescription{
		ReferenceTypeID: ua.NewNumericNodeID(0, referenceType),
		IsForward:       true,
		NodeID:          ua.NewExpandedNodeID(child.ID(), "", 0),
		BrowseName:      &ua.QualifiedName{NamespaceIndex: child.ID().Namespace(), Name: child.ID().String()},
		DisplayName:     ua.NewLocalizedText(name),
		NodeClass:       child.NodeClass(),
	})
	ns.nodes[child.ID().String()] = child
}

// removeNode withdraws one node and every reference to it, including its own
// children.
func (ns *managedNamespace) removeNode(nodeID *ua.NodeID) {
	ns.mu.Lock()
	defer ns.mu.Unlock()
	ns.removeNodeLocked(nodeID)
}

// removeNodeLocked is the recursive body; the caller already holds the lock.
func (ns *managedNamespace) removeNodeLocked(nodeID *ua.NodeID) {
	key := nodeID.String()
	children := ns.refs[key]
	delete(ns.refs, key)
	delete(ns.nodes, key)
	for parent, references := range ns.refs {
		kept := references[:0]
		for _, reference := range references {
			if reference.NodeID != nil && reference.NodeID.NodeID != nil && reference.NodeID.NodeID.String() == key {
				continue
			}
			kept = append(kept, reference)
		}
		ns.refs[parent] = kept
	}
	for _, child := range children {
		if child.NodeID != nil && child.NodeID.NodeID != nil {
			ns.removeNodeLocked(child.NodeID.NodeID)
		}
	}
}

// Browse answers one browse description from the reference table. Both
// directions are served: clients use Forward for the tree and Inverse for the
// owner of a method.
func (ns *managedNamespace) Browse(request *ua.BrowseDescription) *ua.BrowseResult {
	ns.mu.RLock()
	defer ns.mu.RUnlock()
	if request == nil || request.NodeID == nil {
		return &ua.BrowseResult{StatusCode: ua.StatusBadNodeIDUnknown}
	}
	key := request.NodeID.String()
	result := &ua.BrowseResult{StatusCode: ua.StatusOK}
	appendMatching := func(references []*ua.ReferenceDescription, forward bool) {
		for _, reference := range references {
			if reference.IsForward != forward {
				continue
			}
			if request.ReferenceTypeID != nil && reference.ReferenceTypeID != nil {
				if !reference.ReferenceTypeID.Equal(request.ReferenceTypeID) {
					continue
				}
			}
			result.References = append(result.References, reference)
		}
	}
	switch request.BrowseDirection {
	case ua.BrowseDirectionForward:
		appendMatching(ns.refs[key], true)
	case ua.BrowseDirectionInverse:
		// Reverse lookup: a small node set makes a scan the simplest correct
		// answer, and a method has exactly one owner.
		parents := make([]string, 0, len(ns.refs))
		for parent := range ns.refs {
			parents = append(parents, parent)
		}
		sort.Strings(parents)
		for _, parent := range parents {
			for _, reference := range ns.refs[parent] {
				if reference.NodeID == nil || reference.NodeID.NodeID == nil || reference.NodeID.NodeID.String() != key {
					continue
				}
				node := ns.nodes[parent]
				if node == nil {
					continue
				}
				result.References = append(result.References, &ua.ReferenceDescription{
					ReferenceTypeID: reference.ReferenceTypeID,
					IsForward:       false,
					NodeID:          ua.NewExpandedNodeID(node.ID(), "", 0),
					BrowseName:      &ua.QualifiedName{NamespaceIndex: node.ID().Namespace(), Name: node.ID().String()},
					DisplayName:     ua.NewLocalizedText(parent),
					NodeClass:       node.NodeClass(),
				})
			}
		}
	}
	if len(result.References) == 0 {
		if _, ok := ns.nodes[key]; !ok && key != ns.objects.ID().String() && key != ns.root.ID().String() {
			return &ua.BrowseResult{StatusCode: ua.StatusBadNodeIDUnknown}
		}
	}
	return result
}

func (ns *managedNamespace) Attribute(nodeID *ua.NodeID, attribute ua.AttributeID) *ua.DataValue {
	node := ns.Node(nodeID)
	if node == nil {
		return &ua.DataValue{EncodingMask: ua.DataValueValue | ua.DataValueStatusCode, Status: ua.StatusBadNodeIDUnknown}
	}
	value, err := node.Attribute(attribute)
	if err != nil || value == nil {
		return &ua.DataValue{EncodingMask: ua.DataValueValue | ua.DataValueStatusCode, Status: ua.StatusBadAttributeIDInvalid}
	}
	return value.Value
}

func (ns *managedNamespace) SetAttribute(nodeID *ua.NodeID, attribute ua.AttributeID, value *ua.DataValue) ua.StatusCode {
	node := ns.Node(nodeID)
	if node == nil {
		return ua.StatusBadNodeIDUnknown
	}
	if err := node.SetAttribute(attribute, value); err != nil {
		return ua.StatusBadInternalError
	}
	return ua.StatusOK
}

// dataTypeNodeID maps a declared node data type to its OPC UA NodeID.
func dataTypeNodeID(name string) *ua.NodeID {
	switch name {
	case "Int32":
		return ua.NewNumericNodeID(0, id.Int32)
	case "Boolean":
		return ua.NewNumericNodeID(0, id.Boolean)
	case "String":
		return ua.NewNumericNodeID(0, id.String)
	default:
		return ua.NewNumericNodeID(0, id.Double)
	}
}

// variantForNode builds a Variant of the declared data type.
func variantForNode(dataType string, value any) (*ua.Variant, error) {
	switch dataType {
	case "Int32":
		number, ok := managedNumber(value)
		if !ok {
			return nil, errors.New("opcua: Int32 value required")
		}
		return ua.NewVariant(int32(number))
	case "Boolean":
		flag, ok := value.(bool)
		if !ok {
			return nil, errors.New("opcua: Boolean value required")
		}
		return ua.NewVariant(flag)
	case "String":
		text, ok := value.(string)
		if !ok {
			return nil, errors.New("opcua: String value required")
		}
		return ua.NewVariant(text)
	default:
		number, ok := managedNumber(value)
		if !ok {
			return nil, errors.New("opcua: Double value required")
		}
		return ua.NewVariant(number)
	}
}

// managedNumber reads a JSON number from a decoded invoke value.
func managedNumber(value any) (float64, bool) {
	switch typed := value.(type) {
	case float64:
		return typed, true
	case float32:
		return float64(typed), true
	case int:
		return float64(typed), true
	case int64:
		return float64(typed), true
	}
	return 0, false
}
