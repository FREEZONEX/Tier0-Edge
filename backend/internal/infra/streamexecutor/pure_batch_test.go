package streamexecutor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"testing"

	"backend/internal/streamexec"
	"github.com/stretchr/testify/require"
)

func TestClientPureBatchRestoresCompactManifests(t *testing.T) {
	code := `module.exports = function(api) {
		const source=api.sources.use('sensors');
		const output=api.uns.use({collectionId:'points',access:'write'});
		api.stream.onMessage({id:'collect',source},async function(ctx) {
			const p=ctx.input;
			if (!p || !p.recordId || !p.sample) return;
			await output.write({recordId:p.recordId,mode:'upsert',record:{name:p.name,unit:p.unit?.symbol||''},sample:p.sample,time:p.time});
		});
	};`
	sources := map[string]streamexec.ProgramSource{"sensors": {ID: "11", Resources: []string{"opcua:temperature"}}}
	compiled, err := streamexec.ExecuteProgram(context.Background(), streamexec.ProgramRequest{Code: code, TimeoutMs: 1000, CheckOnly: true, SourceAliases: sources}, nil)
	require.NoError(t, err)
	request := streamexec.ProgramRequest{Code: code, TimeoutMs: 1000, EntryID: "collect", ExpectedManifest: &compiled.Manifest, WorkerScope: "pure-batch-client", SourceAliases: sources}
	require.Equal(t, streamexec.MaxStatelessProgramBatch, streamexec.PureProgramBatchLimit(request))
	requests := []streamexec.ProgramRequest{
		{Input: json.RawMessage(`{"recordId":"p1","name":"sensor","sample":{"value":1},"time":1}`), Context: json.RawMessage(`{}`)},
		{Input: json.RawMessage(`{"recordId":"p2","name":"sensor","sample":{"value":2},"time":2}`), Context: json.RawMessage(`{}`)},
	}
	results := make([]streamexec.ProgramResult, len(requests))
	for i := range requests {
		requests[i].Code = request.Code
		requests[i].TimeoutMs = request.TimeoutMs
		requests[i].EntryID = request.EntryID
		requests[i].ExpectedManifest = request.ExpectedManifest
		requests[i].WorkerScope = request.WorkerScope
		requests[i].SourceAliases = request.SourceAliases
		results[i], err = streamexec.ExecuteProgram(context.Background(), requests[i], nil)
		require.NoError(t, err)
	}
	manifest, err := json.Marshal(compiled.Manifest)
	require.NoError(t, err)
	sum := sha256.Sum256(manifest)
	digest := hex.EncodeToString(sum[:])
	compact := results[1]
	compact.Manifest = streamexec.ProgramManifest{}
	calls, fullCalls := 0, 0
	rejectCompact := false
	busyResponses := 1
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		var batch streamexec.PureProgramBatch
		require.NoError(t, json.NewDecoder(r.Body).Decode(&batch))
		calls++
		if busyResponses > 0 {
			busyResponses--
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if batch.Template.Code == "" {
			require.Equal(t, streamexec.ProgramProcessScope(request), batch.WorkerScope)
			if rejectCompact {
				w.WriteHeader(http.StatusConflict)
				return
			}
		} else {
			fullCalls++
		}
		require.NoError(t, json.NewEncoder(w).Encode(streamexec.PureProgramBatchResult{
			Results:         []streamexec.ProgramResult{results[0], compact},
			ManifestDigests: []string{"", digest},
		}))
	})
	actual, err := client.ExecutePureProgramBatch(context.Background(), requests)
	require.NoError(t, err)
	require.Len(t, actual, 2)
	require.Equal(t, results[0], actual[0])
	require.Equal(t, results[1], actual[1])
	require.Equal(t, 1, fullCalls)
	require.Equal(t, 2, calls, "executor busy responses must be retried with the same batch")
	actual, err = client.ExecutePureProgramBatch(context.Background(), requests)
	require.NoError(t, err)
	require.Equal(t, results[1], actual[1])
	require.Equal(t, 1, fullCalls, "initialized scopes must use compact requests")
	rejectCompact = true
	actual, err = client.ExecutePureProgramBatch(context.Background(), requests)
	require.NoError(t, err)
	require.Equal(t, results[1], actual[1])
	require.Equal(t, 2, fullCalls, "a scope miss must retry with the full template")
}
