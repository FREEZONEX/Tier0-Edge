package repo_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func collectorBatchKey(streamID, versionID int64, name string, expiry time.Time) repo.ProgramSourceBatchKey {
	digest := sha256.Sum256([]byte(name))
	return repo.ProgramSourceBatchKey{StreamID: streamID, VersionID: versionID, EntryID: "collect", BatchID: repo.StreamRawMessageID(digest[:], expiry)}
}

func collectorDigest(name string) string {
	digest := sha256.Sum256([]byte(name))
	return hex.EncodeToString(digest[:])
}

func collectorMembers(key repo.ProgramSourceBatchKey, count int) []repo.ProgramSourceReceipt {
	members := make([]repo.ProgramSourceReceipt, count)
	for i := range members {
		members[i] = repo.ProgramSourceReceipt{RunID: fmt.Sprintf("%064x", i+1), Fingerprint: collectorDigest(fmt.Sprint(i)),
			Details: repo.ProgramSourceCommitDetails{StreamID: key.StreamID, VersionID: key.VersionID, EntryID: key.EntryID,
				WriteCount: 1, ReplayExpiresAt: repo.StreamRawExpiry(key.BatchID)}}
	}
	return members
}

func TestCollectorBatchReceiptReplayEvidenceAndTrace(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx, streams := store.UnsDB(), context.Background(), repo.NewSourceStreamRepo(store)
	manifest, doc := v2RequestManifest(), `{"script":"run"}`
	stream, err := streams.SaveProgramV2(ctx, repo.Stream{Name: "batch-evidence", Model: "program", Document: doc}, 0, manifest)
	require.NoError(t, err)
	stream, version, err := streams.StageProgramV2(ctx, stream.ID, stream.Revision, 0, doc, manifest, []repo.StreamSourceSnapshot{})
	require.NoError(t, err)
	_, err = streams.ActivateStagedProgramV2(ctx, stream.ID, stream.Revision, version.ID)
	require.NoError(t, err)
	now := time.Now()
	key := collectorBatchKey(stream.ID, version.ID, "input", now.Add(time.Hour))
	fp := collectorDigest("ordered input")
	all := collectorMembers(key, 3)
	all[0].Details.WriteCount = 0
	all[1].Details.WriteCount = 2
	all[2].Details.LocalAcceptance = true
	all[2].Details.WriteCount = 5
	all[1].Details.ReplayExpiresAt--
	committed, err := repo.ProgramSourceBatchCommitted(ctx, key, fp)
	require.NoError(t, err)
	require.False(t, committed)
	reserve := func(key repo.ProgramSourceBatchKey, digest string, rs []repo.ProgramSourceReceipt) (created bool, err error) {
		err = db.Transaction(func(tx *gorm.DB) error {
			var e error
			created, e = repo.ReserveProgramSourceBatch(tx, key, digest, rs)
			return e
		})
		return
	}
	// Two transactions may race before either can observe a receipt.
	type reservation struct {
		created bool
		err     error
	}
	done := make(chan reservation, 2)
	for i := 0; i < 2; i++ {
		go func() {
			acquired, err := reserve(key, fp, []repo.ProgramSourceReceipt{all[2], all[0], all[1]})
			done <- reservation{acquired, err}
		}()
	}
	a, b := <-done, <-done
	require.NoError(t, a.err)
	require.NoError(t, b.err)
	require.NotEqual(t, a.created, b.created)
	_, err = reserve(key, collectorDigest("changed input"), all)
	require.ErrorIs(t, err, repo.ErrConflict)
	_, err = repo.ProgramSourceBatchCommitted(ctx, key, collectorDigest("changed input"))
	require.ErrorIs(t, err, repo.ErrConflict)
	fenced := collectorBatchKey(stream.ID, version.ID, "discarded", now.Add(time.Hour))
	created, err := reserve(fenced, fp, nil)
	require.NoError(t, err)
	require.True(t, created)
	created, err = reserve(fenced, fp, all)
	require.NoError(t, err)
	require.False(t, created)
	rolled := collectorBatchKey(stream.ID, version.ID, "rolled", now.Add(time.Hour))
	rollback := errors.New("rollback")
	require.ErrorIs(t, db.Transaction(func(tx *gorm.DB) error {
		_, err := repo.ReserveProgramSourceBatch(tx, rolled, fp, all)
		require.NoError(t, err)
		return rollback
	}), rollback)
	committed, err = repo.ProgramSourceBatchCommitted(ctx, rolled, fp)
	require.NoError(t, err)
	require.False(t, committed)
	_, err = reserve(rolled, fp, []repo.ProgramSourceReceipt{all[1], all[1]})
	require.ErrorIs(t, err, repo.ErrInvalidArgument)
	tooLate := all[0]
	tooLate.Details.ReplayExpiresAt = now.Add(-time.Minute).UnixMilli()
	_, err = reserve(rolled, fp, []repo.ProgramSourceReceipt{tooLate})
	require.ErrorIs(t, err, repo.ErrConflict)

	observed, err := streams.ObserveStream(ctx, stream.ID, time.Now().Add(time.Second))
	require.NoError(t, err)
	require.Equal(t, repo.StreamEvidence{CommitEvidenceRuns: 2, ZeroOutputRuns: 1, CommittedWrites: 2, LocalAcceptedRuns: 1}, observed.Evidence)
	require.True(t, observed.SourceLocalAcceptance)
	require.EqualValues(t, 5, observed.SourceWriteCount)
	var metrics struct{ Inputs, Succeeded, Empty, Writes int }
	require.NoError(t, db.Raw(`SELECT sum(inputs) inputs,sum(occurrences) succeeded,sum(zero_outputs) empty,sum(committed_writes) writes FROM public.uns_stream_diagnostic_minute WHERE stream_id=?`, stream.ID).Scan(&metrics).Error)
	require.Equal(t, []int{3, 3, 1, 2}, []int{metrics.Inputs, metrics.Succeeded, metrics.Empty, metrics.Writes})
	seen := []string{}
	for i := range all {
		page, err := streams.TraceSamples(ctx, stream.ID, version.ID, now.Add(-time.Minute).UnixMilli(), time.Now().Add(time.Minute).UnixMilli(), seen, 1)
		require.NoError(t, err)
		require.Len(t, page, 1)
		require.Equal(t, "programSourceCommit:"+all[i].RunID, page[0].ID)
		seen = append(seen, page[0].ID)
		if all[i].Details.LocalAcceptance {
			require.Equal(t, "localAccepted", page[0].Status)
			require.Nil(t, page[0].CommittedWrites)
		} else {
			require.Equal(t, "succeeded", page[0].Status)
			require.NotNil(t, page[0].CommittedWrites)
			require.Equal(t, all[i].Details.WriteCount, *page[0].CommittedWrites)
		}
	}
	page, err := streams.TraceSamples(ctx, stream.ID, version.ID, now.Add(-time.Minute).UnixMilli(), time.Now().Add(time.Minute).UnixMilli(), seen, 1)
	require.NoError(t, err)
	require.Empty(t, page)
}

