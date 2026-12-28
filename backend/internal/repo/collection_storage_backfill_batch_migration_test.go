package repo_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestCollectionSampleBackfillBatchMigration(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	binding := uuid.NewString()
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_binding(id,policy) VALUES(?::uuid,'{"collectionId":"collection"}'::jsonb)`, binding).Error)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_backfill
		(binding_id,collection_id,record_id,sample_time,generation)
		VALUES(?::uuid,'collection','point',statement_timestamp(),pg_current_xact_id())`, binding).Error)

	migration, err := os.ReadFile("migrations/versions/sink/V3.0.0_104__collection_sample_backfill_batch.sql")
	require.NoError(t, err)
	require.NoError(t, db.Exec(string(migration)).Error)
	require.NoError(t, store.Migrate(context.Background()))

	var oldRows int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM public.uns_collection_storage_sample_backfill WHERE binding_id=?::uuid`, binding).Scan(&oldRows).Error)
	require.EqualValues(t, 1, oldRows)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_backfill_batch
		(binding_id,collection_id,generation,identities) VALUES(?::uuid,'collection',pg_current_xact_id(),?::jsonb)`,
		binding, `[{"recordId":"point","time":1}]`).Error)
	var status string
	require.NoError(t, db.Raw(`SELECT status FROM public.uns_collection_storage_sample_backfill_batch WHERE binding_id=?::uuid`, binding).Scan(&status).Error)
	require.Equal(t, "pending", status)

	for _, identity := range []string{`[]`, `{}`} {
		require.Error(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_backfill_batch
			(binding_id,collection_id,generation,identities) VALUES(?::uuid,'collection',pg_current_xact_id(),?::jsonb)`, binding, identity).Error)
	}
	require.Error(t, db.Exec(`UPDATE public.uns_collection_storage_sample_backfill_batch SET status='unknown' WHERE binding_id=?::uuid`, binding).Error)
	var protected bool
	require.NoError(t, db.Raw(`SELECT relrowsecurity FROM pg_class WHERE oid='public.uns_collection_storage_sample_backfill_batch'::regclass`).Scan(&protected).Error)
	require.True(t, protected)
}

func TestStageCollectorSampleBackfillBatch(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	binding, other := uuid.NewString(), uuid.NewString()
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_binding(id,policy) VALUES(?::uuid,'{"collectionId":"collection"}'::jsonb)`, binding).Error)
	currentGeneration := func(tx *gorm.DB) string {
		var generation string
		require.NoError(t, tx.Raw(`SELECT pg_current_xact_id()::text`).Scan(&generation).Error)
		return generation
	}
	row := func(id, bindingID, generation string) repo.CollectorSampleBatchInserted {
		return repo.CollectorSampleBatchInserted{RecordID: id, Millis: 1767225600000, BindingID: bindingID, Generation: generation}
	}
	require.ErrorIs(t, repo.StageCollectorSampleBackfillBatch(db, binding, "collection", []repo.CollectorSampleBatchInserted{row("point", binding, "1")}), repo.ErrInvalidArgument)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		if err := repo.StageCollectorSampleBackfillBatch(tx, binding, "collection", nil); err != nil {
			return err
		}
		generation := currentGeneration(tx)
		return repo.StageCollectorSampleBackfillBatch(tx, binding, "collection",
			[]repo.CollectorSampleBatchInserted{row("point-b", binding, generation), row("point-a", binding, generation)})
	}))
	var identities string
	require.NoError(t, db.Raw(`SELECT identities::text FROM public.uns_collection_storage_sample_backfill_batch WHERE binding_id=?::uuid`, binding).Scan(&identities).Error)
	require.JSONEq(t, `[{"recordId":"point-a","time":1767225600000},{"recordId":"point-b","time":1767225600000}]`, identities)

	for _, tc := range []struct {
		name, bindingID, collectionID string
		generationOffset              int64
	}{
		{"wrong binding", other, "collection", 0},
		{"wrong generation", binding, "collection", 1},
		{"wrong collection", binding, "other-collection", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := db.Transaction(func(tx *gorm.DB) error {
				generation := currentGeneration(tx)
				if tc.generationOffset != 0 {
					var shifted string
					require.NoError(t, tx.Raw(`SELECT (?::text::bigint+?)::text`, generation, tc.generationOffset).Scan(&shifted).Error)
					generation = shifted
				}
				return repo.StageCollectorSampleBackfillBatch(tx, binding, tc.collectionID, []repo.CollectorSampleBatchInserted{row("point", tc.bindingID, generation)})
			})
			require.ErrorIs(t, err, repo.ErrConflict)
		})
	}
	var count int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM public.uns_collection_storage_sample_backfill_batch WHERE binding_id=?::uuid`, binding).Scan(&count).Error)
	require.EqualValues(t, 1, count)
}

func TestExpandCollectionSampleBackfillBatch(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	binding := uuid.NewString()
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_binding(id,policy) VALUES(?::uuid,'{"collectionId":"collection"}'::jsonb)`, binding).Error)
	insert := func(identities string) int64 {
		t.Helper()
		var id int64
		require.NoError(t, db.Raw(`INSERT INTO public.uns_collection_storage_sample_backfill_batch(binding_id,collection_id,generation,identities)
			VALUES(?::uuid,'collection',pg_current_xact_id(),?::jsonb) RETURNING id`, binding, identities).Scan(&id).Error)
		return id
	}
	first := insert(`[{"recordId":"a","time":1767225600000},{"recordId":"b","time":1767225601000}]`)
	var generation string
	require.NoError(t, db.Raw(`SELECT generation::text FROM public.uns_collection_storage_sample_backfill_batch WHERE id=?`, first).Scan(&generation).Error)
	second := insert(`[{"recordId":"c","time":1767225600000}]`)
	holder := db.Begin()
	defer holder.Rollback()
	locked, err := repo.LockCollectionSampleBackfillBatch(holder, binding)
	require.NoError(t, err)
	require.Equal(t, first, locked.ID)
	other := db.Begin()
	defer other.Rollback()
	lockedOther, err := repo.LockCollectionSampleBackfillBatch(other, binding)
	require.NoError(t, err)
	require.Equal(t, second, lockedOther.ID)
	require.NoError(t, other.Rollback().Error)

	rollback := errors.New("rollback")
	require.ErrorIs(t, func() error {
		if err := repo.ExpandCollectionSampleBackfillBatch(holder, binding, first); err != nil {
			return err
		}
		return rollback
	}(), rollback)
	require.NoError(t, holder.Rollback().Error)
	var batches, markers int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM public.uns_collection_storage_sample_backfill_batch WHERE binding_id=?::uuid`, binding).Scan(&batches).Error)
	require.NoError(t, db.Raw(`SELECT count(*) FROM public.uns_collection_storage_sample_backfill WHERE binding_id=?::uuid`, binding).Scan(&markers).Error)
	require.EqualValues(t, 2, batches)
	require.Zero(t, markers)

	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		return repo.ExpandCollectionSampleBackfillBatch(tx, binding, first)
	}))
	require.NoError(t, db.Raw(`SELECT count(*) FROM public.uns_collection_storage_sample_backfill WHERE binding_id=?::uuid`, binding).Scan(&markers).Error)
	require.EqualValues(t, 2, markers)
	var exact int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM public.uns_collection_storage_sample_backfill
		WHERE binding_id=?::uuid AND collection_id='collection' AND generation=?::xid8
		AND ((record_id='a' AND sample_time=TIMESTAMPTZ '2026-01-01 00:00:00+00')
		 OR (record_id='b' AND sample_time=TIMESTAMPTZ '2026-01-01 00:00:01+00'))`, binding, generation).Scan(&exact).Error)
	require.EqualValues(t, 2, exact)
	require.ErrorIs(t, db.Transaction(func(tx *gorm.DB) error {
		return repo.ExpandCollectionSampleBackfillBatch(tx, binding, first)
	}), repo.ErrConflict)

	invalid := insert(`[{"recordId":"duplicate","time":1767225600000},{"recordId":"duplicate","time":1767225600000}]`)
	require.ErrorIs(t, db.Transaction(func(tx *gorm.DB) error {
		return repo.ExpandCollectionSampleBackfillBatch(tx, binding, invalid)
	}), repo.ErrConflict)
	require.NoError(t, db.Raw(`SELECT count(*) FROM public.uns_collection_storage_sample_backfill_batch WHERE binding_id=?::uuid`, binding).Scan(&batches).Error)
	require.NoError(t, db.Raw(`SELECT count(*) FROM public.uns_collection_storage_sample_backfill WHERE binding_id=?::uuid`, binding).Scan(&markers).Error)
	require.EqualValues(t, 2, batches)
	require.EqualValues(t, 2, markers)
}

