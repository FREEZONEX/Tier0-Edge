package unsv2

import (
	"backend/internal/repo"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	assert "github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"sync/atomic"
	"testing"
)

// A real commit whose acknowledgement is lost: neither a rollback fixture nor
// an error before SQL execution can exercise the unknown-outcome boundary.
type bulkCommitPool struct {
	*sql.DB
	commits atomic.Int32
	failAt  int32
}

func (p *bulkCommitPool) BeginTx(ctx context.Context, options *sql.TxOptions) (gorm.ConnPool, error) {
	tx, err := p.DB.BeginTx(ctx, options)
	if err != nil {
		return nil, err
	}
	return &bulkCommitTx{Tx: tx, pool: p}, nil
}

type bulkCommitTx struct {
	*sql.Tx
	pool *bulkCommitPool
}

func (t *bulkCommitTx) Commit() error {
	if err := t.Tx.Commit(); err != nil {
		return err
	}
	if t.pool.commits.Add(1) == t.pool.failAt {
		return errors.New("test lost commit acknowledgement")
	}
	return nil
}
func loseBulkCommit(t *testing.T, ctx context.Context, store *repo.Store, after int32) context.Context {
	t.Helper()
	sqlDB, err := store.UnsDB().DB()
	assert.NoError(t, err)
	db := store.UnsDB().Session(&gorm.Session{NewDB: true})
	config := *db.Config
	db.Config = &config
	pool := &bulkCommitPool{DB: sqlDB, failAt: after}
	db.Config.ConnPool = pool
	db.Statement = &gorm.Statement{DB: db, ConnPool: pool, Context: ctx}
	return repo.WithUnsTransaction(ctx, db)
}

func TestRecordBulkProgressSurvivesUnknownCommit(t *testing.T) {
	store, s, ctx := batchReadFixture(t)
	ctx = loseBulkCommit(t, ctx, store, 3) // root intent, first item, second item acknowledgement
	raw := []byte(`{"collectionId":"data","atomic":false,"ordered":false,"idempotencyKey":"bulk-unknown","operations":[{"insertOne":{"id":"a","data":{"value":1}}},{"insertOne":{"id":"b","data":{"value":2}}},{"insertOne":{"id":"c","data":{"value":3}}}]}`)
	_, err := s.Execute(ctx, "recordBulkWrite", raw)
	var fault *Fault
	assert.ErrorAs(t, err, &fault)
	assert.False(t, fault.RolledBack)
	progress := fault.Data.(map[string]any)
	assert.EqualValues(t, 1, progress["insertedCount"])
	assert.EqualValues(t, 1, progress["nextIndex"])
	assert.EqualValues(t, 2, progress["unknownUntil"])
	assert.NotContains(t, progress, "resumeAfter")
	assert.Empty(t, progress["writeErrors"])
	var count int64
	assert.NoError(t, store.UnsDB().Model(&repo.UnsRecord{}).Where("id IN ('a','b','c')").Count(&count).Error)
	assert.EqualValues(t, 2, count)
	replay, err := s.Execute(ctx, "recordBulkWrite", raw)
	assert.NoError(t, err)
	assert.EqualValues(t, 3, replay.(map[string]any)["insertedCount"])
	assert.NoError(t, store.UnsDB().Model(&repo.UnsRecord{}).Where("id IN ('a','b','c')").Count(&count).Error)
	assert.EqualValues(t, 3, count)
}

func TestRecordBulkCreateChunkKeepsReceiptsWhenCommitReplyIsLost(t *testing.T) {
	store, s, ctx := batchReadFixture(t)
	ctx = loseBulkCommit(t, ctx, store, 2) // Root intent, then the first write window.
	count := SyncItems + minNovaRecordCreateChunk
	operations := make([]map[string]any, count)
	for i := range operations {
		item := map[string]any{"data": map[string]any{"value": i}}
		if i%2 == 0 {
			item["id"] = fmt.Sprintf("chunk-%d", i)
		}
		operations[i] = map[string]any{"insertOne": item}
	}
	raw, err := json.Marshal(map[string]any{"collectionId": "data", "idempotencyKey": "chunk-unknown", "operations": operations})
	assert.NoError(t, err)
	_, err = s.Execute(ctx, "recordBulkWrite", raw)
	var fault *Fault
	assert.ErrorAs(t, err, &fault)
	assert.False(t, fault.RolledBack)
	progress := fault.Data.(map[string]any)
	assert.EqualValues(t, 0, progress["insertedCount"])
	assert.EqualValues(t, 0, progress["nextIndex"])
	assert.EqualValues(t, SyncItems, progress["unknownUntil"])
	var actual int64
	assert.NoError(t, store.UnsDB().Model(&repo.UnsRecord{}).Where("collection_id=?", "data").Count(&actual).Error)
	assert.EqualValues(t, SyncItems+1, actual) // Includes the fixture's existing Record.

	value, err := s.Execute(ctx, "recordBulkWrite", raw)
	assert.NoError(t, err)
	assert.EqualValues(t, count, value.(map[string]any)["insertedCount"])
	assert.NoError(t, store.UnsDB().Model(&repo.UnsRecord{}).Where("collection_id=?", "data").Count(&actual).Error)
	assert.EqualValues(t, count+1, actual)
	replayed, err := s.Execute(ctx, "recordBulkWrite", raw)
	assert.NoError(t, err)
	assert.Equal(t, true, replayed.(map[string]any)["replayed"])
	want, err := json.Marshal(value.(map[string]any)["insertedIds"])
	assert.NoError(t, err)
	got, err := json.Marshal(replayed.(map[string]any)["insertedIds"])
	assert.NoError(t, err)
	assert.JSONEq(t, string(want), string(got))
}

