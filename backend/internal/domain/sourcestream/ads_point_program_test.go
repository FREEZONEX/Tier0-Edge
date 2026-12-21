package sourcestream

import (
	"encoding/json"
	"strings"
	"testing"

	"backend/internal/streamexec"
	"github.com/stretchr/testify/require"
)

func TestADSPointSampleMatchesEditorScript(t *testing.T) {
	const target = "27068444-d79e-49af-a332-6dbbadac0398"
	const tag = `{"tagCode":"speed","name":"转速","resourceRef":"ads:speed","address":"symbol:MAIN.speed","dataType":"integer","unit":"rpm"}`
	render := strings.NewReplacer("{{tags}}", `{"speed":`+tag+`}`, "{{output}}", standardOutput(target), "{{resources}}", `["ads:speed"]`)
	code := render.Replace(strings.TrimSuffix(adsPointTemplate, "\n"))
	def := programV2Definition(code)
	def.ProgramSources = []ProgramSourceBinding{{Alias: "tags", SourceID: "17", ConfigRevision: 3, Resources: []string{"ads:speed"}, Acquisition: map[string]json.RawMessage{"method": json.RawMessage(`"subscribe"`)}}}
	def.Extensions = map[string]json.RawMessage{"pointOutput": json.RawMessage(`{"policy":{"mode":"every"},"tags":[` + tag + `]}`)}
	require.NoError(t, def.indexPointOutput())
	req := streamexec.ProgramRequest{Code: code, SourceAliases: def.sourceAliases(), CheckOnly: true, TimeoutMs: 5000}
	checked, err := streamexec.ExecuteProgram(t.Context(), req, nil)
	require.NoError(t, err)
	p := compileADSPointProgram(def, checked.Manifest)
	require.NotNil(t, p)
	req.ExpectedManifest = &checked.Manifest
	req.CheckOnly = false
	req.EntryID = "collect"
	req.Context = json.RawMessage(`{"resourceRef":"ads:speed","receivedAt":1700000000123}`)
	for _, input := range []string{
		`{"recordId":"speed","value":42,"quality":"good","statusCode":"Good","sampleTime":1700000000123}`,
		`{"recordId":"speed","value":null,"quality":"bad","statusCode":"BadADS(0x711)","sampleTime":1700000000123}`,
		`{"recordId":"speed","value":1,"quality":"good","statusCode":"BadDecodingError","sampleTime":1700000000123}`,
		`{"recordId":"unbound","sampleTime":1700000000123}`,
	} {
		req.Input = json.RawMessage(input)
		result, err := streamexec.ExecuteProgram(t.Context(), req, nil)
		require.NoError(t, err)
		out, handled := p.output("ads:speed", req.Input)
		require.True(t, handled)
		if out == nil {
			require.Empty(t, result.Outputs)
			continue
		}
		require.Len(t, result.Outputs, 1)
		require.Equal(t, result.Outputs[0].CollectionID, out.CollectionID)
		require.JSONEq(t, string(result.Outputs[0].Data), string(out.Data))
	}
	out, handled := p.output("ads:other", json.RawMessage(`{"recordId":"speed"}`))
	require.True(t, handled)
	require.Nil(t, out)
	_, handled = p.output("ads:speed", json.RawMessage(`{"recordId":"speed","value":{},"quality":"good","statusCode":"Good","sampleTime":1000}`))
	require.False(t, handled)
	for _, edit := range []string{code + "\n", strings.Replace(code, "upsert", "replace", 1), strings.Replace(code, "rpm", "Hz", 1), strings.Replace(code, "ads:speed", "ads:other", 1)} {
		def.Script.Code = edit
		require.Nil(t, compileADSPointProgram(def, checked.Manifest))
	}
	def.Script.Code = code
	checked.Manifest.Topics[0].Access = "read"
	require.Nil(t, compileADSPointProgram(def, checked.Manifest))
}

func TestADSWorkflowCreateMatchesScript(t *testing.T) {
	const target = "27068444-d79e-49af-a332-6dbbadac0398"
	code := strings.NewReplacer("{{action}}", `"step-a"`, "{{resources}}", `["ads:p001"]`, "{{output}}", standardOutput(target), "{{source}}", `"17"`).Replace(strings.TrimSuffix(tagCreateTemplate, "\n"))
	def := programV2Definition(code)
	def.ProgramSourceBindings = []ProgramSourceBinding{{SourceID: "17", ConfigRevision: 3, Acquisition: map[string]json.RawMessage{"method": json.RawMessage(`"subscribe"`)}}}
	def.Extensions = map[string]json.RawMessage{"pointOutput": json.RawMessage(`{"policy":{"mode":"every"},"tags":[{"tagCode":"p001","name":"test","resourceRef":"ads:p001","address":"symbol:MAIN.p001","dataType":"integer"}]}`)}
	require.NoError(t, def.indexPointOutput())
	req := streamexec.ProgramRequest{Code: code, CheckOnly: true, TimeoutMs: 5000}
	checked, err := streamexec.ExecuteProgram(t.Context(), req, nil)
	require.NoError(t, err)
	require.Equal(t, target, tagCreateCollection(def, checked.Manifest))
	req.CheckOnly = false
	req.EntryID = "trigger"
	req.ExpectedManifest = &checked.Manifest
	req.Context = json.RawMessage(`{"runId":"abc","resourceRef":"ads:p001","receivedAt":1700000000000}`)
	for _, raw := range []string{`{"recordId":"p001","value":12,"quality":"good"}`, `{"recordId":"p001","value":null,"quality":"bad"}`} {
		req.Input = json.RawMessage(raw)
		result, err := streamexec.ExecuteProgram(t.Context(), req, nil)
		require.NoError(t, err)
		require.Len(t, result.Outputs, 1)
		out, handled := tagCreateOutput(target, "abc", req.Input)
		require.True(t, handled)
		require.Equal(t, result.Outputs[0].CollectionID, out.CollectionID)
		require.JSONEq(t, string(result.Outputs[0].Data), string(out.Data))
	}
	def.Script.Code = code + "\n"
	require.Empty(t, tagCreateCollection(def, checked.Manifest))
	def.Script.Code = code
	checked.Manifest.Topics[0].Access = "read"
	require.Empty(t, tagCreateCollection(def, checked.Manifest))
}
