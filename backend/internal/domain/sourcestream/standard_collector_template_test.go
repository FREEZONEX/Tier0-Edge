package sourcestream

import (
	"compress/gzip"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"backend/internal/streamexec"
	"github.com/stretchr/testify/require"
)

type standardEditorDocument struct {
	Script     string                     `json:"script"`
	Sources    []ProgramSourceBinding     `json:"sources"`
	Extensions map[string]json.RawMessage `json:"extensions"`
}

func standardEditorDocuments(t *testing.T, name string) map[string]standardEditorDocument {
	t.Helper()
	f, err := os.Open("testdata/standard_collectors/" + name)
	require.NoError(t, err)
	defer f.Close()
	rdr, err := gzip.NewReader(f)
	require.NoError(t, err)
	defer rdr.Close()
	var docs map[string]standardEditorDocument
	require.NoError(t, json.NewDecoder(rdr).Decode(&docs))
	return docs
}

func TestStandardCollectorEditorPrograms(t *testing.T) {
	docs := standardEditorDocuments(t, "editor.json.gz")
	require.Len(t, docs, 10)
	polls := standardEditorDocuments(t, "scalar-polls.json.gz")
	require.Len(t, polls, 2)
	for protocol, doc := range polls {
		docs[protocol] = doc
	}
	legacy := standardEditorDocuments(t, "legacy-tag-table.json.gz")
	require.Len(t, legacy, 2)
	for protocol, doc := range legacy {
		docs["legacy-"+protocol] = doc
	}
	for kind, doc := range docs {
		t.Run(kind, func(t *testing.T) {
			def := programV2Definition(doc.Script)
			def.ProgramSources = doc.Sources
			def.Extensions = doc.Extensions
			checked, err := streamexec.ExecuteProgram(t.Context(), streamexec.ProgramRequest{Code: doc.Script, SourceAliases: def.sourceAliases(), CheckOnly: true, TimeoutMs: 5000}, nil)
			require.NoError(t, err)
			p := ExecutionPlan{ExecutionRef: ExecutionRef{EntryID: "collect", SourceID: 17, SourceRevision: 3, VersionID: 11, StreamID: 12}, Manifest: &checked.Manifest, Definition: def, Entry: &checked.Manifest.Entries[0]}
			if kind == "mqtt-record-only" {
				require.False(t, IsStandardCollectorPlan(p))
				return
			}
			require.True(t, IsStandardCollectorPlan(p))
			if kind == "ads" || kind == "ethercat" {
				require.Equal(t, len(doc.Sources[0].Resources), p.ScalarPollSize())
				require.Equal(t, MaxRawSampleWindowSize, StandardCollectorMaxInputs(p))
			}
			if kind == "mqtt-multi" {
				result, err := streamexec.ExecuteProgram(t.Context(), streamexec.ProgramRequest{
					Code: doc.Script, SourceAliases: def.sourceAliases(), ExpectedManifest: &checked.Manifest,
					EntryID: "collect", TimeoutMs: 5000, Context: []byte(`{"resourceRef":"mqtt:data/line/plc","receivedAt":1234}`),
					Input: []byte(`{"pressure":2,"valve":{"open":true}}`),
				}, nil)
				require.NoError(t, err)
				require.Len(t, result.Outputs, 3)
				var recordIDs []string
				for _, output := range result.Outputs {
					var write struct {
						RecordID string
						Sample   map[string]any
					}
					require.NoError(t, json.Unmarshal(output.Data, &write))
					require.NotEmpty(t, write.Sample)
					recordIDs = append(recordIDs, write.RecordID)
				}
				require.Equal(t, []string{"Temp_line_plc_pressure", "Temp_line_plc_valve.open", "Pressure_line_plc"}, recordIDs)
				require.NotEqual(t, result.Outputs[0].CollectionID, result.Outputs[2].CollectionID)
			}
			for _, code := range []string{doc.Script + "\n", strings.Replace(doc.Script, "api.stream.onMessage", "void api.stream.onMessage", 1), strings.Replace(doc.Script, `"upsert"`, `"replace"`, 1)} {
				q := p
				q.Definition.Script.Code = code
				require.False(t, IsStandardCollectorPlan(q))
			}
			q := p
			q.Candidate = true
			require.False(t, IsStandardCollectorPlan(q))
			q = p
			q.SourceRevision++
			require.False(t, IsStandardCollectorPlan(q))
			remote := def
			remote.ProgramSources = append([]ProgramSourceBinding(nil), def.ProgramSources...)
			remote.ProgramSources[0].Target = &ProgramSourceTarget{FleetNodeID: "remote"}
			require.False(t, standardCollectorDefinition(remote, checked.Manifest))
			m := checked.Manifest
			m.Topics = append([]streamexec.ProgramTopic(nil), m.Topics...)
			m.Topics[0].Location = "cloud"
			require.False(t, standardCollectorDefinition(def, m))
			m = checked.Manifest
			m.Entries = append([]streamexec.ProgramEntry(nil), m.Entries...)
			m.Entries[0].Kind = "http-request"
			require.False(t, standardCollectorDefinition(def, m))
			m = checked.Manifest
			m.Sources = append([]streamexec.ProgramSource(nil), m.Sources...)
			m.Sources[0].Resources = []string{"http:unexpected"}
			require.False(t, standardCollectorDefinition(def, m))
			if kind == "mqtt" {
				for _, code := range []string{
					strings.Replace(doc.Script, `"resourceRef": "mqtt:data/#"`, `"resourceRef": "http:evil"`, 1),
					strings.Replace(doc.Script, "const TAGS = [", "const TAGS = (globalThis.changed=true, [", 1),
					strings.Replace(doc.Script, `"tagCode":`, `"unknown": true, "tagCode":`, 1),
				} {
					q := p
					q.Definition.Script.Code = code
					require.False(t, IsStandardCollectorPlan(q))
				}
			}
			if kind == "scalar" {
				q := p
				q.Definition.Script.Code = strings.ReplaceAll(doc.Script, `, sample: {["reading"]: value}, time: point.sampleTime, quality: "Good"`, "")
				require.False(t, IsStandardCollectorPlan(q))
			}
		})
	}
	def, req := folderProgramFixture(t)
	def.ProgramSources[0].ConfigRevision = 1
	require.True(t, standardCollectorDefinition(def, *req.ExpectedManifest))
}
