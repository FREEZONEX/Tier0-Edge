package unsv2

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"backend/internal/testkit"

	assert "github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func batchReadFixture(t *testing.T) (*repo.Store, *Service, context.Context) {
	nativeEdgeTestProduct(t)
	store, _ := testkit.NewTestDB(t)
	assert.NoError(t, repo.ConfigureResourceEventPublisher(store.UnsDB(), func(context.Context, string, string, []byte) error { return nil }))
	ctx := graphContext("uns.read", "uns.write")
	m := unsmeta.New()
	_, err := m.Save(ctx, "data", "collection", 0, unsmeta.Document{Name: "Data", RecordSchema: &unsmeta.Schema{Type: "object", Properties: map[string]unsmeta.Schema{"value": {Type: "number"}, "group": {Type: "string"}}}})
	assert.NoError(t, err)
	_, err = m.SaveRecord(ctx, "data", "first", 0, map[string]any{"value": 2, "group": "A"})
	assert.NoError(t, err)
	return store, New(m, func(_ context.Context, actor contextx.Subject) (contextx.Subject, error) { return actor, nil }), ctx
}

func TestRecordQueryBatchMixedResultsAndBudgets(t *testing.T) {
	store, s, ctx := batchReadFixture(t)
	raw := []byte(`{"queries":[{"id":"get","op":"get","collectionId":"data","ids":["missing","first"]},{"id":"count","op":"count","collectionId":"data"},{"id":"distinct","op":"distinct","collectionId":"data","field":"group"},{"id":"bad","op":"update","collectionId":"data"},{"id":"find","op":"find","collectionId":"data"}]}`)
	out, err := s.Execute(ctx, "recordQueryBatch", raw)
	assert.NoError(t, err)
	results := out.(map[string]any)["results"].(map[string]any)
	get := results["get"].(map[string]any)
	assert.Equal(t, true, get["ok"])
	assert.Equal(t, []string{"missing"}, get["data"].(map[string]any)["missing"])
	assert.EqualValues(t, 1, results["count"].(map[string]any)["data"].(map[string]any)["count"])
	assert.Equal(t, false, results["bad"].(map[string]any)["ok"])
	assert.Equal(t, true, results["find"].(map[string]any)["ok"])
	_, err = s.Execute(ctx, "recordQueryBatch", []byte(`{"queries":[{"id":"same","op":"count","collectionId":"data"},{"id":"same","op":"count","collectionId":"data"}]}`))
	assert.Error(t, err)
	// Replication retains a local copy, so a selected collection can join the batch snapshot.
	db := store.UnsDB()
	assert.NoError(t, repo.SaveGlobalStorage(db, repo.GlobalStoragePolicy{ID: "edge", Mode: "both", CenterID: "center", Revision: 1}))
	assert.NoError(t, repo.SaveStorageSyncScope(db, repo.StorageSyncScope{ID: "edge", Mode: "selected", CollectionIDs: []string{"data"}, Revision: 1}))
	policy, err := repo.CollectionStorage(db, "data")
	assert.NoError(t, err)
	assert.Equal(t, "both", policy.Mode)
	out, err = s.Execute(ctx, "recordQueryBatch", []byte(`{"queries":[{"id":"mirrored","op":"count","collectionId":"data"}]}`))
	assert.NoError(t, err)
	item := out.(map[string]any)["results"].(map[string]any)["mirrored"].(map[string]any)
	assert.Equal(t, true, item["ok"])
	assert.EqualValues(t, 1, item["data"].(map[string]any)["count"])
}