func TestCollectorBatchDurableNotifications(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	now := time.Now()
	key := collectorBatchKey(3, 4, "notifications", now.Add(time.Hour))
	fp := collectorDigest("notification input")
	events := []repo.MetadataResourceEvent{}
	for _, id := range []string{"a", "b", "c"} {
		events = append(events, repo.MetadataResourceEvent{MessageID: "source-" + id, CollectionID: "line", RecordID: id,
			ReceivedAt: now.UnixMilli(), Change: "sample", Data: map[string]any{"value": 12}})
	}
	var calls [][]repo.ResourceEventNotification
	failure := errors.New("unconfirmed")
	err := repo.ConfigureResourceEventBatchPublisher(db, func(_ context.Context, messages []repo.ResourceEventNotification) []error {
		calls = append(calls, append([]repo.ResourceEventNotification(nil), messages...))
		failures := make([]error, len(messages))
		if len(calls) == 1 {
			failures[1] = failure
		}
		return failures
	})
	require.NoError(t, err)
	write := func(tx *gorm.DB) error {
		created, err := repo.ReserveProgramSourceBatch(tx, key, fp, collectorMembers(key, 3))
		require.NoError(t, err)
		require.True(t, created)
		return repo.WithProgramSourceBatchNotifications(tx, key, func(tx *gorm.DB) error {
			return repo.StageProgramWindowEvents(tx.Statement.Context, tx, events)
		})
	}
	// Simulate a crash before commit, then before first publish.
	require.ErrorIs(t, repo.NewUnsMetaRepo(db).SampleWriteTransaction(ctx, func(tx *gorm.DB) error {
		require.NoError(t, write(tx))
		return failure
	}), failure)
	require.NoError(t, repo.NewUnsMetaRepo(db).SampleWriteTransaction(ctx, write))
	require.Empty(t, calls)
	err = repo.FlushProgramSourceBatchNotifications(ctx, key)
	require.ErrorIs(t, err, failure)
	require.ErrorIs(t, err, repo.ErrProgramSourceBatchNotificationPending)
	require.Len(t, calls[0], 3)
	committed, err := repo.ProgramSourceBatchCommitted(ctx, key, fp)
	require.NoError(t, err)
	require.True(t, committed)
	require.NoError(t, repo.FlushProgramSourceBatchNotifications(ctx, key))
	require.Len(t, calls, 2)
	require.Equal(t, []repo.ResourceEventNotification{calls[0][1]}, calls[1])
	// Broker ACK loss after publication does not stage events or write again.
	require.NoError(t, repo.FlushProgramSourceBatchNotifications(ctx, key))
	require.Len(t, calls, 2)
	var cleared bool
	require.NoError(t, db.Raw("SELECT pending_events IS NULL FROM public.uns_stream_batch_receipt").Scan(&cleared).Error)
	require.True(t, cleared)
}