func TestCollectionSampleBackfillBatchRows(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	const collection = "batch-read"
	createRetentionCollection(t, db, collection, "present")
	stamp := time.Now().UTC().Truncate(time.Millisecond)
	writeRetentionSample(t, ctx, db, collection, "present", "", stamp, `{"value":123}`)
	binding := uuid.NewString()
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_binding(id,policy) VALUES(?::uuid,?::jsonb)`, binding, `{"collectionId":"batch-read"}`).Error)
	require.NoError(t, db.Exec(`UPDATE public.uns_sample SET edge_storage_binding_id=?::uuid,edge_retention_generation=pg_current_xact_id() WHERE collection_id=? AND record_id='present' AND time=?`, binding, collection, stamp).Error)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_backfill_batch(binding_id,collection_id,generation,identities)
		SELECT edge_storage_binding_id,collection_id,edge_retention_generation,jsonb_build_array(
		 jsonb_build_object('recordId',record_id,'time',(extract(epoch FROM time)*1000)::bigint),
		 jsonb_build_object('recordId','missing','time',(extract(epoch FROM time)*1000)::bigint))
		FROM public.uns_sample WHERE collection_id=? AND record_id='present' AND time=?`, collection, stamp).Error)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		batch, err := repo.LockCollectionSampleBackfillBatch(tx, binding)
		require.NoError(t, err)
		rows, err := repo.CollectionSampleBackfillBatchRows(tx, batch)
		require.NoError(t, err)
		require.Len(t, rows, 2)
		require.Equal(t, "present", rows[0].RecordID)
		require.True(t, rows[0].Time.Equal(stamp))
		require.Equal(t, batch.Generation, rows[0].Generation)
		require.JSONEq(t, `{"value":123}`, string(rows[0].Data))
		require.Equal(t, "missing", rows[1].RecordID)
		require.Empty(t, rows[1].Data)
		batch.Identities = []byte(`[{"recordId":"different","time":1}]`)
		_, err = repo.CollectionSampleBackfillBatchRows(tx, batch)
		require.ErrorIs(t, err, repo.ErrConflict)
		return nil
	}))
}