func TestRecordBulkCreateChunkPreservesFailureIndex(t *testing.T) {
	_, s, ctx := batchReadFixture(t)
	const bad = 9
	for _, ordered := range []bool{true, false} {
		operations := make([]map[string]any, 20)
		for i := range operations {
			var value any = i
			if i == bad {
				value = "invalid number"
			}
			operations[i] = map[string]any{"insertOne": map[string]any{"id": fmt.Sprintf("bad-%t-%d", ordered, i), "data": map[string]any{"value": value}}}
		}
		raw, err := json.Marshal(map[string]any{"collectionId": "data", "ordered": ordered, "operations": operations})
		assert.NoError(t, err)
		value, err := s.Execute(ctx, "recordBulkWrite", raw)
		assert.NoError(t, err)
		result := value.(map[string]any)
		failures := result["writeErrors"].([]map[string]any)
		assert.Len(t, failures, 1)
		assert.EqualValues(t, bad, failures[0]["index"])
		if ordered {
			assert.EqualValues(t, bad, result["insertedCount"])
			assert.EqualValues(t, bad+1, result["nextIndex"])
		} else {
			assert.EqualValues(t, len(operations)-1, result["insertedCount"])
			assert.NotContains(t, result, "nextIndex")
		}
	}
}

func TestMetadataBulkProgressSurvivesUnknownCommit(t *testing.T) {
	store, s, ctx := batchReadFixture(t)
	ctx = loseBulkCommit(t, ctx, store, 3)
	raw := []byte(`{"kind":"directory","atomic":false,"ordered":false,"idempotencyKey":"meta-unknown","operations":[{"insertOne":{"id":"a","data":{"name":"A"}}},{"insertOne":{"id":"b","data":{"name":"B"}}},{"insertOne":{"id":"c","data":{"name":"C"}}}]}`)
	_, err := s.Execute(ctx, "metadataBulkWrite", raw)
	var fault *Fault
	assert.ErrorAs(t, err, &fault)
	assert.False(t, fault.RolledBack)
	progress := fault.Data.(map[string]any)
	assert.EqualValues(t, 1, progress["insertedCount"])
	assert.EqualValues(t, 1, progress["nextIndex"])
	assert.EqualValues(t, 2, progress["unknownUntil"])
	var count int64
	assert.NoError(t, store.UnsDB().Model(&repo.UnsMeta{}).Where("kind='directory' AND id IN ('a','b','c')").Count(&count).Error)
	assert.EqualValues(t, 2, count)
	replay, err := s.Execute(ctx, "metadataBulkWrite", raw)
	assert.NoError(t, err)
	assert.EqualValues(t, 3, replay.(map[string]any)["insertedCount"])
	assert.NoError(t, store.UnsDB().Model(&repo.UnsMeta{}).Where("kind='directory' AND id IN ('a','b','c')").Count(&count).Error)
	assert.EqualValues(t, 3, count)
}

func TestBulkOrderedProgressAndFilterUnknown(t *testing.T) {
	_, s, ctx := batchReadFixture(t)
	raw := []byte(`{"collectionId":"data","atomic":false,"ordered":true,"operations":[{"insertOne":{"id":"a","data":{"value":1}}},{"insertOne":{"id":"a","data":{"value":2}}},{"insertOne":{"id":"c","data":{"value":3}}}]}`)
	result, err := s.Execute(ctx, "recordBulkWrite", raw)
	assert.NoError(t, err)
	progress := result.(map[string]any)
	assert.EqualValues(t, 2, progress["nextIndex"])
	assert.NotContains(t, progress, "unknownUntil")
	assert.NotContains(t, progress, "resumeAfter")
	meta := []byte(`{"kind":"directory","atomic":false,"ordered":true,"operations":[{"insertOne":{"id":"a","data":{"name":"A"}}},{"insertOne":{"id":"a","data":{"name":"B"}}},{"insertOne":{"id":"c","data":{"name":"C"}}}]}`)
	result, err = s.Execute(ctx, "metadataBulkWrite", meta)
	assert.NoError(t, err)
	assert.EqualValues(t, 2, result.(map[string]any)["nextIndex"])
	input := map[string]any{"status": "partiallyCommitted", "nextIndex": 1, "unknownUntil": 2, "resumeAfter": "a", "hasMore": true}
	result = recordBatchResponse("updateMany", input)
	assert.Equal(t, true, result.(map[string]any)["outcomeUnknown"])
	assert.NotContains(t, result, "resumeAfter")
	assert.NotContains(t, result, "nextIndex")
	// Returned error progress remains JSON serializable and does not enter item faults.
	encoded, err := json.Marshal(recordBatchFault("bulkWrite", &Fault{Code: "TEMPORARILY_UNAVAILABLE", Data: input}))
	assert.NoError(t, err)
	assert.NotContains(t, string(encoded), "nextIndex")
}