func TestDurableCollectorBatchReceiptReplayAndRetention(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	digest := sha256.Sum256([]byte("durable batch"))
	key := repo.ProgramSourceBatchKey{StreamID: 3, VersionID: 4, EntryID: "collect", BatchID: repo.StreamDurableRawMessageID(digest[:])}
	fingerprint := collectorDigest("input")
	members := collectorMembers(key, 2)
	reserve := func(batch repo.ProgramSourceBatchKey, items []repo.ProgramSourceReceipt) (created bool, err error) {
		err = db.Transaction(func(tx *gorm.DB) error {
			var reserveErr error
			created, reserveErr = repo.ReserveProgramSourceBatch(tx, batch, fingerprint, items)
			return reserveErr
		})
		return
	}
	created, err := reserve(key, members)
	require.NoError(t, err)
	require.True(t, created)
	created, err = reserve(key, members)
	require.NoError(t, err)
	require.False(t, created, "redelivery must not reserve a committed batch again")
	_, err = repo.ProgramSourceBatchCommitted(ctx, key, collectorDigest("changed"))
	require.ErrorIs(t, err, repo.ErrConflict)
	bad := append([]repo.ProgramSourceReceipt(nil), members...)
	bad[0].Details.ReplayExpiresAt = time.Now().Add(time.Hour).UnixMilli()
	_, err = reserve(key, bad)
	require.ErrorIs(t, err, repo.ErrInvalidArgument)
	pendingDigest := sha256.Sum256([]byte("durable unacknowledged"))
	unack := key
	unack.BatchID = repo.StreamDurableRawMessageID(pendingDigest[:])
	created, err = reserve(unack, collectorMembers(unack, 2))
	require.NoError(t, err)
	require.True(t, created)
	pendingDigest = sha256.Sum256([]byte("durable pending notification"))
	pending := key
	pending.BatchID = repo.StreamDurableRawMessageID(pendingDigest[:])
	created, err = reserve(pending, collectorMembers(pending, 2))
	require.NoError(t, err)
	require.True(t, created)
	require.NoError(t, db.Exec(`UPDATE public.uns_stream_batch_receipt SET replay_expires_at=-1,pending_events=? WHERE batch_id=?`, []byte(`[]`), pending.BatchID).Error)
	require.NoError(t, db.Exec(`UPDATE public.uns_stream_batch_receipt SET replay_expires_at=-1 WHERE batch_id=?`, key.BatchID).Error)
	_, err = repo.NewSourceStreamRepo(db).PruneStreamDiagnostics(ctx, time.Now(), 100, 0)
	require.NoError(t, err)
	var current int
	require.NoError(t, db.Raw(`SELECT input_count FROM public.uns_stream_batch_receipt WHERE batch_id=?`, key.BatchID).Scan(&current).Error)
	require.Equal(t, 2, current, "recent diagnostic detail must remain available")
	tx := db.Begin()
	require.NoError(t, tx.Error)
	require.NoError(t, tx.Exec(`SET LOCAL enable_seqscan=off`).Error)
	plan, err := tx.Raw(`EXPLAIN SELECT ctid FROM public.uns_stream_batch_receipt
		WHERE created_at<? AND replay_expires_at<=0 AND batch_id LIKE 'raw2.%'
		AND pending_events IS NULL AND input_count>0 ORDER BY created_at LIMIT 100 FOR UPDATE SKIP LOCKED`, time.Now().UnixMilli()).Rows()
	require.NoError(t, err)
	var planText strings.Builder
	for plan.Next() {
		var line string
		require.NoError(t, plan.Scan(&line))
		planText.WriteString(line)
	}
	require.NoError(t, plan.Err())
	require.NoError(t, plan.Close())
	require.Contains(t, planText.String(), "idx_stream_durable_batch_compaction")
	require.NoError(t, tx.Rollback().Error)
	var marked int64
	require.NoError(t, db.Raw("SELECT replay_expires_at FROM public.uns_stream_batch_receipt WHERE batch_id=?", key.BatchID).Scan(&marked).Error)
	require.Negative(t, marked)
	sweepAt := time.Now().Add(30 * 24 * time.Hour)
	more, err := repo.NewSourceStreamRepo(db).PruneStreamDiagnostics(ctx, sweepAt, 1, 0)
	require.NoError(t, err)
	require.True(t, more, "a full compaction page must schedule another sweep")
	var remaining int64
	require.NoError(t, db.Raw(`SELECT sum(input_count) FROM public.uns_stream_batch_receipt WHERE batch_id IN (?,?,?)`, key.BatchID, unack.BatchID, pending.BatchID).Scan(&remaining).Error)
	require.EqualValues(t, 4, remaining)
	_, err = repo.NewSourceStreamRepo(db).PruneStreamDiagnostics(ctx, sweepAt, 1, 0)
	require.NoError(t, err)
	require.NoError(t, db.Raw(`SELECT sum(input_count) FROM public.uns_stream_batch_receipt WHERE batch_id IN (?,?,?)`, key.BatchID, unack.BatchID, pending.BatchID).Scan(&remaining).Error)
	require.EqualValues(t, 2, remaining, "only the pending notification should retain detail")
	committed, err := repo.ProgramSourceBatchCommitted(ctx, key, fingerprint)
	require.NoError(t, err)
	require.True(t, committed, "compacted durable input must retain its replay fingerprint")
	created, err = reserve(key, members)
	require.NoError(t, err)
	require.False(t, created, "a late replay cannot reserve the compacted batch")
	_, err = repo.ProgramSourceBatchCommitted(ctx, key, collectorDigest("changed"))
	require.ErrorIs(t, err, repo.ErrConflict)
	for _, item := range []struct {
		batch repo.ProgramSourceBatchKey
		want  int
	}{{key, 0}, {unack, 0}, {pending, 2}} {
		var count int
		require.NoError(t, db.Raw(`SELECT input_count FROM public.uns_stream_batch_receipt WHERE batch_id=?`, item.batch.BatchID).Scan(&count).Error)
		require.Equal(t, item.want, count, item.batch.BatchID)
	}
}