func TestTransferCollectionSampleBackfillBatch(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	const collection = "batch-transfer"
	createRetentionCollection(t, db, collection, "point")
	stamp := time.Now().UTC().Truncate(time.Millisecond)
	writeRetentionSample(t, ctx, db, collection, "point", "", stamp, `{"value":123}`)
	binding := uuid.NewString()
	policy := repo.CollectionStoragePolicy{CollectionID: collection, Mode: "both", CenterID: "center", TargetCollectionID: "target", Revision: 1}
	policyJSON, err := json.Marshal(policy)
	require.NoError(t, err)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_binding(id,policy) VALUES(?::uuid,?::jsonb)`, binding, string(policyJSON)).Error)
	require.NoError(t, db.Exec(`UPDATE public.uns_sample SET edge_storage_binding_id=?::uuid,edge_retention_generation=pg_current_xact_id() WHERE collection_id=? AND record_id='point' AND time=?`, binding, collection, stamp).Error)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_backfill_batch(binding_id,collection_id,generation,identities)
		SELECT edge_storage_binding_id,collection_id,edge_retention_generation,jsonb_build_array(
		 jsonb_build_object('recordId',record_id,'time',(extract(epoch FROM time)*1000)::bigint))
		FROM public.uns_sample WHERE collection_id=? AND record_id='point' AND time=?`, collection, stamp).Error)
	windowID, pageID := uuid.NewString(), uuid.NewString()
	attempt := func(tx *gorm.DB, tamper string) error {
		batch, err := repo.LockCollectionSampleBackfillBatch(tx, binding)
		if err != nil {
			return err
		}
		rows, err := repo.CollectionSampleBackfillBatchRows(tx, batch)
		if err != nil {
			return err
		}
		if len(rows) != 1 {
			return repo.ErrConflict
		}
		intent, err := json.Marshal(map[string]any{"policy": policy, "sourceBinding": binding, "generation": batch.Generation,
			"samples": []map[string]any{{"recordId": rows[0].RecordID, "time": rows[0].Time.UnixMilli(), "quality": rows[0].Quality}}})
		if err != nil {
			return err
		}
		value := rows[0].Data
		recordID, millis, quality := rows[0].RecordID, rows[0].Time.UnixMilli(), rows[0].Quality
		switch tamper {
		case "value":
			value = []byte(`{"value":999}`)
		case "record":
			recordID = "other"
		case "time":
			millis++
		case "quality":
			quality = "altered"
		}
		payload, err := json.Marshal([]map[string]any{{"recordId": recordID, "time": millis, "quality": quality, "sample": json.RawMessage(value)}})
		if err != nil {
			return err
		}
		return repo.TransferCollectionSampleBackfillBatch(tx, batch, windowID, pageID, intent, payload)
	}
	for _, field := range []string{"value", "record", "time", "quality"} {
		require.ErrorIs(t, db.Transaction(func(tx *gorm.DB) error { return attempt(tx, field) }), repo.ErrConflict, field)
	}
	require.NoError(t, db.Exec(`UPDATE public.uns_storage_queue_budget SET max_bytes=1 WHERE budget_id='collection-storage'`).Error)
	require.ErrorIs(t, db.Transaction(func(tx *gorm.DB) error { return attempt(tx, "") }), repo.ErrFleetQueueFull)
	require.NoError(t, db.Exec(`UPDATE public.uns_storage_queue_budget SET max_bytes=1073741824 WHERE budget_id='collection-storage'`).Error)
	rollback := errors.New("rollback transfer")
	require.ErrorIs(t, db.Transaction(func(tx *gorm.DB) error {
		if err := attempt(tx, ""); err != nil {
			return err
		}
		return rollback
	}), rollback)
	var count int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM public.uns_collection_storage_sample_backfill_batch WHERE binding_id=?::uuid`, binding).Scan(&count).Error)
	require.EqualValues(t, 1, count)
	require.NoError(t, db.Raw(`SELECT count(*) FROM public.uns_collection_storage_window WHERE window_id=?::uuid`, windowID).Scan(&count).Error)
	require.Zero(t, count)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error { return attempt(tx, "") }))
	require.NoError(t, db.Raw(`SELECT count(*) FROM public.uns_collection_storage_sample_backfill_batch WHERE binding_id=?::uuid`, binding).Scan(&count).Error)
	require.Zero(t, count)
	windows, err := repo.ClaimCollectionStorageAppendWindows(ctx, "batch-transfer-test", 1, 60000, "center")
	require.NoError(t, err)
	require.Len(t, windows, 1)
	page, err := repo.NextCollectionStorageWindowPage(ctx, windows[0])
	require.NoError(t, err)
	require.Equal(t, pageID, page.BatchID)
	require.Equal(t, 1, page.SampleCount)
	require.JSONEq(t, fmt.Sprintf(`[{"recordId":"point","time":%d,"quality":"","sample":{"value":123}}]`, stamp.UnixMilli()), string(page.Payload))
}

func TestStageCollectionStorageBackfillBatchWindow(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	const collection = "batch-domain-stage"
	createRetentionCollection(t, db, collection, "point")
	stamp := time.Now().UTC().Truncate(time.Millisecond)
	writeRetentionSample(t, ctx, db, collection, "point", "", stamp, `{"value":123}`)
	binding := uuid.NewString()
	policy := repo.CollectionStoragePolicy{CollectionID: collection, Mode: "both", CenterID: "center", TargetCollectionID: "target", Revision: 1}
	policyJSON, err := json.Marshal(policy)
	require.NoError(t, err)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_binding(id,policy) VALUES(?::uuid,?::jsonb)`, binding, string(policyJSON)).Error)
	require.NoError(t, db.Exec(`UPDATE public.uns_sample SET edge_storage_binding_id=?::uuid,edge_retention_generation=pg_current_xact_id() WHERE collection_id=? AND record_id='point' AND time=?`, binding, collection, stamp).Error)
	createBatch := func(missing bool) {
		t.Helper()
		identities := `jsonb_build_array(jsonb_build_object('recordId',record_id,'time',(extract(epoch FROM time)*1000)::bigint))`
		if missing {
			identities = `jsonb_build_array(jsonb_build_object('recordId',record_id,'time',(extract(epoch FROM time)*1000)::bigint),jsonb_build_object('recordId','missing','time',(extract(epoch FROM time)*1000)::bigint))`
		}
		require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_backfill_batch(binding_id,collection_id,generation,identities)
			SELECT edge_storage_binding_id,collection_id,edge_retention_generation,`+identities+`
			FROM public.uns_sample WHERE collection_id=? AND record_id='point' AND time=?`, collection, stamp).Error)
	}
	createBatch(false)
	require.NoError(t, db.Exec(`UPDATE public.uns_storage_queue_budget SET max_bytes=1 WHERE budget_id='collection-storage'`).Error)
	count, err := unsmeta.StageCollectionStorageBackfillBatchWindow(ctx, binding, 128, 1024*1024)
	require.NoError(t, err)
	require.Zero(t, count)
	require.NoError(t, db.Exec(`UPDATE public.uns_storage_queue_budget SET max_bytes=1073741824 WHERE budget_id='collection-storage'`).Error)
	holder := db.Begin()
	require.NoError(t, holder.Exec(`SELECT pg_advisory_xact_lock_shared(814206108)`).Error)
	require.NoError(t, repo.LockUnsRecords(holder, repo.UnsRecordLock{CollectionID: collection, RecordID: "point"}))
	count, err = unsmeta.StageCollectionStorageBackfillBatchWindow(ctx, binding, 128, 1024*1024)
	require.NoError(t, err)
	require.Zero(t, count)
	require.NoError(t, holder.Rollback().Error)
	count, err = unsmeta.StageCollectionStorageBackfillBatchWindow(ctx, binding, 128, 1024*1024)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	var batches, markers int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM public.uns_collection_storage_sample_backfill_batch WHERE binding_id=?::uuid`, binding).Scan(&batches).Error)
	require.Zero(t, batches)
	windows, err := repo.ClaimCollectionStorageAppendWindows(ctx, "domain-stage", 1, 60000, "center")
	require.NoError(t, err)
	require.Len(t, windows, 1)
	page, err := repo.NextCollectionStorageWindowPage(ctx, windows[0])
	require.NoError(t, err)
	require.Equal(t, 1, page.SampleCount)
	require.NotEmpty(t, page.BatchID)
	createBatch(true)
	count, err = unsmeta.StageCollectionStorageBackfillBatchWindow(ctx, binding, 128, 1024*1024)
	require.NoError(t, err)
	require.Zero(t, count)
	require.NoError(t, db.Raw(`SELECT count(*) FROM public.uns_collection_storage_sample_backfill_batch WHERE binding_id=?::uuid`, binding).Scan(&batches).Error)
	require.NoError(t, db.Raw(`SELECT count(*) FROM public.uns_collection_storage_sample_backfill WHERE binding_id=?::uuid`, binding).Scan(&markers).Error)
	require.Zero(t, batches)
	require.EqualValues(t, 2, markers)
	require.NoError(t, db.Exec(`DELETE FROM public.uns_collection_storage_sample_backfill WHERE binding_id=?::uuid`, binding).Error)
	require.NoError(t, db.Exec(`UPDATE public.uns_sample SET data=jsonb_build_object('value',repeat('x',300000)) WHERE collection_id=? AND record_id='point' AND time=?`, collection, stamp).Error)
	createBatch(false)
	count, err = unsmeta.StageCollectionStorageBackfillBatchWindow(ctx, binding, 128, 1024*1024)
	require.NoError(t, err)
	require.Zero(t, count)
	require.NoError(t, db.Raw(`SELECT count(*) FROM public.uns_collection_storage_sample_backfill_batch WHERE binding_id=?::uuid`, binding).Scan(&batches).Error)
	require.NoError(t, db.Raw(`SELECT count(*) FROM public.uns_collection_storage_sample_backfill WHERE binding_id=?::uuid`, binding).Scan(&markers).Error)
	require.Zero(t, batches)
	require.EqualValues(t, 1, markers)
	require.NoError(t, db.Exec(`DELETE FROM public.uns_collection_storage_sample_backfill WHERE binding_id=?::uuid`, binding).Error)
	require.NoError(t, db.Exec(`UPDATE public.uns_sample SET data=jsonb_build_object('value',repeat('<',50000)) WHERE collection_id=? AND record_id='point' AND time=?`, collection, stamp).Error)
	createBatch(false)
	count, err = unsmeta.StageCollectionStorageBackfillBatchWindow(ctx, binding, 128, 1024*1024)
	require.NoError(t, err)
	require.Zero(t, count)
	require.NoError(t, db.Raw(`SELECT count(*) FROM public.uns_collection_storage_sample_backfill_batch WHERE binding_id=?::uuid`, binding).Scan(&batches).Error)
	require.NoError(t, db.Raw(`SELECT count(*) FROM public.uns_collection_storage_sample_backfill WHERE binding_id=?::uuid`, binding).Scan(&markers).Error)
	require.Zero(t, batches)
	require.EqualValues(t, 1, markers, "JSON escaping must be included in the value limit")
}

