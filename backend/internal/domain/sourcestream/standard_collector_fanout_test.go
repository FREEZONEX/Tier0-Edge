package sourcestream

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"backend/internal/streamexec"
	"github.com/stretchr/testify/require"
)

// Exercise the same editor code and executor as ingress. Without a JSON path,
// each matching tag can emit 64 fields for one message, even with a scalar data type.
func TestStandardCollectorExpandedTagFanout(t *testing.T) {
	editor := standardEditorDocuments(t, "editor.json.gz")["mqtt"]
	var frozen []standardTag
	tagLiteral, ok := standardLiteral(editor.Script, "\nconst TAGS = ", &frozen)
	require.True(t, ok)
	require.Len(t, frozen, 1)
	payload := map[string]any{}
	for n := 0; n < 80; n++ {
		payload[fmt.Sprintf("field%02d", n)] = n
	}
	input, err := json.Marshal(payload)
	require.NoError(t, err)
	for _, tc := range []struct {
		name                               string
		expanded, selected, limit, outputs int
	}{
		{"dynamic", 1, 0, 16, 64},
		{"selected", 0, 2, 512, 2},
		{"mixed", 1, 1, 15, 65},
		{"single_input_at_executor_limit", 15, 40, 1, 1000},
		{"single_input_exceeds_executor_limit", 15, 41, 1, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var tags []map[string]string
			for i := range tc.expanded + tc.selected {
				row := map[string]string{"tagCode": fmt.Sprintf("T%d", i), "name": "Reading", "resourceRef": frozen[0].ResourceRef, "dataType": "number", "address": "data/#"}
				if i >= tc.expanded {
					row["jsonPath"] = "field00"
				}
				tags = append(tags, row)
			}
			literal, err := json.Marshal(tags)
			require.NoError(t, err)
			def := programV2Definition(strings.Replace(editor.Script, tagLiteral, string(literal), 1))
			def.ProgramSources = editor.Sources
			req := streamexec.ProgramRequest{Code: def.Script.Code, SourceAliases: def.sourceAliases(), CheckOnly: true, TimeoutMs: 5000}
			checked, err := streamexec.ExecuteProgram(t.Context(), req, nil)
			require.NoError(t, err)
			plan := ExecutionPlan{ExecutionRef: ExecutionRef{EntryID: "collect", SourceID: 17, SourceRevision: 3, VersionID: 11, StreamID: 12}, Definition: def, Manifest: &checked.Manifest, Entry: &checked.Manifest.Entries[0]}
			require.Equal(t, tc.limit, StandardCollectorMaxInputs(plan))
			req.CheckOnly, req.EntryID, req.Input = false, "collect", input
			req.Context = json.RawMessage(`{"resourceRef":"mqtt:data/line1","receivedAt":1720000000000}`)
			result, err := streamexec.ExecuteProgram(t.Context(), req, nil)
			if tc.outputs < 0 {
				require.Error(t, err)
				require.Empty(t, result.Outputs)
				return
			}
			require.NoError(t, err)
			require.Len(t, result.Outputs, tc.outputs)
			require.LessOrEqual(t, tc.limit*len(result.Outputs), MaxRawSampleWindowSize)
		})
	}
}