func TestRecordQueryBatchKeepsOneSnapshot(t *testing.T) {
	store, s, ctx := batchReadFixture(t)
	sqlDB, err := store.UnsDB().DB()
	assert.NoError(t, err)
	var reads atomic.Int32
	inserted := false
	// Run between the two reads, after get has drained and closed its SQL rows.
	// Calling the whole write domain from an After(row) hook leaves the reader
	// open while waiting on another transaction; it is not a safe interleaving.
	assert.NoError(t, store.UnsDB().Callback().Row().Before("gorm:row").Register("test:concurrent_record", func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), "public.uns_record") && reads.Add(1) == 2 {
			_, err := sqlDB.ExecContext(tx.Statement.Context, `INSERT INTO public.uns_record(collection_id,id,data,revision,created_at,updated_at) VALUES('data','later','{"value":3}',1,1,1)`)
			assert.NoError(t, err)
			inserted = true
		}
	}))
	t.Cleanup(func() { store.UnsDB().Callback().Row().Remove("test:concurrent_record") })
	out, err := s.Execute(ctx, "recordQueryBatch", []byte(`{"queries":[{"id":"first","op":"get","collectionId":"data","ids":["first"]},{"id":"second","op":"count","collectionId":"data"}]}`))
	assert.NoError(t, err)
	assert.True(t, inserted)
	results := out.(map[string]any)["results"].(map[string]any)
	assert.EqualValues(t, 1, results["second"].(map[string]any)["data"].(map[string]any)["count"])
	var count int64
	assert.NoError(t, store.UnsDB().Model(&repo.UnsRecord{}).Where("collection_id='data'").Count(&count).Error)
	assert.EqualValues(t, 2, count)
}

func TestRecordQueryBatchBindsScopedIDs(t *testing.T) {
	store, service, ctx := batchReadFixture(t)
	body := []byte(`{"scope":{"idsFrom":"ids","requireEmpty":"guard","minIds":1,"maxIds":200},"queries":[
		{"id":"ids","op":"find","collectionId":"data","limit":200,"projection":{"_id":1}},
		{"id":"guard","op":"find","collectionId":"data","filter":{"_id":{"$like":"blocked-%"}},"limit":1,"projection":{"_id":1}},
		{"id":"result","op":"aggregate","collectionId":"data","pipeline":[{"$match":{"_id":{"$in":["$batch.recordIds"]}}},{"$project":{"_id":1}}]}
	]}`)
	query := func() map[string]any {
		t.Helper()
		out, err := service.Execute(ctx, "recordQueryBatch", body)
		assert.NoError(t, err)
		return out.(map[string]any)["results"].(map[string]any)["result"].(map[string]any)
	}
	result := query()
	assert.Equal(t, true, result["ok"])
	assert.JSONEq(t, `[{"_id":"first"}]`, string(mustMarshalBatchItems(t, result)))

	// Add a guard Record on a separate connection between the ID and guard
	// queries. The existing batch still sees its first read snapshot.
	sqlDB, err := store.UnsDB().DB()
	assert.NoError(t, err)
	const callback = "test:scoped_batch_snapshot"
	inserted := false
	assert.NoError(t, store.UnsDB().Callback().Row().Before("gorm:row").Register(callback, func(tx *gorm.DB) {
		if inserted || !strings.Contains(tx.Statement.SQL.String(), "public.uns_record") {
			return
		}
		inserted = true
		_, err := sqlDB.ExecContext(tx.Statement.Context, `INSERT INTO public.uns_record(collection_id,id,data,revision,created_at,updated_at) VALUES('data','blocked-stop','{}',1,1,1)`)
		assert.NoError(t, err)
	}))
	t.Cleanup(func() { _ = store.UnsDB().Callback().Row().Remove(callback) })
	result = query()
	assert.True(t, inserted)
	assert.Equal(t, true, result["ok"])
	assert.JSONEq(t, `[{"_id":"first"}]`, string(mustMarshalBatchItems(t, result)))
	blocked := query()
	assert.Equal(t, false, blocked["ok"])
	fault := blocked["error"].(*Fault)
	assert.Equal(t, "CONDITION_FAILED", fault.Code)
	assert.Equal(t, "notStarted", fault.Execution)
	assert.Equal(t, "result", fault.QueryID)
	assert.NoError(t, store.UnsDB().Transaction(func(tx *gorm.DB) error {
		_, err := service.Execute(repo.WithUnsTransaction(ctx, tx), "recordQueryBatch", body)
		assert.ErrorContains(t, err, "own repeatable-read transaction")
		return nil
	}))
}

