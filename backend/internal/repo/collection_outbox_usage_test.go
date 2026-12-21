// 验证 Collection 待传额度迁移回填，以及入队、领取、确认和回滚后的精确计数。
package repo_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestCollectionOutboxUsageTracksTransactionalChanges(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	ctx := context.Background()
	// This fixture checks queue accounting independently of the upload clock.
	_, saved, err := repo.SaveStorageUploadPolicy(ctx, 0, repo.StorageUploadConfig{Mode: repo.StorageUploadImmediate})
	require.NoError(t, err)
	require.True(t, saved)
	outbox := repo.NewStorageOutboxRepo(db)
	event := func(id string) repo.OutboxEvent {
		return repo.OutboxEvent{EventID: id, EventType: repo.CollectionStorageEvent, AggregateID: "collection", Payload: []byte(`{"value": 123}`)}
	}
	check := func(tx *gorm.DB, eventCount int64) {
		t.Helper()
		var persisted, actual repo.FleetQueueUsage
		require.NoError(t, tx.Raw("SELECT events, bytes FROM public.uns_collection_storage_outbox_usage WHERE singleton").Scan(&persisted).Error)
		require.NoError(t, tx.Raw(`SELECT count(*) AS events, COALESCE(sum(octet_length(payload::text) + 512),0) AS bytes
			FROM public.uns_collection_storage_outbox WHERE status='pending'`).Scan(&actual).Error)
		require.Equal(t, eventCount, actual.Events)
		require.Equal(t, actual, persisted)
	}

	require.NoError(t, outbox.EnqueueOutboxBatch(ctx, []repo.OutboxEvent{event("first"), event("second")}))
	var tuned bool
	require.NoError(t, db.Raw(`SELECT 'fillfactor=60' = ANY(reloptions)
		FROM pg_class WHERE oid='public.uns_collection_storage_outbox'::regclass`).Scan(&tuned).Error)
	require.True(t, tuned)
	require.NoError(t, outbox.EnqueueOutbox(ctx, event("first")))
	check(db, 2)
	claimed, err := outbox.ClaimOutboxByTypes(ctx, "fixture", []string{repo.CollectionStorageEvent}, 2, 60_000)
	require.NoError(t, err)
	require.Len(t, claimed, 2)
	require.NoError(t, outbox.MarkOutboxRetry(ctx, "first", 1, 0, "retry"))
	require.NoError(t, outbox.UpdateOutboxPayload(ctx, "first", []byte(`{"value":123.00}`)))
	check(db, 2)
	require.NoError(t, outbox.MarkOutboxDone(ctx, "second"))
	check(db, 1)
	rollback := errors.New("rollback test transaction")
	require.ErrorIs(t, db.Transaction(func(tx *gorm.DB) error {
		require.NoError(t, repo.NewStorageOutboxRepo(tx).EnqueueOutbox(ctx, event("rollback")))
		check(tx, 2)
		return rollback
	}), rollback)
	check(db, 1)

	// Simulate the pre-migration schema around the populated outbox.
	require.NoError(t, db.Exec("DROP FUNCTION public.track_collection_storage_outbox_usage() CASCADE").Error)
	require.NoError(t, db.Exec("DROP FUNCTION public.track_collection_storage_pending_payload() CASCADE").Error)
	require.NoError(t, db.Exec("DROP TABLE public.uns_collection_storage_outbox_usage").Error)
	migration, err := os.ReadFile("migrations/versions/sink/V3.0.0_061__collection_outbox_usage.sql")
	require.NoError(t, err)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error { return tx.Exec(string(migration)).Error }))
	check(db, 1)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_storage_queue_budget(budget_id,max_events,max_deliveries,max_bytes)
		VALUES ('collection-storage',1,200000,1073741824) ON CONFLICT (budget_id) DO UPDATE SET max_events=1`).Error)
	require.ErrorIs(t, db.Transaction(func(tx *gorm.DB) error {
		return repo.CheckCollectionStorageAdmission(tx, 64)
	}), repo.ErrFleetQueueFull)
	require.NoError(t, db.Exec("DELETE FROM public.uns_collection_storage_outbox WHERE event_id='first'").Error)
	check(db, 0)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		return repo.CheckCollectionStorageAdmission(tx, 64)
	}))
	require.NoError(t, outbox.EnqueueOutbox(ctx, event("truncate")))
	require.NoError(t, db.Exec("TRUNCATE public.uns_collection_storage_outbox").Error)
	check(db, 0)

	require.NoError(t, db.Exec(`INSERT INTO public.uns_storage_policy(id,upload_mode,flush_interval_ms,upload_revision,upload_effective_at_ms)
		VALUES ('edge','periodic',60000,7,0) ON CONFLICT(id) DO UPDATE SET upload_mode='periodic',flush_interval_ms=60000,upload_revision=7`).Error)
	require.NoError(t, outbox.EnqueueOutboxBatch(ctx, []repo.OutboxEvent{event("insert-fallback")}))
	require.NoError(t, repo.NewUnsMetaRepo(ctx).SampleWriteTransaction(ctx, func(tx *gorm.DB) error {
		return repo.NewStorageOutboxRepo(tx).EnqueueSampleStorageOutboxBatch(ctx,
			[]repo.OutboxEvent{event("copy-first"), event("copy-second")})
	}))
	var withCadence int64
	require.NoError(t, db.Table("uns_collection_storage_outbox").
		Where("upload_policy_revision=7 AND release_at_ms=(next_retry_time / 60000 + 1) * 60000").Count(&withCadence).Error)
	require.EqualValues(t, 3, withCadence)
	check(db, 3)
}

// 批次共享租约、混合旧租约和当前Sample的代次/摘要校验均不能扩大ACK的确认范围。
func TestCollectionStorageBatchLeaseAccounting(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.Exec(`SET plan_cache_mode=force_generic_plan`).Error)
	createRetentionCollection(t, db, "batch-lease", "point")
	const members = 32
	base := time.Now().Add(-time.Minute).UnixMilli()
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`SELECT set_config('public.collection_storage_write','batch-lease',true)`).Error; err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO public.uns_sample(collection_id,record_id,time,received_at,data,quality)
		 SELECT 'batch-lease','point',TIMESTAMPTZ 'epoch'+(?::bigint+n)*interval '1 millisecond',statement_timestamp(),jsonb_build_object('value',n),''
		 FROM generate_series(1,?) AS n`, base, members).Error; err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO public.uns_collection_storage_outbox(event_id,event_type,aggregate_type,aggregate_id,payload,created_time)
		 SELECT 'batch-lease-'||n,'collection.storage.deliver','collection','batch-lease',
		 jsonb_build_object('eventId','batch-lease-'||n,'kind','sample','policy',
		 jsonb_build_object('mode','both','collectionId','batch-lease','targetCollectionId','center-copy','centerId','center'),
		 'value',jsonb_build_object('recordId','point','time',?::bigint+n,'sample',jsonb_build_object('value',n))),statement_timestamp()-interval '1 second'
		 FROM generate_series(1,?) AS n`, base, members).Error; err != nil {
			return err
		}
		return tx.Exec(`INSERT INTO public.uns_edge_sample_retention_delivery(event_id,collection_id,record_id,sample_time,generation,digest,admitted_at)
		 SELECT 'batch-lease-'||row_number() OVER(ORDER BY time),collection_id,record_id,time,edge_retention_generation,
		 public.edge_sample_retention_digest(data,quality),received_at FROM public.uns_sample WHERE collection_id='batch-lease'`).Error
	}))
	queue := repo.NewStorageOutboxRepo(db)
	policy := repo.CollectionStoragePolicy{CollectionID: "batch-lease", CenterID: "center", TargetCollectionID: "center-copy"}
	for seen := 0; seen < members; {
		events, err := queue.ClaimOutboxByTypes(ctx, "batch-lease", []string{repo.CollectionStorageEvent}, 16, 60000)
		require.NoError(t, err)
		require.Len(t, events, 16)
		blocked, err := repo.BlockedCollectionStorageEvents(ctx, policy, events)
		require.NoError(t, err)
		require.Empty(t, blocked)
		for i := range events {
			events[i].RetentionSampleConfirmed = true
		}
		if seen == 0 {
			rollback := errors.New("rollback lease boundary fixture")
			require.ErrorIs(t, db.Transaction(func(tx *gorm.DB) error {
				require.NoError(t, tx.Exec(`UPDATE public.uns_sample SET data='{"value":-1}',quality='Changed' WHERE collection_id='batch-lease' AND time=?`, time.UnixMilli(base+1)).Error)
				require.NoError(t, tx.Exec(`UPDATE public.uns_sample SET edge_retention_generation=pg_current_xact_id() WHERE collection_id='batch-lease' AND time=?`, time.UnixMilli(base+2)).Error)
				count, err := repo.NewStorageOutboxRepo(tx).CompleteClaimedOutboxBatch(ctx, events[:2])
				require.NoError(t, err)
				require.EqualValues(t, 2, count)
				var confirmed int64
				require.NoError(t, tx.Table("uns_edge_sample_retention_delivery").Where("confirmed_at IS NOT NULL").Count(&confirmed).Error)
				require.Zero(t, confirmed, "changed local data or generation cannot gain proof from the old ACK")
				return rollback
			}), rollback)
			mixed := []repo.OutboxEvent{events[0], events[1]}
			mixed[0].LockedBy = "mixed-stale"
			require.ErrorIs(t, db.Transaction(func(tx *gorm.DB) error {
				count, err := repo.NewStorageOutboxRepo(tx).CompleteClaimedOutboxBatch(ctx, mixed)
				require.NoError(t, err)
				require.EqualValues(t, 1, count)
				var confirmed int64
				require.NoError(t, tx.Table("uns_edge_sample_retention_delivery").Where("confirmed_at IS NOT NULL").Count(&confirmed).Error)
				require.EqualValues(t, 1, confirmed)
				return rollback
			}), rollback)
			unproven := []repo.OutboxEvent{events[0], events[1]}
			unproven[1].RetentionSampleConfirmed = false
			require.ErrorIs(t, db.Transaction(func(tx *gorm.DB) error {
				count, err := repo.NewStorageOutboxRepo(tx).CompleteClaimedOutboxBatch(ctx, unproven)
				require.NoError(t, err)
				require.EqualValues(t, 2, count)
				var confirmed int64
				require.NoError(t, tx.Table("uns_edge_sample_retention_delivery").Where("confirmed_at IS NOT NULL").Count(&confirmed).Error)
				require.EqualValues(t, 1, confirmed)
				return rollback
			}), rollback)
		}
		stale := events[0]
		stale.LockedBy = "stale-batch"
		count, err := queue.CompleteClaimedOutboxBatch(ctx, []repo.OutboxEvent{stale})
		require.NoError(t, err)
		require.Zero(t, count)
		count, err = queue.CompleteClaimedOutboxBatch(ctx, events)
		require.NoError(t, err)
		require.EqualValues(t, len(events), count)
		seen += len(events)
	}
	var confirmed int64
	require.NoError(t, db.Table("uns_edge_sample_retention_delivery").Where("confirmed_at IS NOT NULL").Count(&confirmed).Error)
	require.EqualValues(t, members, confirmed)
	var usage repo.FleetQueueUsage
	require.NoError(t, db.Table("uns_collection_storage_outbox_usage").Take(&usage).Error)
	require.Zero(t, usage.Events)
	require.Zero(t, usage.Bytes)
}

// Head租约保持旧Worker的FIFO屏障；迟提交的range内新成员不属于原领取集合。
func TestCollectionStorageHeadLeaseFencesOriginalMembers(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.Exec(`SET plan_cache_mode=force_generic_plan`).Error)
	seed := func() {
		t.Helper()
		require.NoError(t, db.Exec(`TRUNCATE public.uns_collection_storage_outbox RESTART IDENTITY`).Error)
		require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_outbox(id,event_id,event_type,aggregate_id,payload,created_time)
		 SELECT n,'head-'||n,'collection.storage.deliver','head-fence',jsonb_build_object('eventId','head-'||n,'kind','sample',
		 'policy',jsonb_build_object('mode','both','centerId','center','collectionId','source','targetCollectionId','target'),
		 'value',jsonb_build_object('recordId','point','time',1700000000000+n,'sample',jsonb_build_object('value',n))),statement_timestamp()-interval '1 second'
		 FROM generate_series(1,8) AS n WHERE n<>4`).Error)
	}
	late := func() {
		t.Helper()
		require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_outbox(id,event_id,event_type,aggregate_id,payload) VALUES(4,'late-hole','collection.storage.deliver','head-fence','{}')`).Error)
	}
	claim := func(q *repo.OutboxRepo) []repo.OutboxEvent {
		t.Helper()
		rows, err := q.ClaimOutboxByTypes(ctx, "fixture", []string{repo.CollectionStorageEvent}, 16, 60000)
		require.NoError(t, err)
		return rows
	}
	complete := func(q *repo.OutboxRepo, rows []repo.OutboxEvent, want int64) {
		t.Helper()
		n, err := q.CompleteClaimedOutboxBatch(ctx, rows)
		require.NoError(t, err)
		require.Equal(t, want, n)
	}
	for _, materialize := range []bool{false, true} {
		seed()
		q, old := repo.NewStorageOutboxRepo(db), repo.NewStorageOutboxRepo(db)
		q.PrefetchCollectionPages("center", 16)
		rows := claim(q)
		require.Len(t, rows, 7)
		for _, row := range rows {
			require.EqualValues(t, 1, row.HeadLeaseID)
		}
		require.Len(t, rows[0].HeadLeaseMembers, 7)
		var leased int64
		require.NoError(t, db.Table("uns_collection_storage_outbox").Where("locked_by<>''").Count(&leased).Error)
		require.EqualValues(t, 1, leased)
		require.Empty(t, claim(old))
		complete(q, rows[:1], 0)
		require.ErrorIs(t, q.MaterializeCollectionHeadLease(ctx, rows[:3]), repo.ErrConflict)
		require.ErrorIs(t, q.MarkClaimedOutboxRetry(ctx, rows[0], 1, 0, "retry"), repo.ErrConflict)
		require.ErrorIs(t, q.MarkClaimedCollectionStorageBatchDeferred(ctx, rows), repo.ErrConflict)
		require.ErrorIs(t, q.ReleaseClaimedStorageBatch(ctx, rows), repo.ErrConflict)
		require.ErrorIs(t, q.ParkCollectionStorageMembers(ctx, map[repo.CollectionMemberFailure][]repo.OutboxEvent{{Status: "rejected", Code: "CONFLICT", Scope: "collection"}: {rows[0]}}), repo.ErrConflict)
		complete(q, rows[1:3], 2)
		require.Empty(t, claim(old), "early tail ACK must leave the real head fencing every old worker")
		late()
		if materialize {
			prior := rows[0].LockedBy
			require.NoError(t, q.MaterializeCollectionHeadLease(ctx, rows))
			require.NotEqual(t, prior, rows[0].LockedBy)
			for _, row := range rows {
				require.Zero(t, row.HeadLeaseID)
			}
			var untouched repo.OutboxEvent
			require.NoError(t, db.Table("uns_collection_storage_outbox").Where("event_id='late-hole'").Take(&untouched).Error)
			require.Empty(t, untouched.LockedBy, "materialization cannot seize a late member just because its ID lies within the bounds")
			require.Empty(t, claim(old))
		}
		final := append([]repo.OutboxEvent{rows[0]}, rows[3:]...)
		complete(q, final, 5)
		remaining := claim(old)
		require.Len(t, remaining, 1)
		require.Equal(t, "late-hole", remaining[0].EventID)
	}
	// An expired/replaced actual head fences every old virtual tail ACK.
	seed()
	q, other := repo.NewStorageOutboxRepo(db), repo.NewStorageOutboxRepo(db)
	q.PrefetchCollectionPages("center", 16)
	stale := claim(q)
	require.NoError(t, db.Exec(`UPDATE public.uns_collection_storage_outbox SET locked_until_time=0 WHERE id=1`).Error)
	complete(q, stale[1:], 0)
	current := claim(other)
	require.Len(t, current, 7)
	complete(q, stale[1:], 0)
	require.ErrorIs(t, q.MaterializeCollectionHeadLease(ctx, stale), repo.ErrConflict)
	complete(other, current, 7)
	// Ordinary non-prefetch Collection claims keep their physical row leases.
	seed()
	physical := claim(repo.NewStorageOutboxRepo(db))
	require.Len(t, physical, 7)
	for _, row := range physical {
		require.Zero(t, row.HeadLeaseID)
	}
	var leased int64
	require.NoError(t, db.Table("uns_collection_storage_outbox").Where("locked_by<>''").Count(&leased).Error)
	require.EqualValues(t, 7, leased)
	seed()
	small := repo.NewStorageOutboxRepo(db)
	small.PrefetchCollectionPages("center", 2)
	smallRows := claim(small)
	require.Len(t, smallRows, 2)
	complete(small, smallRows, 2)
	// Even an enabled worker keeps shared Stream output on ordinary leases.
	require.NoError(t, db.Exec(`TRUNCATE public.uns_collection_storage_outbox RESTART IDENTITY`).Error)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_outbox(event_id,event_type,aggregate_id,payload,created_time)
	 SELECT 'stream-'||n,'stream.cloud-output.deliver','head-fence','{}',statement_timestamp()-interval '1 second' FROM generate_series(1,3) AS n`).Error)
	stream := repo.NewStorageOutboxRepo(db)
	stream.PrefetchCollectionPages("center", 16)
	streamRows, err := stream.ClaimOutboxByTypes(ctx, "stream", []string{repo.ProgramCloudOutputEvent}, 3, 60000)
	require.NoError(t, err)
	require.Len(t, streamRows, 3)
	for _, row := range streamRows {
		require.Zero(t, row.HeadLeaseID)
	}
}