func TestStageCollectionStorageBackfillBatchWindowPartialProgress(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	const collection = "batch-partial-stage"
	createRetentionCollection(t, db, collection, "a", "b")
	stamp := time.Now().UTC().Truncate(time.Millisecond)
	writeRetentionSample(t, ctx, db, collection, "a", "", stamp, `{"value":1}`)
	writeRetentionSample(t, ctx, db, collection, "b", "", stamp, `{"value":2}`)
	binding := uuid.NewString()
	policy := repo.CollectionStoragePolicy{CollectionID: collection, Mode: "both", CenterID: "center", TargetCollectionID: "target", Revision: 1}
	policyJSON, err := json.Marshal(policy)
	require.NoError(t, err)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_binding(id,policy) VALUES(?::uuid,?::jsonb)`, binding, string(policyJSON)).Error)
	require.NoError(t, db.Exec(`UPDATE public.uns_sample SET edge_storage_binding_id=?::uuid,edge_retention_generation=pg_current_xact_id() WHERE collection_id=?`, binding, collection).Error)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_backfill_batch(binding_id,collection_id,generation,identities)
		SELECT edge_storage_binding_id,collection_id,edge_retention_generation,
		 jsonb_agg(jsonb_build_object('recordId',record_id,'time',(extract(epoch FROM time)*1000)::bigint) ORDER BY record_id)
		FROM public.uns_sample WHERE collection_id=? GROUP BY edge_storage_binding_id,collection_id,edge_retention_generation`, collection).Error)

	holder := db.Begin()
	require.NoError(t, holder.Error)
	require.NoError(t, repo.LockUnsRecords(holder, repo.UnsRecordLock{CollectionID: collection, RecordID: "a"}))
	count, err := unsmeta.StageCollectionStorageBackfillBatchWindow(ctx, binding, 128, 1024*1024)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	var pending string
	require.NoError(t, db.Raw(`SELECT identities::text FROM public.uns_collection_storage_sample_backfill_batch WHERE binding_id=?::uuid AND status='pending'`, binding).Scan(&pending).Error)
	require.JSONEq(t, `[{"recordId":"a","time":`+fmt.Sprint(stamp.UnixMilli())+`}]`, pending)
	require.NoError(t, holder.Rollback().Error)

	count, err = unsmeta.StageCollectionStorageBackfillBatchWindow(ctx, binding, 128, 1024*1024)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	var batches, windows int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM public.uns_collection_storage_sample_backfill_batch WHERE binding_id=?::uuid`, binding).Scan(&batches).Error)
	require.NoError(t, db.Raw(`SELECT count(*) FROM public.uns_collection_storage_window WHERE collection_id=?`, collection).Scan(&windows).Error)
	require.Zero(t, batches)
	require.EqualValues(t, 2, windows)
}

const mappedBackfillPolicy = `{"collectionId":"collection","centerId":"center","targetCollectionId":"target","revision":1}`

func TestNextCollectionSampleBackfillBindingIncludesBatchAndRotates(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	waiting, first, second := uuid.NewString(), uuid.NewString(), uuid.NewString()
	// A registration waiting for its mapping is older but cannot be staged.
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_binding(id,policy,last_scan_at)
		VALUES(?::uuid,'{"collectionId":"collection","centerId":"center","revision":1}'::jsonb,'epoch'::timestamptz-interval '1 second')`, waiting).Error)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_binding(id,policy,last_scan_at)
		VALUES(?::uuid,?::jsonb,'epoch'),(?::uuid,?::jsonb,'epoch'::timestamptz+interval '1 second')`, first, mappedBackfillPolicy, second, mappedBackfillPolicy).Error)
	for _, binding := range []string{waiting, first, second} {
		require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_backfill_batch(binding_id,collection_id,generation,identities)
			VALUES(?::uuid,'collection',pg_current_xact_id(),'[{"recordId":"point","time":1}]'::jsonb)`, binding).Error)
	}
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_backfill(binding_id,collection_id,record_id,sample_time,generation)
		VALUES(?::uuid,'collection','old',statement_timestamp(),pg_current_xact_id())`, first).Error)
	binding, err := repo.NextCollectionSampleBackfillBinding(ctx)
	require.NoError(t, err)
	require.Equal(t, first, binding.ID)
	require.True(t, binding.HasMarkers)
	require.True(t, binding.HasBatches)
	binding, err = repo.NextCollectionSampleBackfillBinding(ctx)
	require.NoError(t, err)
	require.Equal(t, second, binding.ID)
	require.False(t, binding.HasMarkers)
	require.True(t, binding.HasBatches)
}

func TestCollectionBackfillPreservesOrderAcrossBatchAndMarkers(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	const collection = "batch-marker-order"
	createRetentionCollection(t, db, collection, "point")
	old := time.Now().UTC().Truncate(time.Millisecond)
	newer := old.Add(time.Second)
	writeRetentionSample(t, ctx, db, collection, "point", "", old, `{"value":1}`)
	writeRetentionSample(t, ctx, db, collection, "point", "", newer, `{"value":2}`)
	binding := uuid.NewString()
	policy := repo.CollectionStoragePolicy{CollectionID: collection, Mode: "both", CenterID: "center", TargetCollectionID: "target", Revision: 1}
	policyJSON, err := json.Marshal(policy)
	require.NoError(t, err)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_binding(id,policy) VALUES(?::uuid,?::jsonb)`, binding, string(policyJSON)).Error)
	require.NoError(t, db.Exec(`UPDATE public.uns_sample SET edge_storage_binding_id=?::uuid,edge_retention_generation=pg_current_xact_id() WHERE collection_id=?`, binding, collection).Error)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_backfill_batch(binding_id,collection_id,generation,identities,registered_at)
		SELECT edge_storage_binding_id,collection_id,edge_retention_generation,jsonb_build_array(
		 jsonb_build_object('recordId',record_id,'time',(extract(epoch FROM time)*1000)::bigint)),statement_timestamp()-interval '1 second'
		FROM public.uns_sample WHERE collection_id=? AND record_id='point' AND time=?`, collection, old).Error)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_backfill(binding_id,collection_id,record_id,sample_time,generation)
		SELECT edge_storage_binding_id,collection_id,record_id,time,edge_retention_generation
		FROM public.uns_sample WHERE collection_id=? AND record_id='point' AND time=?`, collection, newer).Error)
	count, err := unsmeta.StageCollectionStorageBackfillWindow(ctx, binding, 128, 1024*1024)
	require.NoError(t, err)
	require.Zero(t, count, "newer marker must not overtake an earlier batch for the same point")
	count, err = unsmeta.StageCollectionStorageBackfillBatchWindow(ctx, binding, 128, 1024*1024)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	count, err = unsmeta.StageCollectionStorageBackfillWindow(ctx, binding, 128, 1024*1024)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	var times []int64
	require.NoError(t, db.Raw(`SELECT (payload->'samples'->0->>'time')::bigint FROM public.uns_collection_storage_window WHERE collection_id=? ORDER BY id`, collection).Scan(&times).Error)
	require.Equal(t, []int64{old.UnixMilli(), newer.UnixMilli()}, times)

	markerTime, batchTime := old.Add(2*time.Second), old.Add(3*time.Second)
	writeRetentionSample(t, ctx, db, collection, "point", "", markerTime, `{"value":3}`)
	writeRetentionSample(t, ctx, db, collection, "point", "", batchTime, `{"value":4}`)
	require.NoError(t, db.Exec(`UPDATE public.uns_sample SET edge_storage_binding_id=?::uuid,edge_retention_generation=pg_current_xact_id() WHERE collection_id=? AND time IN (?,?)`, binding, collection, markerTime, batchTime).Error)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_backfill(binding_id,collection_id,record_id,sample_time,generation,registered_at)
		SELECT edge_storage_binding_id,collection_id,record_id,time,edge_retention_generation,statement_timestamp()-interval '1 second'
		FROM public.uns_sample WHERE collection_id=? AND record_id='point' AND time=?`, collection, markerTime).Error)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_backfill_batch(binding_id,collection_id,generation,identities)
		SELECT edge_storage_binding_id,collection_id,edge_retention_generation,jsonb_build_array(
		 jsonb_build_object('recordId',record_id,'time',(extract(epoch FROM time)*1000)::bigint))
		FROM public.uns_sample WHERE collection_id=? AND record_id='point' AND time=?`, collection, batchTime).Error)
	count, err = unsmeta.StageCollectionStorageBackfillBatchWindow(ctx, binding, 128, 1024*1024)
	require.NoError(t, err)
	require.Zero(t, count, "newer batch must not overtake an earlier marker for the same point")
	count, err = unsmeta.StageCollectionStorageBackfillWindow(ctx, binding, 128, 1024*1024)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	count, err = unsmeta.StageCollectionStorageBackfillBatchWindow(ctx, binding, 128, 1024*1024)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	require.NoError(t, db.Raw(`SELECT (payload->'samples'->0->>'time')::bigint FROM public.uns_collection_storage_window WHERE collection_id=? ORDER BY id`, collection).Scan(&times).Error)
	require.Equal(t, []int64{old.UnixMilli(), newer.UnixMilli(), markerTime.UnixMilli(), batchTime.UnixMilli()}, times)

	markerTime, batchTime = old.Add(4*time.Second), old.Add(5*time.Second)
	writeRetentionSample(t, ctx, db, collection, "point", "", markerTime, `{"value":5}`)
	writeRetentionSample(t, ctx, db, collection, "point", "", batchTime, `{"value":6}`)
	require.NoError(t, db.Exec(`UPDATE public.uns_sample SET edge_storage_binding_id=?::uuid,edge_retention_generation=pg_current_xact_id() WHERE collection_id=? AND time IN (?,?)`, binding, collection, markerTime, batchTime).Error)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_backfill(binding_id,collection_id,record_id,sample_time,generation,registered_at)
		SELECT edge_storage_binding_id,collection_id,record_id,time,edge_retention_generation,?
		FROM public.uns_sample WHERE collection_id=? AND record_id='point' AND time=?`, old, collection, markerTime).Error)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_backfill_batch(binding_id,collection_id,generation,identities,registered_at)
		SELECT edge_storage_binding_id,collection_id,edge_retention_generation,jsonb_build_array(
		 jsonb_build_object('recordId',record_id,'time',(extract(epoch FROM time)*1000)::bigint)),?
		FROM public.uns_sample WHERE collection_id=? AND record_id='point' AND time=?`, old, collection, batchTime).Error)
	count, err = unsmeta.StageCollectionStorageBackfillWindow(ctx, binding, 128, 1024*1024)
	require.NoError(t, err)
	require.Equal(t, 1, count, "equal registration timestamps must have a deterministic tiebreak")
	count, err = unsmeta.StageCollectionStorageBackfillBatchWindow(ctx, binding, 128, 1024*1024)
	require.NoError(t, err)
	require.Equal(t, 1, count)
}

