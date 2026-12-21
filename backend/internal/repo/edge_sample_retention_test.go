// 验证 PostgreSQL 和 TimescaleDB 回执确认、逐行清理、保护条件及中断续跑。
package repo_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/testkit"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestEdgeSampleWindowRetentionRecoversOnlyExactSuccessfulGenerations(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	const collection = "window-proof-source"
	createRetentionCollection(t, db, collection, "good", "rejected", "changed", "generation")
	stamp := time.Now().AddDate(0, 0, -14).Truncate(time.Millisecond)
	type row struct {
		RecordID string          `json:"recordId"`
		Time     int64           `json:"time"`
		Quality  string          `json:"quality,omitempty"`
		Sample   json.RawMessage `json:"sample"`
	}
	rows := make([]row, 0, 4)
	identities := make([]map[string]any, 0, 4)
	for _, record := range []string{"good", "rejected", "changed", "generation"} {
		require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
			return tx.Exec(`INSERT INTO public.uns_sample(collection_id,record_id,time,data,edge_retention_generation)
 VALUES(?,?,?,'{"value":1}'::jsonb,pg_current_xact_id())`, collection, record, stamp).Error
		}))
		var generation string
		require.NoError(t, db.Raw(`SELECT edge_retention_generation::text FROM public.uns_sample WHERE collection_id=? AND record_id=? AND time=?`, collection, record, stamp).Scan(&generation).Error)
		rows = append(rows, row{RecordID: record, Time: stamp.UnixMilli(), Sample: json.RawMessage(`{"value":1}`)})
		identities = append(identities, map[string]any{"recordId": record, "time": stamp.UnixMilli(), "generation": generation})
	}
	require.NoError(t, db.Exec(`UPDATE public.uns_sample SET data='{"value":999}'::jsonb WHERE collection_id=? AND record_id='changed'`, collection).Error)
	require.NoError(t, db.Exec(`UPDATE public.uns_sample SET edge_retention_generation=pg_current_xact_id() WHERE collection_id=? AND record_id='generation'`, collection).Error)
	batchID, windowID := uuid.NewString(), uuid.NewString()
	body, err := json.Marshal(rows)
	require.NoError(t, err)
	var storedBody string
	require.NoError(t, db.Raw(`SELECT ?::jsonb::text`, string(body)).Scan(&storedBody).Error)
	wireBody, err := json.Marshal(json.RawMessage(storedBody))
	require.NoError(t, err)
	hash := sha256.Sum256(wireBody)
	intent, err := json.Marshal(map[string]any{"policy": repo.CollectionStoragePolicy{CollectionID: collection, CenterID: "center", TargetCollectionID: "target", Mode: "both", Revision: 1}, "samples": identities})
	require.NoError(t, err)
	ack, err := json.Marshal(map[string]any{"batchId": batchID, "hash": hex.EncodeToString(hash[:]), "count": len(rows), "failures": []map[string]any{{"index": 1, "code": "INVALID_REQUEST"}}})
	require.NoError(t, err)
	var id int64
	require.NoError(t, db.Raw(`INSERT INTO public.uns_collection_storage_window(window_id,collection_id,payload,status) VALUES(?::uuid,?,?::jsonb,'rejected') RETURNING id`, windowID, collection, string(intent)).Scan(&id).Error)
	confirmed := time.Now().Add(-time.Hour).Truncate(time.Microsecond)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_window_page(window_id,offset_index,batch_id,sample_count,payload,status,result,confirmed_at)
 VALUES(?,0,?::uuid,?,?::jsonb,'rejected',?::jsonb,?)`, id, batchID, len(rows), string(body), string(ack), confirmed).Error)
	processed, err := repo.RecoverEdgeSampleWindowRetention(ctx, 8)
	require.NoError(t, err)
	require.Equal(t, 1, processed)
	var proofs []struct {
		RecordID    string
		ConfirmedAt time.Time
	}
	require.NoError(t, db.Table("uns_edge_sample_retention_delivery").Find(&proofs).Error)
	require.Len(t, proofs, 1)
	require.Equal(t, "good", proofs[0].RecordID)
	require.True(t, proofs[0].ConfirmedAt.Equal(confirmed), "retain actual ACK time for cleanup grace")
	processed, err = repo.RecoverEdgeSampleWindowRetention(ctx, 8)
	require.NoError(t, err)
	require.Zero(t, processed, "recovery cursor and proofs commit atomically")
	pruned, err := repo.PruneCollectionStorageWindows(ctx, time.Now().Add(time.Hour), 10)
	require.NoError(t, err)
	require.Zero(t, pruned, "partial rejection retains repair manifest after successful members gain proof")
	var localWindow int64
	require.NoError(t, db.Raw(`INSERT INTO public.uns_collection_storage_window(window_id,collection_id,payload,status)
 VALUES(?::uuid,?,?::jsonb,'rejected') RETURNING id`, uuid.NewString(), collection, string(intent)).Scan(&localWindow).Error)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_window_page(window_id,offset_index,batch_id,sample_count,payload,status,result)
 VALUES(?,0,?::uuid,1,'[{"recordId":"rejected","time":1,"sample":null}]'::jsonb,'rejected',
 '{"local":true,"failures":[{"index":0,"code":"SOURCE_SAMPLE_MISSING"}]}'::jsonb)`, localWindow, uuid.NewString()).Error)
	processed, err = repo.RecoverEdgeSampleWindowRetention(ctx, 8)
	require.NoError(t, err)
	require.Equal(t, 1, processed, "local rejection is not interpreted as a remote ACK")
	var count int64
	require.NoError(t, db.Table("uns_edge_sample_retention_delivery").Count(&count).Error)
	require.EqualValues(t, 1, count)
	require.NoError(t, db.Exec(`UPDATE public.uns_collection_storage_window_page SET retention_recovered_at=NULL,
 result=jsonb_set(result,'{hash}','"tampered"'::jsonb) WHERE window_id=?`, id).Error)
	_, err = repo.RecoverEdgeSampleWindowRetention(ctx, 8)
	require.ErrorIs(t, err, repo.ErrConflict, "changed authenticated receipt creates no new cleanup permission")
}

