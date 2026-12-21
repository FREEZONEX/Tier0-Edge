package repo_test

// 真实 PG/Timescale：只在缺少分区时提前加锁；已存在分区不串行化。
import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestUnsSampleWriteGateOnlyLocksMissingChunks(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	db := store.UnsDB()
	var timescale bool
	require.NoError(t, db.Raw(`SELECT EXISTS(SELECT 1 FROM pg_extension WHERE extname='timescaledb')`).Scan(&timescale).Error)
	if !timescale {
		t.Skip("Timescale chunk-lock integration requires the timescaledb extension")
	}
	var hypertable bool
	require.NoError(t, db.Raw(`SELECT EXISTS(SELECT 1 FROM timescaledb_information.hypertables WHERE hypertable_schema='public' AND hypertable_name='uns_sample')`).Scan(&hypertable).Error)
	require.True(t, hypertable, "this integration case requires the actual test Timescale hypertable")
	stamp := time.Now().UTC().Truncate(24 * time.Hour).Add(12 * time.Hour)
	checkGate := func(tx *gorm.DB, want bool) {
		var locked bool
		require.NoError(t, tx.Raw(`SELECT EXISTS(SELECT 1 FROM pg_locks WHERE pid=pg_backend_pid()
		 AND relation='public.uns_sample'::regclass AND mode='ShareUpdateExclusiveLock' AND granted)`).Scan(&locked).Error)
		require.Equal(t, want, locked)
	}
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		require.NoError(t, repo.PrepareUnsSampleWrites(tx, stamp))
		checkGate(tx, true)
		return nil
	}))
	schema := &unsmeta.Schema{Type: "object", Properties: map[string]unsmeta.Schema{"value": {Type: "number"}}, Required: []string{"value"}}
	created, err := unsmeta.New().CreateCollection(ctx, "", unsmeta.Document{Name: "Chunk gate", RecordSchema: schema, SampleSchema: schema})
	require.NoError(t, err)
	collection := created["collection"].(repo.UnsMeta).ID
	_, err = unsmeta.CommitProgram(ctx, unsmeta.ProgramCommit{RunID: "first-chunk", StreamID: 1, VersionID: 1, EntryID: "run", ReceivedAt: stamp.UnixMilli(),
		Writes: []unsmeta.ProgramWrite{{CollectionID: collection, Value: unsmeta.IngestValue{RecordID: "r", Record: map[string]any{"value": 1}, Sample: map[string]any{"value": 1}, Time: stamp.UnixMilli()}}}})
	require.NoError(t, err)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		require.NoError(t, repo.PrepareUnsSampleWrites(tx, stamp, stamp.Add(time.Second)))
		checkGate(tx, false)
		require.NoError(t, repo.PrepareFleetSampleWrites(tx, stamp, stamp.Add(time.Second)))
		checkGate(tx, false)
		require.NoError(t, repo.PrepareUnsSampleWrites(tx, stamp, stamp.Add(8*24*time.Hour)))
		checkGate(tx, true)
		return nil
	}))
	// Endpoints in existing nonadjacent chunks do not establish coverage of
	// the middle. A compressed chunk counts as existing like a hot one.
	future := stamp.Add(21 * 24 * time.Hour)
	require.NoError(t, db.Create(&repo.UnsSample{CollectionID: collection, RecordID: "r", Time: future,
		ReceivedAt: future, Data: []byte("{}")}).Error)
	require.NoError(t, db.Exec(`SELECT compress_chunk(format('%I.%I',chunk_schema,chunk_name)::regclass)
	 FROM timescaledb_information.chunks WHERE hypertable_name='uns_sample'
	 AND range_start<=? AND ?<range_end`, future, future).Error)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		require.NoError(t, repo.PrepareUnsSampleWrites(tx, future, future.Add(time.Second)))
		checkGate(tx, false)
		require.NoError(t, repo.PrepareUnsSampleWrites(tx, future, stamp))
		checkGate(tx, false)
		require.NoError(t, repo.PrepareUnsSampleWrites(tx, future, stamp.Add(8*24*time.Hour), stamp))
		checkGate(tx, true)
		return nil
	}))

	// A writer wholly inside an existing chunk must not wait for a creation
	// gate held by an unrelated future-chunk transaction.
	holder := db.Begin()
	require.NoError(t, holder.Error)
	defer holder.Rollback()
	require.NoError(t, repo.PrepareUnsSampleWrites(holder, stamp.Add(8*24*time.Hour)))
	bounded, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	// The write includes metadata notifications, so the outer transaction must
	// expose its commit boundary to the same helper used by production writes.
	require.NoError(t, repo.MetadataEventTransaction(bounded, db, func(tx *gorm.DB) error {
		if err := repo.PrepareUnsSampleWrites(tx, stamp); err != nil {
			return err
		}
		_, err := unsmeta.New().AppendSamples(repo.WithUnsTransaction(bounded, tx), collection,
			[]unsmeta.SampleInput{{RecordID: "r", Time: stamp.Add(time.Second).UnixMilli(), Data: map[string]any{"value": 2}}})
		return err
	}))
}

