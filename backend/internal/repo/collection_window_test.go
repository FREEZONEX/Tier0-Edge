// 验证镜像窗口意图的落库、按 id 顺序租约、失败重试、完成互斥与租约释放。
package repo_test

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func stageWindow(t *testing.T, ctx context.Context, db *gorm.DB, collection string) string {
	t.Helper()
	windowID := uuid.NewString()
	require.NoError(t, repo.EnqueueCollectionStorageWindow(ctx, db, collection, windowID, []byte(`{"samples":[]}`)))
	return windowID
}

func TestCollectionStorageWindowClaimRetryAndFinish(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	ctx := context.Background()
	first := stageWindow(t, ctx, db, "collection-a")
	second := stageWindow(t, ctx, db, "collection-a")
	other := stageWindow(t, ctx, db, "collection-b")

	// One claim leases the oldest window of each Collection, in id order.
	claimed, err := repo.ClaimCollectionStorageWindows(ctx, "tester", 4, time.Minute.Milliseconds())
	require.NoError(t, err)
	require.Len(t, claimed, 2)
	require.Equal(t, first, claimed[0].WindowID)
	require.Equal(t, other, claimed[1].WindowID)

	// A live lease hides the row from another claimant; the queued successor is
	// still fenced behind its own Collection head.
	again, err := repo.ClaimCollectionStorageWindows(ctx, "other", 4, time.Minute.Milliseconds())
	require.NoError(t, err)
	require.Empty(t, again)

	// Finishing the head frees exactly its Collection's next window.
	require.NoError(t, repo.FinishCollectionStorageWindow(ctx, claimed[0], time.Now()))
	require.ErrorIs(t, repo.FinishCollectionStorageWindow(ctx, claimed[0], time.Now()), repo.ErrConflict)
	next, err := repo.ClaimCollectionStorageWindows(ctx, "tester", 4, time.Minute.Milliseconds())
	require.NoError(t, err)
	require.Len(t, next, 1)
	require.Equal(t, second, next[0].WindowID)

	// A failed expansion returns the intent with backoff and no lease.
	require.NoError(t, repo.RetryCollectionStorageWindow(ctx, next[0], 1, time.Now().Add(time.Minute).UnixMilli(), "boom"))
	var retried repo.CollectionStorageWindow
	require.NoError(t, db.Where("window_id=?", second).Take(&retried).Error)
	require.Equal(t, "pending", retried.Status)
	require.EqualValues(t, 1, retried.Attempts)
	require.Empty(t, retried.LockedBy)
	require.Equal(t, "boom", retried.LastError)

	// Nothing is claimable before the backoff elapses.
	early, err := repo.ClaimCollectionStorageWindows(ctx, "tester", 4, time.Minute.Milliseconds())
	require.NoError(t, err)
	require.Empty(t, early)

	// Pruning only drops completed intents.
	require.NoError(t, repo.FinishCollectionStorageWindow(ctx, claimed[1], time.Now()))
	removed, err := repo.PruneCollectionStorageWindows(ctx, time.Now().Add(time.Minute), 10)
	require.NoError(t, err)
	require.EqualValues(t, 2, removed)
	var remaining int64
	require.NoError(t, db.Model(&repo.CollectionStorageWindow{}).Count(&remaining).Error)
	require.EqualValues(t, 1, remaining)
}

