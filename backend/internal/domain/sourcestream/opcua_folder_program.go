package sourcestream

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"backend/internal/streamexec"
)

// This is the complete current OPC UA folder collector emitted by acquisitionProgram.
// Placeholders accept only the indicated declarative data. Modified/historical scripts
// use the isolated executor. No extension flag or user-supplied JS is evaluated here.
//
//go:embed opcua_folder_program.js.tmpl
var opcuaFolderTemplate string

type opcuaRecordProgram struct {
	fixed           bool
	routed          bool
	options         *opcuaPointOptions
	outputs         []string
	routes, folders map[string]int
	aliases         map[string]string
	ancestors       [][]string
	depth           int
	historical      bool
}

func compileOPCUAFolderProgram(def StreamDefinition, manifest streamexec.ProgramManifest) *opcuaRecordProgram {
	if len(def.Script.Code) > streamexec.MaxCodeBytes || containsSurrogateEscape([]byte(def.Script.Code)) {
		return nil
	}
	bindings := def.programBindings()
	if len(bindings) != 1 || bindings[0].Alias != "points" || bindings[0].Target != nil ||
		string(bindings[0].Acquisition["pointSchema"]) != "true" || len(bindings[0].Resources) != 1 ||
		len(manifest.Sources) != 1 || len(manifest.Entries) != 1 || len(manifest.Topics) == 0 {
		return nil
	}
	binding := bindings[0]
	var discovery OPCUADiscoveryRule
	if json.Unmarshal(binding.Acquisition["discovery"], &discovery) != nil || discovery.Root == "" || binding.Resources[0] != "opcua:"+discovery.Root {
		return nil
	}
	src := streamexec.ProgramSource{ID: binding.SourceID, Resources: binding.Resources}
	entry := streamexec.ProgramEntry{ID: "collect", Kind: "source-event", SourceID: src.ID, ResourceRefs: src.Resources}
	if !reflect.DeepEqual(src, manifest.Sources[0]) || !reflect.DeepEqual(entry, manifest.Entries[0]) {
		return nil
	}
	lines := strings.Split(def.Script.Code, "\n")
	// 已发布的旧脚本仍执行原来的 Record 镜像语义。两个完整模板之外的修改交给 JS 执行器。
	template := opcuaFolderTemplate
	historical := strings.Contains(def.Script.Code, "\n    await output.write({recordId: point.recordId, mode: \"upsert\", record, sample, time: point.sampleTime, quality});\n")
	if historical {
		template = strings.NewReplacer("sampleSchema: point.sampleSchema};", "current: sample, quality, sampleSchema: point.sampleSchema};", `unset: ["current","quality"], `, "").Replace(template)
	}
	pattern := strings.Split(strings.TrimSuffix(template, "\n"), "\n")
	if len(lines) != len(pattern) {
		return nil
	}
	params := make(map[string]string)
	for i, line := range pattern {
		prefix, rest, dynamic := strings.Cut(line, "{{")
		if !dynamic {
			if line != lines[i] {
				return nil
			}
			continue
		}
		key, suffix, _ := strings.Cut(rest, "}}")
		value, ok := strings.CutPrefix(lines[i], prefix)
		if !ok {
			return nil
		}
		value, ok = strings.CutSuffix(value, suffix)
		if !ok {
			return nil
		}
		params[key] = value
	}
	p := &opcuaRecordProgram{historical: historical}
	uses := make([]string, len(manifest.Topics))
	for i, t := range manifest.Topics {
		if t != (streamexec.ProgramTopic{CollectionID: t.CollectionID, Access: "write"}) || !t.Valid() || !t.Canonical() || t.CollectionID == "" {
			return nil
		}
		identifier, err := json.Marshal(t.CollectionID)
		if err != nil {
			return nil
		}
		uses[i] = `api.uns.use({"collectionId":` + string(identifier) + `,"access":"write"})`
		p.outputs = append(p.outputs, t.CollectionID)
	}
	var resources []string
	if params["outputs"] != strings.Join(uses, ", ") || json.Unmarshal([]byte(params["resources"]), &resources) != nil || !slices.Equal(resources, src.Resources) {
		return nil
	}
	var err error
	p.depth, err = strconv.Atoi(params["depth"])
	if err != nil || p.depth <= 0 || strconv.Itoa(p.depth) != params["depth"] {
		return nil
	}
	p.routes = opcuaRouteIndexes(params["routes"], len(p.outputs))
	p.folders = opcuaRouteIndexes(params["folderRoutes"], len(p.outputs))
	if p.routes == nil || p.folders == nil || json.Unmarshal([]byte(params["aliases"]), &p.aliases) != nil || p.aliases == nil ||
		json.Unmarshal([]byte(params["ancestors"]), &p.ancestors) != nil || p.ancestors == nil {
		return nil
	}
	for key := range p.aliases {
		if !strings.HasPrefix(key, "[") {
			return nil
		}
	}
	for _, pair := range p.ancestors {
		if len(pair) != 2 || pair[0] == "" || pair[1] == "" {
			return nil
		}
	}
	return p
}

func opcuaRouteIndexes(literal string, count int) map[string]int {
	var entries map[string]json.RawMessage
	if json.Unmarshal([]byte(literal), &entries) != nil || entries == nil {
		return nil
	}
	routes := make(map[string]int, len(entries))
	for key, raw := range entries {
		n, err := strconv.Atoi(string(raw))
		if err != nil || n < 0 || n >= count || !strings.HasPrefix(key, "[") {
			return nil
		}
		routes[key] = n
	}
	return routes
}