func TestEdgeSampleRetentionPendingWindowProtectsExactKeys(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	slot := retentionTestSlot(0)
	old, newer := slot.ScheduledAt.AddDate(0, 0, -42).Truncate(time.Millisecond), slot.ScheduledAt.Truncate(time.Millisecond)
	const collection = "window-protected-history"
	createRetentionCollection(t, db, collection, "protected", "independent")
	writeRetentionSample(t, ctx, db, collection, "protected", "window-protected-old", old, `{"value":1}`)
	writeRetentionSample(t, ctx, db, collection, "protected", "", newer, `{"value":2}`)
	writeRetentionSample(t, ctx, db, collection, "independent", "window-independent-old", old, `{"value":1}`)
	writeRetentionSample(t, ctx, db, collection, "independent", "", newer, `{"value":2}`)
	confirmRetentionEvents(t, ctx, "window-protected-old", "window-independent-old")
	intent, err := json.Marshal(map[string]any{"samples": []map[string]any{{"recordId": "protected", "time": old.UnixMilli()}}})
	require.NoError(t, err)
	require.NoError(t, repo.EnqueueCollectionStorageWindow(ctx, db, collection, uuid.NewString(), intent))
	setRetentionTestPolicy(t, ctx, db, 0, repo.EdgeSampleRetentionEnabled, slot)
	_, err = repo.SweepEdgeSampleRetention(ctx, slot, repo.EdgeSampleRetentionSweepLimit)
	require.NoError(t, err)
	assertRetentionRecord(t, db, collection, "protected", old, newer)
	assertRetentionRecord(t, db, collection, "independent", newer)
}