func TestCollectorBatchReceiptRetention(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	now := time.Now()
	sweepAt := now.Add(25 * time.Hour)
	for _, test := range []struct {
		name    string
		expiry  time.Time
		local   bool
		pending bool
	}{{"old", now.Add(time.Hour), false, false}, {"active-replay", now.Add(27 * time.Hour), false, false}, {"local", now.Add(time.Hour), true, false}, {"pending", now.Add(time.Hour), false, true}} {
		key := collectorBatchKey(3, 4, test.name, test.expiry)
		members := collectorMembers(key, 1)
		members[0].Details.LocalAcceptance = test.local
		require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
			created, err := repo.ReserveProgramSourceBatch(tx, key, collectorDigest(test.name), members)
			require.True(t, created)
			return err
		}))
		if test.pending {
			require.NoError(t, db.Exec(`UPDATE public.uns_stream_batch_receipt SET pending_events=? WHERE batch_id=?`, []byte(`[]`), key.BatchID).Error)
		}
	}
	st := repo.NewSourceStreamRepo(db)
	_, err := st.PruneStreamDiagnostics(ctx, now.Add(23*time.Hour), 100, 0)
	require.NoError(t, err)
	var count int64
	require.NoError(t, db.Table("public.uns_stream_batch_receipt").Count(&count).Error)
	require.EqualValues(t, 4, count)
	_, err = st.PruneStreamDiagnostics(ctx, sweepAt, 100, 0)
	require.NoError(t, err)
	require.NoError(t, db.Table("public.uns_stream_batch_receipt").Count(&count).Error)
	require.EqualValues(t, 3, count)
	var inputs int64
	require.NoError(t, db.Raw("SELECT sum(inputs) FROM public.uns_stream_diagnostic_minute WHERE stream_id=3").Scan(&inputs).Error)
	require.EqualValues(t, 4, inputs)
	pending := collectorBatchKey(3, 4, "pending", now.Add(time.Hour))
	require.NoError(t, db.Exec(`UPDATE public.uns_stream_batch_receipt SET pending_events=NULL WHERE batch_id=?`, pending.BatchID).Error)
	_, err = st.PruneStreamDiagnostics(ctx, sweepAt, 100, 0)
	require.NoError(t, err)
	var retained []string
	require.NoError(t, db.Table("public.uns_stream_batch_receipt").Order("batch_id").Pluck("batch_id", &retained).Error)
	require.ElementsMatch(t, []string{collectorBatchKey(3, 4, "active-replay", now.Add(27*time.Hour)).BatchID, collectorBatchKey(3, 4, "local", now.Add(time.Hour)).BatchID}, retained)
}