func mustMarshalBatchItems(t *testing.T, result map[string]any) []byte {
	t.Helper()
	encoded, err := json.Marshal(result["data"].(map[string]any)["items"])
	assert.NoError(t, err)
	return encoded
}

func TestRecordBatchScopeBindsOnlyPositiveMatchSlots(t *testing.T) {
	const match = `{"$match":{"siteId":{"$in":["$batch.recordIds"]}}}`
	for _, test := range []struct {
		pipeline string
		allowed  bool
	}{
		{`[` + match + `,{"$lookup":{"pipeline":[` + match + `]}},{"$unionWith":{"pipeline":[` + match + `]}},{"$branch":[[` + match + `],[` + match + `]]}]`, true},
		{`[{"$match":{"$and":[{"siteId":{"$in":["$batch.recordIds"]}}]}}]`, true},
		{`[{"$match":{"$or":[{"siteId":{"$in":["$batch.recordIds"]}}]}}]`, false},
		{`[{"$match":{"siteId":{"$in":["literal","$batch.recordIds"]}}}]`, false},
		{`[{"$match":{"siteId":{"$nin":["$batch.recordIds"]}}}]`, false},
		{`[` + match + `,{"$project":{"siteId":{"$literal":"$batch.recordIds"}}}]`, false},
	} {
		var pipeline []map[string]json.RawMessage
		assert.NoError(t, Decode([]byte(test.pipeline), &pipeline))
		binding, err := prepareRecordBatchIDs(pipeline)
		if !test.allowed {
			assert.ErrorContains(t, err, "marker")
			continue
		}
		assert.NoError(t, err)
		bound, err := binding.bind([]string{"site-1", "site-2"})
		assert.NoError(t, err)
		encoded, err := json.Marshal(bound)
		assert.NoError(t, err)
		assert.JSONEq(t, strings.ReplaceAll(test.pipeline, `"$batch.recordIds"`, `"site-1","site-2"`), string(encoded))
	}
}

func TestRecordReadCardinality(t *testing.T) {
	_, s, ctx := batchReadFixture(t)
	ids := []string{"first"}
	for i := 1; i <= 200; i++ {
		ids = append(ids, fmt.Sprintf("missing-%d", i))
	}
	body, err := json.Marshal(map[string]any{"collectionId": "data", "ids": ids})
	assert.NoError(t, err)
	out, err := s.Execute(ctx, "recordGet", body)
	assert.NoError(t, err)
	assert.Equal(t, ids[1:], out.(map[string]any)["missing"])
	assert.Len(t, out.(map[string]any)["items"], 1)

	queries := make([]map[string]any, 0, 22)
	for i := 0; i < 21; i++ {
		queries = append(queries, map[string]any{
			"id": fmt.Sprintf("find-%d", i), "op": "find", "collectionId": "data", "limit": 200,
			"filter": map[string]any{"_id": map[string]any{"$in": ids}},
		})
	}
	queries = append(queries, map[string]any{"id": "get", "op": "get", "collectionId": "data", "ids": ids})
	body, err = json.Marshal(map[string]any{"queries": queries})
	assert.NoError(t, err)
	out, err = s.Execute(ctx, "recordQueryBatch", body)
	assert.NoError(t, err)
	results := out.(map[string]any)["results"].(map[string]any)
	assert.Len(t, results, 22)
	for _, query := range queries {
		result := results[query["id"].(string)].(map[string]any)
		assert.Equal(t, true, result["ok"], "%v", result)
		assert.Len(t, result["data"].(map[string]any)["items"], 1)
	}

	_, err = unsmeta.New().SaveRecord(ctx, "data", "without-group", 0, map[string]any{"value": 3})
	assert.NoError(t, err)
	groups := []any{"A"}
	for _, id := range ids[1:] {
		groups = append(groups, id)
	}
	for _, scenario := range []struct {
		operator string
		values   []any
		want     int
	}{
		{"$in", groups, 1},
		{"$nin", groups, 1},
		{"$nin", append(groups, nil), 0},
		{"$in", append(groups, nil), 2},
	} {
		body, err = json.Marshal(map[string]any{
			"collectionId": "data", "filter": map[string]any{"group": map[string]any{scenario.operator: scenario.values}},
		})
		assert.NoError(t, err)
		out, err = s.Execute(ctx, "recordFind", body)
		assert.NoError(t, err)
		assert.Len(t, out.(map[string]any)["items"], scenario.want)
	}
}