func TestUnsSampleWriteGatePlainPostgres(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	var timescale bool
	require.NoError(t, db.Raw(`SELECT EXISTS(SELECT 1 FROM pg_extension WHERE extname='timescaledb')`).Scan(&timescale).Error)
	if timescale {
		t.Skip("plain PostgreSQL case requires a database without Timescale")
	}
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		require.NoError(t, repo.PrepareUnsSampleWrites(tx, time.Now()))
		var locked bool
		require.NoError(t, tx.Raw(`SELECT EXISTS(SELECT 1 FROM pg_locks WHERE pid=pg_backend_pid()
		 AND relation='public.uns_sample'::regclass AND mode='ShareUpdateExclusiveLock' AND granted)`).Scan(&locked).Error)
		require.False(t, locked, "plain PostgreSQL writes need no Timescale chunk lock")
		return nil
	}))
}

func TestUnsSampleWriteGateRejectsInvalidUsage(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	require.NoError(t, repo.PrepareUnsSampleWrites(nil))
	require.ErrorIs(t, repo.PrepareUnsSampleWrites(nil, time.Now()), repo.ErrInvalidArgument)
	require.ErrorIs(t, repo.PrepareUnsSampleWrites(store.UnsDB(), time.Now()), repo.ErrInvalidArgument)
	require.NoError(t, store.UnsDB().Transaction(func(tx *gorm.DB) error {
		require.ErrorIs(t, repo.PrepareUnsSampleWrites(tx, time.UnixMilli(0)), repo.ErrInvalidArgument)
		require.ErrorIs(t, repo.PrepareUnsSampleWrites(tx, time.UnixMilli(253402300800000)), repo.ErrInvalidArgument)
		require.ErrorIs(t, repo.PrepareUnsSampleWrites(tx, make([]time.Time, 10001)...), repo.ErrInvalidArgument)
		fleetTimes := make([]time.Time, repo.MaxCollectionStorageSampleBatch)
		for i := range fleetTimes {
			fleetTimes[i] = time.Now()
		}
		require.ErrorIs(t, repo.PrepareUnsSampleWrites(tx, fleetTimes...), repo.ErrInvalidArgument, "ordinary writes retain their original upper bound")
		require.NoError(t, repo.PrepareFleetSampleWrites(tx, fleetTimes...))
		require.ErrorIs(t, repo.PrepareFleetSampleWrites(tx, append(fleetTimes, time.Now())...), repo.ErrInvalidArgument)
		return nil
	}))
}

func TestFleetSampleChunkWaiterReleasesRedundantGate(t *testing.T) {
	testSampleChunkWaiterReleasesRedundantGate(t, repo.PrepareFleetSampleWrites)
}

func TestIndependentSampleChunkWaiterReleasesRedundantGate(t *testing.T) {
	testSampleChunkWaiterReleasesRedundantGate(t, repo.PrepareIndependentSampleWrites)
}