func TestEdgeSampleWindowRetentionAdoptsOnlyActualSweepCandidates(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	for _, test := range []struct {
		generation string
		count      int64
	}{
		{"18446744073709551615", 1}, {"18446744073709551616", 0}, {"999999999999999999999999999999", 0}, {"000000000000000000000000000001", 1}, {"0000", 0}, {"invalid", 0},
	} {
		var count int64
		require.NoError(t, db.Raw(`SELECT cardinality(public.collection_window_source_generations(jsonb_build_object('generation',?::text)))`, test.generation).Scan(&count).Error)
		require.Equal(t, test.count, count, "invalid historical generation must not abort migration")
	}
	const collection = "window-demand-proof"
	createRetentionCollection(t, db, collection, "point")
	slot := retentionTestSlot(0)
	old := slot.ScheduledAt.AddDate(0, 0, -14).Truncate(time.Millisecond)
	newer := slot.ScheduledAt.Truncate(time.Millisecond)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		return tx.Exec(`INSERT INTO public.uns_sample(collection_id,record_id,time,data,edge_retention_generation)
	 VALUES(?,'point',?,'{"value":1}',pg_current_xact_id()),(?,'point',?,'{"value":2}',pg_current_xact_id())`, collection, old, collection, newer).Error
	}))
	var generation string
	require.NoError(t, db.Raw(`SELECT edge_retention_generation::text FROM public.uns_sample WHERE collection_id=? AND time=?`, collection, old).Scan(&generation).Error)
	body, err := json.Marshal([]map[string]any{{"recordId": "point", "time": old.UnixMilli(), "sample": map[string]any{"value": 1}}, {"recordId": "point", "time": newer.UnixMilli(), "sample": map[string]any{"value": 2}}})
	require.NoError(t, err)
	var stored string
	require.NoError(t, db.Raw(`SELECT ?::jsonb::text`, string(body)).Scan(&stored).Error)
	wire, err := json.Marshal(json.RawMessage(stored))
	require.NoError(t, err)
	hash := sha256.Sum256(wire)
	batch := uuid.NewString()
	intent, err := json.Marshal(map[string]any{"policy": repo.CollectionStoragePolicy{CollectionID: collection, CenterID: "center", TargetCollectionID: "target", Mode: "both", Revision: 1}, "generation": generation, "samples": []map[string]any{{"recordId": "point", "time": old.UnixMilli()}, {"recordId": "point", "time": newer.UnixMilli()}}})
	require.NoError(t, err)
	ack, err := json.Marshal(map[string]any{"batchId": batch, "hash": hex.EncodeToString(hash[:]), "count": 2})
	require.NoError(t, err)
	var id int64
	require.NoError(t, db.Raw(`INSERT INTO public.uns_collection_storage_window(window_id,collection_id,payload,status)
	 VALUES(?::uuid,?,?::jsonb,'done') RETURNING id`, uuid.NewString(), collection, string(intent)).Scan(&id).Error)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_window_page(window_id,offset_index,batch_id,sample_count,payload,status,result,confirmed_at)
	 VALUES(?,0,?::uuid,2,?::jsonb,'done',?::jsonb,?)`, id, batch, stored, string(ack), time.Now().Add(-time.Hour)).Error)
	var count int64
	require.NoError(t, db.Table("uns_edge_sample_retention_delivery").Count(&count).Error)
	require.Zero(t, count, "durable ACK creates no eager point proofs")
	pruned, err := repo.PruneCollectionStorageWindows(ctx, time.Now().Add(time.Hour), 10)
	require.NoError(t, err)
	require.Zero(t, pruned, "late retention configuration must retain the sole batch evidence")
	setRetentionTestPolicy(t, ctx, db, 0, repo.EdgeSampleRetentionEnabled, slot)
	status, err := repo.SweepEdgeSampleRetention(ctx, slot, repo.EdgeSampleRetentionSweepLimit)
	require.NoError(t, err)
	require.EqualValues(t, 1, status.DeletedSamples)
	assertRetentionRecord(t, db, collection, "point", newer)
	require.NoError(t, db.Table("uns_edge_sample_retention_delivery").Count(&count).Error)
	require.EqualValues(t, 1, count, "only the actual expired candidate gains a tombstone; the live sibling gets no proof")
	pruned, err = repo.PruneCollectionStorageWindows(ctx, time.Now().Add(time.Hour), 10)
	require.NoError(t, err)
	require.Zero(t, pruned, "the live sibling still owns independent unrecovered evidence")
	cursor, retired, err := repo.RetireGoneEdgeSampleWindows(ctx, time.Now().Add(time.Hour), repo.EdgeSampleWindowGCCursor{}, 8)
	require.NoError(t, err)
	require.Zero(t, retired, "a live original generation prevents cold reclamation")
	require.Positive(t, cursor.WindowID)
	require.NoError(t, db.Exec(`DELETE FROM public.uns_sample WHERE collection_id=?`, collection).Error)
	cursor, retired, err = repo.RetireGoneEdgeSampleWindows(ctx, time.Now().Add(time.Hour), cursor, 8)
	require.NoError(t, err)
	require.Zero(t, retired)
	require.Zero(t, cursor.WindowID, "keyset wraps only after reaching the end")
	_, retired, err = repo.RetireGoneEdgeSampleWindows(ctx, time.Now().Add(time.Hour), cursor, 8)
	require.NoError(t, err)
	require.Equal(t, 1, retired, "wholly gone originals need no per-Sample proof")
	pruned, err = repo.PruneCollectionStorageWindows(ctx, time.Now().Add(time.Hour), 10)
	require.NoError(t, err)
	require.EqualValues(t, 1, pruned)
	require.NoError(t, db.Table("uns_edge_sample_retention_delivery").Count(&count).Error)
	require.EqualValues(t, 1, count, "cold GC must not manufacture a ledger entry for the externally deleted sibling")
}

func TestEdgeSampleRetentionDeletesOnlyProvenHistory(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	today, yesterday := retentionTestSlot(0), retentionTestSlot(-1)
	now := today.ScheduledAt.Truncate(time.Millisecond)
	old := now.AddDate(0, 0, -42)
	recent := now.AddDate(0, 0, -3)
	const managed, foreign = "retention-managed", "retention-inbound"
	createRetentionCollection(t, db, managed, "normal", "updated", "generation", "sole", "without-proof")
	createRetentionCollection(t, db, foreign, "remote")
	writeRetentionSample(t, ctx, db, managed, "normal", "safe-old", old, `{"value":1}`)
	writeRetentionSample(t, ctx, db, managed, "normal", "confirmed-recent", recent, `{"value":2}`)
	writeRetentionSample(t, ctx, db, managed, "normal", "", now, `{"value":3}`)
	writeRetentionSample(t, ctx, db, managed, "updated", "digest-changed", old, `{"value":4}`)
	writeRetentionSample(t, ctx, db, managed, "updated", "", now, `{"value":5}`)
	writeRetentionSample(t, ctx, db, managed, "generation", "generation-changed", old, `{"value":6}`)
	writeRetentionSample(t, ctx, db, managed, "generation", "", now, `{"value":7}`)
	writeRetentionSample(t, ctx, db, managed, "sole", "still-latest", old, `{"value":8}`)
	confirmRetentionEvents(t, ctx, "safe-old", "confirmed-recent", "digest-changed", "generation-changed", "still-latest")

	// A legacy ACK clears the outbox but conveys no exact Sample proof.
	writeRetentionSample(t, ctx, db, managed, "without-proof", "unproven-ack", old, `{"value":9}`)
	outbox := repo.NewStorageOutboxRepo(ctx)
	events, err := outbox.ClaimOutboxByTypes(ctx, "retention-test", []string{repo.CollectionStorageEvent}, 1, 10000)
	require.NoError(t, err)
	require.Len(t, events, 1)
	require.Equal(t, "unproven-ack", events[0].EventID)
	require.NoError(t, outbox.MarkClaimedOutboxBatchDone(ctx, events))
	unproven, err := outbox.GetOutboxEvent(ctx, "unproven-ack")
	require.NoError(t, err)
	require.Equal(t, "done", unproven.Status)
	writeRetentionSample(t, ctx, db, managed, "without-proof", "", old.Add(time.Second), `{"value":10}`)
	writeRetentionSample(t, ctx, db, managed, "without-proof", "", now, `{"value":11}`)
	writeRetentionSample(t, ctx, db, foreign, "remote", "incoming-history", old, `{"value":12}`)
	writeRetentionSample(t, ctx, db, foreign, "remote", "", now, `{"value":13}`)
	confirmRetentionEvents(t, ctx, "incoming-history")
	require.NoError(t, db.Create(&repo.StorageInboundCollection{
		NodeID: "other-edge", CollectionID: "remote-source", TargetCollectionID: foreign, SourceRevision: 1, TargetRevision: 1,
	}).Error)
	require.NoError(t, db.Exec(`UPDATE public.uns_sample SET data='{"value":40}',quality='Changed'
		WHERE collection_id=? AND record_id='updated' AND time=?`, managed, old).Error)
	require.NoError(t, db.Exec(`UPDATE public.uns_sample SET edge_retention_generation=pg_current_xact_id()
		WHERE collection_id=? AND record_id='generation' AND time=?`, managed, old).Error)

	// Exercise deletion while the selected Collection is actively routed and
	// the ordinary SQL write guard still prohibits unscoped Sample deletes.
	require.NoError(t, repo.SaveGlobalStorage(ctx, repo.GlobalStoragePolicy{ID: "edge", Mode: "both", CenterID: "center", Revision: 1}))
	require.NoError(t, db.Exec(`UPDATE public.uns_storage_policy SET scope_mode='selected',scope_revision=1,
		collection_ids=jsonb_build_array(?::text) WHERE id='edge'`, managed).Error)
	var timescale bool
	require.NoError(t, db.Raw(`SELECT EXISTS(SELECT 1 FROM pg_extension WHERE extname='timescaledb')`).Scan(&timescale).Error)
	if timescale {
		require.EqualValues(t, 1, nativeSampleRetentionJobs(t, db))
		require.NoError(t, db.Exec(`SELECT compress_chunk(format('%I.%I',chunk_schema,chunk_name)::regclass)
			FROM timescaledb_information.chunks WHERE hypertable_schema='public' AND hypertable_name='uns_sample'
			AND range_start<=? AND ?<range_end`, old, old).Error)
	}

	initial, err := repo.GetEdgeSampleRetention(ctx)
	require.NoError(t, err)
	require.Equal(t, repo.EdgeSampleRetentionDisabled, initial.Mode)
	require.Equal(t, repo.EdgeSampleRetentionRows, initial.Strategy)
	_, err = repo.SweepEdgeSampleRetention(ctx, yesterday, repo.EdgeSampleRetentionSweepLimit)
	require.NoError(t, err)
	assertRetentionRecord(t, db, managed, "normal", old, recent, now)
	adopted, err := repo.SetEdgeSampleRetention(ctx, 0, repo.EdgeSampleRetentionUpdate{
		Mode: repo.EdgeSampleRetentionDisabled, MaxAgeDays: 7,
	})
	require.NoError(t, err)
	require.Equal(t, repo.EdgeSampleRetentionRows, adopted.Strategy)
	_, err = repo.SetEdgeSampleRetention(ctx, 0, repo.EdgeSampleRetentionUpdate{
		Mode: repo.EdgeSampleRetentionEnabled, MaxAgeDays: 7,
	})
	require.ErrorIs(t, err, repo.ErrConflict)

	policy := setRetentionTestPolicy(t, ctx, db, adopted.Revision, repo.EdgeSampleRetentionPreview, yesterday)
	preview, err := repo.SweepEdgeSampleRetention(ctx, yesterday, repo.EdgeSampleRetentionSweepLimit)
	require.NoError(t, err)
	require.True(t, preview.Supported)
	require.EqualValues(t, 5, preview.ScannedSamples)
	require.EqualValues(t, 1, preview.EligibleSamples)
	require.EqualValues(t, 4, preview.SkippedSamples)
	require.Zero(t, preview.DeletedSamples)
	require.Positive(t, preview.CompletedAt)
	if timescale {
		require.EqualValues(t, 1, nativeSampleRetentionJobs(t, db), "preview preserves the existing global retention policy")
	}
	assertRetentionRecord(t, db, managed, "normal", old, recent, now)

	setRetentionTestPolicy(t, ctx, db, policy.Revision, repo.EdgeSampleRetentionEnabled, today)
	if timescale {
		require.Zero(t, nativeSampleRetentionJobs(t, db), "enabling adopts proof-gated retention")
	}
	stillPreview, err := repo.SweepEdgeSampleRetention(ctx, yesterday, repo.EdgeSampleRetentionSweepLimit)
	require.NoError(t, err)
	require.Zero(t, stillPreview.DeletedSamples, "a policy edit must not rerun the passed daily slot")
	applied, err := repo.SweepEdgeSampleRetention(ctx, today, repo.EdgeSampleRetentionSweepLimit)
	require.NoError(t, err)
	require.EqualValues(t, 1, applied.DeletedSamples)
	require.Positive(t, applied.CompletedAt)
	require.False(t, applied.More)
	assertRetentionRecord(t, db, managed, "normal", recent, now)
	assertRetentionRecord(t, db, managed, "updated", old, now)
	assertRetentionRecord(t, db, managed, "generation", old, now)
	assertRetentionRecord(t, db, managed, "sole", old)
	assertRetentionRecord(t, db, managed, "without-proof", old, old.Add(time.Second), now)
	assertRetentionRecord(t, db, foreign, "remote", old, now)
	row, err := outbox.GetOutboxEvent(ctx, "safe-old")
	require.NoError(t, err)
	require.Contains(t, string(row.Payload), repo.EdgeRetainedPayloadDigestKey)
	require.NotContains(t, string(row.Payload), `"value":`)
	if timescale {
		var compressedChunk int64
		require.NoError(t, db.Raw(`SELECT count(*) FROM timescaledb_information.chunks
			WHERE hypertable_schema='public' AND hypertable_name='uns_sample' AND range_start<=? AND ?<range_end`, old, old).Scan(&compressedChunk).Error)
		require.EqualValues(t, 1, compressedChunk, "row cleanup keeps the physical partition")
		require.Zero(t, nativeSampleRetentionJobs(t, db))
	}

	require.NoError(t, repo.NewUnsMetaRepo(ctx).SampleWriteTransaction(ctx, func(tx *gorm.DB) error {
		if err := tx.Exec(`SELECT set_config('public.collection_storage_write',?,true)`, managed).Error; err != nil {
			return err
		}
		inserted, err := repo.InsertSamples(tx, []repo.UnsSample{
			{CollectionID: managed, RecordID: "normal", Time: old, ReceivedAt: now, Data: json.RawMessage(`{"value":1}`)},
			{CollectionID: managed, RecordID: "normal", Time: now.Add(time.Second), ReceivedAt: now, Data: json.RawMessage(`{"value":14}`)},
		})
		require.NoError(t, err)
		require.Len(t, inserted, 1, "COPY fallback reports only the newly inserted row after replay suppression")
		require.True(t, inserted[repo.SampleKey{CollectionID: managed, RecordID: "normal", Millis: now.Add(time.Second).UnixMilli()}])
		return err
	}))
	assertRetentionRecord(t, db, managed, "normal", recent, now, now.Add(time.Second))
	if timescale {
		current, err := repo.GetEdgeSampleRetention(ctx)
		require.NoError(t, err)
		_, err = repo.SetEdgeSampleRetention(ctx, current.Revision, repo.EdgeSampleRetentionUpdate{
			Mode: repo.EdgeSampleRetentionDisabled, MaxAgeDays: 7,
		})
		require.NoError(t, err)
		// Startup configuration must not reintroduce unproven global deletion
		// after proof-gated retention has been enabled and then paused.
		require.NoError(t, db.Exec(`SELECT public.configure_sample_timeseries(10,90)`).Error)
		require.Zero(t, nativeSampleRetentionJobs(t, db))
	}
}

func TestEdgeSampleRetentionAdvancesPastPendingAndBusy(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	yesterday, today := retentionTestSlot(-1), retentionTestSlot(0)
	old := yesterday.ScheduledAt.AddDate(0, 0, -42).Truncate(time.Millisecond)
	now := today.ScheduledAt.Truncate(time.Millisecond)
	const collection = "retention-cursor"
	records := []string{"generation", "legacy", "ambiguous", "busy", "safe"}
	createRetentionCollection(t, db, collection, records...)
	for i, record := range records {
		at := old.Add(time.Duration(i) * time.Second)
		writeRetentionSample(t, ctx, db, collection, record, record, at, `{"value":1}`)
		writeRetentionSample(t, ctx, db, collection, record, "", now, `{"value":2}`)
	}
	confirmRetentionEvents(t, ctx, records...)
	// A later-generation pending event for the same stored key still blocks.
	writeRetentionSample(t, ctx, db, collection, "generation", "new-generation", old, `{"value":99}`)
	enqueueRetentionTestEvent(t, ctx, db, collection, "legacy", "pending-legacy", old.Add(time.Second), `{"value":98}`)
	enqueueRetentionTestEvent(t, ctx, db, collection, "ambiguous", "ambiguous-legacy", old.Add(2*time.Second), `{"value":97}`)
	require.NoError(t, db.Exec(`UPDATE public.uns_collection_storage_outbox
		SET payload=jsonb_set(payload,'{value,time}',to_jsonb('bad-time'::text)) WHERE event_id='ambiguous-legacy'`).Error)

	setRetentionTestPolicy(t, ctx, db, 0, repo.EdgeSampleRetentionEnabled, yesterday)
	locker := db.Begin()
	defer locker.Rollback()
	require.NoError(t, locker.Exec(`SELECT pg_advisory_xact_lock_shared(814206108)`).Error)
	require.NoError(t, repo.LockUnsRecords(locker, repo.UnsRecordLock{CollectionID: collection, RecordID: "busy"}))
	for i := range records {
		status, err := repo.SweepEdgeSampleRetention(ctx, yesterday, 1)
		require.NoError(t, err)
		require.EqualValues(t, i+1, status.ScannedSamples)
		require.Equal(t, i+1 < len(records), status.More)
	}
	require.NoError(t, locker.Rollback().Error)
	assertRetentionRecord(t, db, collection, "safe", now)
	for i, record := range records[:4] {
		assertRetentionRecord(t, db, collection, record, old.Add(time.Duration(i)*time.Second), now)
	}
	sameDay, err := repo.SweepEdgeSampleRetention(ctx, yesterday, 1)
	require.NoError(t, err)
	require.EqualValues(t, 1, sameDay.DeletedSamples)
	require.False(t, sameDay.More)
	assertRetentionRecord(t, db, collection, "busy", old.Add(3*time.Second), now)
	nextDay, err := repo.SweepEdgeSampleRetention(ctx, today, repo.EdgeSampleRetentionSweepLimit)
	require.NoError(t, err)
	require.EqualValues(t, 1, nextDay.DeletedSamples)
	assertRetentionRecord(t, db, collection, "busy", now)
}

func TestEdgeSampleRetentionRollsBackDeletionAndTombstone(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	slot := retentionTestSlot(0)
	old := slot.ScheduledAt.AddDate(0, 0, -42).Truncate(time.Millisecond)
	latest := slot.ScheduledAt.Truncate(time.Millisecond)
	const collection = "retention-atomic"
	createRetentionCollection(t, db, collection, "record")
	writeRetentionSample(t, ctx, db, collection, "record", "rollback-sample", old, `{"value":1}`)
	writeRetentionSample(t, ctx, db, collection, "record", "", latest, `{"value":2}`)
	confirmRetentionEvents(t, ctx, "rollback-sample")
	setRetentionTestPolicy(t, ctx, db, 0, repo.EdgeSampleRetentionEnabled, slot)
	require.NoError(t, db.Exec(`CREATE FUNCTION fail_retention_compaction() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'unavailable payload compaction'; END; $$;
		CREATE TRIGGER fail_retention_compaction BEFORE UPDATE OF payload ON public.uns_collection_storage_outbox
		FOR EACH ROW WHEN (OLD.event_id='rollback-sample') EXECUTE FUNCTION fail_retention_compaction();`).Error)
	failed, err := repo.SweepEdgeSampleRetention(ctx, slot, repo.EdgeSampleRetentionSweepLimit)
	require.ErrorContains(t, err, "unavailable payload compaction")
	require.True(t, failed.More)
	require.Zero(t, failed.ScannedSamples)
	require.Zero(t, failed.DeletedSamples)
	require.Zero(t, failed.CompletedAt)
	assertRetentionRecord(t, db, collection, "record", old, latest)
	var tombstones int64
	require.NoError(t, db.Table("public.uns_edge_sample_retention_delivery").
		Where("event_id='rollback-sample' AND removed_at IS NOT NULL").Count(&tombstones).Error)
	require.Zero(t, tombstones)

	require.NoError(t, db.Exec(`DROP TRIGGER fail_retention_compaction ON public.uns_collection_storage_outbox`).Error)
	retried, err := repo.SweepEdgeSampleRetention(ctx, slot, repo.EdgeSampleRetentionSweepLimit)
	require.NoError(t, err)
	require.EqualValues(t, 1, retried.DeletedSamples)
	require.Empty(t, retried.Error)
	require.False(t, retried.More)
	assertRetentionRecord(t, db, collection, "record", latest)
}

func TestEdgeSampleRetentionRetriesBusyLeader(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	slot := retentionTestSlot(0)
	const collection = "retention-leader"
	createRetentionCollection(t, db, collection, "record")
	latest := slot.ScheduledAt.Truncate(time.Millisecond)
	old := latest.AddDate(0, 0, -42)
	writeRetentionSample(t, ctx, db, collection, "record", "leader-proven", old, `{"value":1}`)
	writeRetentionSample(t, ctx, db, collection, "record", "", latest, `{"value":2}`)
	confirmRetentionEvents(t, ctx, "leader-proven")
	// Durable proof survives ordinary done-outbox retention.
	require.NoError(t, db.Exec(`DELETE FROM public.uns_collection_storage_outbox WHERE event_id='leader-proven'`).Error)
	setRetentionTestPolicy(t, ctx, db, 0, repo.EdgeSampleRetentionEnabled, slot)

	leader := db.Begin()
	defer leader.Rollback()
	require.NoError(t, leader.Exec(`SELECT pg_advisory_xact_lock(hashtext('tier0.uns.edge.sample-retention'))`).Error)
	_, err := repo.SweepEdgeSampleRetention(ctx, slot, repo.EdgeSampleRetentionSweepLimit)
	require.ErrorIs(t, err, repo.ErrEdgeSampleRetentionBusy)
	status, err := repo.EdgeSampleRetentionStatus(ctx)
	require.NoError(t, err)
	require.Empty(t, status.RunDate)
	require.NoError(t, leader.Rollback().Error)

	status, err = repo.SweepEdgeSampleRetention(ctx, slot, repo.EdgeSampleRetentionSweepLimit)
	require.NoError(t, err)
	require.Equal(t, slot.Date, status.RunDate)
	require.Positive(t, status.CompletedAt)
	require.EqualValues(t, 1, status.DeletedSamples)
	assertRetentionRecord(t, db, collection, "record", latest)
}

func retentionTestSlot(addDays int) repo.EdgeSampleRetentionSlot {
	at := time.Now().UTC().Add(-time.Second).AddDate(0, 0, addDays)
	return repo.EdgeSampleRetentionSlot{Date: at.Format(time.DateOnly), ScheduledAt: at}
}

func setRetentionTestPolicy(t *testing.T, ctx context.Context, db *gorm.DB, revision int64, mode string, slot repo.EdgeSampleRetentionSlot) repo.EdgeSampleRetentionPolicy {
	t.Helper()
	policy, err := repo.SetEdgeSampleRetention(ctx, revision, repo.EdgeSampleRetentionUpdate{
		Mode: mode, Strategy: repo.EdgeSampleRetentionRows, MaxAgeDays: 7,
	})
	require.NoError(t, err)
	// The maintenance test clock uses a past slot. Production callers must
	// have persisted the configuration before its scheduled start.
	require.NoError(t, db.Exec(`UPDATE public.uns_edge_sample_retention_policy SET effective_at_ms=?`, slot.ScheduledAt.UnixMilli()-1).Error)
	return policy
}

func assertRetentionRecord(t *testing.T, db *gorm.DB, collection, record string, expected ...time.Time) {
	t.Helper()
	var actual []time.Time
	require.NoError(t, db.Table("public.uns_sample").Where("collection_id=? AND record_id=?", collection, record).Order("time").Pluck("time", &actual).Error)
	requireRetentionTimes(t, expected, actual)
}

func requireRetentionTimes(t *testing.T, expected, actual []time.Time) {
	t.Helper()
	require.Len(t, actual, len(expected))
	for i := range expected {
		require.True(t, expected[i].Equal(actual[i]), "sample %d: got %v, want %v", i, actual[i], expected[i])
	}
}

func createRetentionCollection(t *testing.T, db *gorm.DB, id string, records ...string) {
	t.Helper()
	now := time.Now().UnixMilli()
	doc, err := json.Marshal(map[string]any{"name": id, "recordSchema": map[string]string{"type": "object"}, "sampleSchema": map[string]string{"type": "object"}})
	require.NoError(t, err)
	require.NoError(t, db.Create(&repo.UnsMeta{Kind: "collection", ID: id, Data: doc, Revision: 1, CreatedAt: now, UpdatedAt: now}).Error)
	for _, record := range records {
		require.NoError(t, db.Create(&repo.UnsRecord{CollectionID: id, ID: record, Data: json.RawMessage(`{}`), Revision: 1, CreatedAt: now, UpdatedAt: now}).Error)
	}
}

func writeRetentionSample(t *testing.T, ctx context.Context, db *gorm.DB, collection, record, eventID string, at time.Time, data string) {
	t.Helper()
	require.NoError(t, db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if eventID != "" {
			enqueueRetentionTestEvent(t, ctx, tx, collection, record, eventID, at, data)
			require.NoError(t, repo.RecordEdgeSampleRetentionDeliveries(ctx, tx, []string{eventID}))
			require.NoError(t, tx.Exec(`SELECT set_config('public.collection_storage_write',?,true)`, collection).Error)
		}
		_, err := repo.InsertSamples(tx, []repo.UnsSample{{CollectionID: collection, RecordID: record, Time: at, ReceivedAt: time.Now(), Data: json.RawMessage(data)}})
		return err
	}))
}

func enqueueRetentionTestEvent(t *testing.T, ctx context.Context, db *gorm.DB, collection, record, eventID string, at time.Time, data string) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"eventId": eventID, "kind": "sample",
		"policy": map[string]any{"mode": "both", "collectionId": collection, "targetCollectionId": "center-copy", "centerId": "center"},
		"value":  map[string]any{"recordId": record, "time": at.UnixMilli(), "sample": json.RawMessage(data)},
	})
	require.NoError(t, err)
	require.NoError(t, repo.NewStorageOutboxRepo(db).EnqueueOutbox(ctx, repo.OutboxEvent{
		EventID: eventID, EventType: repo.CollectionStorageEvent, AggregateType: "collection", AggregateID: collection, Payload: payload,
	}))
	// This fixture tests retention independently of the production upload window.
	require.NoError(t, db.Exec(`UPDATE public.uns_collection_storage_outbox SET release_at_ms=0 WHERE event_id=?`, eventID).Error)
}

func confirmRetentionEvents(t *testing.T, ctx context.Context, eventIDs ...string) {
	t.Helper()
	store := repo.NewStorageOutboxRepo(ctx)
	events, err := store.ClaimOutboxByTypes(ctx, "retention-test", []string{repo.CollectionStorageEvent}, len(eventIDs), 10000)
	require.NoError(t, err)
	require.Len(t, events, len(eventIDs))
	for i := range events {
		require.Equal(t, eventIDs[i], events[i].EventID)
		events[i].RetentionSampleConfirmed = true
	}
	stale := events[0]
	stale.LockedBy = "previous-lease"
	completed, err := store.CompleteClaimedOutboxBatch(ctx, []repo.OutboxEvent{stale})
	require.NoError(t, err)
	require.Zero(t, completed)
	var confirmed int64
	require.NoError(t, repo.GetUnsConn(ctx).Table("public.uns_edge_sample_retention_delivery").
		Where("event_id=? AND confirmed_at IS NOT NULL", stale.EventID).Count(&confirmed).Error)
	require.Zero(t, confirmed)
	completed, err = store.CompleteClaimedOutboxBatch(ctx, events)
	require.NoError(t, err)
	require.EqualValues(t, len(events), completed, "a positive ACK must actually retire every current lease")
}

func nativeSampleRetentionJobs(t *testing.T, db *gorm.DB) int64 {
	t.Helper()
	var count int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM timescaledb_information.jobs
		WHERE hypertable_schema='public' AND hypertable_name='uns_sample' AND proc_name='policy_retention'`).Scan(&count).Error)
	return count
}

