package sourcestream

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"backend/internal/domain/unsmeta"
	"backend/internal/streamexec"
	"github.com/stretchr/testify/require"
)

func TestCollectorRequestWorkerScopeKeepsPartitionAffinity(t *testing.T) {
	const scope = "owner:1:2:entry:sample:"
	require.Equal(t, scope+"partition:3", collectorRequestWorkerScope(WithPartitionedCollectorLane(context.Background(), 3), scope, true, 0))
	require.Equal(t, scope+"partition:7", collectorRequestWorkerScope(WithPartitionedCollectorLane(context.Background(), 7), scope, true, 0))
	require.Equal(t, scope+"1", collectorRequestWorkerScope(context.Background(), scope, false, 0))
	require.Equal(t, scope+"2", collectorRequestWorkerScope(context.Background(), scope, false, 1))
}

func TestCollectorPointIdentityRawJSONMatchesExistingValidation(t *testing.T) {
	id := strings.Repeat("ab", 32)
	for name, data := range map[string]any{
		"valid":                        json.RawMessage(`{"recordId":"` + id + `","value":9007199254740993}`),
		"invalid":                      json.RawMessage(`{"recordId":"` + id + `",`),
		"wrong type":                   json.RawMessage(`{"recordId":42}`),
		"uppercase":                    json.RawMessage(`{"recordId":"` + strings.ToUpper(id) + `"}`),
		"whitespace over limit":        json.RawMessage(`{"recordId":"` + id + `"}` + strings.Repeat(" ", streamexec.MaxJSONBytes)),
		"escaped expansion over limit": json.RawMessage(`{"recordId":"` + id + `","data":"` + strings.Repeat("<", streamexec.MaxJSONBytes/5) + `"}`),
		"map":                          map[string]any{"recordId": id},
		"invalid map":                  map[string]any{"recordId": id, "value": make(chan int)},
	} {
		t.Run(name, func(t *testing.T) {
			encoded, err := json.Marshal(data)
			var decoded struct {
				RecordID string `json:"recordId"`
			}
			valid := err == nil && len(encoded) > 0 && len(encoded) <= streamexec.MaxJSONBytes && json.Unmarshal(encoded, &decoded) == nil && decoded.RecordID == id
			got, ok := CollectorPointIdentity(RawInput{SourceID: 1, Input: SourceInput{ResourceRef: "opcua:point", Data: data}})
			require.Equal(t, valid, ok)
			if valid {
				require.Equal(t, id, got)
			}
		})
	}
}

func TestPartitionedCollectorRejectsUnprovenPlanBeforeCommit(t *testing.T) {
	fixture := newDeferredMQTTFixture(t)
	batchID, raws := standardCollectorRaws(t, fixture, 1)
	err := fixture.service.ProcessStandardCollectorBatch(WithPartitionedCollector(fixture.ctx), batchID, raws, fixture.sink)
	require.ErrorIs(t, err, ErrBatchUnsupported)
	require.Zero(t, sourceEventCount(t, fixture, "public.uns_sample"))
	require.Zero(t, sourceEventCount(t, fixture, "public.uns_stream_batch_receipt"))
	require.Zero(t, fixture.runtime.calls.Load())
}

func TestCollectorPartitionRejectsMismatchedRuntimeWrites(t *testing.T) {
	id := strings.Repeat("ab", 32)
	raws := []RawInput{{SourceID: 1, Input: SourceInput{ResourceRef: "opcua:point", Data: map[string]any{"recordId": id}}}}
	commits := []unsmeta.SourceSampleCommit{{Batch: unsmeta.ProgramCommit{Writes: []unsmeta.ProgramWrite{{Value: unsmeta.IngestValue{RecordID: id, Sample: map[string]any{"value": 1}}}}}}}
	require.True(t, collectorPartitionWritesMatch(raws, commits))
	commits[0].Batch.Writes[0].Value.RecordID = strings.Repeat("cd", 32)
	require.False(t, collectorPartitionWritesMatch(raws, commits))
	commits[0].Batch.Writes[0].Value.RecordID = id
	commits[0].Batch.Writes[0].Value.Sample = nil
	require.False(t, collectorPartitionWritesMatch(raws, commits))
	commits[0].Batch.Writes = nil
	require.True(t, collectorPartitionWritesMatch(raws, commits), "a filtered point has no conflicting writes")
	require.False(t, collectorPartitionWritesMatch(raws, nil))
}

func TestCollectorPartitionRequiresPointIdentityAndPointKeyedWrites(t *testing.T) {
	fixture := newDeferredMQTTFixture(t)
	plans, err := fixture.service.Plans(fixture.ctx)
	require.NoError(t, err)
	require.Len(t, plans, 1)
	plan := plans[0]
	require.False(t, CanPartitionCollectorPlan(plan), "a fixed record cannot be split by point")
	plan.Definition.ProgramSources = append([]ProgramSourceBinding(nil), plan.Definition.ProgramSources...)
	plan.Definition.ProgramSources[0].Acquisition = map[string]json.RawMessage{"pointIdentity": json.RawMessage(`true`)}
	require.False(t, CanPartitionCollectorPlan(plan), "point identity alone cannot make fixed writes safe")
	plan.Definition.Script.Code = strings.Replace(plan.Definition.Script.Code, "recordId:'point'", "recordId:p.recordId", 1)
	require.True(t, CanPartitionCollectorPlan(plan))
	wrong := plan
	wrong.Definition.ProgramSources = append([]ProgramSourceBinding(nil), plan.Definition.ProgramSources...)
	wrong.Definition.ProgramSources[0].Acquisition = map[string]json.RawMessage{"pointIdentity": json.RawMessage(`false`)}
	require.False(t, CanPartitionCollectorPlan(wrong))
	wrong = plan
	wrong.Definition.Script.Code = strings.Replace(wrong.Definition.Script.Code, "await mqtt.publish(", "const receipt=await mqtt.publish(", 1)
	require.False(t, CanPartitionCollectorPlan(wrong))
	wrong = plan
	wrong.Candidate = true
	require.False(t, CanPartitionCollectorPlan(wrong))
}
