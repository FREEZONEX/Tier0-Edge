// 验证无人员工作负载的异步任务按真实 Key 隔离，不能共享零用户任务归属。
package unsv2

import (
	"context"
	"encoding/json"
	"testing"

	"backend/internal/contextx"
	"backend/internal/domain/unsmeta"
	"backend/internal/testkit"
	assert "github.com/stretchr/testify/require"
)

func TestWorkloadJobsRemainKeyBound(t *testing.T) {
	nativeEdgeTestProduct(t)
	testkit.NewTestDB(t)
	actor := contextx.Subject{AuthType: "apiKey", APIKeyID: 11, KeyType: "service", APIKeyPermission: "full_access", ResourceKeys: map[string]struct{}{"uns.read": {}, "uns.write": {}}}
	ctx := contextx.WithSubject(context.Background(), actor)
	s := New(unsmeta.New(), func(_ context.Context, subject contextx.Subject) (contextx.Subject, error) { return subject, nil })
	out, err := s.Apply(ctx, Batch{Mode: "async", IdempotencyKey: "workload-job", Items: []Change{{OpID: "create", Action: "meta.create", Kind: "directory", ID: Identity{ID: "queued-directory"}, Data: json.RawMessage(`{"schemaVersion":1,"name":"Queued"}`)}}})
	assert.NoError(t, err)
	assert.NotEmpty(t, out.JobID)
	_, err = s.jobs(ctx, Query{JobIDs: []string{out.JobID}})
	assert.NoError(t, err)
	ownGraph, err := graphQuery(ctx, Query{Kinds: []string{"task"}})
	assert.NoError(t, err)
	assert.Len(t, ownGraph["nodes"], 1)
	assert.Equal(t, out.JobID, ownGraph["nodes"].([]map[string]any)[0]["id"])
	_, err = graphQuery(ctx, Query{Mode: "focus", Kinds: []string{"task"}, Targets: []Target{{Kind: "task", ID: out.JobID}}})
	assert.NoError(t, err)
	actor.APIKeyID++
	other := contextx.WithSubject(ctx, actor)
	_, err = s.jobs(other, Query{JobIDs: []string{out.JobID}})
	assert.Error(t, err, "其他系统 Key 不能读取任务结果")
	graph, err := graphQuery(other, Query{Kinds: []string{"task"}})
	assert.NoError(t, err)
	assert.Empty(t, graph["nodes"], "其他系统 Key 不能从图谱发现任务")
	_, err = graphQuery(other, Query{Mode: "focus", Kinds: []string{"task"}, Targets: []Target{{Kind: "task", ID: out.JobID}}})
	assert.Error(t, err, "其他系统 Key 不能从图谱聚焦任务")
}