func TestEdgeSampleRetentionBackfillBatchProtectsExactGeneration(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	slot := retentionTestSlot(0)
	old, newer := slot.ScheduledAt.AddDate(0, 0, -42).Truncate(time.Millisecond), slot.ScheduledAt.Truncate(time.Millisecond)
	const collection = "batch-protected-history"
	points := []string{"pending", "missing", "oversized", "wrong-generation", "independent"}
	createRetentionCollection(t, db, collection, points...)
	for _, point := range points {
		writeRetentionSample(t, ctx, db, collection, point, "batch-proof-"+point, old, `{"value":1}`)
		writeRetentionSample(t, ctx, db, collection, point, "", newer, `{"value":2}`)
		confirmRetentionEvents(t, ctx, "batch-proof-"+point)
	}
	binding := uuid.NewString()
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_binding(id,policy) VALUES(?::uuid,?::jsonb)`, binding, `{"collectionId":"batch-protected-history"}`).Error)
	for _, point := range points[:4] {
		require.NoError(t, db.Exec(`UPDATE public.uns_sample SET edge_storage_binding_id=?::uuid WHERE collection_id=? AND record_id=? AND time=?`, binding, collection, point, old).Error)
	}
	for _, point := range points[:3] {
		require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_backfill_batch(binding_id,collection_id,generation,identities,status)
			SELECT edge_storage_binding_id,collection_id,edge_retention_generation,
			jsonb_build_array(jsonb_build_object('recordId',record_id,'time',(extract(epoch FROM time)*1000)::bigint)),?
			FROM public.uns_sample WHERE collection_id=? AND record_id=? AND time=?`, point, collection, point, old).Error)
	}
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_sample_backfill_batch(binding_id,collection_id,generation,identities)
		SELECT edge_storage_binding_id,collection_id,edge_retention_generation,
		jsonb_build_array(jsonb_build_object('recordId','wrong-generation','time',(extract(epoch FROM time)*1000)::bigint))
		FROM public.uns_sample WHERE collection_id=? AND record_id='pending' AND time=?`, collection, old).Error)
	for _, point := range points[:3] {
		rows, err := repo.StoredCollectionSamples(db, collection, []repo.CollectionSampleReplayKey{{RecordID: point, Time: old.UnixMilli(), EventID: "unrelated"}})
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.True(t, rows[0].Registered)
		require.Error(t, db.Exec(`DELETE FROM public.uns_sample WHERE collection_id=? AND record_id=? AND time=?`, collection, point, old).Error)
		require.Error(t, db.Exec(`UPDATE public.uns_sample SET data='{"value":999}'::jsonb WHERE collection_id=? AND record_id=? AND time=?`, collection, point, old).Error)
	}
	rows, err := repo.StoredCollectionSamples(db, collection, []repo.CollectionSampleReplayKey{{RecordID: "wrong-generation", Time: old.UnixMilli(), EventID: "unrelated"}})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.False(t, rows[0].Registered)
	setRetentionTestPolicy(t, ctx, db, 0, repo.EdgeSampleRetentionEnabled, slot)
	_, err = repo.SweepEdgeSampleRetention(ctx, slot, repo.EdgeSampleRetentionSweepLimit)
	require.NoError(t, err)
	for _, point := range points[:3] {
		assertRetentionRecord(t, db, collection, point, old, newer)
	}
	for _, point := range points[3:] {
		assertRetentionRecord(t, db, collection, point, newer)
	}
}
