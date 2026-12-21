package sourcestream

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"backend/internal/streamexec"
	"github.com/stretchr/testify/require"
)

func folderProgramFixture(t *testing.T) (StreamDefinition, streamexec.ProgramRequest) {
	t.Helper()
	ref := "opcua:ns=2;s=Plant"
	source := ProgramSourceBinding{Alias: "points", SourceID: "8101", Resources: []string{ref}, Acquisition: map[string]json.RawMessage{
		"pointSchema": json.RawMessage("true"), "discovery": json.RawMessage(`{"root":"ns=2;s=Plant"}`)}}
	asJSON := func(v any) string { b, err := json.Marshal(v); require.NoError(t, err); return string(b) }
	key := `["urn:plant","s=Pressure"]`
	escapedKey := `["urn:\"雪&<>","s=x\\path"]`
	group := `[["urn:plant","s=Plant"],["urn:plant","s=Line1"]]`
	replacements := strings.NewReplacer(
		"{{outputs}}", `api.uns.use({"collectionId":"line","access":"write"}), api.uns.use({"collectionId":"overrides","access":"write"})`,
		"{{routes}}", asJSON(map[string]int{key: 1, escapedKey: 1}),
		"{{folderRoutes}}", asJSON(map[string]int{group: 0}),
		"{{aliases}}", asJSON(map[string]string{key: "Line <Pressure>"}),
		"{{resources}}", asJSON([]string{ref}),
		"{{ancestors}}", `[["http://opcfoundation.org/UA/","i=85"]]`, "{{depth}}", "2")
	code := replacements.Replace(strings.TrimSuffix(opcuaFolderTemplate, "\n"))
	def := programV2Definition(code)
	def.ProgramSources = []ProgramSourceBinding{source}
	request := streamexec.ProgramRequest{Code: code, SourceAliases: def.sourceAliases(), TimeoutMs: 1000, CheckOnly: true}
	checked, err := streamexec.ExecuteProgram(t.Context(), request, nil)
	require.NoError(t, err)
	request.CheckOnly = false
	request.ExpectedManifest = &checked.Manifest
	request.Context = json.RawMessage(`{}`)
	request.EntryID = "collect"
	return def, request
}

func TestOPCUAFolderProgramMatchesFrozenJS(t *testing.T) {
	def, req := folderProgramFixture(t)
	compiled := compileOPCUAFolderProgram(def, *req.ExpectedManifest)
	require.NotNil(t, compiled)
	newPoint := func() map[string]any {
		return map[string]any{
			"recordId": "stable", "namespaceUri": "urn:plant", "nodeId": "ns=12;s=New", "name": "圧力🌡", "good": true,
			"sampleSchema": map[string]any{"type": "object"}, "sample": map[string]any{"value": json.Number("9007199254740993"), "empty": "", "flag": false},
			"folderPath":      []any{map[string]any{"id": "ns=9;s=Plant", "namespaceUri": "urn:plant"}, map[string]any{"id": "ns=9;s=Line1", "namespaceUri": "urn:plant"}},
			"engineeringUnit": map[string]any{"symbol": "bar"}, "dataType": "ns=0;i=11", "valueRank": -1, "sampleTime": 1700000000000,
		}
	}
	testCases := []struct {
		name   string
		edit   func(map[string]any)
		native bool
		writes int
	}{
		{"discovered", func(map[string]any) {}, true, 1},
		{"escaped stable identity", func(m map[string]any) {
			m["namespaceUri"] = `urn:"雪&<>`
			m["nodeId"] = `ns=8;s=x\path`
			delete(m, "folderPath")
		}, true, 1},
		{"negative zero", func(m map[string]any) { m["sample"] = map[string]any{"value": json.Number("-0")} }, false, 1},
		{"normal numeric exponents", func(m map[string]any) { m["sample"] = map[string]any{"first": 1e-7, "second": 1e20, "third": 1e30} }, true, 1},
		{"bad quality", func(m map[string]any) {
			m["good"] = false
			m["statusCode"] = "BadCommunicationError"
			delete(m, "sample")
			delete(m, "sampleTime")
		}, true, 1},
		{"override without folders", func(m map[string]any) {
			m["nodeId"] = "ns=4;s=Pressure"
			delete(m, "folderPath")
			delete(m, "valueRank")
			m["dataType"] = nil
		}, true, 1},
		{"unmapped", func(m map[string]any) {
			m["folderPath"] = []any{map[string]any{"id": "s=Line2", "namespaceUri": "urn:plant"}}
		}, true, 0},
		{"unknown namespace", func(m map[string]any) { m["folderPath"].([]any)[0].(map[string]any)["namespaceUri"] = "urn:other" }, true, 0},
		{"missing sample", func(m map[string]any) { delete(m, "sample") }, false, 0},
		{"nonboolean truth", func(m map[string]any) { m["good"] = 1 }, false, 1},
		{"truthy nonscalar unit", func(m map[string]any) { m["engineeringUnit"] = map[string]any{"symbol": 42} }, false, 1},
		{"escaped separator", func(m map[string]any) { m["nodeId"] = "s=T\u2028" }, false, 1},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			point := newPoint()
			tc.edit(point)
			request := req
			request.Input, _ = json.Marshal(point)
			js, err := streamexec.ExecuteProgram(t.Context(), request, nil)
			require.NoError(t, err)
			require.Len(t, js.Outputs, tc.writes)
			output, ok := compiled.output(request.Input)
			require.Equal(t, tc.native, ok)
			if !ok || tc.writes == 0 {
				require.Nil(t, output)
			} else {
				require.NotNil(t, output)
				require.Equal(t, js.Outputs[0].CollectionID, output.CollectionID)
				decode := func(raw json.RawMessage) any {
					decoder := json.NewDecoder(bytes.NewReader(raw))
					decoder.UseNumber()
					var value any
					require.NoError(t, decoder.Decode(&value))
					return value
				}
				require.Equal(t, decode(js.Outputs[0].Data), decode(output.Data))
			}
		})
	}
}

