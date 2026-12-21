package sourcestream

import (
	_ "embed"
	"encoding/json"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"backend/internal/streamexec"
)

// Only these complete editor-generated programs are eligible. Their holes contain
// frozen resource/collection declarations or parsed JSON, never executable input.
var (
	//go:embed standard_collectors/tags.js.tmpl
	tagsCollectorTemplate string
	//go:embed standard_collectors/tags_expanded.js.tmpl
	expandedTagsCollectorTemplate string
	//go:embed standard_collectors/point.js.tmpl
	pointCollectorTemplate string
	//go:embed standard_collectors/point_legacy.js.tmpl
	legacyPointCollectorTemplate string
	//go:embed standard_collectors/record.js.tmpl
	recordCollectorTemplate string
	//go:embed standard_collectors/scalar.js.tmpl
	scalarCollectorTemplate string
)

var standardCollectorForms = map[string]string{
	"tags":          strings.TrimSuffix(tagsCollectorTemplate, "\n"),
	"tags-expanded": strings.TrimSuffix(expandedTagsCollectorTemplate, "\n"),
	"point":         strings.TrimSuffix(pointCollectorTemplate, "\n"),
	"record":        strings.TrimSuffix(recordCollectorTemplate, "\n"),
	"scalar":        strings.TrimSuffix(scalarCollectorTemplate, "\n"),
}

// IsStandardCollectorPlan checks the activated release and its exact frozen entry.
func IsStandardCollectorPlan(p ExecutionPlan) bool {
	if p.Candidate || p.StreamID <= 0 || p.VersionID <= 0 || p.Entry == nil || p.Manifest == nil ||
		len(p.Manifest.Entries) != 1 || p.EntryID != "collect" || !reflect.DeepEqual(*p.Entry, p.Manifest.Entries[0]) {
		return false
	}
	b := p.Definition.programBindings()
	return len(b) == 1 && p.SourceID > 0 && strconv.FormatInt(p.SourceID, 10) == b[0].SourceID &&
		p.SourceRevision > 0 && p.SourceRevision == b[0].ConfigRevision && standardCollectorDefinition(p.Definition, *p.Manifest)
}

func standardCollectorDefinition(def StreamDefinition, m streamexec.ProgramManifest) bool {
	bindings := def.programBindings()
	if !def.IsCompleteProgram() || len(def.Script.Code) > streamexec.MaxCodeBytes || len(bindings) != 1 || def.validateProgramBindings() != nil ||
		len(m.Sources) != 1 || len(m.Entries) != 1 || len(m.Topics) == 0 {
		return false
	}
	b := bindings[0]
	if len(b.Resources) == 0 ||
		!reflect.DeepEqual(m.Sources[0], streamexec.ProgramSource{ID: b.SourceID, Resources: b.Resources}) {
		return false
	}
	ids := make([]string, 0, len(m.Topics))
	for _, t := range m.Topics {
		if t != (streamexec.ProgramTopic{CollectionID: t.CollectionID, Access: "write"}) || !t.Valid() || t.CollectionID == "" {
			return false
		}
		ids = append(ids, t.CollectionID)
	}
	entry := streamexec.ProgramEntry{ID: "collect", Kind: "source-event", SourceID: b.SourceID, ResourceRefs: b.Resources}
	qos := ""
	if raw, ok := b.Acquisition["qos"]; ok {
		if b.Alias != "tags" || len(raw) != 1 || raw[0] < '0' || raw[0] > '2' {
			return false
		}
		entry.QoS = int(raw[0] - '0')
		qos = ", qos: " + string(raw)
	}
	if !reflect.DeepEqual(entry, m.Entries[0]) {
		return false
	}
	code := def.Script.Code
	switch b.Alias {
	case "points":
		if !standardResourcePrefix(b.Resources, "opcua:") {
			return false
		}
		if folder := compileOPCUAFolderProgram(def, m); folder != nil {
			return !folder.historical
		}
		return standardPointProgram(code, b, ids)
	case "tags":
		return standardTagProgram(code, b, ids, qos)
	default:
		return false
	}
}

func standardResourcePrefix(refs []string, prefix string) bool {
	for _, ref := range refs {
		if !strings.HasPrefix(ref, prefix) || len(ref) == len(prefix) {
			return false
		}
	}
	return true
}

// The decoder gives the exact end of a single literal, including nested arrays
// and escaped delimiters. The rest of the program is compared byte for byte.
func standardLiteral(code, prefix string, out any) (string, bool) {
	_, tail, ok := strings.Cut(code, prefix)
	if !ok {
		return "", false
	}
	d := json.NewDecoder(strings.NewReader(tail))
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil {
		return "", false
	}
	return tail[:d.InputOffset()], true
}

func standardJSON(v any) string {
	s, _ := opcuaProgramKey(v)
	return s
}

func standardOutput(id string) string {
	return `api.uns.use({"collectionId":` + standardJSON(id) + `,"access":"write"})`
}

