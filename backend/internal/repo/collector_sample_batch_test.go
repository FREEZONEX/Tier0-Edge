// 覆盖 Collector Sample 批量预检、冲突返回契约，以及暂存篡改和未知触发器时的安全边界。
package repo_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestCollectorSampleBatchStagesCheckedKeys(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	created, err := unsmeta.New().CreateCollection(ctx, "", unsmeta.Document{Name: "Batch samples", RecordSchema: &unsmeta.Schema{Type: "object"}, SampleSchema: &unsmeta.Schema{Type: "object"}})
	require.NoError(t, err)
	collection := created["collection"].(repo.UnsMeta).ID
	for i := range 256 {
		_, err = unsmeta.New().SaveRecord(ctx, collection, fmt.Sprintf("point-%d", i), 0, map[string]any{})
		require.NoError(t, err)
	}
	policy := repo.CollectionStoragePolicy{CollectionID: collection, Mode: "both", CenterID: "center", Revision: 1}
	stamp := time.Now().UTC().Truncate(time.Millisecond)
	rows := make([]repo.UnsSample, 256)
	for i := range rows {
		rows[i] = repo.UnsSample{CollectionID: collection, RecordID: fmt.Sprintf("point-%d", i), Time: stamp, ReceivedAt: stamp, Data: []byte(`{}`)}
	}
	rollback := errors.New("rollback batch")
	err = repo.NewUnsMetaRepo(store.UnsDB()).SampleWriteTransaction(ctx, func(tx *gorm.DB) error {
		require.NoError(t, tx.Exec(`SELECT set_config('public.collection_storage_write',?,true)`, collection).Error)
		require.NoError(t, repo.PrepareUnsSampleWrites(tx, stamp))
		inserted, err := repo.InsertCollectorSamplesWithBackfill(tx, policy, rows)
		require.NoError(t, err)
		require.Nil(t, inserted)
		var count int64
		require.NoError(t, tx.Raw(`SELECT count(*) FROM public.uns_sample WHERE collection_id=? AND source_id IS NULL`, collection).Scan(&count).Error)
		require.EqualValues(t, 256, count)
		require.NoError(t, tx.Raw(`SELECT count(*) FROM public.uns_collection_storage_sample_backfill_batch b
			CROSS JOIN LATERAL jsonb_to_recordset(b.identities) AS k("recordId" text,"time" bigint)
			JOIN public.uns_sample s ON s.collection_id=b.collection_id AND s.record_id=k."recordId"
			 AND s.time=TIMESTAMPTZ 'epoch'+k."time"*interval '1 millisecond'
			 AND s.edge_storage_binding_id=b.binding_id AND s.edge_retention_generation=b.generation
			WHERE b.collection_id=?`, collection).Scan(&count).Error)
		require.EqualValues(t, 256, count)
		return rollback
	})
	require.ErrorIs(t, err, rollback)
}

func TestCollectorSampleBatchRejectsUncheckedKeys(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	created, err := unsmeta.New().CreateCollection(ctx, "", unsmeta.Document{Name: "Batch rejection", RecordSchema: &unsmeta.Schema{Type: "object"}, SampleSchema: &unsmeta.Schema{Type: "object"}})
	require.NoError(t, err)
	collection := created["collection"].(repo.UnsMeta).ID
	for i := range 128 {
		_, err = unsmeta.New().SaveRecord(ctx, collection, fmt.Sprintf("point-%d", i), 0, map[string]any{})
		require.NoError(t, err)
	}
	policy := repo.CollectionStoragePolicy{CollectionID: collection, Mode: "both", CenterID: "center", Revision: 1}
	stamp := time.Now().UTC().Truncate(time.Millisecond)
	rows := make([]repo.UnsSample, 128)
	for i := range rows {
		rows[i] = repo.UnsSample{CollectionID: collection, RecordID: fmt.Sprintf("point-%d", i), Time: stamp, ReceivedAt: stamp, Data: []byte(`{}`)}
	}
	rollback := errors.New("rollback rejection")
	err = repo.NewUnsMetaRepo(store.UnsDB()).SampleWriteTransaction(ctx, func(tx *gorm.DB) error {
		require.NoError(t, tx.Exec(`SELECT set_config('public.collection_storage_write',?,true)`, collection).Error)
		require.NoError(t, repo.PrepareUnsSampleWrites(tx, stamp))
		inserted, err := repo.InsertCollectorSamplesWithBackfill(tx, policy, rows)
		require.NoError(t, err)
		require.Nil(t, inserted)
		rows[0].Data = []byte(`{"changed":true}`)
		inserted, err = repo.InsertCollectorSamplesWithBackfill(tx, policy, rows)
		require.NoError(t, err)
		require.Equal(t, map[repo.SampleKey]bool{}, inserted)
		var markerCount int64
		require.NoError(t, tx.Raw(`SELECT (SELECT count(*) FROM public.uns_collection_storage_sample_backfill WHERE collection_id=?) +
			(SELECT COALESCE(sum(jsonb_array_length(identities)),0) FROM public.uns_collection_storage_sample_backfill_batch WHERE collection_id=?)`, collection, collection).Scan(&markerCount).Error)
		require.EqualValues(t, 128, markerCount)
		inserted, err = repo.InsertCollectorSamplesWithBackfill(tx, policy, rows[:2])
		require.NoError(t, err)
		require.Equal(t, map[repo.SampleKey]bool{}, inserted)
		mixed := append([]repo.UnsSample(nil), rows...)
		for i := 0; i < 64; i++ {
			mixed[i].Time = stamp.Add(time.Millisecond)
		}
		inserted, err = repo.InsertCollectorSamplesWithBackfill(tx, policy, mixed)
		require.NoError(t, err)
		require.Len(t, inserted, 64)
		for i := 0; i < 64; i++ {
			require.True(t, inserted[mixed[i].Key()])
		}
		require.NoError(t, tx.Raw(`SELECT (SELECT count(*) FROM public.uns_collection_storage_sample_backfill WHERE collection_id=?) +
			(SELECT COALESCE(sum(jsonb_array_length(identities)),0) FROM public.uns_collection_storage_sample_backfill_batch WHERE collection_id=?)`, collection, collection).Scan(&markerCount).Error)
		require.EqualValues(t, 192, markerCount)
		var pgErr *pgconn.PgError
		err = tx.Exec(`INSERT INTO public.uns_sample(collection_id,record_id,time,received_at,data) VALUES (?,?,?,?,'{}')`, collection, "missing-point", stamp.Add(time.Millisecond), stamp).Error
		require.ErrorAs(t, err, &pgErr)
		require.Equal(t, "23503", pgErr.Code)
		return rollback
	})
	require.ErrorIs(t, err, rollback)
}