func TestReleaseCollectionStorageWindowsFreesUnstartedLeases(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	ctx := context.Background()
	first := stageWindow(t, ctx, db, "collection-a")
	second := stageWindow(t, ctx, db, "collection-b")
	var initial repo.CollectionStorageWindow
	require.NoError(t, db.Where("window_id=?", second).Take(&initial).Error)

	claimed, err := repo.ClaimCollectionStorageWindows(ctx, "worker-1", 4, time.Minute.Milliseconds())
	require.NoError(t, err)
	require.Len(t, claimed, 2)
	require.Equal(t, initial.UpdatedTime, claimed[1].UpdatedTime)
	require.NotEmpty(t, claimed[1].LeaseVersion)

	// A failed predecessor releases the siblings it never started.
	require.NoError(t, repo.ReleaseCollectionStorageWindows(ctx, claimed[1:]))
	next, err := repo.ClaimCollectionStorageWindows(ctx, "worker-2", 4, time.Minute.Milliseconds())
	require.NoError(t, err)
	require.Len(t, next, 1)
	require.Equal(t, second, next[0].WindowID)
	require.Equal(t, initial.UpdatedTime, next[0].UpdatedTime, "lease churn is not delivery progress")
	require.NotEqual(t, claimed[1].LeaseVersion, next[0].LeaseVersion)
	require.ErrorIs(t, repo.FinishCollectionStorageWindow(ctx, claimed[1], time.Now()), repo.ErrConflict)

	// The started lease stays with its own worker.
	var held repo.CollectionStorageWindow
	require.NoError(t, db.Where("window_id=?", first).Take(&held).Error)
	require.Equal(t, "worker-1", held.LockedBy)
	require.NotZero(t, held.LockedUntilTime)
}

func TestCollectionStorageWindowLeaseFillfactorUpgrade(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	check := func() {
		t.Helper()
		var tuned bool
		require.NoError(t, db.Raw(`SELECT 'fillfactor=75' = ANY(reloptions)
			 AND 'autovacuum_enabled=false' = ANY(reloptions)
			 FROM pg_class WHERE oid='public.uns_collection_storage_window'::regclass`).Scan(&tuned).Error)
		require.True(t, tuned)
		var entries int64
		require.NoError(t, db.Raw(`SELECT count(*) FROM public.sys_schema_migration
			WHERE scope='sink' AND version='3.0.0' AND sequence=117 AND name='collection_window_lease_fillfactor' AND success`).Scan(&entries).Error)
		require.EqualValues(t, 1, entries)
	}
	check()
	require.NoError(t, db.Exec(`ALTER TABLE public.uns_collection_storage_window RESET (fillfactor);
		DELETE FROM public.sys_schema_migration WHERE scope='sink' AND version='3.0.0' AND sequence=117`).Error)
	id := stageWindow(t, ctx, db, "existing")
	windows, err := repo.ClaimCollectionStorageWindows(ctx, "worker", 1, time.Hour.Milliseconds())
	require.NoError(t, err)
	require.Len(t, windows, 1)
	physical := func() string {
		t.Helper()
		var state string
		require.NoError(t, db.Raw(`SELECT concat_ws('/', pg_relation_filenode(tableoid),
			pg_relation_filenode('public.collection_window_retention_sample_keys'), xmin::text)
			FROM public.uns_collection_storage_window WHERE window_id=?::uuid`, id).Scan(&state).Error)
		require.NotEmpty(t, state)
		return state
	}
	before := physical()
	require.NoError(t, store.Migrate(ctx))
	check()
	require.Equal(t, before, physical(), "upgrading must not rewrite the heap, retention index or pending lease")
	require.NoError(t, repo.FinishCollectionStorageWindow(ctx, windows[0], time.Now()))
}

func TestCollectionStorageWindowKeepsCollectionOrderAcrossRetry(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	ctx := context.Background()
	first := stageWindow(t, ctx, db, "collection-a")
	second := stageWindow(t, ctx, db, "collection-a")
	other := stageWindow(t, ctx, db, "collection-b")

	claimed, err := repo.ClaimCollectionStorageWindows(ctx, "worker-1", 1, time.Minute.Milliseconds())
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	require.Equal(t, first, claimed[0].WindowID)

	// The failed head backs off. Its successor must stay queued behind it.
	require.NoError(t, repo.RetryCollectionStorageWindow(ctx, claimed[0], 1, time.Now().Add(time.Minute).UnixMilli(), "center down"))
	next, err := repo.ClaimCollectionStorageWindows(ctx, "worker-1", 4, time.Minute.Milliseconds())
	require.NoError(t, err)
	require.Len(t, next, 1)
	require.Equal(t, other, next[0].WindowID, "a later window of the same Collection must not overtake the failed head")

	var queued repo.CollectionStorageWindow
	require.NoError(t, db.Where("window_id=?", second).Take(&queued).Error)
	require.Equal(t, "pending", queued.Status)
	require.Zero(t, queued.Attempts)
}