func TestBackfillMarkerPagePrioritizesOlderRegistrations(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	const collection = "marker-page-cutoff"
	createRetentionCollection(t, db, collection, "old", "new", "batch")
	stamp := time.Now().UTC().Truncate(time.Millisecond)
	for _, point := range []string{"old", "new", "batch"} {
		writeRetentionSample(t, ctx, db, collection, point, "", stamp, `{"value":1}`)
	}
	binding := uuid.NewString()
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_binding(id,policy) VALUES(?::uuid,'{}'::jsonb)`, binding).Error)
	require.NoError(t, db.Exec(`UPDATE public.uns_sample SET edge_storage_binding_id=?::uuid,edge_retention_generation=pg_current_xact_id() WHERE collection_id=?`, binding, collection).Error)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_backfill(binding_id,collection_id,record_id,sample_time,generation,registered_at)
		SELECT edge_storage_binding_id,collection_id,record_id,time,edge_retention_generation,
		 CASE WHEN record_id='old' THEN ?::timestamptz-interval '1 second' ELSE ?::timestamptz+interval '1 second' END
		FROM public.uns_sample WHERE collection_id=? AND record_id IN ('old','new')`, stamp, stamp, collection).Error)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_backfill_batch(binding_id,collection_id,generation,identities,registered_at)
		SELECT edge_storage_binding_id,collection_id,edge_retention_generation,
		 jsonb_build_array(jsonb_build_object('recordId',record_id,'time',(extract(epoch FROM time)*1000)::bigint)),?
		FROM public.uns_sample WHERE collection_id=? AND record_id='batch'`, stamp, collection).Error)
	check := func(expected string) {
		t.Helper()
		tx := db.Begin()
		defer tx.Rollback()
		page, err := repo.CollectionSampleBackfillRows(tx, binding, 128)
		require.NoError(t, err)
		require.Len(t, page.Rows, 1)
		require.Equal(t, expected, page.Rows[0].RecordID)
	}
	check("old")
	require.NoError(t, db.Exec(`DELETE FROM public.uns_collection_storage_sample_backfill WHERE binding_id=?::uuid AND record_id='old'`, binding).Error)
	check("new")
}

func TestParallelCollectionBackfillPreservesPointOrder(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	const collection = "parallel-order"
	createRetentionCollection(t, db, collection, "a", "b")
	base := time.Now().UTC().Truncate(time.Millisecond)
	writeRetentionSample(t, ctx, db, collection, "a", "", base, `{"value":1}`)
	writeRetentionSample(t, ctx, db, collection, "b", "", base, `{"value":2}`)
	writeRetentionSample(t, ctx, db, collection, "a", "", base.Add(time.Second), `{"value":3}`)
	binding := uuid.NewString()
	policy := repo.CollectionStoragePolicy{CollectionID: collection, CenterID: "center", TargetCollectionID: "target", Mode: "both", Revision: 1}
	body, err := json.Marshal(policy)
	require.NoError(t, err)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_binding(id,policy) VALUES(?::uuid,?::jsonb)`, binding, string(body)).Error)
	require.NoError(t, db.Exec(`UPDATE public.uns_sample SET edge_storage_binding_id=?::uuid,edge_retention_generation=pg_current_xact_id() WHERE collection_id=?`, binding, collection).Error)
	add := func(record string, stamp time.Time) {
		t.Helper()
		require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_backfill_batch(binding_id,collection_id,generation,identities)
 SELECT edge_storage_binding_id,collection_id,edge_retention_generation,jsonb_build_array(jsonb_build_object('recordId',record_id,'time',(extract(epoch FROM time)*1000)::bigint))
 FROM public.uns_sample WHERE collection_id=? AND record_id=? AND time=?`, collection, record, stamp).Error)
	}
	add("a", base)
	add("b", base)
	add("a", base.Add(time.Second))
	holder := db.Begin()
	defer holder.Rollback()
	require.NoError(t, holder.Exec(`SELECT pg_advisory_xact_lock_shared(814206108)`).Error)
	batch, err := repo.LockCollectionSampleBackfillBatch(holder, binding)
	require.NoError(t, err)
	require.NotZero(t, batch.ID)
	require.NoError(t, repo.LockUnsRecords(holder, repo.UnsRecordLock{CollectionID: collection, RecordID: "a"}))
	count, err := unsmeta.StageCollectionStorageBackfillBatchWindow(ctx, binding, 128, 1024*1024)
	require.NoError(t, err)
	require.Equal(t, 1, count, "independent point should progress")
	count, err = unsmeta.StageCollectionStorageBackfillBatchWindow(ctx, binding, 128, 1024*1024)
	require.NoError(t, err)
	require.Zero(t, count, "same point must wait")
	require.NoError(t, holder.Rollback().Error)
	count, err = unsmeta.StageCollectionStorageBackfillBatchWindow(ctx, binding, 128, 1024*1024)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	count, err = unsmeta.StageCollectionStorageBackfillBatchWindow(ctx, binding, 128, 1024*1024)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	var times []int64
	require.NoError(t, db.Raw(`SELECT (payload->'samples'->0->>'time')::bigint FROM public.uns_collection_storage_window WHERE collection_id=? AND payload->'samples'->0->>'recordId'='a' ORDER BY id`, collection).Scan(&times).Error)
	require.Equal(t, []int64{base.UnixMilli(), base.Add(time.Second).UnixMilli()}, times)
}

func TestParallelBatchTransferRespectsAvailableBudget(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	const collection = "parallel-budget"
	createRetentionCollection(t, db, collection, "a", "b")
	stamp := time.Now().UTC().Truncate(time.Millisecond)
	for _, point := range []string{"a", "b"} {
		writeRetentionSample(t, ctx, db, collection, point, "", stamp, `{"value":1}`)
	}
	binding := uuid.NewString()
	policy := repo.CollectionStoragePolicy{CollectionID: collection, CenterID: "center", TargetCollectionID: "target", Mode: "both", Revision: 1}
	policyJSON, err := json.Marshal(policy)
	require.NoError(t, err)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_binding(id,policy) VALUES(?::uuid,?::jsonb)`, binding, string(policyJSON)).Error)
	require.NoError(t, db.Exec(`UPDATE public.uns_sample SET edge_storage_binding_id=?::uuid,edge_retention_generation=pg_current_xact_id() WHERE collection_id=?`, binding, collection).Error)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_backfill_batch(binding_id,collection_id,generation,identities)
		SELECT edge_storage_binding_id,collection_id,edge_retention_generation,jsonb_build_array(jsonb_build_object('recordId',record_id,'time',(extract(epoch FROM time)*1000)::bigint))
		FROM public.uns_sample WHERE collection_id=? ORDER BY record_id`, collection).Error)
	require.NoError(t, db.Exec(`UPDATE public.uns_storage_queue_budget SET max_events=1 WHERE budget_id='collection-storage'`).Error)
	holder := db.Begin()
	defer holder.Rollback()
	batch, err := repo.LockCollectionSampleBackfillBatch(holder, binding)
	require.NoError(t, err)
	rows, err := repo.CollectionSampleBackfillBatchRows(holder, batch)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	intent, err := json.Marshal(map[string]any{"policy": policy, "sourceBinding": binding, "generation": batch.Generation,
		"samples": []map[string]any{{"recordId": rows[0].RecordID, "time": rows[0].Time.UnixMilli(), "quality": rows[0].Quality}}})
	require.NoError(t, err)
	payload, err := json.Marshal([]map[string]any{{"recordId": rows[0].RecordID, "time": rows[0].Time.UnixMilli(), "quality": rows[0].Quality, "sample": json.RawMessage(rows[0].Data)}})
	require.NoError(t, err)
	require.NoError(t, repo.TransferCollectionSampleBackfillBatch(holder, batch, uuid.NewString(), uuid.NewString(), intent, payload))
	count, err := unsmeta.StageCollectionStorageBackfillBatchWindow(ctx, binding, 128, 1024*1024)
	require.NoError(t, err)
	require.Zero(t, count, "a busy budget must not admit a competing batch")
	require.NoError(t, holder.Commit().Error)
	count, err = unsmeta.StageCollectionStorageBackfillBatchWindow(ctx, binding, 128, 1024*1024)
	require.NoError(t, err)
	require.Zero(t, count, "the committed window uses the only event allowance")
	var events, pending int64
	require.NoError(t, db.Raw(`SELECT COALESCE(sum(queued_events),0) FROM public.uns_collection_storage_window WHERE status='pending'`).Scan(&events).Error)
	require.NoError(t, db.Raw(`SELECT count(*) FROM public.uns_collection_storage_sample_backfill_batch WHERE binding_id=?::uuid AND status='pending'`, binding).Scan(&pending).Error)
	require.EqualValues(t, 1, events)
	require.EqualValues(t, 1, pending)
}

func TestParallelBatchBudgetReservationsAreBounded(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	const collection = "parallel-reservation"
	points := []string{"a", "b", "c", "d", "e"}
	createRetentionCollection(t, db, collection, points...)
	stamp := time.Now().UTC().Truncate(time.Millisecond)
	for _, point := range points {
		writeRetentionSample(t, ctx, db, collection, point, "", stamp, `{"value":1}`)
	}
	binding := uuid.NewString()
	policy := repo.CollectionStoragePolicy{CollectionID: collection, CenterID: "center", TargetCollectionID: "target", Mode: "both", Revision: 1}
	policyJSON, err := json.Marshal(policy)
	require.NoError(t, err)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_binding(id,policy) VALUES(?::uuid,?::jsonb)`, binding, string(policyJSON)).Error)
	require.NoError(t, db.Exec(`UPDATE public.uns_sample SET edge_storage_binding_id=?::uuid,edge_retention_generation=pg_current_xact_id() WHERE collection_id=?`, binding, collection).Error)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_backfill_batch(binding_id,collection_id,generation,identities)
		SELECT edge_storage_binding_id,collection_id,edge_retention_generation,jsonb_build_array(jsonb_build_object('recordId',record_id,'time',(extract(epoch FROM time)*1000)::bigint))
		FROM public.uns_sample WHERE collection_id=? ORDER BY record_id`, collection).Error)
	require.NoError(t, db.Exec(`UPDATE public.uns_storage_queue_budget SET max_events=4 WHERE budget_id='collection-storage'`).Error)
	var holders []*gorm.DB
	defer func() {
		for _, holder := range holders {
			holder.Rollback()
		}
	}()
	for range 4 {
		holder := db.Begin()
		require.NoError(t, holder.Error)
		holders = append(holders, holder)
		batch, err := repo.LockCollectionSampleBackfillBatch(holder, binding)
		require.NoError(t, err)
		rows, err := repo.CollectionSampleBackfillBatchRows(holder, batch)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		intent, err := json.Marshal(map[string]any{"policy": policy, "sourceBinding": binding, "generation": batch.Generation,
			"samples": []map[string]any{{"recordId": rows[0].RecordID, "time": rows[0].Time.UnixMilli(), "quality": rows[0].Quality}}})
		require.NoError(t, err)
		payload, err := json.Marshal([]map[string]any{{"recordId": rows[0].RecordID, "time": rows[0].Time.UnixMilli(), "quality": rows[0].Quality, "sample": json.RawMessage(rows[0].Data)}})
		require.NoError(t, err)
		require.NoError(t, repo.TransferCollectionSampleBackfillBatch(holder, batch, uuid.NewString(), uuid.NewString(), intent, payload))
	}
	count, err := unsmeta.StageCollectionStorageBackfillBatchWindow(ctx, binding, 128, 1024*1024)
	require.NoError(t, err)
	require.Zero(t, count, "the fifth concurrent reservation must wait")
	require.ErrorIs(t, db.Transaction(func(tx *gorm.DB) error {
		return repo.CheckCollectionSampleAdmission(tx, []json.RawMessage{json.RawMessage(`{}`)})
	}), repo.ErrFleetQueueFull, "outbox admission must not bypass shared reservations")
	for _, holder := range holders {
		require.NoError(t, holder.Commit().Error)
	}
	var events int64
	require.NoError(t, db.Raw(`SELECT COALESCE(sum(queued_events),0) FROM public.uns_collection_storage_window WHERE status='pending'`).Scan(&events).Error)
	require.EqualValues(t, 4, events)
	require.NoError(t, db.Exec(`UPDATE public.uns_collection_storage_window SET status='done' WHERE id=(SELECT min(id) FROM public.uns_collection_storage_window WHERE collection_id=?)`, collection).Error)
	count, err = unsmeta.StageCollectionStorageBackfillBatchWindow(ctx, binding, 128, 1024*1024)
	require.NoError(t, err)
	require.Equal(t, 1, count, "exclusive fallback must make progress near the limit")
}

func TestCollectionSampleBackfillBatchRowsBoundTotalBytes(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	const collection = "batch-read-bound"
	points := []string{"a", "b", "c", "d", "e"}
	createRetentionCollection(t, db, collection, points...)
	stamp := time.Now().UTC().Truncate(time.Millisecond)
	for _, point := range points {
		writeRetentionSample(t, ctx, db, collection, point, "", stamp, `{"value":1}`)
	}
	binding := uuid.NewString()
	policy := repo.CollectionStoragePolicy{CollectionID: collection, CenterID: "center", TargetCollectionID: "target", Mode: "both", Revision: 1}
	policyJSON, err := json.Marshal(policy)
	require.NoError(t, err)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_binding(id,policy) VALUES(?::uuid,?::jsonb)`, binding, string(policyJSON)).Error)
	require.NoError(t, db.Exec(`UPDATE public.uns_sample SET edge_storage_binding_id=?::uuid,edge_retention_generation=pg_current_xact_id(),
		data=jsonb_build_object('value',repeat('x',1800000)) WHERE collection_id=?`, binding, collection).Error)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_backfill_batch(binding_id,collection_id,generation,identities)
		SELECT edge_storage_binding_id,collection_id,edge_retention_generation,
		jsonb_agg(jsonb_build_object('recordId',record_id,'time',(extract(epoch FROM time)*1000)::bigint) ORDER BY record_id)
		FROM public.uns_sample WHERE collection_id=? GROUP BY edge_storage_binding_id,collection_id,edge_retention_generation`, collection).Error)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		batch, err := repo.LockCollectionSampleBackfillBatch(tx, binding)
		require.NoError(t, err)
		rows, err := repo.CollectionSampleBackfillBatchRows(tx, batch)
		require.NoError(t, err)
		require.Len(t, rows, len(points))
		bytes := 0
		for i, row := range rows {
			require.Equal(t, points[i], row.RecordID)
			if i < 4 {
				require.NotEmpty(t, row.Data)
			} else {
				require.Empty(t, row.Data)
			}
			bytes += len(row.Data)
		}
		require.LessOrEqual(t, bytes, repo.MaxCollectionSampleBackfillBytes)
		return nil
	}))
	count, err := unsmeta.StageCollectionStorageBackfillBatchWindow(ctx, binding, 128, 8*1024*1024)
	require.NoError(t, err)
	require.Zero(t, count)
	var pending int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM public.uns_collection_storage_sample_backfill WHERE binding_id=?::uuid AND status='pending'`, binding).Scan(&pending).Error)
	require.EqualValues(t, len(points), pending)
}

