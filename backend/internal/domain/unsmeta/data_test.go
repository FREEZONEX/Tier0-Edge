package unsmeta_test

// 原生 Record/Sample 写入与事件同事务；无变化和幂等样本不会重复发事件。
import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestNativeMetadataWritesEventsAndRollback(t *testing.T) {
	store, _, collectionID := programFixture(t)
	ctx := context.Background()
	s := unsmeta.New()
	row, err := s.SaveRecord(ctx, collectionID, "machine", 0, map[string]any{"value": 1})
	require.NoError(t, err)
	require.EqualValues(t, 2, metadataEvents(t, store))
	unchanged, err := s.SaveRecord(ctx, collectionID, "machine", row.Revision, map[string]any{"value": 1})
	require.NoError(t, err)
	require.Equal(t, row.Revision, unchanged.Revision)
	require.EqualValues(t, 2, metadataEvents(t, store))
	_, err = s.SaveRecord(ctx, collectionID, "machine", 0, map[string]any{"value": 9})
	require.ErrorIs(t, err, repo.ErrConflict)
	input := []unsmeta.SampleInput{{RecordID: "machine", Time: time.Now().UnixMilli(), Data: map[string]any{"value": 2}}}
	result, err := s.AppendSamples(ctx, collectionID, input)
	require.NoError(t, err)
	require.EqualValues(t, 1, result["inserted"])
	require.EqualValues(t, 4, metadataEvents(t, store))
	result, err = s.AppendSamples(ctx, collectionID, input)
	require.NoError(t, err)
	require.EqualValues(t, 1, result["replayed"])
	require.EqualValues(t, 4, metadataEvents(t, store))
	input[0].Data["value"] = 3
	result, err = s.AppendSamples(ctx, collectionID, input)
	require.NoError(t, err)
	require.EqualValues(t, 1, result["replayed"])
	require.NoError(t, store.UnsDB().Exec(`CREATE FUNCTION public.reject_native_event() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'reject data write'; RETURN NEW; END $$; CREATE TRIGGER reject_native_event BEFORE INSERT ON public.uns_record FOR EACH ROW EXECUTE FUNCTION public.reject_native_event(); CREATE TRIGGER reject_native_sample BEFORE INSERT ON public.uns_sample FOR EACH ROW EXECUTE FUNCTION public.reject_native_event()`).Error)
	_, err = s.SaveRecord(ctx, collectionID, "new-record", 0, map[string]any{"value": 5})
	require.Error(t, err)
	_, err = repo.NewUnsMetaRepo(ctx).Record(ctx, collectionID, "new-record")
	require.ErrorIs(t, err, repo.ErrNotFound)
	input[0].Time++
	_, err = s.AppendSamples(ctx, collectionID, input)
	require.Error(t, err)
	var count int64
	require.NoError(t, store.UnsDB().Model(&repo.UnsSample{}).Count(&count).Error)
	require.EqualValues(t, 1, count)
	require.EqualValues(t, 4, metadataEvents(t, store))
}