// 不同尾页可同时持有live head共享锁；最终head确认和物化仍必须独占它。
func TestCollectionStorageHeadLeaseTailTransactionsShareHead(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(4)
	createRetentionCollection(t, db, "shared-head", "point")
	base := time.Now().UnixMilli()
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`SELECT set_config('public.collection_storage_write','shared-head',true)`).Error; err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO uns_sample(collection_id,record_id,time,received_at,data,quality)
		 SELECT 'shared-head','point',TIMESTAMPTZ 'epoch'+(?::bigint+n)*interval '1 millisecond',statement_timestamp(),jsonb_build_object('value',n),'' FROM generate_series(1,7)n`, base).Error; err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO uns_collection_storage_outbox(event_id,event_type,aggregate_id,payload,created_time)
		 SELECT 'shared-head-'||n,'collection.storage.deliver','shared-head',jsonb_build_object('eventId','shared-head-'||n,'kind','sample',
		 'policy',jsonb_build_object('mode','both','collectionId','shared-head','centerId','center','targetCollectionId','target'),
		 'value',jsonb_build_object('recordId','point','time',?::bigint+n,'sample',jsonb_build_object('value',n))),statement_timestamp()-interval '1 second' FROM generate_series(1,7)n`, base).Error; err != nil {
			return err
		}
		return tx.Exec(`INSERT INTO uns_edge_sample_retention_delivery(event_id,collection_id,record_id,sample_time,generation,digest,admitted_at)
		 SELECT 'shared-head-'||row_number() OVER(ORDER BY time),collection_id,record_id,time,edge_retention_generation,public.edge_sample_retention_digest(data,quality),received_at FROM uns_sample WHERE collection_id='shared-head'`).Error
	}))
	q := repo.NewStorageOutboxRepo(db)
	q.PrefetchCollectionPages("center", 16)
	rows, err := q.ClaimOutboxByTypes(ctx, "shared", []string{repo.CollectionStorageEvent}, 16, 60000)
	require.NoError(t, err)
	require.Len(t, rows, 7)
	require.NotZero(t, rows[0].HeadLeaseID)
	for i := range rows {
		rows[i].RetentionSampleConfirmed = true
	}
	rows[4].RetentionSampleConfirmed = false
	require.NoError(t, db.Exec(`CREATE FUNCTION probe_concurrent_tail() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM pg_advisory_xact_lock(73519); RETURN NEW; END $$`).Error)
	require.NoError(t, db.Exec(`CREATE TRIGGER probe_concurrent_tail BEFORE UPDATE ON uns_collection_storage_outbox FOR EACH ROW WHEN(OLD.event_id='shared-head-4' AND NEW.status='done') EXECUTE FUNCTION probe_concurrent_tail()`).Error)
	first := db.Begin()
	defer first.Rollback()
	n, err := repo.NewStorageOutboxRepo(first).CompleteClaimedOutboxBatch(ctx, rows[1:3])
	require.NoError(t, err)
	require.EqualValues(t, 2, n)
	type outcome struct {
		n   int64
		err error
	}
	finished := make(chan outcome, 1)
	tailCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	go func() { n, err := q.CompleteClaimedOutboxBatch(tailCtx, rows[3:5]); finished <- outcome{n, err} }()
	entered := false
	for deadline := time.Now().Add(5 * time.Second); !entered && time.Now().Before(deadline); {
		require.NoError(t, db.Raw(`SELECT EXISTS(SELECT 1 FROM pg_locks WHERE locktype='advisory' AND classid=0 AND objid=73519 AND database=(SELECT oid FROM pg_database WHERE datname=current_database()))`).Scan(&entered).Error)
		if !entered {
			time.Sleep(10 * time.Millisecond)
		}
	}
	require.True(t, entered, "second tail must reach its own row while the first tail holds the head lock")
	select {
	case result := <-finished:
		t.Fatalf("second tail passed the uncommitted usage counter: %+v", result)
	default:
	}
	finalCtx, stopFinal := context.WithTimeout(ctx, 200*time.Millisecond)
	n, err = q.CompleteClaimedOutboxBatch(finalCtx, rows[:1])
	stopFinal()
	// A plan may reject an incomplete window without evaluating/locking its
	// head at all. Either that zero result or the blocked lock timeout is safe.
	require.Zero(t, n)
	materializeCtx, stopMaterialize := context.WithTimeout(ctx, 200*time.Millisecond)
	err = q.MaterializeCollectionHeadLease(materializeCtx, rows)
	stopMaterialize()
	require.Error(t, err)
	require.NoError(t, first.Commit().Error)
	result := <-finished
	require.NoError(t, result.err)
	require.EqualValues(t, 2, result.n)
	var confirmed int64
	require.NoError(t, db.Table("uns_edge_sample_retention_delivery").Where("confirmed_at IS NOT NULL").Count(&confirmed).Error)
	require.EqualValues(t, 3, confirmed)
	final := append([]repo.OutboxEvent{rows[0]}, rows[5:]...)
	n, err = q.CompleteClaimedOutboxBatch(ctx, final)
	require.NoError(t, err)
	require.EqualValues(t, 3, n)
	require.NoError(t, db.Table("uns_edge_sample_retention_delivery").Where("confirmed_at IS NOT NULL").Count(&confirmed).Error)
	require.EqualValues(t, 6, confirmed)
	var unproven int64
	require.NoError(t, db.Table("uns_edge_sample_retention_delivery").Where("event_id='shared-head-5' AND confirmed_at IS NULL").Count(&unproven).Error)
	require.EqualValues(t, 1, unproven)
}