// 新发布脚本只清理标准镜像字段，既有冻结源码仍保留原输出。
func TestOPCUAFolderHistoricalAndStaticOutputs(t *testing.T) {
	def, request := folderProgramFixture(t)
	point := json.RawMessage(`{"recordId":"p","namespaceUri":"urn:plant","nodeId":"ns=1;s=Pressure","good":true,"sample":{"value":0},"sampleSchema":{"type":"object"},"sampleTime":42}`)
	for _, historical := range []bool{false, true} {
		code := def.Script.Code
		if historical {
			code = strings.Replace(code, "sampleSchema: point.sampleSchema};", "current: sample, quality, sampleSchema: point.sampleSchema};", 1)
			code = strings.Replace(code, `unset: ["current","quality"], `, "", 1)
		}
		def.Script.Code, request.Code, request.Input = code, code, point
		program := compileOPCUAFolderProgram(def, *request.ExpectedManifest)
		require.NotNil(t, program)
		output, handled := program.output(point)
		require.True(t, handled)
		require.NotNil(t, output)
		executed, err := streamexec.ExecuteProgram(t.Context(), request, nil)
		require.NoError(t, err)
		require.Len(t, executed.Outputs, 1)
		require.JSONEq(t, string(executed.Outputs[0].Data), string(output.Data))
		var write struct {
			Record map[string]any
			Unset  []string
		}
		require.NoError(t, json.Unmarshal(output.Data, &write))
		if historical {
			require.Contains(t, write.Record, "current")
			require.Contains(t, write.Record, "quality")
			require.Empty(t, write.Unset)
		} else {
			require.NotContains(t, write.Record, "current")
			require.NotContains(t, write.Record, "quality")
			require.Equal(t, []string{"current", "quality"}, write.Unset)
		}
	}
}

func TestOPCUAFolderProgramRejectsModifiedCodeAndFrozenDeclarations(t *testing.T) {
	def, request := folderProgramFixture(t)
	m := *request.ExpectedManifest
	for _, change := range [][2]string{
		{`const point = context.input;`, `const point = await source.read();`},
		{`const aliases = {`, `const aliases = sideEffect() || {`},
		{`"access":"write"`, `"access":"read-write"`},
		{`].concat(point.folderPath`, `].map(sideEffect).concat(point.folderPath`},
		{`"opcua:ns=2;s=Plant"`, `"opcua:ns=2;s=Other"`},
		{`path.slice(0, 2)`, `path.slice(0, depth())`},
		{`const routes = {`, `const routes = {"__proto__":1,`},
		{`unset: ["current","quality"], `, `unset: ["unit"], `},
		{`unset: ["current","quality"], `, ``},
	} {
		altered := def
		altered.Script.Code = strings.Replace(def.Script.Code, change[0], change[1], 1)
		require.NotEqual(t, def.Script.Code, altered.Script.Code)
		require.Nil(t, compileOPCUAFolderProgram(altered, m))
	}
	m.Sources = []streamexec.ProgramSource{{ID: "9000", Resources: []string{"opcua:ns=2;s=Plant"}}}
	require.Nil(t, compileOPCUAFolderProgram(def, m))
}
