package sourcestream

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"reflect"
	"strings"

	"backend/internal/streamexec"
)

//go:embed standard_collectors/tag_create.js.tmpl
var tagCreateTemplate string

// Match the complete single-action workflow once per frozen window. The
// step identifier only affects dry runs, which always use the interpreter.
func tagCreateCollection(def StreamDefinition, m streamexec.ProgramManifest) string {
	if def.pointOutput == nil || len(m.Sources) != 1 || len(m.Topics) != 1 || len(m.Entries) != 1 || len(def.programBindings()) != 1 {
		return ""
	}
	b := def.programBindings()[0]
	src, t := m.Sources[0], m.Topics[0]
	if b.Target != nil || len(src.Resources) == 0 || len(def.pointOutput.Tags) == 0 || len(def.pointOutput.byResource) != len(src.Resources) {
		return ""
	}
	for _, ref := range src.Resources {
		if len(def.pointOutput.byResource[ref]) == 0 {
			return ""
		}
	}
	if !reflect.DeepEqual(src, streamexec.ProgramSource{ID: b.SourceID, Resources: src.Resources}) ||
		!reflect.DeepEqual(m.Entries[0], streamexec.ProgramEntry{ID: "trigger", Kind: "source-event", SourceID: src.ID, ResourceRefs: src.Resources}) {
		return ""
	}
	if t.CollectionID == "" || !t.Valid() || !t.Canonical() || t != (streamexec.ProgramTopic{CollectionID: t.CollectionID, Access: "write"}) {
		return ""
	}
	var action string
	_, ok := standardLiteral(def.Script.Code, "\n  const action = ", &action)
	if !ok || action == "" {
		return ""
	}
	render := strings.NewReplacer("{{action}}", standardJSON(action), "{{resources}}", standardJSON(src.Resources), "{{source}}", standardJSON(src.ID), "{{output}}", standardOutput(t.CollectionID))
	if render.Replace(strings.TrimSuffix(tagCreateTemplate, "\n")) != def.Script.Code {
		return ""
	}
	return t.CollectionID
}

func tagCreateOutput(collection, runID string, input json.RawMessage) (*streamexec.ProgramOutput, bool) {
	if runID == "" || len(input) > streamexec.MaxJSONBytes/16 || containsSurrogateEscape(input) {
		return nil, false
	}
	var record map[string]any
	if json.Unmarshal(input, &record) != nil || record == nil {
		return nil, false
	}
	data, err := json.Marshal(map[string]any{"recordId": "flow-" + runID + "-0-0", "record": record, "mode": "create"})
	if err != nil || bytes.Contains(data, []byte("-0")) && opcuaNegativeZero.Match(data) {
		return nil, false
	}
	return &streamexec.ProgramOutput{CollectionID: collection, Data: data}, true
}