func TestRecordQueryBatchPerChildByteLimit(t *testing.T) {
	store, s, ctx := batchReadFixture(t)
	data, _ := json.Marshal(map[string]any{"payload": strings.Repeat("x", 70000)})
	records := []repo.UnsRecord{}
	ids := []string{}
	for i := 0; i < 125; i++ {
		id := fmt.Sprintf("record-%d", i)
		ids = append(ids, id)
		records = append(records, repo.UnsRecord{CollectionID: "data", ID: id, Revision: 1, Data: data})
	}
	assert.NoError(t, store.UnsDB().CreateInBatches(records, 20).Error)
	child := func(id string, ids []string) map[string]any {
		return map[string]any{"id": id, "op": "get", "collectionId": "data", "ids": ids}
	}
	body, _ := json.Marshal(map[string]any{"queries": []any{child("a", ids[:100]), child("b", ids[:100])}})
	out, err := s.Execute(ctx, "recordQueryBatch", body)
	assert.NoError(t, err)
	results := out.(map[string]any)["results"].(map[string]any)
	for _, id := range []string{"a", "b"} {
		result := results[id].(map[string]any)
		assert.Equal(t, true, result["ok"])
		assert.Len(t, result["data"].(map[string]any)["items"], 100)
	}

	body, _ = json.Marshal(map[string]any{"queries": []any{child("a", ids[:100]), child("b", ids)}})
	_, err = s.Execute(ctx, "recordQueryBatch", body)
	var fault *Fault
	assert.ErrorAs(t, err, &fault)
	assert.Equal(t, "RESPONSE_TOO_LARGE", fault.Code)
}

