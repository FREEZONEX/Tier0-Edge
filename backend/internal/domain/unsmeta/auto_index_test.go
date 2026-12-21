package unsmeta

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestRecordTTLExpiresOnlyEligibleRecords(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	service := New()
	id := uuid.NewString()
	schema := autoIndexTestSchema()
	spec := IndexSpec{Path: "createdAt", ExpireAfterSeconds: TTLMinSeconds}
	doc := Document{SchemaVersion: 1, Name: "Record TTL", RecordSchema: schema, Indexes: []IndexSpec{spec}}
	_, err := service.Save(ctx, id, "collection", 0, doc)
	require.NoError(t, err)
	require.Equal(t, IndexManagedByApp, IndexManagedBy(spec))
	longer := spec
	longer.ExpireAfterSeconds++
	require.Equal(t, indexSpecKey(spec), indexSpecKey(longer))
	require.Equal(t, IndexDefinitionKey(spec), IndexDefinitionKey(IndexSpec{Path: "createdAt"}))
	require.Eventually(t, func() bool {
		require.NoError(t, ReconcileQueryIndex(ctx))
		states, err := QueryIndexStates(ctx, id, doc)
		require.NoError(t, err)
		for _, state := range states {
			if state.Status == "ready" {
				return true
			}
		}
		return false
	}, 8*time.Second, 50*time.Millisecond)

	now := time.Now()
	old := now.Add(-time.Duration(TTLMinSeconds+60) * time.Second).UnixMilli()
	for name, ts := range map[string]int64{"expired": old, "recent": now.UnixMilli(), "leased": old} {
		_, err := service.SaveRecord(ctx, id, name, 0, map[string]any{"createdAt": ts})
		require.NoError(t, err)
	}
	require.NoError(t, store.UnsDB().Exec("UPDATE public.uns_record SET lock_expires_at=? WHERE collection_id=? AND id='leased'",
		now.Add(time.Minute), id).Error)
	require.NoError(t, store.UnsDB().Create(&repo.UnsSample{CollectionID: id, RecordID: "expired", Time: now, ReceivedAt: now, Data: json.RawMessage(`{}`)}).Error)
	require.NoError(t, expireRecordTTLBatch(ctx, id))
	var rows []repo.UnsRecord
	require.NoError(t, store.UnsDB().Unscoped().Where("collection_id=?", id).Order("id").Find(&rows).Error)
	require.Len(t, rows, 2)
	require.Equal(t, []string{"leased", "recent"}, []string{rows[0].ID, rows[1].ID})
	var samples int64
	require.NoError(t, store.UnsDB().Model(&repo.UnsSample{}).Where("collection_id=? AND record_id='expired'", id).Count(&samples).Error)
	require.Zero(t, samples)
	require.NoError(t, expireRecordTTLBatch(ctx, id))
}

func autoIndexTestSchema() *Schema {
	return &Schema{Type: "object", Properties: map[string]Schema{
		"status":    {Type: "string"},
		"createdAt": {Type: "integer"},
		"done":      {Type: "boolean"},
		"note":      {Type: "string"},
	}}
}

// 声明任务的 JSON 不能因为新增的 form 字段变化，否则存量索引会换 ID 重建。
func TestDeclaredQueryIndexIdentityUnchanged(t *testing.T) {
	doc := Document{RecordSchema: autoIndexTestSchema(), Indexes: []IndexSpec{{Paths: []string{"status", "createdAt"}}}}
	index := queryIndexes(doc)[0]
	raw, err := json.Marshal(index)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "form")
	require.Equal(t, `{"spec":{"paths":["status","createdAt"]},"name":"`+index.Name+`","kind":"records","type":"btree","fields":[{"field":"status","direction":"asc"},{"field":"createdAt","direction":"asc"}]}`, string(raw))
	id := queryIndexID("orders", index, doc.RecordSchema)
	require.True(t, strings.HasPrefix(id, "query-index-"))
	require.False(t, IsAutoQueryIndexID(id))
	require.Equal(t, []string{"qi_" + strings.TrimPrefix(id, "query-index-") + "_j", "qi_" + strings.TrimPrefix(id, "query-index-") + "_v"}, queryIndexNames(id, index))
	task := queryIndexTask{Type: "queryIndexTask", CollectionID: "orders", Index: index, Schema: doc.RecordSchema, Status: "pending"}
	raw, err = json.Marshal(task)
	require.NoError(t, err)
	for _, field := range []string{"origin", "takenOverAt", "pinned", "reason", "readyAt", "p95AfterMs", "replaces"} {
		require.NotContains(t, string(raw), `"`+field+`"`)
	}
}