// PG jsonb 的空格和指数展开不应回滚整页；协议无法承载的单项保留本地代次并显式隔离。
func TestMirroredSampleBackfillJSONBRepresentationBoundaries(t *testing.T) {
	t.Setenv("SOURCE_STREAM_MIRROR_WINDOW", "0")
	store, _, _ := programFixture(t)
	ctx, service := context.Background(), unsmeta.New()
	db := store.UnsDB()
	collection, err := service.Save(ctx, "", "collection", 0, unsmeta.Document{Name: "Replay boundaries", RecordSchema: &unsmeta.Schema{Type: "object"}, SampleSchema: &unsmeta.Schema{Type: "object"}})
	require.NoError(t, err)
	_, err = service.SaveRecord(ctx, collection.ID, "point", 0, map[string]any{})
	require.NoError(t, err)
	require.NoError(t, repo.SaveGlobalStorage(db, repo.GlobalStoragePolicy{ID: "edge", Mode: "both", CenterID: "center", Revision: 1}))
	require.NoError(t, repo.SaveStorageSyncScope(db, repo.StorageSyncScope{ID: "edge", Mode: "selected", CollectionIDs: []string{collection.ID}, Revision: 1}))
	require.NoError(t, db.Create(&repo.StorageCollectionMapping{CollectionID: collection.ID, CenterID: "center", TargetCollectionID: "target", SourceRevision: collection.Revision}).Error)
	require.NoError(t, repo.NewStorageOutboxRepo(db).EnqueueOutbox(ctx, repo.OutboxEvent{EventID: "boundary-capacity", EventType: repo.CollectionStorageEvent, AggregateID: "seed", Payload: json.RawMessage(`{}`)}))
	require.NoError(t, db.Exec(`UPDATE uns_storage_queue_budget SET max_events=1 WHERE budget_id='collection-storage'`).Error)
	base := time.Now().UnixMilli()
	spaced := map[string]any{"padding": ""}
	for i := 0; i < 1000; i++ {
		spaced[fmt.Sprintf("n%04d", i)] = i
	}
	initial, err := json.Marshal(unsmeta.IngestValue{RecordID: "point", Sample: spaced, Time: base})
	require.NoError(t, err)
	spaced["padding"] = strings.Repeat("x", repo.MaxCollectionStorageValueBytes-len(initial))
	exponents := func(count int) map[string]any {
		data := map[string]any{}
		for i := 0; i < count; i++ {
			data[fmt.Sprintf("n%02d", i)] = json.Number("1e100000")
		}
		return data
	}
	samples := []unsmeta.SampleInput{
		{RecordID: "point", Time: base, Data: spaced},
		{RecordID: "point", Time: base + 1, Data: exponents(3)},
		{RecordID: "point", Time: base + 2, Data: exponents(32)},
		{RecordID: "point", Time: base + 3, Data: map[string]any{"value": 1}},
	}
	for _, sample := range samples {
		raw, err := json.Marshal(unsmeta.IngestValue{RecordID: sample.RecordID, Sample: sample.Data, Time: sample.Time})
		require.NoError(t, err)
		require.LessOrEqual(t, len(raw), repo.MaxCollectionStorageValueBytes)
	}
	// Each public append request stays within its own 256 KiB parser budget.
	for _, sample := range samples {
		response, err := service.AppendSamples(ctx, collection.ID, []unsmeta.SampleInput{sample})
		require.NoError(t, err)
		require.EqualValues(t, 1, response["inserted"])
	}
	var sizes []int
	require.NoError(t, db.Raw(`SELECT octet_length(data::text) FROM uns_sample WHERE collection_id=? ORDER BY time`, collection.ID).Scan(&sizes).Error)
	require.Len(t, sizes, 4)
	require.Greater(t, sizes[0], repo.MaxCollectionStorageValueBytes)
	require.Greater(t, sizes[1], repo.MaxCollectionStorageValueBytes)
	require.Less(t, sizes[1], 2*1024*1024)
	require.Greater(t, sizes[2], 2*1024*1024)
	t.Logf("stored JSONB bytes: whitespace=%d, exponent=%d, over-page exponent=%d", sizes[0], sizes[1], sizes[2])
	require.NoError(t, repo.NewStorageOutboxRepo(db).MarkOutboxDone(ctx, "boundary-capacity"))
	require.NoError(t, db.Exec(`UPDATE uns_storage_queue_budget SET max_events=100 WHERE budget_id='collection-storage'`).Error)
	n, err := unsmeta.ReplayCollectionStorageSamples(ctx, 256)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	var parked []struct {
		Status, LastError string
		Generation        string
	}
	require.NoError(t, db.Raw(`SELECT status,last_error,generation::text FROM uns_collection_storage_sample_backfill WHERE collection_id=? ORDER BY sample_time`, collection.ID).Scan(&parked).Error)
	require.Len(t, parked, 2)
	for _, row := range parked {
		require.Equal(t, "oversized", row.Status)
		require.Equal(t, "SOURCE_SAMPLE_EXCEEDS_REPLAY_LIMIT", row.LastError)
		require.NotEmpty(t, row.Generation)
	}
	var events []repo.OutboxEvent
	require.NoError(t, db.Table("uns_collection_storage_outbox").Where("status='pending'").Order("id").Find(&events).Error)
	require.Len(t, events, 2)
	for _, event := range events {
		var delivery repo.CollectionStorageDelivery
		require.NoError(t, json.Unmarshal(event.Payload, &delivery))
		// Ordinary transport encoding strips JSONB spaces before the unchanged
		// center-side 256 KiB limit is applied; no numeric rounding is introduced.
		wire, err := json.Marshal(delivery)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(wire, &delivery))
		require.LessOrEqual(t, len(delivery.Value), repo.MaxCollectionStorageValueBytes)
	}
	var outstanding int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM uns_collection_storage_sample_backfill b JOIN uns_sample s
	 ON s.edge_storage_binding_id=b.binding_id AND s.collection_id=b.collection_id AND s.record_id=b.record_id
	 AND s.time=b.sample_time AND s.edge_retention_generation=b.generation WHERE b.collection_id=?`, collection.ID).Scan(&outstanding).Error)
	require.EqualValues(t, 2, outstanding)
	var confirmed int64
	require.NoError(t, db.Table("uns_edge_sample_retention_delivery").Where("collection_id=? AND confirmed_at IS NOT NULL", collection.ID).Count(&confirmed).Error)
	require.Zero(t, confirmed)
	n, err = unsmeta.ReplayCollectionStorageSamples(ctx, 256)
	require.NoError(t, err)
	require.Zero(t, n)
}

func TestAppendMirroredSamplesBatchIsAtomicAndIdempotent(t *testing.T) {
	store, _, collectionID := programFixture(t)
	ctx := context.Background()
	service := unsmeta.New()
	_, err := service.SaveRecord(ctx, collectionID, "sensor", 0, map[string]any{"value": 0})
	require.NoError(t, err)
	collection, err := repo.NewUnsMetaRepo(ctx).Get(ctx, collectionID, false, "collection")
	require.NoError(t, err)
	require.NoError(t, repo.SaveGlobalStorage(store.UnsDB(), repo.GlobalStoragePolicy{ID: "edge", Mode: "both", CenterID: "center", Revision: 1}))
	require.NoError(t, repo.SaveStorageSyncScope(store.UnsDB(), repo.StorageSyncScope{ID: "edge", Mode: "selected", CollectionIDs: []string{collectionID}, Revision: 1}))
	require.NoError(t, store.UnsDB().Create(&repo.StorageCollectionMapping{CollectionID: collectionID, CenterID: "center", TargetCollectionID: "target", SourceRevision: collection.Revision}).Error)
	now := time.Now().UnixMilli()
	first := unsmeta.SampleInput{RecordID: "sensor", Time: now, Data: map[string]any{"value": 1}}
	second := unsmeta.SampleInput{RecordID: "sensor", Time: now + 1, Data: map[string]any{"value": 2}}
	input := []unsmeta.SampleInput{first, second, second}
	response, err := service.AppendSamples(ctx, collectionID, input)
	require.NoError(t, err)
	require.Equal(t, 2, response["inserted"])
	response, err = service.AppendSamples(ctx, collectionID, input)
	require.NoError(t, err)
	require.Equal(t, 0, response["inserted"])
	newSample := unsmeta.SampleInput{RecordID: "sensor", Time: now + 2, Data: map[string]any{"value": 3}}
	second.Data = map[string]any{"value": 99}
	_, err = service.AppendSamples(ctx, collectionID, []unsmeta.SampleInput{newSample, second})
	require.ErrorIs(t, err, repo.ErrConflict)
	var count int64
	require.NoError(t, store.UnsDB().Table("uns_collection_storage_outbox").Count(&count).Error)
	require.EqualValues(t, 2, count)
	require.NoError(t, store.UnsDB().Model(&repo.UnsSample{}).Count(&count).Error)
	require.EqualValues(t, 2, count)
}

// Queue/window overflow must preserve local commits and exact old destinations;
// retries, late timestamps, busy admission and lost ACKs cannot invent receipts.
func TestMirroredSampleOverflowRecovery(t *testing.T) {
	for _, window := range []string{"0", "1"} {
		t.Run("window"+window, func(t *testing.T) {
			t.Setenv("SOURCE_STREAM_MIRROR_WINDOW", window)
			store, _, collectionID := programFixture(t)
			db, ctx, service := store.UnsDB(), context.Background(), unsmeta.New()
			_, err := service.SaveRecord(ctx, collectionID, "sensor", 0, map[string]any{"value": 0})
			require.NoError(t, err)
			base := time.Now().UnixMilli()
			lostAt := time.Now().AddDate(0, 0, -21).UnixMilli()
			input := func(at int64) unsmeta.SampleInput {
				return unsmeta.SampleInput{RecordID: "sensor", Time: at, Data: map[string]any{"value": at - base}}
			}
			_, err = service.AppendSamples(ctx, collectionID, []unsmeta.SampleInput{input(base - 20)})
			require.NoError(t, err)
			collection, err := repo.NewUnsMetaRepo(ctx).Get(ctx, collectionID, false, "collection")
			require.NoError(t, err)
			require.NoError(t, repo.SaveGlobalStorage(db, repo.GlobalStoragePolicy{ID: "edge", Mode: "both", CenterID: "center1", Revision: 1}))
			require.NoError(t, repo.SaveStorageSyncScope(db, repo.StorageSyncScope{ID: "edge", Mode: "selected", CollectionIDs: []string{collectionID}, Revision: 1}))
			require.NoError(t, db.Create(&repo.StorageCollectionMapping{CollectionID: collectionID, CenterID: "center1", TargetCollectionID: "target1", SourceRevision: collection.Revision}).Error)
			require.NoError(t, repo.NewStorageOutboxRepo(db).EnqueueOutbox(ctx, repo.OutboxEvent{EventID: "capacity-seed", EventType: repo.CollectionStorageEvent, AggregateID: "seed", Payload: json.RawMessage(`{}`)}))
			require.NoError(t, db.Exec(`UPDATE uns_storage_queue_budget SET max_events=1 WHERE budget_id='collection-storage'`).Error)
			batch := []unsmeta.SampleInput{input(base + 2), input(lostAt), input(base + 1)}
			response, err := service.AppendSamples(ctx, collectionID, batch)
			require.NoError(t, err)
			require.EqualValues(t, 3, response["inserted"])
			_, err = service.AppendSamples(ctx, collectionID, append(batch, input(base-20)))
			require.NoError(t, err)
			unregistered := input(base - 20)
			unregistered.Data = map[string]any{"value": 999}
			_, err = service.AppendSamples(ctx, collectionID, []unsmeta.SampleInput{unregistered})
			require.NoError(t, err) // Unselected history retains append's old-value semantics.
			conflicting := input(base + 2)
			conflicting.Data = map[string]any{"value": 999}
			_, err = service.AppendSamples(ctx, collectionID, []unsmeta.SampleInput{conflicting})
			require.ErrorIs(t, err, repo.ErrConflict) // A pending marker still fixes the original value.
			firstDuplicate, secondDuplicate := input(base+7), input(base+7)
			secondDuplicate.Data = map[string]any{"value": 999}
			_, err = service.AppendSamples(ctx, collectionID, []unsmeta.SampleInput{firstDuplicate, secondDuplicate})
			require.ErrorIs(t, err, repo.ErrConflict)
			var count int64
			require.NoError(t, db.Table("uns_collection_storage_sample_backfill").Count(&count).Error)
			require.EqualValues(t, 3, count)
			require.NoError(t, db.Table("uns_collection_storage_outbox").Count(&count).Error)
			require.EqualValues(t, 1, count)
			require.Error(t, db.Transaction(func(tx *gorm.DB) error {
				if err := tx.Exec(`SELECT set_config('public.collection_storage_write',?,true)`, collectionID).Error; err != nil {
					return err
				}
				return tx.Exec(`DELETE FROM uns_sample WHERE collection_id=? AND time=?`, collectionID, time.UnixMilli(lostAt)).Error
			}))
			// Byte capacity, independently of event capacity.
			require.NoError(t, db.Exec(`UPDATE uns_storage_queue_budget SET max_events=1000,max_bytes=1 WHERE budget_id='collection-storage'`).Error)
			_, err = service.AppendSamples(ctx, collectionID, []unsmeta.SampleInput{input(base + 3)})
			require.NoError(t, err)
			// The direct queue path must not wait for another admission transaction.
			t.Setenv("SOURCE_STREAM_MIRROR_WINDOW", "0")
			require.NoError(t, db.Exec(`UPDATE uns_storage_queue_budget SET max_bytes=1073741824 WHERE budget_id='collection-storage'`).Error)
			locker := db.Begin()
			require.NoError(t, locker.Error)
			require.NoError(t, locker.Exec(`SELECT 1 FROM uns_storage_queue_budget WHERE budget_id='collection-storage' FOR UPDATE`).Error)
			writeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			_, err = service.AppendSamples(writeCtx, collectionID, []unsmeta.SampleInput{input(base + 4)})
			cancel()
			require.NoError(t, locker.Rollback().Error)
			require.NoError(t, err)
			t.Setenv("SOURCE_STREAM_MIRROR_WINDOW", window)
			require.NoError(t, db.Exec(`UPDATE uns_storage_queue_budget SET max_events=1 WHERE budget_id='collection-storage'`).Error)
			// Stream pure Sample keeps its business receipt and recovery key atomic.
			committed, err := unsmeta.CommitSourceProgram(ctx, unsmeta.ProgramCommit{RunID: "overflow-source", StreamID: 10, VersionID: 1, EntryID: "sample", ReceivedAt: base + 5,
				Writes: []unsmeta.ProgramWrite{{CollectionID: collectionID, Value: unsmeta.IngestValue{RecordID: "sensor", Sample: map[string]any{"value": 5}, Time: base + 5}}}}, strings.Repeat("a", 64), func(*gorm.DB) error { return nil })
			require.NoError(t, err)
			require.True(t, committed)
			// Cancellation leaves old keys at the original destination; local history
			// and a later binding are never included by a broad time rescan.
			require.NoError(t, repo.SaveStorageSyncScope(db, repo.StorageSyncScope{ID: "edge", Mode: "selected", CollectionIDs: []string{}, Revision: 2}))
			_, err = service.AppendSamples(ctx, collectionID, []unsmeta.SampleInput{input(base + 100)})
			require.NoError(t, err)
			require.NoError(t, repo.SaveGlobalStorage(db, repo.GlobalStoragePolicy{ID: "edge", Mode: "both", CenterID: "center2", Revision: 2}))
			require.NoError(t, db.Model(&repo.StorageCollectionMapping{}).Where("collection_id=?", collectionID).Updates(map[string]any{"center_id": "center2", "target_collection_id": "target2"}).Error)
			require.NoError(t, repo.SaveStorageSyncScope(db, repo.StorageSyncScope{ID: "edge", Mode: "selected", CollectionIDs: []string{collectionID}, Revision: 3}))
			_, err = service.AppendSamples(ctx, collectionID, []unsmeta.SampleInput{input(base + 6)})
			require.NoError(t, err)
			// Simulate native drop_chunks, which bypasses row DELETE guards.
			require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
				var hypertable bool
				if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM pg_extension WHERE extname='timescaledb')`).Scan(&hypertable).Error; err != nil {
					return err
				}
				if hypertable {
					return tx.Exec(`SELECT drop_chunks('public.uns_sample',older_than=>?::timestamptz)`, time.Now().AddDate(0, 0, -14)).Error
				}
				if err := tx.Exec(`ALTER TABLE uns_sample DISABLE TRIGGER uns_sample_storage_backfill_guard`).Error; err != nil {
					return err
				}
				if err := tx.Exec(`SELECT set_config('public.collection_storage_write',?,true)`, collectionID).Error; err != nil {
					return err
				}
				if err := tx.Exec(`DELETE FROM uns_sample WHERE collection_id=? AND time=?`, collectionID, time.UnixMilli(lostAt)).Error; err != nil {
					return err
				}
				return tx.Exec(`ALTER TABLE uns_sample ENABLE TRIGGER uns_sample_storage_backfill_guard`).Error
			}))
			require.NoError(t, repo.NewStorageOutboxRepo(db).MarkOutboxDone(ctx, "capacity-seed"))
			seen := 0
			for attempt := 0; attempt < 20; attempt++ {
				n, err := unsmeta.ReplayCollectionStorageSamples(ctx, 256)
				require.NoError(t, err)
				require.LessOrEqual(t, n, 1) // A 1-row queue must still drain a larger replay page.
				var pending []repo.OutboxEvent
				require.NoError(t, db.Table("uns_collection_storage_outbox").Where("status='pending'").Find(&pending).Error)
				if len(pending) == 0 {
					continue
				}
				require.Len(t, pending, 1)
				var delivery repo.CollectionStorageDelivery
				require.NoError(t, json.Unmarshal(pending[0].Payload, &delivery))
				var value unsmeta.IngestValue
				require.NoError(t, json.Unmarshal(delivery.Value, &value))
				if value.Time == base+6 {
					require.Equal(t, "center2", delivery.Policy.CenterID)
				} else {
					require.Equal(t, "center1", delivery.Policy.CenterID)
				}
				// Without an ACK the key stays in outbox, with the same identity.
				again, err := unsmeta.ReplayCollectionStorageSamples(ctx, 256)
				require.NoError(t, err)
				require.Zero(t, again)
				pending[0].RetentionSampleConfirmed = true
				require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
					if err := repo.SaveEdgeSampleRetentionProofs(ctx, tx, pending); err != nil {
						return err
					}
					return repo.NewStorageOutboxRepo(tx).MarkOutboxDone(ctx, pending[0].EventID)
				}))
				seen++
			}
			require.Equal(t, 6, seen)
			require.NoError(t, db.Table("uns_collection_storage_sample_backfill").Where("status='missing' AND last_error='SOURCE_SAMPLE_MISSING'").Count(&count).Error)
			require.EqualValues(t, 1, count)
			require.NoError(t, db.Raw(`SELECT count(*) FROM uns_edge_sample_retention_delivery d JOIN uns_sample s ON s.collection_id=d.collection_id AND s.record_id=d.record_id AND s.time=d.sample_time WHERE d.confirmed_at IS NOT NULL AND d.generation=s.edge_retention_generation`).Scan(&count).Error)
			require.EqualValues(t, 6, count)
			require.NoError(t, db.Raw(`SELECT count(*) FROM uns_collection_storage_sample_backfill b JOIN uns_sample s
			 ON s.edge_storage_binding_id=b.binding_id AND s.collection_id=b.collection_id AND s.record_id=b.record_id
			 AND s.time=b.sample_time AND s.edge_retention_generation=b.generation`).Scan(&count).Error)
			require.Zero(t, count)
			// The old row keeps its generation and binding. Once the durable marker
			// is gone, the authorized retention writer can remove it normally.
			require.NoError(t, db.Table("uns_sample").Where("collection_id=? AND time=? AND edge_storage_binding_id IS NOT NULL", collectionID, time.UnixMilli(base+6)).Count(&count).Error)
			require.EqualValues(t, 1, count)
			require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
				if err := tx.Exec(`SELECT set_config('public.collection_storage_write',?,true)`, collectionID).Error; err != nil {
					return err
				}
				deleted := tx.Exec(`DELETE FROM uns_sample WHERE collection_id=? AND time=?`, collectionID, time.UnixMilli(base+6))
				require.EqualValues(t, 1, deleted.RowsAffected)
				return deleted.Error
			}))
			// Configuration loss is a DB error, while a locked existing row was
			// already verified above as a recoverable admission-busy condition.
			for _, table := range []string{"uns_storage_queue_budget", "uns_collection_storage_outbox_usage"} {
				attempt := db.Begin()
				require.NoError(t, attempt.Error)
				require.NoError(t, attempt.Exec("DELETE FROM "+table).Error)
				err := repo.CheckCollectionSampleAdmission(attempt, []json.RawMessage{json.RawMessage(`{}`)})
				require.Error(t, err)
				require.NotErrorIs(t, err, repo.ErrFleetQueueFull)
				require.NoError(t, attempt.Rollback().Error)
			}
			policy, err := repo.CollectionStorage(db, collectionID)
			require.NoError(t, err)
			require.ErrorIs(t, db.Transaction(func(tx *gorm.DB) error {
				return repo.MarkCollectionSampleBackfill(tx, policy, []repo.CollectionSampleReplayKey{{RecordID: "sensor", Time: base - 20}})
			}), repo.ErrConflict) // A pre-existing row cannot manufacture new-write recovery.
			require.ErrorIs(t, db.Transaction(func(tx *gorm.DB) error {
				return repo.MarkCollectionSampleBackfill(tx, policy, []repo.CollectionSampleReplayKey{{RecordID: "missing", Time: base + 1000}})
			}), repo.ErrConflict)
			// Once recovery handed the value to durable outbox, this temporary
			// guard must not keep rejecting an otherwise authorized deletion.
			require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
				if err := tx.Exec(`SELECT set_config('public.collection_storage_write',?,true)`, collectionID).Error; err != nil {
					return err
				}
				return tx.Exec(`DELETE FROM uns_sample WHERE collection_id=? AND time=?`, collectionID, time.UnixMilli(base+2)).Error
			}))
		})
	}
}