func TestCloudRecordSampleSync(t *testing.T) {
	store, s, ctx := batchReadFixture(t)
	ctx = graphContext("uns.read", "uns.write", "uns.delete")
	call := func(op, body string) map[string]any {
		out, err := s.Execute(ctx, op, []byte(body))
		assert.NoError(t, err)
		return out.(map[string]any)
	}
	first := call("recordUpdateManyAtomic", `{"collectionId":"data","filter":{},"update":{"$inc":{"value":1}},"idempotencyKey":"range"}`)
	assert.EqualValues(t, 1, first["modifiedCount"])
	replay := call("recordUpdateManyAtomic", `{"collectionId":"data","filter":{},"update":{"$inc":{"value":1}},"idempotencyKey":"range"}`)
	assert.Equal(t, true, replay["replayed"])
	receipt, err := s.TransactionStatus(ctx, TransactionStatusInput{IdempotencyKey: "range"})
	assert.NoError(t, err)
	assert.Equal(t, "committed", receipt.Status)
	call("recordUpdateManyAtomic", `{"collectionId":"data","filter":{},"update":{"$inc":{"value":100}},"dryRun":true}`)
	got := call("recordFind", `{"collectionId":"data","filter":{"group":{"$contains":"a"}},"count":{"max":1}}`)
	assert.Len(t, got["items"], 1)
	assert.EqualValues(t, 1, got["total"].(map[string]any)["count"])
	assert.Equal(t, false, got["total"].(map[string]any)["capped"])
	_, err = s.Execute(ctx, "recordUpdateManyAtomic", []byte(`{"collectionId":"data","filter":{},"update":{"$set":{"value":"bad"}}}`))
	assert.Error(t, err)
	row, err := repo.NewUnsMetaRepo(ctx).Record(ctx, "data", "first")
	assert.NoError(t, err)
	assert.JSONEq(t, `{"value":3,"group":"A"}`, string(row.Data))
	_, err = s.Execute(graphContext("uns.read"), "recordUpdateManyAtomic", []byte(`{"collectionId":"data","filter":{},"update":{"$inc":{"value":1}}}`))
	assert.Error(t, err)
	call("recordFind", `{"collectionId":"data","filter":{"group":{"$ilike":"a%"}}}`)
	call("recordAggregatePipeline", `{"collectionId":"data","pipeline":[{"$unionWith":{"collectionId":"data"}}],"count":{}}`)
	// Add a sampled collection through the real metadata writer.
	schema := &unsmeta.Schema{Type: "object", Properties: map[string]unsmeta.Schema{"value": {Type: "number"}}}
	_, err = s.metadata.Save(ctx, "sampled", "collection", 0, unsmeta.Document{Name: "Sampled", RecordSchema: schema, SampleSchema: schema})
	assert.NoError(t, err)
	_, err = s.metadata.SaveRecord(ctx, "sampled", "r", 0, map[string]any{"value": 1})
	assert.NoError(t, err)
	stamp := time.Now().UnixMilli()
	_, err = s.metadata.AppendSamples(ctx, "sampled", []unsmeta.SampleInput{{RecordID: "r", Time: stamp, Data: map[string]any{"value": 1}}, {RecordID: "r", Time: stamp + 1, Data: map[string]any{"value": 2}}})
	assert.NoError(t, err)
	preview := call("sampleDeleteExact", fmt.Sprintf(`{"collectionId":"sampled","samples":[{"recordId":"r","time":%d}],"dryRun":true}`, stamp))
	assert.EqualValues(t, 1, preview["deletedCount"])
	deleted := call("sampleDeleteExact", fmt.Sprintf(`{"collectionId":"sampled","samples":[{"recordId":"r","time":%d}],"idempotencyKey":"exact"}`, stamp))
	assert.EqualValues(t, 1, deleted["deletedCount"])
	replay = call("sampleDeleteExact", fmt.Sprintf(`{"collectionId":"sampled","samples":[{"recordId":"r","time":%d}],"idempotencyKey":"exact"}`, stamp))
	assert.EqualValues(t, 1, replay["deletedCount"])
	var n int64
	assert.NoError(t, store.UnsDB().Model(&repo.UnsSample{}).Where("collection_id='sampled'").Count(&n).Error)
	assert.EqualValues(t, 1, n)
	call("recordDeleteOne", `{"collectionId":"sampled","filter":{"_id":"r"}}`)
	assert.NoError(t, store.UnsDB().Model(&repo.UnsSample{}).Where("collection_id='sampled'").Count(&n).Error)
	assert.Zero(t, n)
	call("recordRestore", `{"collectionId":"sampled","ids":["r"]}`)
	assert.NoError(t, store.UnsDB().Model(&repo.UnsSample{}).Where("collection_id='sampled'").Count(&n).Error)
	assert.Zero(t, n)
}

func TestRecordTransactionCapacitySync(t *testing.T) {
	items := make([]Change, 10001)
	for i := range items {
		items[i] = Change{OpID: fmt.Sprintf("r-%d", i), Action: "record.create", CollectionID: Identity{ID: "data"}, ID: Identity{ID: fmt.Sprintf("r-%d", i)}, Data: json.RawMessage(`{"value":1}`)}
	}
	_, err := newPlan(Batch{Items: items})
	assert.NoError(t, err)
	items[0].Action = "sample.append"
	_, err = newPlan(Batch{Items: items})
	assert.Error(t, err)
}

func TestCloudFaultExecutionSync(t *testing.T) {
	assert.Equal(t, "notStarted", PublicFaultExecution(&Fault{Code: "INVALID_REQUEST"}))
	assert.Equal(t, "rolledBack", PublicFaultExecution(&Fault{Code: "VERSION_CONFLICT", RolledBack: true}))
	assert.Equal(t, "unknown", PublicFaultExecution(&Fault{Code: "INTERNAL_ERROR"}))
	assert.Equal(t, false, PublicFaultRetry(&Fault{Code: "INTERNAL_ERROR", Execution: "unknown"})["safe"])
	assert.Equal(t, "committed", PublicFaultExecution(&Fault{Data: map[string]any{"status": "partiallyCommitted"}}))
	raw, err := json.Marshal(&Fault{Code: "INVALID_REQUEST"})
	assert.NoError(t, err)
	assert.Contains(t, string(raw), `"execution":"notStarted"`)
	assert.Contains(t, string(raw), `"retry"`)
}