func testSampleChunkWaiterReleasesRedundantGate(t *testing.T, prepare func(*gorm.DB, ...time.Time) error) {
	t.Helper()
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	var enabled bool
	require.NoError(t, db.Raw("SELECT EXISTS(SELECT 1 FROM pg_extension WHERE extname='timescaledb')").Scan(&enabled).Error)
	if !enabled {
		t.Skip("chunk contention requires Timescale")
	}
	created, err := unsmeta.New().CreateCollection(ctx, "", unsmeta.Document{Name: "Fleet cold chunk", RecordSchema: &unsmeta.Schema{Type: "object"}, SampleSchema: &unsmeta.Schema{Type: "object"}})
	require.NoError(t, err)
	cid := created["collection"].(repo.UnsMeta).ID
	_, err = unsmeta.New().SaveRecord(ctx, cid, "r", 0, map[string]any{})
	require.NoError(t, err)
	stamp := time.Now().UTC().Truncate(time.Millisecond)
	holder := db.Begin()
	require.NoError(t, holder.Error)
	defer holder.Rollback()
	require.NoError(t, holder.Exec("SELECT pg_advisory_xact_lock_shared(814206108)").Error)
	require.NoError(t, repo.PrepareUnsSampleWrites(holder, stamp))
	ready, result, release := make(chan int, 1), make(chan error, 1), make(chan struct{})
	defer close(release)
	go func() {
		bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		waiter := db.WithContext(bounded).Begin()
		defer waiter.Rollback()
		var pid int
		if err := waiter.Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
			result <- err
			return
		}
		ready <- pid
		if err := waiter.Exec("SELECT pg_advisory_xact_lock_shared(814206108)").Error; err != nil {
			result <- err
			return
		}
		result <- prepare(waiter, stamp)
		<-release
	}()
	pid := <-ready
	require.Eventually(t, func() bool {
		var waiting bool
		err := db.Raw(`SELECT EXISTS(SELECT 1 FROM pg_locks WHERE pid=?
 AND relation='public.uns_sample'::regclass AND mode='ShareUpdateExclusiveLock' AND NOT granted)`, pid).Scan(&waiting).Error
		return err == nil && waiting
	}, 3*time.Second, 10*time.Millisecond)
	require.NoError(t, holder.Create(&repo.UnsSample{CollectionID: cid, RecordID: "r", Time: stamp, ReceivedAt: stamp, Data: []byte("{}")}).Error)
	require.NoError(t, holder.Commit().Error)
	require.NoError(t, <-result)
	var retained bool
	require.NoError(t, db.Raw(`SELECT EXISTS(SELECT 1 FROM pg_locks WHERE pid=?
 AND relation='public.uns_sample'::regclass AND mode='ShareUpdateExclusiveLock' AND granted)`, pid).Scan(&retained).Error)
	require.False(t, retained, "a waiter must not serialize its entire batch after another transaction created the chunk")
	third := db.Begin()
	defer third.Rollback()
	require.NoError(t, third.Exec("SET LOCAL lock_timeout='1s'").Error)
	require.NoError(t, third.Exec("LOCK TABLE public.uns_sample IN SHARE UPDATE EXCLUSIVE MODE").Error)
}

func TestCollectorSampleInsertTriggerProfile(t *testing.T) {
	if os.Getenv("TEST_SAMPLE_TRIGGER_PROFILE") != "1" {
		t.Skip("requires explicit isolated database profiling")
	}
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	created, err := unsmeta.New().CreateCollection(ctx, "", unsmeta.Document{Name: "Trigger profile", RecordSchema: &unsmeta.Schema{Type: "object"}, SampleSchema: &unsmeta.Schema{Type: "object"}})
	require.NoError(t, err)
	collection := created["collection"].(repo.UnsMeta).ID
	require.NoError(t, db.Exec(`INSERT INTO public.uns_record(collection_id,id,data,revision,created_at,updated_at)
		SELECT ?, 'p-'||g, '{}'::jsonb,1,1,1 FROM generate_series(1,10000) g`, collection).Error)
	stamp := time.Now().UTC().Truncate(time.Millisecond)
	rollback := errors.New("rollback profiling write")
	err = repo.NewUnsMetaRepo(db).SampleWriteTransaction(ctx, func(tx *gorm.DB) error {
		if err := repo.PrepareUnsSampleWrites(tx, stamp); err != nil {
			return err
		}
		rows, err := tx.Raw(`EXPLAIN (ANALYZE, BUFFERS) INSERT INTO public.uns_sample(collection_id,record_id,time,received_at,data,quality)
			SELECT ?, 'p-'||g, ?::timestamptz, ?::timestamptz, '{}'::jsonb, '' FROM generate_series(1,10000) g`, collection, stamp, stamp).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				return err
			}
			if strings.Contains(line, "Trigger") || strings.Contains(line, "Execution Time") || strings.Contains(line, "Planning Time") {
				t.Log(line)
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		return rollback
	})
	require.ErrorIs(t, err, rollback)
	var count int64
	require.NoError(t, db.Model(&repo.UnsSample{}).Where("collection_id=?", collection).Count(&count).Error)
	require.Zero(t, count)
}