func TestBackfillBindingSelectionYieldsWhileSelectorIsBusy(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	binding := uuid.NewString()
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_binding(id,policy) VALUES(?::uuid,?::jsonb)`, binding, mappedBackfillPolicy).Error)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_backfill_batch(binding_id,collection_id,generation,identities)
		VALUES(?::uuid,'collection',pg_current_xact_id(),'[{"recordId":"point","time":1}]'::jsonb)`, binding).Error)
	holder := db.Begin()
	defer holder.Rollback()
	require.NoError(t, holder.Exec(`SELECT pg_advisory_xact_lock(814206122,100)`).Error)
	bounded, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	selected, err := repo.NextCollectionSampleBackfillBinding(bounded)
	require.NoError(t, err)
	require.Empty(t, selected.ID)
	require.NoError(t, holder.Commit().Error)
	selected, err = repo.NextCollectionSampleBackfillBinding(ctx)
	require.NoError(t, err)
	require.Equal(t, binding, selected.ID)
}

func TestConcurrentBackfillBindingSelectionDoesNotDeadlock(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	binding := uuid.NewString()
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_binding(id,policy) VALUES(?::uuid,?::jsonb)`, binding, mappedBackfillPolicy).Error)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_backfill_batch(binding_id,collection_id,generation,identities)
		VALUES(?::uuid,'collection',pg_current_xact_id(),'[{"recordId":"point","time":1}]'::jsonb)`, binding).Error)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	const workers, iterations = 8, 200
	var selected atomic.Int64
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	start := make(chan struct{})
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for range iterations {
				result, err := repo.NextCollectionSampleBackfillBinding(ctx)
				if err != nil {
					errs <- err
					return
				}
				if result.ID != "" {
					selected.Add(1)
				}
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	require.NoError(t, ctx.Err())
	require.Positive(t, selected.Load())
}