func TestAtomicSampleAppendBatchesWritesAndNotifications(t *testing.T) {
	store, s, ctx := batchReadFixture(t)
	db := store.UnsDB()
	schema := &unsmeta.Schema{Type: "object", Properties: map[string]unsmeta.Schema{"value": {Type: "number"}}}
	_, err := s.metadata.Save(ctx, "sampled", "collection", 0, unsmeta.Document{Name: "Sampled", RecordSchema: schema, SampleSchema: schema})
	assert.NoError(t, err)
	_, err = s.metadata.SaveRecord(ctx, "sampled", "parent", 0, map[string]any{"value": 1})
	assert.NoError(t, err)
	_, err = s.metadata.Save(ctx, "sample-topic", "topic", 0, unsmeta.Document{Name: "Sample Topic", CollectionID: "sampled", ViewMode: "records"})
	assert.NoError(t, err)

	var topicQueries, notifications int
	pool, err := db.DB()
	assert.NoError(t, err)
	assert.NoError(t, db.Callback().Query().After("gorm:query").Register("test:sample-topics", func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), "kind='topic' AND deleted_at=0") {
			topicQueries++
		}
	}))
	assert.NoError(t, repo.ConfigureResourceEventPublisher(db, func(_ context.Context, _, _ string, _ []byte) error {
		assert.Zero(t, pool.Stats().InUse, "sample COPY connection must return before publishing")
		notifications++
		return nil
	}))
	appendSamples := func(raw string) (Outcome, error) {
		value, err := s.Execute(ctx, "sampleAppend", []byte(raw))
		if err != nil {
			return Outcome{}, err
		}
		return value.(Outcome), nil
	}

	base := time.Now().UnixMilli()
	body := fmt.Sprintf(`{"collectionId":"sampled","recordId":"parent","dryRun":false,"idempotencyKey":"sample-batch","items":[{"time":%d,"data":{"value":2}},{"time":%d,"data":{"value":1}}]}`, base+1, base)
	out, err := appendSamples(body)
	assert.NoError(t, err)
	assert.Equal(t, "committed", out.Status)
	assert.Len(t, out.Results, 2)
	assert.EqualValues(t, base+1, out.Results[0].Time)
	assert.EqualValues(t, base, out.Results[1].Time)
	assert.Equal(t, "appended", out.Results[1].Status)
	assert.Equal(t, &WriteDelivery{State: "localCompleted", LocalCommitted: true}, out.Results[1].Delivery)
	assert.Equal(t, 1, topicQueries)
	assert.Equal(t, 4, notifications)

	out, err = appendSamples(body)
	assert.NoError(t, err)
	assert.True(t, out.Replayed)
	assert.Equal(t, 4, notifications)

	// Repeated keys keep the first value and publish no extra notifications.
	out, err = appendSamples(fmt.Sprintf(`{"collectionId":"sampled","recordId":"parent","dryRun":false,"items":[{"time":%d,"data":{"value":3}},{"time":%d,"data":{"value":9}}]}`, base+1, base))
	assert.NoError(t, err)
	assert.Equal(t, "unchanged", out.Results[1].Status)
	assert.Equal(t, 4, notifications)

	out, err = appendSamples(fmt.Sprintf(`{"collectionId":"sampled","recordId":"parent","dryRun":true,"items":[{"time":%d,"data":{"value":3}},{"time":%d,"data":{"value":4}}]}`, base+100, base+200))
	assert.NoError(t, err)
	assert.Equal(t, "validated", out.Status)
	assert.Nil(t, out.Results[0].Delivery)
	assert.Equal(t, 4, notifications)
	var count int64
	assert.NoError(t, db.Model(&repo.UnsSample{}).Where("collection_id='sampled'").Count(&count).Error)
	assert.EqualValues(t, 2, count)

	// A matching row from a different request returns unchanged.
	// Only the genuinely new Sample should generate notifications.
	out, err = appendSamples(fmt.Sprintf(`{"collectionId":"sampled","recordId":"parent","dryRun":false,"items":[{"time":%d,"data":{"value":3}},{"time":%d,"data":{"value":1}}]}`, base+2, base))
	assert.NoError(t, err)
	assert.Equal(t, "unchanged", out.Results[1].Status)
	assert.Equal(t, 6, notifications)

	var items []map[string]any
	for i := 0; i < 501; i++ {
		items = append(items, map[string]any{"time": base + 1000 + int64(i), "data": map[string]any{"value": i}})
	}
	raw, err := json.Marshal(map[string]any{"collectionId": "sampled", "recordId": "parent", "dryRun": false, "mode": "async", "items": items})
	assert.NoError(t, err)
	queued, err := appendSamples(string(raw))
	assert.NoError(t, err)
	assert.Equal(t, "accepted", queued.Status)
	assert.NotEmpty(t, queued.JobID)
	actor, _ := contextx.SubjectFrom(ctx)
	s.refresh = func(context.Context, contextx.Subject) (contextx.Subject, error) { return actor, nil }
	topicQueries, notifications = 0, 0
	assert.NoError(t, s.workJob(ctx, queued.JobID))
	var jobRow repo.UnsMeta
	assert.NoError(t, db.Where("kind='task' AND id=?", queued.JobID).Take(&jobRow).Error)
	var job jobData
	assert.NoError(t, json.Unmarshal(jobRow.Data, &job))
	assert.Equal(t, "succeeded", job.Status, "worker error: %v", job.Error)
	assert.NoError(t, db.Model(&repo.UnsSample{}).Where("collection_id='sampled'").Count(&count).Error)
	assert.EqualValues(t, 504, count)
	assert.Equal(t, 1, topicQueries)
	assert.Equal(t, 1002, notifications)

	// A maximal synchronous request can notify the Collection and its Topic
	// for every committed Sample without hitting the ordinary buffer ceiling.
	items = make([]map[string]any, SampleAppendSyncItems)
	firstTime := base - int64(len(items))
	for i := range items {
		items[i] = map[string]any{"time": firstTime + int64(i), "data": map[string]any{"value": i}}
	}
	raw, err = json.Marshal(map[string]any{"collectionId": "sampled", "recordId": "parent", "dryRun": false, "idempotencyKey": "max-sample-batch", "items": items})
	assert.NoError(t, err)
	topicQueries, notifications = 0, 0
	out, err = appendSamples(string(raw))
	assert.NoError(t, err)
	assert.Equal(t, "committed", out.Status)
	assert.Len(t, out.Results, SampleAppendSyncItems)
	assert.Equal(t, 1, topicQueries)
	assert.Equal(t, 2*SampleAppendSyncItems, notifications)

	out, err = appendSamples(string(raw))
	assert.NoError(t, err)
	assert.True(t, out.Replayed)
	assert.Equal(t, 2*SampleAppendSyncItems, notifications)
}