func TestCollectionStorageAppendWindowsPreservePointOrder(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	stage := func(point string, stamp int64) string {
		t.Helper()
		id := uuid.NewString()
		payload, err := json.Marshal(map[string]any{"policy": map[string]any{"centerId": "center"}, "samples": []map[string]any{{"recordId": point, "time": stamp}}})
		require.NoError(t, err)
		require.NoError(t, repo.EnqueueCollectionStorageWindow(ctx, db, "collection", id, payload, repo.FleetQueueUsage{Events: 1, Bytes: 4096}))
		return id
	}
	first := stage("point-a", 1)
	later := stage("point-a", 2)
	independent := stage("point-b", 1)
	claimed, err := repo.ClaimCollectionStorageAppendWindows(ctx, "worker", 8, time.Minute.Milliseconds(), "center")
	require.NoError(t, err)
	ids := make([]string, 0, len(claimed))
	var head repo.CollectionStorageWindow
	for _, window := range claimed {
		ids = append(ids, window.WindowID)
		if window.WindowID == first {
			head = window
		}
	}
	require.ElementsMatch(t, []string{first, independent}, ids)
	require.NotZero(t, head.ID)
	require.NoError(t, repo.RetryCollectionStorageWindow(ctx, head, 1, time.Now().Add(time.Minute).UnixMilli(), "center unavailable"))
	next, err := repo.ClaimCollectionStorageAppendWindows(ctx, "worker", 8, time.Minute.Milliseconds(), "center")
	require.NoError(t, err)
	require.Empty(t, next, "a retrying predecessor must still fence later samples")
	require.NoError(t, db.Exec(`UPDATE public.uns_collection_storage_window SET next_retry_time=0 WHERE id=?`, head.ID).Error)
	retry, err := repo.ClaimCollectionStorageAppendWindows(ctx, "worker", 8, time.Minute.Milliseconds(), "center")
	require.NoError(t, err)
	require.Len(t, retry, 1)
	require.Equal(t, first, retry[0].WindowID)
	require.NoError(t, repo.FinishCollectionStorageWindow(ctx, retry[0], time.Now()))
	next, err = repo.ClaimCollectionStorageAppendWindows(ctx, "worker", 8, time.Minute.Milliseconds(), "center")
	require.NoError(t, err)
	require.Len(t, next, 1)
	require.Equal(t, later, next[0].WindowID)
}

