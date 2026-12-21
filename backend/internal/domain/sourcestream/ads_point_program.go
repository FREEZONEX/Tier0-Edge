package sourcestream

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"reflect"
	"strings"

	"backend/internal/streamexec"
)

// Only the exact single-collection Sample template produced by the editor
// can skip per-point JavaScript. The frozen manifest and commit checks still apply.
//
//go:embed standard_collectors/ads_point.js.tmpl
var adsPointTemplate string

type adsPointProgram struct {
	collection string
	tags       map[string]pointOutputTag
}

// Field order matches the editor's JSON.stringify. Reconstructing the entire
// declaration also excludes executable expressions and extra properties.
type adsTagLiteral struct {
	TagCode     string   `json:"tagCode"`
	Name        string   `json:"name"`
	ResourceRef string   `json:"resourceRef"`
	Address     string   `json:"address"`
	DataType    string   `json:"dataType"`
	Scale       *float64 `json:"scale,omitempty"`
	Offset      *float64 `json:"offset,omitempty"`
	Unit        string   `json:"unit,omitempty"`
}

func compileADSPointProgram(def StreamDefinition, m streamexec.ProgramManifest) *adsPointProgram {
	if def.pointOutput == nil || len(def.pointOutput.Tags) == 0 || !strings.HasPrefix(def.Script.Code, "const TAGS = {") || len(m.Sources) != 1 || len(m.Entries) != 1 || len(m.Topics) != 1 {
		return nil
	}
	bindings := def.programBindings()
	if len(bindings) != 1 {
		return nil
	}
	b := bindings[0]
	if b.Alias != "tags" || b.Target != nil || string(b.Acquisition["method"]) != `"subscribe"` || !standardResourcePrefix(b.Resources, "ads:") || len(b.Resources) != len(def.pointOutput.Tags) {
		return nil
	}
	src := streamexec.ProgramSource{ID: b.SourceID, Resources: b.Resources}
	entry := streamexec.ProgramEntry{ID: "collect", Kind: "source-event", SourceID: b.SourceID, ResourceRefs: b.Resources}
	t := m.Topics[0]
	if !reflect.DeepEqual(src, m.Sources[0]) || !reflect.DeepEqual(entry, m.Entries[0]) || t.CollectionID == "" || !t.Valid() || !t.Canonical() || t != (streamexec.ProgramTopic{CollectionID: t.CollectionID, Access: "write"}) {
		return nil
	}
	p := &adsPointProgram{collection: t.CollectionID, tags: make(map[string]pointOutputTag, len(b.Resources))}
	var tags strings.Builder
	tags.WriteByte('{')
	for i, tag := range def.pointOutput.Tags {
		if tag.TagCode == "__proto__" || tag.TagCode == "" || tag.ResourceRef != b.Resources[i] || tag.Writable || tag.TargetCollectionID != "" {
			return nil
		}
		literal := standardJSON(adsTagLiteral{tag.TagCode, tag.Name, tag.ResourceRef, tag.Address, tag.DataType, tag.Scale, tag.Offset, tag.Unit})
		if literal == "" {
			return nil
		}
		if i > 0 {
			tags.WriteByte(',')
		}
		tags.WriteString(standardJSON(tag.TagCode))
		tags.WriteByte(':')
		tags.WriteString(literal)
		p.tags[tag.TagCode] = tag
	}
	tags.WriteByte('}')
	render := strings.NewReplacer("{{tags}}", tags.String(), "{{output}}", standardOutput(t.CollectionID), "{{resources}}", standardJSON(b.Resources))
	if render.Replace(strings.TrimSuffix(adsPointTemplate, "\n")) != def.Script.Code {
		return nil
	}
	return p
}

func (p *adsPointProgram) output(ref string, input json.RawMessage) (*streamexec.ProgramOutput, bool) {
	if len(input) > streamexec.MaxJSONBytes/16 || containsSurrogateEscape(input) {
		return nil, false
	}
	var point map[string]any
	if json.Unmarshal(input, &point) != nil {
		return nil, false
	}
	id, ok := point["recordId"].(string)
	if !ok {
		return nil, false
	}
	tag, found := p.tags[id]
	if !found || tag.ResourceRef != ref {
		return nil, true
	}
	timestamp, ok := point["sampleTime"].(float64)
	if !ok || timestamp <= 0 || timestamp > 1<<53-1 || timestamp != float64(int64(timestamp)) {
		return nil, false
	}
	sample := map[string]any{}
	quality := "Bad"
	if point["quality"] == "good" && point["statusCode"] == "Good" {
		switch v := point["value"].(type) {
		case bool, string, float64:
			sample["value"] = v
		default:
			return nil, false
		}
		quality = "Good"
	}
	schema := map[string]any{"type": "object", "properties": map[string]any{"value": map[string]string{"type": tag.DataType}}}
	record := map[string]any{"name": tag.Name, "nodeId": ref, "address": tag.Address, "dataType": tag.DataType, "unit": tag.Unit, "writable": false, "sampleSchema": schema}
	data, err := json.Marshal(map[string]any{"recordId": id, "mode": "upsert", "record": record, "unset": []string{"current", "quality"}, "sample": sample, "time": timestamp, "quality": quality})
	if err != nil || len(data) > streamexec.MaxJSONBytes || bytes.Contains(data, []byte("-0")) && opcuaNegativeZero.Match(data) {
		return nil, false
	}
	return &streamexec.ProgramOutput{CollectionID: p.collection, Data: data}, true
}