// 修理根项和子项在 pending 期间继续阻挡后继，直到真实 ACK 完成。
func TestCollectionStorageRepairPendingScopeBlocksUntilActualACK(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	policy := repo.CollectionStoragePolicy{CollectionID: "source", CenterID: "center", TargetCollectionID: "target", Mode: "both", Revision: 1}
	queue := repo.NewStorageOutboxRepo(db)
	insert := func(id, status, scope, record string) repo.OutboxEvent {
		t.Helper()
		kind := "sample"
		if status == "rejected" {
			kind = "upsert"
		}
		value, err := json.Marshal(map[string]any{"recordId": record, "record": map[string]any{"value": 1}, "sample": map[string]any{"value": 1}, "time": 1})
		require.NoError(t, err)
		payload, err := json.Marshal(repo.CollectionStorageDelivery{EventID: id, Kind: kind, Policy: policy, Value: value})
		require.NoError(t, err)
		require.NoError(t, db.Exec(`INSERT INTO uns_collection_storage_outbox(event_id,event_type,aggregate_type,aggregate_id,payload,status,blocking_scope,next_retry_time,release_at_ms)
		 VALUES (?,?,'collection','repair-barrier',?::jsonb,?,?,0,0)`, id, repo.CollectionStorageEvent, string(payload), status, scope).Error)
		row, err := queue.GetOutboxEvent(ctx, id)
		require.NoError(t, err)
		return row
	}
	blocked := func(members []repo.OutboxEvent, want map[string]string) {
		t.Helper()
		actual, err := repo.BlockedCollectionStorageEvents(ctx, policy, members)
		require.NoError(t, err)
		require.Equal(t, want, actual)
		other := policy
		other.CenterID = "another-center"
		foreign, err := repo.BlockedCollectionStorageEvents(ctx, other, members)
		require.NoError(t, err)
		require.Empty(t, foreign, "repair audit must not cross the frozen binding")
	}
	claim := func(count int) []repo.OutboxEvent {
		t.Helper()
		rows, err := queue.ClaimOutboxByTypes(ctx, "repair-barrier-worker", []string{repo.CollectionStorageEvent}, count, 60_000)
		require.NoError(t, err)
		require.Len(t, rows, count)
		return rows
	}
	complete := func(rows []repo.OutboxEvent) {
		t.Helper()
		count, err := queue.CompleteClaimedOutboxBatch(ctx, rows)
		require.NoError(t, err)
		require.EqualValues(t, len(rows), count)
	}
	root := insert("repair-root", "rejected", "record", "r1")
	descendant := insert("repair-descendant", "pending", "", "r1")
	healthy := insert("repair-healthy", "pending", "", "r2")
	members := claim(2) // A later lease can already be active when the DBA releases the root.
	blocked([]repo.OutboxEvent{descendant, healthy}, map[string]string{descendant.EventID: "record"})
	step, err := repo.ReplayCollectionStorageStep(ctx, db, root.EventID, policy, "admin", "center corrected", true)
	require.NoError(t, err)
	require.Equal(t, "released", step.State)
	pending, err := queue.GetOutboxEvent(ctx, root.EventID)
	require.NoError(t, err)
	require.Equal(t, "pending", pending.Status)
	blocked(members, map[string]string{descendant.EventID: "record"})
	// Parking must retain its existing fallback when the blocker is now pending:
	// release this child's lease and reconsider it after the parent's true ACK.
	require.NoError(t, queue.ParkCollectionStorageMembers(ctx, map[repo.CollectionMemberFailure][]repo.OutboxEvent{
		{Status: "blocked", Code: "DEPENDENCY_REJECTED", Scope: "record"}: {members[0]},
	}))
	child, err := queue.GetOutboxEvent(ctx, descendant.EventID)
	require.NoError(t, err)
	require.Equal(t, "pending", child.Status)
	require.Empty(t, child.LockedBy)
	blocked(members, map[string]string{descendant.EventID: "record"})
	repairedRoot := claim(1)
	require.Equal(t, root.EventID, repairedRoot[0].EventID)
	complete(repairedRoot)
	blocked(members, map[string]string{})
	complete(claim(1))
	complete(members[1:])
	// A subsequently released blocked child has its own audit identity and keeps
	// fencing grandchildren until ordinary receipt completion, just like the root.
	child = insert("repair-child", "blocked", "record", "r1")
	grandchild := insert("repair-grandchild", "pending", "", "r1")
	healthy = insert("repair-healthy-next", "pending", "", "r2")
	members = claim(2)
	blocked(members, map[string]string{grandchild.EventID: "record"})
	step, err = repo.ReplayCollectionStorageStep(ctx, db, root.EventID, policy, "admin", "center corrected", false)
	require.NoError(t, err)
	require.Equal(t, "released", step.State)
	require.Equal(t, child.EventID, step.EventID)
	blocked([]repo.OutboxEvent{grandchild, healthy}, map[string]string{grandchild.EventID: "record"})
	repairedChild := claim(1)
	require.Equal(t, child.EventID, repairedChild[0].EventID)
	complete(repairedChild)
	blocked(members, map[string]string{})
	complete(members)
}