// Topic fan-out depends on live metadata. A fixed RAW can exceed the ordinary
// transaction notification budget even when every input is small.
func TestCollectorBatchNotificationFanoutPartsAndSavepoint(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	now := time.Now()
	key := collectorBatchKey(1, 2, "fanout", now.Add(time.Hour))
	for i := range 4 {
		require.NoError(t, db.Create(&repo.UnsMeta{Kind: "topic", ID: fmt.Sprint(i), Data: []byte(`{"collectionId":"line"}`), Revision: 1, CreatedAt: now.UnixMilli(), UpdatedAt: now.UnixMilli()}).Error)
	}
	fp := collectorDigest("wide")
	var events []repo.MetadataResourceEvent
	for i := range 850 {
		events = append(events, repo.MetadataResourceEvent{MessageID: fmt.Sprintf("m%d", i), CollectionID: "line", RecordID: fmt.Sprint(i), ReceivedAt: now.UnixMilli(), Change: "sample"})
	}
	abort := errors.New("abort chunk")
	require.NoError(t, repo.NewUnsMetaRepo(db).SampleWriteTransaction(ctx, func(tx *gorm.DB) error {
		_, err := repo.ReserveProgramSourceBatch(tx, key, fp, collectorMembers(key, len(events)))
		if err != nil {
			return err
		}
		return repo.WithProgramSourceBatchNotifications(tx, key, func(tx *gorm.DB) error {
			err := repo.MetadataEventTransaction(tx.Statement.Context, tx, func(child *gorm.DB) error {
				if err := repo.StageProgramWindowEvents(child.Statement.Context, child, events); err != nil {
					return err
				}
				return abort
			})
			require.ErrorIs(t, err, abort)
			return repo.StageProgramWindowEvents(tx.Statement.Context, tx, events)
		})
	}))
	var parts int64
	require.NoError(t, db.Table("public.uns_stream_batch_notification_part").Count(&parts).Error)
	require.EqualValues(t, 2, parts)
	published := map[string]bool{}
	var batches []int
	require.NoError(t, repo.ConfigureResourceEventBatchPublisher(db, func(_ context.Context, messages []repo.ResourceEventNotification) []error {
		batches = append(batches, len(messages))
		for _, message := range messages {
			require.False(t, published[message.ID])
			published[message.ID] = true
		}
		return make([]error, len(messages))
	}))
	require.NoError(t, repo.FlushProgramSourceBatchNotifications(ctx, key))
	require.Equal(t, []int{4096, 154}, batches)
	require.Len(t, published, 4250)
	require.NoError(t, db.Table("public.uns_stream_batch_notification_part").Count(&parts).Error)
	require.Zero(t, parts)
	require.NoError(t, repo.FlushProgramSourceBatchNotifications(ctx, key))
	require.Len(t, batches, 2)
}