func standardPointProgram(code string, b ProgramSourceBinding, ids []string) bool {
	outputs := "  const output = " + standardOutput(ids[0]) + ";"
	selection := ""
	multi := strings.Contains(code, "\n  const outputs = [")
	if multi {
		if _, rule := b.Acquisition["discovery"]; rule {
			return false
		} // Scheduled folders already matched the native template.
		var routes map[string]int
		raw, ok := standardLiteral(code, "\n  const routes = ", &routes)
		if !ok || opcuaRouteIndexes(raw, len(ids)) == nil {
			return false
		}
		uses := make([]string, len(ids))
		for i, id := range ids {
			uses[i] = standardOutput(id)
		}
		outputs = "  const outputs = [" + strings.Join(uses, ", ") + "];\n  const routes = " + raw + ";"
		selection = "    const output = outputs[routes[key]];\n    if (!output) return;\n"
	} else if len(ids) != 1 {
		return false
	}
	bind := []string{"{{outputs}}", outputs, "{{resources}}", standardJSON(b.Resources), "{{selection}}", selection}
	kind := "record"
	prefix := "\n  const aliases = "
	if !strings.Contains(code, prefix) {
		kind = "point"
		prefix = "\n  const names = "
		if multi {
			return false
		}
	}
	if strings.Contains(code, prefix) {
		var names map[string]string
		raw, ok := standardLiteral(code, prefix, &names)
		if !ok || names == nil || (kind == "record" && string(b.Acquisition["pointSchema"]) != "true") {
			return false
		}
		for k := range names {
			if !strings.HasPrefix(k, "[") {
				return false
			}
		}
		render := strings.NewReplacer(append(bind, "{{names}}", raw)...)
		return render.Replace(standardCollectorForms[kind]) == code || kind == "point" && render.Replace(strings.TrimSuffix(legacyPointCollectorTemplate, "\n")) == code
	}
	var field string
	raw, ok := standardLiteral(code, "sample: {[", &field)
	if !ok || field == "" {
		return false
	}
	for _, guard := range []string{"Number.isSafeInteger(value)", "Number.isFinite(value)", `typeof value === "boolean"`, `typeof value === "string"`} {
		if strings.NewReplacer(append(bind, "{{field}}", raw, "{{guard}}", guard)...).Replace(standardCollectorForms["scalar"]) == code {
			return true
		}
	}
	return false
}

type standardTag struct {
	TagCode            string   `json:"tagCode"`
	Name               string   `json:"name"`
	ResourceRef        string   `json:"resourceRef"`
	Address            string   `json:"address"`
	DataType           string   `json:"dataType"`
	ElementIndex       *int     `json:"elementIndex"`
	ModbusEncoding     string   `json:"modbusEncoding"`
	JSONPath           string   `json:"jsonPath"`
	Scale              *float64 `json:"scale"`
	Offset             *float64 `json:"offset"`
	Unit               string   `json:"unit"`
	Writable           bool     `json:"writable"`
	TargetCollectionID string   `json:"targetCollectionId"`
}

// Raw tag literals cannot contain an unescaped newline. This selects the
// matching editor generation; eligibility still compares the entire program.
func expandedStandardTagProgram(code string) bool {
	return strings.Contains(code, "\nfunction flattenScalars(obj, prefix, depth, out) {\n")
}

func standardTagProgram(code string, b ProgramSourceBinding, ids []string, qos string) bool {
	var protocol string
	rawProtocol, ok := standardLiteral(code, "\nconst PROTOCOL = ", &protocol)
	prefix := map[string]string{
		"mqtt": "mqtt:", "modbus-tcp": "modbus:", "s7": "s7:", "knxnet-ip": "knx:",
		"bacnet-ip": "bacnet:", "snmp": "snmp:", "ads": "ads:", "ethercat": "ethercat:", "io-link": "io-link:", "keyence-iv2": "keyence-iv2:",
		"profinet-io": "profinet-io:", "profibus-dp": "profibus-dp:",
	}[protocol]
	if !ok || prefix == "" || !standardResourcePrefix(b.Resources, prefix) || (qos != "" && protocol != "mqtt") {
		return false
	}
	var tags []standardTag
	rawTags, ok := standardLiteral(code, "\nconst TAGS = ", &tags)
	if !ok || len(tags) == 0 {
		return false
	}
	resources := make(map[string]bool, len(b.Resources))
	for _, r := range b.Resources {
		resources[r] = true
	}
	multi := len(ids) > 1
	for _, tag := range tags {
		if !resources[tag.ResourceRef] || tag.TagCode == "" || tag.Name == "" || tag.DataType == "" ||
			(multi && !slices.Contains(ids, tag.TargetCollectionID)) || (!multi && tag.TargetCollectionID != "") {
			return false
		}
	}
	outputs := "  const output = " + standardOutput(ids[0]) + ";"
	write := "      await output."
	if multi {
		decls := []string{"  const outputs = {"}
		for _, id := range ids {
			decls = append(decls, "    "+standardJSON(id)+": "+standardOutput(id)+",")
		}
		outputs = strings.Join(append(decls, "  };"), "\n")
		write = "      const targetOutput = outputs[tag.targetCollectionId]; if (!targetOutput) continue; await targetOutput."
	}
	form := standardCollectorForms["tags"]
	if expandedStandardTagProgram(code) {
		form = standardCollectorForms["tags-expanded"]
	}
	return strings.NewReplacer("{{protocol}}", rawProtocol, "{{tags}}", rawTags, "{{resources}}", standardJSON(b.Resources), "{{qos}}", qos, "{{outputs}}", outputs, "{{writePrefix}}", write).Replace(form) == code
}