// 重放保持原身份、原目的地、错误审计和逐项ACK顺序；预算/租约/其他坏父项均不能被越过。
func TestCollectionStorageRepairPreservesIdentityAndACKOrder(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	ctx := context.Background()
	policy := repo.CollectionStoragePolicy{CollectionID: "source", CenterID: "old-center", TargetCollectionID: "target", Mode: "both"}
	insert := func(id, status, scope, record string) {
		t.Helper()
		payload, err := json.Marshal(repo.CollectionStorageDelivery{EventID: id, Policy: policy, Kind: "upsert", Value: json.RawMessage(`{"recordId":"` + record + `","data":{"v":1}}`)})
		require.NoError(t, err)
		require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_outbox(event_id,event_type,aggregate_id,payload,status,last_error,blocking_scope) VALUES (?,?,?,?::jsonb,?,'SCHEMA_MISMATCH',?)`, id, repo.CollectionStorageEvent, "destination", string(payload), status, scope).Error)
	}
	insert("bad-root", "rejected", "collection", "r1")
	insert("child-1", "blocked", "collection", "r1")
	insert("child-2", "blocked", "collection", "r2")
	step := func(retry bool) repo.StorageRepairStep {
		t.Helper()
		value, err := repo.ReplayCollectionStorageStep(ctx, db, "bad-root", policy, "admin", "center fixed", retry)
		require.NoError(t, err)
		return value
	}
	wrong := policy
	wrong.CenterID = "new-center"
	_, err := repo.ReplayCollectionStorageStep(ctx, db, "bad-root", wrong, "admin", "fixed", true)
	require.ErrorIs(t, err, repo.ErrConflict)
	// Active leases and queue budgets are preserved, with no partial audit.
	require.NoError(t, db.Exec(`UPDATE public.uns_collection_storage_outbox SET locked_until_time=9223372036854775807 WHERE event_id='bad-root'`).Error)
	require.Equal(t, "waiting", step(true).State)
	require.NoError(t, db.Exec(`UPDATE public.uns_collection_storage_outbox SET locked_until_time=0 WHERE event_id='bad-root'`).Error)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_storage_queue_budget(budget_id,max_events,max_deliveries,max_bytes) VALUES ('collection-storage',1,200000,1) ON CONFLICT(budget_id) DO UPDATE SET max_bytes=1`).Error)
	_, err = repo.ReplayCollectionStorageStep(ctx, db, "bad-root", policy, "admin", "fixed", true)
	require.ErrorIs(t, err, repo.ErrFleetQueueFull)
	var count int64
	require.NoError(t, db.Model(&repo.StorageRepairAudit{}).Count(&count).Error)
	require.Zero(t, count)
	require.NoError(t, db.Exec(`UPDATE public.uns_storage_queue_budget SET max_bytes=1073741824 WHERE budget_id='collection-storage'`).Error)
	require.Equal(t, repo.StorageRepairStep{State: "released", EventID: "bad-root"}, step(true))
	require.Equal(t, "waiting", step(false).State)
	view, err := repo.InspectCollectionStorageRepair(ctx, db, "bad-root")
	require.NoError(t, err)
	require.Len(t, view.Audit, 1)
	require.Equal(t, "SCHEMA_MISMATCH", view.Audit[0].PriorError)
	require.JSONEq(t, string(view.Event.Payload), string(view.Audit[0].Payload))
	require.Equal(t, "old-center", policy.CenterID)
	// Only ordinary completion advances dependencies; the repair call itself
	// has not inserted any center receipt or local retention proof.
	require.NoError(t, db.Table("uns_collection_storage_receipt").Count(&count).Error)
	require.Zero(t, count)
	require.NoError(t, db.Exec(`UPDATE public.uns_collection_storage_outbox SET status='done',blocking_scope='' WHERE event_id='bad-root'`).Error)
	require.Equal(t, repo.StorageRepairStep{State: "released", EventID: "child-1"}, step(false))
	require.Equal(t, repo.StorageRepairStep{State: "waiting", EventID: "child-1"}, step(false))
	require.NoError(t, db.Exec(`UPDATE public.uns_collection_storage_outbox SET status='done' WHERE event_id='child-1'`).Error)
	require.Equal(t, repo.StorageRepairStep{State: "released", EventID: "child-2"}, step(false))
	require.NoError(t, db.Exec(`UPDATE public.uns_collection_storage_outbox SET status='done' WHERE event_id='child-2'`).Error)
	require.Equal(t, "done", step(false).State)
	// A separate rejected parent is never released by the original recovery.
	insert("other-bad", "rejected", "record", "r3")
	insert("other-child", "blocked", "record", "r3")
	require.Equal(t, repo.StorageRepairStep{State: "blocked", EventID: "other-child", BlockerID: "other-bad"}, step(false))
	// A new explicit repair invocation may retry the same original ID after
	// another center fix; the active invocation stops after renewed rejection.
	require.NoError(t, db.Exec(`UPDATE public.uns_collection_storage_outbox SET status='rejected',blocking_scope='collection' WHERE event_id='bad-root'`).Error)
	require.Equal(t, "rejected", step(false).State)
	require.Equal(t, "released", step(true).State)
	// Completion cleanup never erases historical errors or fabricates an ACK.
	require.NoError(t, db.Exec(`DELETE FROM public.uns_collection_storage_outbox WHERE event_id='bad-root'`).Error)
	view, err = repo.InspectCollectionStorageRepair(ctx, db, "bad-root")
	require.NoError(t, err)
	require.False(t, view.OutboxPresent)
	require.Equal(t, "notPresent", view.Event.Status)
	require.Equal(t, "SCHEMA_MISMATCH", view.Event.LastError)
	_, err = repo.ReplayCollectionStorageStep(ctx, db, "bad-root", policy, "admin", "fixed", true)
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)
	// A Record repair stays within its Record and frozen binding. A concurrent
	// administrator cannot steal a row held by another short repair transaction.
	insert("record-root", "rejected", "record", "r4")
	insert("record-child", "blocked", "record", "r4")
	insert("unrelated-child", "blocked", "record", "r5")
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		require.NoError(t, tx.Exec(`SELECT 1 FROM public.uns_collection_storage_outbox WHERE event_id='record-root' FOR UPDATE`).Error)
		_, err = repo.ReplayCollectionStorageStep(ctx, db, "record-root", policy, "other-admin", "concurrent", true)
		require.Error(t, err)
		return nil
	}))
	value, err := repo.ReplayCollectionStorageStep(ctx, db, "record-root", policy, "admin", "fixed", true)
	require.NoError(t, err)
	require.Equal(t, "released", value.State)
	require.NoError(t, db.Exec(`UPDATE public.uns_collection_storage_outbox SET status='done' WHERE event_id='record-root'`).Error)
	value, err = repo.ReplayCollectionStorageStep(ctx, db, "record-root", policy, "admin", "fixed", false)
	require.NoError(t, err)
	require.Equal(t, "record-child", value.EventID)
	require.NoError(t, db.Exec(`UPDATE public.uns_collection_storage_outbox SET status='done' WHERE event_id='record-child'`).Error)
	value, err = repo.ReplayCollectionStorageStep(ctx, db, "record-root", policy, "admin", "fixed", false)
	require.NoError(t, err)
	require.Equal(t, "done", value.State)
	var unrelated repo.StorageRepairRow
	require.NoError(t, db.Table("uns_collection_storage_outbox").Where("event_id='unrelated-child'").Take(&unrelated).Error)
	require.Equal(t, "blocked", unrelated.Status)
}