func TestCollectorSampleInsertWithBackfillPreservesReplayAndRollback(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	db := store.UnsDB()
	created, err := unsmeta.New().CreateCollection(ctx, "", unsmeta.Document{Name: "Collector binding", RecordSchema: &unsmeta.Schema{Type: "object"}, SampleSchema: &unsmeta.Schema{Type: "object"}})
	require.NoError(t, err)
	collection := created["collection"].(repo.UnsMeta).ID
	for _, id := range []string{"first", "second", "third"} {
		_, err := unsmeta.New().SaveRecord(ctx, collection, id, 0, map[string]any{})
		require.NoError(t, err)
	}
	policy := repo.CollectionStoragePolicy{CollectionID: collection, Mode: "both", CenterID: "center", Revision: 1}
	stamp := time.Now().UTC().Truncate(time.Millisecond)
	sample := func(id string) repo.UnsSample {
		return repo.UnsSample{CollectionID: collection, RecordID: id, Time: stamp, ReceivedAt: stamp, Data: []byte(`{}`)}
	}
	write := repo.NewUnsMetaRepo(db).SampleWriteTransaction
	commit := func(rows []repo.UnsSample, rollback bool) error {
		return write(ctx, func(tx *gorm.DB) error {
			if err := tx.Exec(`SELECT set_config('public.collection_storage_write',?,true)`, collection).Error; err != nil {
				return err
			}
			if err := repo.PrepareUnsSampleWrites(tx, stamp); err != nil {
				return err
			}
			if _, err := repo.InsertCollectorSamplesWithBackfill(tx, policy, rows); err != nil {
				return err
			}
			if rollback {
				return repo.ErrConflict
			}
			return nil
		})
	}
	require.NoError(t, commit([]repo.UnsSample{sample("first"), sample("second")}, false))
	policy.CenterID = "new-center"
	policy.Revision++
	replay := sample("first")
	replay.Data = []byte(`{"changed":true}`)
	require.NoError(t, commit([]repo.UnsSample{replay, sample("third")}, false))
	var first repo.UnsSample
	require.NoError(t, db.Where("collection_id=? AND record_id=?", collection, "first").First(&first).Error)
	require.JSONEq(t, `{}`, string(first.Data))
	var matched int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM public.uns_sample s JOIN public.uns_collection_storage_sample_backfill b
		ON b.collection_id=s.collection_id AND b.record_id=s.record_id AND b.sample_time=s.time
		AND b.generation=s.edge_retention_generation AND b.binding_id=s.edge_storage_binding_id WHERE s.collection_id=?`, collection).Scan(&matched).Error)
	require.EqualValues(t, 3, matched)
	var bindings int64
	require.NoError(t, db.Table("public.uns_collection_storage_sample_backfill").Where("collection_id=?", collection).Distinct("binding_id").Count(&bindings).Error)
	require.EqualValues(t, 2, bindings, "replay must retain the original binding after the policy changes")
	var count int64
	require.NoError(t, db.Table("public.uns_collection_storage_sample_backfill").Where("collection_id=?", collection).Count(&count).Error)
	require.EqualValues(t, 3, count)
	err = db.Exec(`DELETE FROM public.uns_sample WHERE collection_id=? AND record_id=?`, collection, "first").Error
	require.Error(t, err, "a pending Fleet sample must remain protected")
	changed := sample("third")
	changed.Time = stamp.Add(time.Second)
	require.ErrorIs(t, commit([]repo.UnsSample{changed}, true), repo.ErrConflict)
	require.NoError(t, db.Model(&repo.UnsSample{}).Where("collection_id=?", collection).Count(&count).Error)
	require.EqualValues(t, 3, count)
	require.NoError(t, db.Table("public.uns_collection_storage_sample_backfill").Where("collection_id=?", collection).Count(&count).Error)
	require.EqualValues(t, 3, count)
	earlier, later := sample("first"), sample("second")
	earlier.Time = stamp.Add(-8 * 24 * time.Hour)
	later.Time = stamp.Add(8 * 24 * time.Hour)
	require.NoError(t, commit([]repo.UnsSample{later, earlier}, false))
	require.NoError(t, db.Raw(`SELECT count(*) FROM public.uns_sample s JOIN public.uns_collection_storage_sample_backfill b
		ON b.collection_id=s.collection_id AND b.record_id=s.record_id AND b.sample_time=s.time
		AND b.generation=s.edge_retention_generation AND b.binding_id=s.edge_storage_binding_id WHERE s.collection_id=?`, collection).Scan(&matched).Error)
	require.EqualValues(t, 5, matched, "out-of-order samples in different chunks retain matching Fleet records")
}

func TestUnsSampleCopyConflictAndRollback(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	db := store.UnsDB()
	schema := &unsmeta.Schema{Type: "object"}
	result, err := unsmeta.New().CreateCollection(ctx, "", unsmeta.Document{Name: "Sample identity", RecordSchema: schema, SampleSchema: schema})
	require.NoError(t, err)
	collection := result["collection"].(repo.UnsMeta).ID
	require.NoError(t, db.Create(&repo.UnsRecord{CollectionID: collection, ID: "r", Revision: 1, Data: []byte("{}")}).Error)

	at := time.Now().UTC().Truncate(time.Millisecond)
	first := repo.UnsSample{CollectionID: collection, RecordID: "r", Time: at, ReceivedAt: at, Data: []byte("{}")}
	later := first
	later.Time = at.Add(8 * 24 * time.Hour)
	write := repo.NewUnsMetaRepo(db).SampleWriteTransaction
	require.NoError(t, write(ctx, func(tx *gorm.DB) error {
		inserted, err := repo.InsertSamples(tx, []repo.UnsSample{first, later})
		require.NoError(t, err)
		require.Nil(t, inserted)
		return nil
	}))
	next := first
	next.Time = at.Add(time.Millisecond)
	require.NoError(t, write(ctx, func(tx *gorm.DB) error {
		inserted, err := repo.InsertSamples(tx, []repo.UnsSample{next, next, first})
		require.NoError(t, err)
		require.Equal(t, map[repo.SampleKey]bool{next.Key(): true}, inserted)
		return nil
	}))
	next.Time = at.Add(2 * time.Millisecond)
	invalid := next
	invalid.Time = at.Add(3 * time.Millisecond)
	invalid.Quality = string(make([]byte, 65))
	require.Error(t, write(ctx, func(tx *gorm.DB) error {
		_, err := repo.InsertSamples(tx, []repo.UnsSample{next, invalid})
		return err
	}))
	var count int64
	require.NoError(t, db.Model(&repo.UnsSample{}).Where("collection_id=?", collection).Count(&count).Error)
	require.EqualValues(t, 3, count)
}

func TestUnsSampleInsertHonorsRecordIdentityLock(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	db := store.UnsDB()
	schema := &unsmeta.Schema{Type: "object"}
	created, err := unsmeta.New().CreateCollection(ctx, "", unsmeta.Document{Name: "Sample identity lock", RecordSchema: schema, SampleSchema: schema})
	require.NoError(t, err)
	collection := created["collection"].(repo.UnsMeta).ID
	record := repo.UnsRecord{CollectionID: collection, ID: "r", Revision: 1, Data: []byte("{}")}
	require.NoError(t, db.Create(&record).Error)

	holder := db.Begin()
	require.NoError(t, holder.Error)
	defer holder.Rollback()
	require.NoError(t, repo.LockUnsRecords(holder, repo.UnsRecordLock{CollectionID: collection, RecordID: record.ID}))

	now := time.Now().UTC().Truncate(time.Millisecond)
	sample := repo.UnsSample{CollectionID: collection, RecordID: record.ID, Time: now, ReceivedAt: now, Data: []byte("{}")}
	bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var conflict *pgconn.PgError
	require.ErrorAs(t, db.WithContext(bounded).Create(&sample).Error, &conflict)
	require.Equal(t, "55P03", conflict.Code)
	require.NoError(t, holder.Commit().Error)
	require.NoError(t, db.Create(&sample).Error)
}