func TestCollectorBatchReceiptUpgradeWithExistingSourceReceipt(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	// Recreate the 072 schema in this private test DB before upgrading it.
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		return tx.Exec(`DROP TABLE public.uns_stream_batch_notification_part;
			DROP TABLE public.uns_stream_batch_receipt;
			DROP FUNCTION public.capture_stream_batch_diagnostic();
			DELETE FROM public.sys_schema_migration WHERE scope='sink' AND version='3.0.0' AND
				((sequence=73 AND name='collector_batch_receipts') OR (sequence=74 AND name='collector_notification_parts'))`).Error
	}))
	fp := collectorDigest("historical")
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		_, err := repo.ReserveProgramSourceCommit(tx, "existing-source-run", fp, repo.ProgramSourceCommitDetails{StreamID: 3, VersionID: 5, EntryID: "collect", WriteCount: 2})
		return err
	}))
	require.NoError(t, store.Migrate(ctx))
	key := collectorBatchKey(3, 5, "new", time.Now().Add(time.Hour))
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		_, err := repo.ReserveProgramSourceBatch(tx, key, fp, collectorMembers(key, 1))
		return err
	}))
	require.NoError(t, store.Migrate(ctx))
	old, err := repo.ProgramSourceCommitted(ctx, "existing-source-run", fp)
	require.NoError(t, err)
	require.True(t, old)
	updated, err := repo.ProgramSourceBatchCommitted(ctx, key, fp)
	require.NoError(t, err)
	require.True(t, updated)
	var applied int64
	require.NoError(t, db.Table("public.sys_schema_migration").Where("scope='sink' AND version='3.0.0' AND sequence IN (73,74) AND success").Count(&applied).Error)
	require.EqualValues(t, 2, applied)
}