func TestPartialSampleBlocksPreserveResultsAndReceipts(t *testing.T) {
	store, s, ctx := batchReadFixture(t)
	actor, _ := contextx.SubjectFrom(ctx)
	s.refresh = func(context.Context, contextx.Subject) (contextx.Subject, error) { return actor, nil }
	db := store.UnsDB()
	schema := &unsmeta.Schema{Type: "object", Required: []string{"value"}, Properties: map[string]unsmeta.Schema{"value": {Type: "number"}}}
	_, err := s.metadata.Save(ctx, "partial-sampled", "collection", 0,
		unsmeta.Document{Name: "Partial Samples", RecordSchema: schema, SampleSchema: schema})
	assert.NoError(t, err)
	_, err = s.metadata.SaveRecord(ctx, "partial-sampled", "parent", 0, map[string]any{"value": 1})
	assert.NoError(t, err)

	var topicQueries, notifications int
	assert.NoError(t, db.Callback().Query().After("gorm:query").Register("test:partial-sample-topics", func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), "kind='topic' AND deleted_at=0") {
			topicQueries++
		}
	}))
	assert.NoError(t, repo.ConfigureResourceEventPublisher(db, func(context.Context, string, string, []byte) error {
		notifications++
		return nil
	}))
	now := time.Now().UnixMilli()
	items := make([]map[string]any, SyncItems)
	for i := range items {
		items[i] = map[string]any{"time": now + int64(i), "data": map[string]any{"value": i}}
	}
	items[1]["time"] = now // A duplicate in the same block keeps the first value.
	request := func(key string, samples []map[string]any) []byte {
		raw, err := json.Marshal(map[string]any{"collectionId": "partial-sampled", "recordId": "parent", "mode": "sync",
			"dryRun": false, "allowPartial": true, "items": samples, "idempotencyKey": key})
		assert.NoError(t, err)
		return raw
	}
	run := func(raw []byte) Outcome {
		result, err := s.Execute(ctx, "sampleAppend", raw)
		assert.NoError(t, err)
		return result.(Outcome)
	}

	raw := request("partial-healthy", items)
	out := run(raw)
	assert.NotEmpty(t, out.Results, "partial outcome: %+v", out)
	firstResult, _ := json.Marshal(out.Results[0])
	assert.Equal(t, "committed", out.Status, "first result: %s", firstResult)
	assert.Equal(t, SyncItems, out.Summary.Succeeded)
	assert.NotEmpty(t, out.JobID)
	assert.Equal(t, 1, topicQueries, "healthy items should share one collection notification lookup")
	assert.Equal(t, SyncItems-1, notifications)
	var stored repo.UnsSample
	assert.NoError(t, db.Where("collection_id=? AND record_id=? AND time=?", "partial-sampled", "parent", time.UnixMilli(now)).Take(&stored).Error)
	assert.JSONEq(t, `{"value":0}`, string(stored.Data))

	// The same child receipts can also prove a completed block if its commit
	// acknowledgement was lost before the worker was able to record the outcome.
	var fields map[string]json.RawMessage
	assert.NoError(t, json.Unmarshal(raw, &fields))
	partial := partialRequest{Operation: "sampleAppend", Fields: fields}
	identity, err := requestIdentity(ctx, "partial-healthy")
	assert.NoError(t, err)
	block := make(partialSampleBatch, len(items))
	for i, item := range partial.items() {
		child, digest := partialItemReceipt(partial.Operation, identity, "partial-sampled", "parent", item, i)
		block[i] = partialSampleReceipt{id: "api-receipt-" + child, digest: digest}
	}
	recovered, found := block.recoverCommitted(ctx)
	assert.True(t, found)
	assert.Equal(t, out.Results, recovered.Results)
	replayed := run(raw)
	assert.True(t, replayed.Replayed)
	assert.Equal(t, out.JobID, replayed.JobID)
	assert.Equal(t, SyncItems-1, notifications)

	now += 1000
	mixed := request("partial-mixed", []map[string]any{
		{"time": now, "data": map[string]any{"value": 1}},
		{"time": now + 1, "quality": "Bad", "data": map[string]any{}},
		{"time": now + 2, "data": map[string]any{"value": 3}},
	})
	out = run(mixed)
	assert.Equal(t, "partiallyCommitted", out.Status)
	assert.Equal(t, 2, out.Summary.Succeeded)
	assert.Equal(t, 1, out.Summary.Failed)
	assert.Equal(t, "SCHEMA_MISMATCH", out.Results[1].Error.Code)
	assert.Equal(t, "item-1", out.Results[1].OpID)
	assert.Equal(t, "committed", out.Results[2].Status)
	assert.Equal(t, SyncItems+1, notifications)
	var count int64
	assert.NoError(t, db.Model(&repo.UnsSample{}).Where("collection_id=?", "partial-sampled").Count(&count).Error)
	assert.EqualValues(t, SyncItems+1, count)
}