func TestBackfillBatchSelectionRevisitsOldestUnderBacklog(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	binding := uuid.NewString()
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_binding(id,policy) VALUES(?::uuid,'{}'::jsonb)`, binding).Error)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_backfill_batch(binding_id,collection_id,generation,identities)
		SELECT ?::uuid,'collection',pg_current_xact_id(),jsonb_build_array(jsonb_build_object('recordId','point-'||n,'time',n))
		FROM generate_series(1,128) n ORDER BY n`, binding).Error)
	var oldest int64
	require.NoError(t, db.Raw(`SELECT min(id) FROM public.uns_collection_storage_sample_backfill_batch WHERE binding_id=?::uuid`, binding).Scan(&oldest).Error)
	require.NoError(t, db.Exec(`UPDATE public.uns_collection_storage_sample_backfill_batch SET last_scan_at=clock_timestamp() WHERE id=?`, oldest).Error)
	found := false
	for range 32 {
		require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
			batch, err := repo.LockCollectionSampleBackfillBatch(tx, binding)
			if err != nil {
				return err
			}
			if batch.ID == oldest {
				found = true
			}
			return repo.RotateCollectionSampleBackfillBatch(tx, binding, batch.ID)
		}))
		if found {
			break
		}
	}
	require.True(t, found, "the oldest batch must be retried within a bounded number of selections")
}