// A real collision on the 16-way minute counter must serialize only the short
// final counter update, not the unrelated Sample inserts of concurrent batches.
func TestCollectorBatchDefersContendedMinuteUntilCommit(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	pool, err := db.DB()
	require.NoError(t, err)
	limit := pool.Stats().MaxOpenConnections
	pool.SetMaxOpenConns(20)
	defer pool.SetMaxOpenConns(limit)
	now := time.Now()
	require.NoError(t, db.Create(&repo.UnsMeta{Kind: "collection", ID: "line", Data: []byte(`{"name":"Line","recordSchema":{"type":"object"},"sampleSchema":{"type":"object"}}`), Revision: 1, CreatedAt: now.UnixMilli(), UpdatedAt: now.UnixMilli()}).Error)
	for _, id := range []string{"a", "b"} {
		require.NoError(t, db.Create(&repo.UnsRecord{CollectionID: "line", ID: id, Data: []byte("{}"), Revision: 1, CreatedAt: now.UnixMilli(), UpdatedAt: now.UnixMilli()}).Error)
	}
	// Create the Timescale chunk outside the transactions being tested.
	require.NoError(t, db.Create(&repo.UnsSample{CollectionID: "line", RecordID: "a", Time: now, ReceivedAt: now, Data: []byte(`{"v":0}`)}).Error)
	require.NoError(t, db.Where("collection_id = ? AND record_id = ?", "line", "a").Delete(&repo.UnsSample{}).Error)
	// At most seventeen backend sessions guarantee two on the same shard,
	// independent of unrelated tests or the allocator's next backend PID.
	shards := map[int]*gorm.DB{}
	var a, b *gorm.DB
	for b == nil {
		tx := db.Begin()
		require.NoError(t, tx.Error)
		defer tx.Rollback()
		var shard int
		require.NoError(t, tx.Raw("SELECT pg_backend_pid()%16").Scan(&shard).Error)
		if existing := shards[shard]; existing != nil {
			a, b = existing, tx
		} else {
			shards[shard] = tx
		}
	}
	for _, tx := range shards {
		if tx != a {
			require.NoError(t, tx.Rollback().Error)
		}
	}
	require.NoError(t, b.Exec("SET LOCAL lock_timeout='500ms'").Error)
	reserve := func(tx *gorm.DB, id string) int64 {
		t.Helper()
		key := collectorBatchKey(411, 51, id, now.Add(time.Hour))
		created, err := repo.ReserveProgramSourceBatch(tx, key, collectorDigest(id), collectorMembers(key, 1))
		require.NoError(t, err)
		require.True(t, created)
		var minute int64
		require.NoError(t, tx.Raw("SELECT created_at/60000 FROM public.uns_stream_batch_receipt WHERE batch_id=?", key.BatchID).Scan(&minute).Error)
		return minute
	}
	sample := func(tx *gorm.DB, id string) {
		t.Helper()
		require.NoError(t, tx.Create(&repo.UnsSample{CollectionID: "line", RecordID: id, Time: now, ReceivedAt: now, Data: []byte(`{"v":1}`)}).Error)
	}
	ma := reserve(a, "a")
	sample(a, "a")
	mb := reserve(b, "b")
	sample(b, "b")
	expected := 2
	if ma != mb { // crossing a wall-clock minute must not weaken the contention test
		require.Equal(t, mb, reserve(a, "next-minute"))
		expected++
	}
	var count int64
	require.NoError(t, a.Raw("SELECT count(*) FROM public.uns_stream_diagnostic_minute WHERE stream_id=411").Scan(&count).Error)
	require.Zero(t, count)
	// Forcing the original early update reproduces the real lock that used
	// to block B's reserve, with A's transaction still holding its Sample.
	require.NoError(t, a.Exec("SET CONSTRAINTS stream_diagnostic_batch IMMEDIATE").Error)
	require.NoError(t, b.Exec("SAVEPOINT before_counter").Error)
	var lockError interface{ SQLState() string }
	require.ErrorAs(t, b.Exec("SET CONSTRAINTS stream_diagnostic_batch IMMEDIATE").Error, &lockError)
	require.Equal(t, "55P03", lockError.SQLState())
	require.NoError(t, b.Exec("ROLLBACK TO SAVEPOINT before_counter").Error)
	require.NoError(t, a.Commit().Error)
	require.NoError(t, b.Commit().Error)
	require.NoError(t, db.Raw("SELECT sum(inputs) FROM public.uns_stream_diagnostic_minute WHERE stream_id=411").Scan(&count).Error)
	require.EqualValues(t, expected, count)
	require.NoError(t, db.Model(&repo.UnsSample{}).Where("collection_id='line'").Count(&count).Error)
	require.EqualValues(t, 2, count)
}
