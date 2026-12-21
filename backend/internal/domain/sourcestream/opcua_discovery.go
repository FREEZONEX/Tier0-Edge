package sourcestream

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

// MaxDiscoveryRuleNodes limits each discovery scan and its live point index.
const MaxDiscoveryRuleNodes = 20000

// MaxOPCUANodeIDBytes bounds the UTF-8 wire identifier without the "opcua:" resource prefix.
const MaxOPCUANodeIDBytes = 1023

func OPCUANodeIDFromRef(ref string) (string, bool) {
	node, ok := strings.CutPrefix(ref, "opcua:")
	return node, ok && strings.TrimSpace(node) != "" && len(node) <= MaxOPCUANodeIDBytes
}

// OPC UA abbreviates NodeIds in the standard namespace by omitting ns=0;.
func (o OPCUAOptions) allowsNode(node string) bool {
	if len(o.NodeIDs) == 0 {
		return true
	}
	node = strings.TrimPrefix(node, "ns=0;")
	for _, permitted := range o.NodeIDs {
		if strings.TrimPrefix(permitted, "ns=0;") == node {
			return true
		}
	}
	return false
}

// Build the Source allowlist once when validating a whole Stream selection.
func opcuaNodeScope(options *OPCUAOptions) map[string]bool {
	if options == nil || len(options.NodeIDs) == 0 {
		return nil
	}
	nodes := make(map[string]bool, len(options.NodeIDs))
	for _, id := range options.NodeIDs {
		nodes[strings.TrimPrefix(id, "ns=0;")] = true
	}
	return nodes
}
func scopeAllowsOPCUARef(scope map[string]bool, ref string) bool {
	node, ok := OPCUANodeIDFromRef(ref)
	return ok && (scope == nil || scope[strings.TrimPrefix(node, "ns=0;")])
}

// Every selected NodeId must have a URI for its declared namespace index.
func validWatchNamespaces(uris map[string]string, refs []string) bool {
	if len(refs) == 0 || len(uris) == 0 || len(uris) > len(refs) {
		return false
	}
	used := map[string]bool{}
	for _, ref := range refs {
		node, ok := strings.CutPrefix(ref, "opcua:")
		if !ok || node == "" {
			return false
		}
		index := "0"
		if rest, explicit := strings.CutPrefix(node, "ns="); explicit {
			key, identifier, found := strings.Cut(rest, ";")
			n, err := strconv.ParseUint(key, 10, 16)
			if !found || identifier == "" || err != nil || key != strconv.FormatUint(n, 10) {
				return false
			}
			index = key
		}
		uri := uris[index]
		if strings.TrimSpace(uri) == "" || len(uri) > 2048 {
			return false
		}
		used[index] = true
	}
	return len(used) == len(uris)
}

// A rule describes readable variables within one OPC UA object, optionally including its descendants.
// Automatic admission is explicit; an empty approval list alone collects nothing.
type OPCUADiscoveryRule struct {
	Recursive    bool     `json:"recursive,omitempty"`
	AutoInclude  bool     `json:"autoInclude"`
	Root         string   `json:"root"`
	NamespaceURI string   `json:"namespaceUri"`
	Prefix       string   `json:"prefix"`
	ValueType    string   `json:"valueType"`
	IntervalMs   int      `json:"intervalMs"`
	Approved     []string `json:"approved"`
}

// OPCUADiscoveryBuiltinID resolves the exact namespace-zero scalar types supported by discovery.
func OPCUADiscoveryBuiltinID(valueType string) uint8 {
	if !strings.HasPrefix(valueType, "i=") {
		return 0
	}
	n, err := strconv.ParseUint(valueType[2:], 10, 8)
	// UInt64 (9) is outside the supported Sample range.
	if err != nil || n < 1 || n == 9 || n > 13 || valueType[2:] != strconv.FormatUint(n, 10) {
		return 0
	}
	return uint8(n)
}

func (r OPCUADiscoveryRule) valid(source SourceDefinition, refs []string) bool {
	if source.OPCUA == nil || source.ConnectionRole() != ClientRole || len(source.OPCUA.NodeIDs) != 0 ||
		r.Root == "" || len(r.Root) > MaxOPCUANodeIDBytes || strings.TrimSpace(r.NamespaceURI) == "" || len(r.NamespaceURI) > 2048 ||
		len(refs) != 1 || refs[0] != "opcua:"+r.Root || utf8.RuneCountInString(r.Prefix) > 128 || r.IntervalMs < 1000 || r.IntervalMs > 86400000 {
		return false
	}
	switch r.ValueType {
	case "number", "integer", "string", "boolean", "declared":
	default:
		if OPCUADiscoveryBuiltinID(r.ValueType) == 0 {
			return false
		}
	}
	return len(r.Approved) == 0 || !r.AutoInclude && distinctResourceRefs(r.Approved)
}