func TestCollectorSampleBatchRejectsUncheckedRecordKey(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	created, err := unsmeta.New().CreateCollection(ctx, "", unsmeta.Document{Name: "Batch unchecked", RecordSchema: &unsmeta.Schema{Type: "object"}, SampleSchema: &unsmeta.Schema{Type: "object"}})
	require.NoError(t, err)
	collection := created["collection"].(repo.UnsMeta).ID
	for i := range 127 {
		_, err = unsmeta.New().SaveRecord(ctx, collection, fmt.Sprintf("point-%d", i), 0, map[string]any{})
		require.NoError(t, err)
	}
	policy := repo.CollectionStoragePolicy{CollectionID: collection, Mode: "both", CenterID: "center", Revision: 1}
	stamp := time.Now().UTC().Truncate(time.Millisecond)
	rows := make([]repo.UnsSample, 128)
	for i := range rows {
		rows[i] = repo.UnsSample{CollectionID: collection, RecordID: fmt.Sprintf("point-%d", i), Time: stamp, ReceivedAt: stamp, Data: []byte(`{}`)}
	}
	err = repo.NewUnsMetaRepo(store.UnsDB()).SampleWriteTransaction(ctx, func(tx *gorm.DB) error {
		require.NoError(t, tx.Exec(`SELECT set_config('public.collection_storage_write',?,true)`, collection).Error)
		require.NoError(t, repo.PrepareUnsSampleWrites(tx, stamp))
		_, err := repo.InsertCollectorSamplesWithBackfill(tx, policy, rows)
		return err
	})
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "23503", pgErr.Code)
	var count int64
	require.NoError(t, store.UnsDB().Model(&repo.UnsSample{}).Where("collection_id=?", collection).Count(&count).Error)
	require.Zero(t, count)
}

func TestCollectorSampleBatchFallsBackForUnknownTrigger(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	created, err := unsmeta.New().CreateCollection(ctx, "", unsmeta.Document{Name: "Batch fallback", RecordSchema: &unsmeta.Schema{Type: "object"}, SampleSchema: &unsmeta.Schema{Type: "object"}})
	require.NoError(t, err)
	collection := created["collection"].(repo.UnsMeta).ID
	for i := range 128 {
		_, err = unsmeta.New().SaveRecord(ctx, collection, fmt.Sprintf("point-%d", i), 0, map[string]any{})
		require.NoError(t, err)
	}
	policy := repo.CollectionStoragePolicy{CollectionID: collection, Mode: "both", CenterID: "center", Revision: 1}
	stamp := time.Now().UTC().Truncate(time.Millisecond)
	rows := make([]repo.UnsSample, 128)
	for i := range rows {
		rows[i] = repo.UnsSample{CollectionID: collection, RecordID: fmt.Sprintf("point-%d", i), Time: stamp, ReceivedAt: stamp, Data: []byte(`{}`)}
	}
	require.NoError(t, store.UnsDB().Exec(`CREATE FUNCTION public.reject_collector_batch_test() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
		 IF public.collector_sample_batch_scope(NEW.collection_id,NEW.source_id) THEN
		  RAISE EXCEPTION 'collector batch scope reached an unknown trigger' USING ERRCODE='23514';
		 END IF;
		 RETURN NEW;
		END $$;
		CREATE TRIGGER reject_collector_batch_test BEFORE INSERT ON public.uns_sample
		FOR EACH ROW EXECUTE FUNCTION public.reject_collector_batch_test()`).Error)
	err = repo.NewUnsMetaRepo(store.UnsDB()).SampleWriteTransaction(ctx, func(tx *gorm.DB) error {
		require.NoError(t, tx.Exec(`SELECT set_config('public.collection_storage_write',?,true)`, collection).Error)
		require.NoError(t, repo.PrepareUnsSampleWrites(tx, stamp))
		inserted, err := repo.InsertCollectorSamplesWithBackfill(tx, policy, rows)
		require.NoError(t, err)
		require.Nil(t, inserted)
		var count int64
		require.NoError(t, tx.Raw(`SELECT count(*) FROM public.uns_sample WHERE collection_id=? AND source_id IS NULL`, collection).Scan(&count).Error)
		require.EqualValues(t, 128, count)
		return nil
	})
	require.NoError(t, err)
}