func TestCollectionStorageWindowUnknownPointsFenceOnlySameDestination(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	first, blocked, other := uuid.NewString(), uuid.NewString(), uuid.NewString()
	// Pre-upgrade intents may lack enough information to identify the points.
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_window(window_id,collection_id,payload,queued_events,queued_bytes) VALUES
		(?::uuid,'unknown','{"policy":{"centerId":"center","targetCollectionId":"a"}}',1,4096),
		(?::uuid,'unknown','{"policy":{"centerId":"center","targetCollectionId":"a"},"samples":[{"recordId":"p","time":2}]}',1,4096),
		(?::uuid,'unknown','{"policy":{"centerId":"center","targetCollectionId":"b"},"samples":[{"recordId":"p","time":3}]}',1,4096)`,
		first, blocked, other).Error)
	windows, err := repo.ClaimCollectionStorageAppendWindows(ctx, "worker", 8, time.Minute.Milliseconds(), "center")
	require.NoError(t, err)
	require.Len(t, windows, 2)
	require.ElementsMatch(t, []string{first, other}, []string{windows[0].WindowID, windows[1].WindowID})
}

func TestCollectionStorageWindowPointOrderUpgrade(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	require.NoError(t, db.Exec(`DROP TRIGGER collection_window_record_hashes ON public.uns_collection_storage_window;
		ALTER TABLE public.uns_collection_storage_window DROP COLUMN sample_record_hashes`).Error)
	old := uuid.NewString()
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_window(window_id,collection_id,payload,queued_events,queued_bytes)
		VALUES(?::uuid,'upgrade','{"policy":{"centerId":"center"},"samples":[{"recordId":"a","time":1}]}'::jsonb,1,4096)`, old).Error)
	var before, after uint32
	require.NoError(t, db.Raw(`SELECT pg_relation_filenode('public.uns_collection_storage_window')`).Scan(&before).Error)
	migration, err := os.ReadFile("migrations/versions/sink/V3.0.0_104__collection_sample_backfill_batch.sql")
	require.NoError(t, err)
	require.NoError(t, db.Exec(string(migration)).Error)
	require.NoError(t, db.Raw(`SELECT pg_relation_filenode('public.uns_collection_storage_window')`).Scan(&after).Error)
	require.Equal(t, before, after, "the upgrade must not rewrite existing windows")
	var legacy bool
	require.NoError(t, db.Raw(`SELECT sample_record_hashes IS NULL FROM public.uns_collection_storage_window WHERE window_id=?::uuid`, old).Scan(&legacy).Error)
	require.True(t, legacy)
	later, independent := uuid.NewString(), uuid.NewString()
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_window(window_id,collection_id,payload,queued_events,queued_bytes) VALUES
		(?::uuid,'upgrade','{"policy":{"centerId":"center"},"samples":[{"recordId":"a","time":2}]}'::jsonb,1,4096),
		(?::uuid,'upgrade','{"policy":{"centerId":"center"},"samples":[{"recordId":"b","time":1}]}'::jsonb,1,4096)`, later, independent).Error)
	var computed bool
	require.NoError(t, db.Raw(`SELECT sample_record_hashes=ARRAY[('x'||substr(md5('b'),1,16))::bit(64)::bigint] FROM public.uns_collection_storage_window WHERE window_id=?::uuid`, independent).Scan(&computed).Error)
	require.True(t, computed)
	require.NoError(t, db.Exec(`UPDATE public.uns_collection_storage_window SET payload=jsonb_set(payload,'{samples,0,recordId}','"a"') WHERE window_id=?::uuid`, independent).Error)
	require.NoError(t, db.Raw(`SELECT sample_record_hashes=ARRAY[('x'||substr(md5('a'),1,16))::bit(64)::bigint] FROM public.uns_collection_storage_window WHERE window_id=?::uuid`, independent).Scan(&computed).Error)
	require.True(t, computed)
	require.NoError(t, db.Exec(`UPDATE public.uns_collection_storage_window SET payload=jsonb_set(payload,'{samples,0,recordId}','"b"') WHERE window_id=?::uuid`, independent).Error)
	windows, err := repo.ClaimCollectionStorageAppendWindows(ctx, "upgrade-worker", 8, time.Minute.Milliseconds(), "center")
	require.NoError(t, err)
	ids := make([]string, 0, len(windows))
	for _, window := range windows {
		ids = append(ids, window.WindowID)
	}
	require.ElementsMatch(t, []string{old, independent}, ids)
}

func TestCollectionStorageWindowPointHashCollisionWaits(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	require.NoError(t, db.Exec(`CREATE OR REPLACE FUNCTION public.collection_window_record_hashes(doc jsonb)
		RETURNS bigint[] LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$ SELECT ARRAY[42]::bigint[] $$`).Error)
	first, second := uuid.NewString(), uuid.NewString()
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_window(window_id,collection_id,payload,queued_events,queued_bytes) VALUES
		(?::uuid,'hash-collision','{"policy":{"centerId":"center"},"samples":[{"recordId":"a","time":1}]}'::jsonb,1,4096),
		(?::uuid,'hash-collision','{"policy":{"centerId":"center"},"samples":[{"recordId":"b","time":1}]}'::jsonb,1,4096)`, first, second).Error)
	windows, err := repo.ClaimCollectionStorageAppendWindows(ctx, "collision-worker", 8, time.Minute.Milliseconds(), "center")
	require.NoError(t, err)
	require.Len(t, windows, 1)
	require.Equal(t, first, windows[0].WindowID)
	require.NoError(t, repo.FinishCollectionStorageWindow(ctx, windows[0], time.Now()))
	windows, err = repo.ClaimCollectionStorageAppendWindows(ctx, "collision-worker", 8, time.Minute.Milliseconds(), "center")
	require.NoError(t, err)
	require.Len(t, windows, 1)
	require.Equal(t, second, windows[0].WindowID)
}
