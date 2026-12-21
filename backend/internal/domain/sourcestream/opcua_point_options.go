package sourcestream

import (
	"encoding/json"
	"strings"
)

// Point options belong to the immutable Stream version. The shared watch never sees them.
type opcuaPointOptions struct {
	SourceID   string
	ByIdentity map[[2]string]opcuaPointOption
}

type opcuaPointOption struct {
	Name   string `json:"name,omitempty"`
	Output *int   `json:"output,omitempty"`
}

func (d *StreamDefinition) indexOPCUAPointOptions() error {
	raw := d.Extensions["opcuaPointOptions"]
	if len(raw) == 0 {
		return nil
	}
	var declared struct {
		SourceID string                      `json:"sourceId"`
		Points   map[string]opcuaPointOption `json:"points"`
	}
	if json.Unmarshal(raw, &declared) != nil || declared.SourceID == "" || declared.Points == nil {
		return invalid("extensions.opcuaPointOptions", "invalid")
	}
	bound := false
	for _, source := range d.programBindings() {
		if source.SourceID == declared.SourceID && len(source.Resources) > 0 && strings.HasPrefix(source.Resources[0], "opcua:") {
			bound = true
			break
		}
	}
	if !bound {
		return invalid("extensions.opcuaPointOptions.sourceId", "missingOrUnsupported")
	}
	points := make(map[[2]string]opcuaPointOption, len(declared.Points))
	for encoded, opt := range declared.Points {
		var id []string
		if json.Unmarshal([]byte(encoded), &id) != nil || len(id) != 2 || id[0] == "" || id[1] == "" || (opt.Output != nil && *opt.Output < 0) {
			return invalid("extensions.opcuaPointOptions.points", "invalid")
		}
		key := [2]string{id[0], id[1]}
		if _, duplicate := points[key]; duplicate {
			return invalid("extensions.opcuaPointOptions.points", "invalidOrDuplicate")
		}
		points[key] = opt
	}
	d.opcuaPointOptions = &opcuaPointOptions{SourceID: declared.SourceID, ByIdentity: points}
	return nil
}

func (d StreamDefinition) pointContext(sourceID string, raw json.RawMessage, fields map[string]any) json.RawMessage {
	if opts := d.opcuaPointOptions; opts != nil && opts.SourceID == sourceID {
		var event struct {
			NamespaceURI string `json:"namespaceUri"`
			NodeID       string `json:"nodeId"`
		}
		if json.Unmarshal(raw, &event) == nil {
			if point, ok := opts.ByIdentity[[2]string{event.NamespaceURI, opcuaNamespaceIndex.ReplaceAllString(event.NodeID, "")}]; ok {
				fields["opcuaPoint"] = point
			}
		}
	}
	out, _ := json.Marshal(fields)
	return out
}