// 自动索引只建一个物理索引，过滤列用 COALESCE 的 JSONB 写法，排序列用标量写法。
func TestAutoQueryIndexPerColumnForms(t *testing.T) {
	schema := autoIndexTestSchema()
	index := QueryIndex{Kind: "records", Type: "btree", Fields: []QueryIndexField{
		{Field: "status", Direction: "asc", Form: IndexFormJSON},
		{Field: "createdAt", Direction: "desc", Form: IndexFormScalar},
		{Field: "done", Direction: "asc", Form: IndexFormScalar},
	}}
	id := autoQueryIndexID("orders", index, schema)
	require.True(t, IsAutoQueryIndexID(id))
	require.Equal(t, []string{AutoIndexNamePrefix + strings.TrimPrefix(id, "auto-index-")}, queryIndexNames(id, index))
	require.Equal(t, strings.TrimPrefix(queryIndexID("orders", index, schema), "query-index-"), strings.TrimPrefix(id, "auto-index-"))
	task := queryIndexTask{Type: "queryIndexTask", CollectionID: "orders", Index: index, Schema: schema, Origin: IndexOriginAuto}
	for _, scalar := range []bool{false, true} {
		terms, err := queryIndexExpressions(task, scalar)
		require.NoError(t, err)
		require.Equal(t, []string{
			"(COALESCE(jsonb_extract_path(data,'status'),'null'::jsonb)) ASC NULLS LAST",
			"(((jsonb_extract_path(data,'createdAt') #>> '{}'))::numeric) DESC NULLS LAST",
			"(((jsonb_extract_path(data,'done') #>> '{}'))::boolean) ASC NULLS LAST",
		}, terms)
	}
	task.Index.Fields[0].Form = "text"
	_, err := queryIndexExpressions(task, false)
	require.ErrorIs(t, err, ErrSchema)
}

// 平台管理的声明对外恒为 ready；唯一、Sample 保留真实状态。
func TestIndexStatesManagedBy(t *testing.T) {
	doc := Document{RecordSchema: autoIndexTestSchema(), Indexes: []IndexSpec{
		{Path: "status"},
		{Path: "note", Unique: true},
		{Path: "note", Target: "samples"},
	}}
	states := []QueryIndexState{}
	for _, spec := range doc.Indexes {
		states = append(states, QueryIndexState{Name: indexSpecKey(spec), Spec: spec, Status: "building"})
	}
	states = append(states, QueryIndexState{Name: "retired", Spec: IndexSpec{Path: "done"}, Status: "failed", ErrorCode: "INDEX_BUILD_FAILED"})
	out := IndexStates(states, doc)
	require.Len(t, out, 4)
	require.Equal(t, IndexState{Name: states[0].Name, Spec: doc.Indexes[0], State: "ready", ManagedBy: IndexManagedByPlatform}, out[0])
	for _, item := range out[1:3] {
		require.Equal(t, "building", item.State)
		require.Equal(t, IndexManagedByApp, item.ManagedBy)
	}
	require.Equal(t, "failed", out[3].State)
	require.Equal(t, IndexManagedByPlatform, out[3].ManagedBy)
	raw, err := json.Marshal(out[1])
	require.NoError(t, err)
	// managedBy 与 spec 并列，不能出现在 spec 里（老 SDK 严格比对 spec 的键）
	require.JSONEq(t, `{"name":"`+out[1].Name+`","spec":{"path":"note","unique":true},"state":"building","managedBy":"app"}`, string(raw))
}

func TestAutoIndexSpecKeyNormalizes(t *testing.T) {
	a := AutoIndexSpecKey([]QueryIndexField{{Field: "status"}, {Field: "createdAt", Direction: "DESC", Form: IndexFormScalar}})
	b := AutoIndexSpecKey([]QueryIndexField{{Field: "status", Direction: "asc", Form: IndexFormJSON}, {Field: "createdAt", Direction: "desc", Form: IndexFormScalar}})
	require.Equal(t, a, b)
	require.NotEqual(t, a, AutoIndexSpecKey([]QueryIndexField{{Field: "status"}, {Field: "createdAt", Direction: "asc", Form: IndexFormScalar}}))
	require.Len(t, a, 32)
}