func containsSurrogateEscape(raw []byte) bool {
	return bytes.Contains(raw, []byte(`\uD`)) || bytes.Contains(raw, []byte(`\ud`))
}

var opcuaNamespaceIndex = regexp.MustCompile(`^ns=[0-9]+;`)
var opcuaNegativeZero = regexp.MustCompile(`[:,\[]-0[,}\]]`)

// JSON.stringify escapes control characters but leaves HTML and line separators
// unescaped. Delegate the latter cases to JS to preserve their exact route keys.
func opcuaProgramKey(value any) (string, bool) {
	var b bytes.Buffer
	encoder := json.NewEncoder(&b)
	encoder.SetEscapeHTML(false)
	if encoder.Encode(value) != nil || bytes.Contains(b.Bytes(), []byte(`\u2028`)) || bytes.Contains(b.Bytes(), []byte(`\u2029`)) {
		return "", false
	}
	return strings.TrimSuffix(b.String(), "\n"), true
}

// Only normal driver-shaped input is specialized. An unusual field type, an
// ambiguous JSON value or an unbounded payload gets full JS handling and limits.
// A nil output with handled=true represents the collector’s explicit early return.
func (p *opcuaRecordProgram) output(input json.RawMessage) (*streamexec.ProgramOutput, bool) {
	if p == nil || len(input) > streamexec.MaxJSONBytes/16 || containsSurrogateEscape(input) {
		return nil, false
	}
	var point map[string]any
	if json.Unmarshal(input, &point) != nil {
		return nil, false
	}
	id, idOK := point["recordId"].(string)
	node, nodeOK := point["nodeId"].(string)
	uri, uriOK := point["namespaceUri"].(string)
	good, goodOK := point["good"].(bool)
	schema, schemaOK := point["sampleSchema"].(map[string]any)
	sample, sampleOK := point["sample"].(map[string]any)
	if !idOK || id == "" || !nodeOK || !uriOK || !goodOK || !schemaOK || good && !sampleOK {
		return nil, false
	}
	if !good {
		sample = map[string]any{}
	}
	key, ok := opcuaProgramKey([]string{uri, opcuaNamespaceIndex.ReplaceAllString(node, "")})
	if !ok {
		return nil, false
	}
	index, overridden := p.routes[key]
	if p.fixed && p.routed {
		index, ok = p.fixedOutput(uri, node)
		if !ok {
			return nil, true
		}
	}
	if !p.fixed && !overridden {
		folders, ok := point["folderPath"].([]any)
		if !ok || len(folders) == 0 {
			return nil, true // The collector returns without writing.
		}
		path := make([][]string, 0, len(p.ancestors)+len(folders))
		path = append(path, p.ancestors...)
		for _, raw := range folders {
			folder, _ := raw.(map[string]any)
			ns, validNS := folder["namespaceUri"].(string)
			id, validID := folder["id"].(string)
			if !validNS || !validID {
				return nil, false
			}
			path = append(path, []string{ns, opcuaNamespaceIndex.ReplaceAllString(id, "")})
		}
		if len(path) > 1 && path[0][0] == "http://opcfoundation.org/UA/" && path[0][1] == "i=85" {
			path = path[1:]
		}
		group, ok := opcuaProgramKey(path[:min(p.depth, len(path))])
		if !ok {
			return nil, false
		}
		index, ok = p.folders[group]
		if !ok {
			return nil, true
		}
	}
	quality, ok := point["statusCode"].(string)
	if !ok && point["statusCode"] != nil {
		return nil, false
	}
	if quality == "" {
		quality = "Bad"
		if good {
			quality = "Good"
		}
	}
	name := p.aliases[key]
	if p.fixed && p.options != nil {
		name = p.options.ByIdentity[[2]string{uri, opcuaNamespaceIndex.ReplaceAllString(node, "")}].Name
	}
	if name == "" {
		name, ok = point["name"].(string)
		if !ok && point["name"] != nil {
			return nil, false
		}
		if name == "" {
			name = node
		}
	}
	unit := ""
	if value := point["engineeringUnit"]; value != nil {
		engineer, ok := value.(map[string]any)
		if !ok {
			return nil, false
		}
		unit, ok = engineer["symbol"].(string)
		if !ok && engineer["symbol"] != nil {
			return nil, false
		}
	}
	record := map[string]any{"name": name, "nodeId": node, "namespaceUri": uri, "unit": unit, "sampleSchema": schema}
	for _, field := range []string{"dataType", "valueRank"} {
		if v, ok := point[field]; ok {
			record[field] = v
		}
	}
	out := map[string]any{"recordId": id, "mode": "upsert", "record": record, "sample": sample, "quality": quality}
	if p.historical {
		record["current"], record["quality"] = sample, quality
	} else {
		out["unset"] = []string{"current", "quality"}
	}
	if v, ok := point["sampleTime"]; ok {
		out["time"] = v
	}
	raw, err := json.Marshal(out)
	// encoding/json preserves IEEE negative zero. JavaScript serializes it as 0.
	if err != nil || len(raw) > streamexec.MaxJSONBytes || bytes.Contains(raw, []byte("-0")) && opcuaNegativeZero.Match(raw) {
		return nil, false
	}
	return &streamexec.ProgramOutput{CollectionID: p.outputs[index], Data: raw}, true
}