func TestBackfillBatchFirstUsesOldestPendingRegistration(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	binding := uuid.NewString()
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_binding(id,policy) VALUES(?::uuid,'{}'::jsonb)`, binding).Error)
	first, err := repo.CollectionSampleBackfillBatchFirst(ctx, binding)
	require.NoError(t, err)
	require.False(t, first)
	registered := time.Now().UTC().Truncate(time.Microsecond)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_backfill_batch(binding_id,collection_id,generation,identities,registered_at)
		VALUES(?::uuid,'collection',pg_current_xact_id(),'[{"recordId":"a","time":1}]'::jsonb,?)`, binding, registered).Error)
	first, err = repo.CollectionSampleBackfillBatchFirst(ctx, binding)
	require.NoError(t, err)
	require.True(t, first)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_backfill(binding_id,collection_id,record_id,sample_time,generation,registered_at)
		VALUES(?::uuid,'collection','point',now(),pg_current_xact_id(),?)`, binding, registered.Add(time.Second)).Error)
	first, err = repo.CollectionSampleBackfillBatchFirst(ctx, binding)
	require.NoError(t, err)
	require.True(t, first, "an older batch must not wait behind newer markers")
	require.NoError(t, db.Exec(`UPDATE public.uns_collection_storage_sample_backfill SET registered_at=? WHERE binding_id=?::uuid`, registered, binding).Error)
	first, err = repo.CollectionSampleBackfillBatchFirst(ctx, binding)
	require.NoError(t, err)
	require.False(t, first, "equal timestamps prefer markers consistently")
	require.NoError(t, db.Exec(`UPDATE public.uns_collection_storage_sample_backfill SET registered_at=? WHERE binding_id=?::uuid`, registered.Add(-time.Second), binding).Error)
	first, err = repo.CollectionSampleBackfillBatchFirst(ctx, binding)
	require.NoError(t, err)
	require.False(t, first)
}