func TestCollectionStorageWindowAndOutboxShareBudget(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	require.NoError(t, db.Exec(`UPDATE public.uns_storage_queue_budget SET max_events=1 WHERE budget_id='collection-storage'`).Error)
	body := []byte(`{"samples":[{"recordId":"point","time":1}]}`)
	usage := repo.FleetQueueUsage{Events: 1, Bytes: 4096}
	windowID := uuid.NewString()
	holder := db.Begin()
	require.NoError(t, holder.Error)
	require.NoError(t, repo.EnqueueCollectionStorageWindow(ctx, holder, "budget-test", uuid.NewString(), body, usage))
	require.ErrorIs(t, db.Transaction(func(tx *gorm.DB) error {
		return repo.CheckCollectionSampleAdmission(tx, []json.RawMessage{json.RawMessage(`{}`)})
	}), repo.ErrFleetQueueFull, "a concurrent window reservation must fence Sample admission")
	require.NoError(t, holder.Rollback().Error)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		return repo.EnqueueCollectionStorageWindow(ctx, tx, "budget-test", windowID, body, usage)
	}))
	require.ErrorIs(t, db.Transaction(func(tx *gorm.DB) error {
		return repo.CheckCollectionSampleAdmission(tx, []json.RawMessage{json.RawMessage(`{}`)})
	}), repo.ErrFleetQueueFull)
	require.ErrorIs(t, db.Transaction(func(tx *gorm.DB) error {
		return repo.CheckCollectionStorageAdmission(tx, 2)
	}), repo.ErrFleetQueueFull)
	require.NoError(t, db.Exec(`DELETE FROM public.uns_collection_storage_window WHERE window_id=?::uuid`, windowID).Error)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		if err := repo.CheckCollectionStorageAdmission(tx, 2); err != nil {
			return err
		}
		return repo.NewStorageOutboxRepo(tx).EnqueueOutbox(ctx, repo.OutboxEvent{EventID: "budget-outbox", EventType: repo.CollectionStorageEvent, Payload: json.RawMessage(`{}`)})
	}))
	require.ErrorIs(t, db.Transaction(func(tx *gorm.DB) error {
		return repo.EnqueueCollectionStorageWindow(ctx, tx, "budget-test", uuid.NewString(), body, usage)
	}), repo.ErrFleetQueueFull)
}
