package repo_test

// 真实 PostgreSQL 回归，覆盖分批清理、旧定时间隔重投、失败保留和分钟容量水位。
import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"backend/internal/repo"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestStreamRetentionReplayAndProtectedState(t *testing.T) {
	r, store, stream, version := programV2Fixture(t)
	ctx := context.Background()
	db := store.UnsDB()
	owner := openOwner(t, r)
	now := time.Now().Truncate(time.Millisecond)
	digest := strings.Repeat("a", 64)
	req := repo.ProgramIntervalSchedule{StreamID: stream.ID, VersionID: version.ID, EntryID: "tick", IntervalMs: 1000, FirstDueAt: now.UnixMilli(), Now: now.UnixMilli(), MaxSlots: 1}
	legacy, err := r.ScheduleProgramInterval(ctx, req)
	require.NoError(t, err)
	req.MessageMaxAge = time.Hour
	req.Now += 10_000
	req.MaxSlots = 10
	timed, err := r.ScheduleProgramInterval(ctx, req)
	require.NoError(t, err)
	slots := append(legacy, timed...)
	states := []string{"succeeded", "succeeded", "failed", "unknown", "effect", "partial-failure", "queued", "cloud", "request", "unproven", "recovering"}
	runs := map[string]repo.StreamRun{}
	for i, slot := range slots {
		state := states[i]
		summary := map[string]any{"requestHash": digest, "phase": "admitted", "usesNATS": state != "request"}
		if expiry := repo.StreamRawExpiry(slot.ID); expiry > 0 && state != "unproven" {
			summary["replayExpiresAt"] = expiry
		}
		encode := func() string { b, err := json.Marshal(summary); require.NoError(t, err); return string(b) }
		run := repo.StreamRun{ID: repo.ProgramRunIdentity(slot.ID, stream.ID, version.ID, "tick"), MessageID: slot.ID, Model: "program", StreamID: stream.ID, VersionID: version.ID, EntryID: "tick", Status: "processing", InputResourceRef: "interval", InputReceivedAt: slot.DueAt, CreatedAt: now.UnixMilli(), Summary: encode()}
		created, err := r.AdmitOwnedProgramV2Run(ctx, run, false, owner.ID(), nil)
		require.NoError(t, err)
		require.True(t, created)
		require.NoError(t, r.MarkProgramIntervalSent(ctx, slot.ID))
		key := state
		if i == 0 {
			key = "legacy"
		}
		runs[key] = run
		switch state {
		case "failed", "unknown":
			summary["phase"] = "execution"
			require.NoError(t, r.FinishRun(ctx, run.ID, state, encode(), 2))
			continue
		case "effect":
			_, err = r.ReserveProgramEffect(ctx, repo.StreamProgramEffect{RunID: run.ID, EntryID: "tick", CallID: "0", OpID: "source.write", RequestHash: digest})
			require.NoError(t, err)
		}
		_, err = r.PutProgramV2Task(ctx, repo.StreamTask{ID: run.ID, StreamID: stream.ID, VersionID: version.ID, EntryID: "tick", Model: "program", Output: "{}", ReceivedAt: slot.DueAt}, run)
		require.NoError(t, err)
		if state == "queued" {
			continue
		}
		summary["phase"] = "uns-commit"
		summary["targets"] = []any{}
		terminal := "succeeded"
		if state == "partial-failure" {
			terminal = state
		}
		if state == "cloud" {
			summary["commitScope"] = "localAcceptance"
		}
		require.NoError(t, r.FinishProgramV2Task(ctx, run.ID, terminal, encode(), 2))
		if state == "recovering" {
			require.NoError(t, db.Exec("UPDATE public.uns_stream_run_owner SET recovery_state='pending' WHERE run_id=?", run.ID).Error)
		}
	}
	for _, item := range []struct {
		id     string
		remote bool
		expiry int64
	}{{"local-source", false, now.Add(time.Hour).UnixMilli()}, {"cloud-source", true, now.Add(time.Hour).UnixMilli()}, {"unmarked", false, 0}, {"long-window", false, now.Add(72 * time.Hour).UnixMilli()}} {
		require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
			_, e := repo.ReserveProgramSourceCommit(tx, item.id, digest, repo.ProgramSourceCommitDetails{StreamID: stream.ID, VersionID: version.ID, EntryID: "source", LocalAcceptance: item.remote, ReplayExpiresAt: item.expiry})
			return e
		}))
	}
	expired := repo.ProgramSourceReceipt{RunID: "expired-source", Fingerprint: digest, Details: repo.ProgramSourceCommitDetails{StreamID: stream.ID, VersionID: version.ID, EntryID: "source", ReplayExpiresAt: now.Add(-time.Hour).UnixMilli()}}
	fresh := expired
	fresh.RunID = "fresh-source"
	fresh.Details.ReplayExpiresAt = now.Add(time.Hour).UnixMilli()
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		_, err := repo.ReserveProgramSourceCommit(tx, expired.RunID, digest, expired.Details)
		require.ErrorIs(t, err, repo.ErrProgramSourceCommitted)
		created, err := repo.ReserveProgramSourceCommits(tx, []repo.ProgramSourceReceipt{expired, fresh})
		require.NoError(t, err)
		require.Equal(t, map[string]bool{"fresh-source": true}, created)
		return nil
	}))
	drain := func(at time.Time) {
		for n := 0; n < 30; n++ {
			more, err := r.PruneStreamDiagnostics(ctx, at, 1, 0)
			require.NoError(t, err)
			if !more {
				return
			}
		}
		t.Fatal("bounded batches did not drain")
	}
	drain(now.Add(48 * time.Hour))
	for key, run := range runs {
		_, err := r.Run(ctx, run.ID)
		if key == "succeeded" || key == "legacy" {
			require.ErrorIs(t, err, gorm.ErrRecordNotFound, key)
			_, err = r.Task(ctx, run.ID)
			require.ErrorIs(t, err, gorm.ErrRecordNotFound, key)
		} else {
			require.NoError(t, err, key)
		}
	}
	for id, expected := range map[string]bool{"local-source": false, "cloud-source": true, "unmarked": true, "long-window": true} {
		present, err := repo.ProgramSourceCommitted(ctx, id, digest)
		require.NoError(t, err)
		require.Equal(t, expected, present, id)
	}
	old := runs["legacy"]
	_, err = r.AdmitOwnedProgramV2Run(ctx, old, false, owner.ID(), nil)
	require.ErrorIs(t, err, repo.ErrProgramSourceCommitted)
	old.Summary = strings.ReplaceAll(old.Summary, digest, strings.Repeat("b", 64))
	_, err = r.AdmitOwnedProgramV2Run(ctx, old, false, owner.ID(), nil)
	require.ErrorIs(t, err, repo.ErrConflict)
	drain(now.Add(8 * 24 * time.Hour))
	_, err = r.Run(ctx, runs["failed"].ID)
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)
	_, err = r.Run(ctx, runs["unknown"].ID)
	require.NoError(t, err)

	// Delay the actual insert past its deadline. Its receipt and any siblings
	// must roll back so a late reservation cannot publish business writes.
	require.NoError(t, db.Exec(`CREATE FUNCTION delay_source_reservation() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN PERFORM pg_sleep(GREATEST(0, ((NEW.data->'payload'->>'replayExpiresAt')::bigint -
		extract(epoch FROM clock_timestamp())*1000)/1000)+0.05); RETURN NEW; END $$`).Error)
	require.NoError(t, db.Exec(`CREATE TRIGGER test_delayed_source BEFORE INSERT ON public.uns_stream_commit_receipt
		FOR EACH ROW WHEN (NEW.data->'payload'->>'entryId'='slow-insert') EXECUTE FUNCTION delay_source_reservation()`).Error)
	fresh.Details.EntryID = "slow-insert"
	fresh.RunID = "late-insert"
	fresh.Details.ReplayExpiresAt = time.Now().Add(time.Second).UnixMilli()
	require.ErrorIs(t, db.Transaction(func(tx *gorm.DB) error {
		_, err := repo.ReserveProgramSourceCommit(tx, fresh.RunID, digest, fresh.Details)
		return err
	}), repo.ErrProgramSourceCommitted)
	fresh.Details.ReplayExpiresAt = time.Now().Add(time.Second).UnixMilli()
	sibling := fresh
	sibling.RunID = "live-sibling"
	sibling.Details.EntryID = "immediate"
	sibling.Details.ReplayExpiresAt = 0
	require.ErrorIs(t, db.Transaction(func(tx *gorm.DB) error {
		_, err := repo.ReserveProgramSourceCommits(tx, []repo.ProgramSourceReceipt{fresh, sibling})
		return err
	}), repo.ErrConflict)
	for _, item := range []repo.ProgramSourceReceipt{fresh, sibling} {
		stored, err := repo.ProgramSourceCommitted(ctx, item.RunID, digest)
		require.NoError(t, err)
		require.False(t, stored)
	}
}

func TestStreamDiagnosticCapacityDropsWholeMinutes(t *testing.T) {
	r, store, _, _ := programV2Fixture(t)
	ctx := context.Background()
	db := store.UnsDB()
	start := time.Now().Truncate(time.Minute).Add(time.Minute)
	for minute := 0; minute < 3; minute++ {
		for i := 1; i <= 2; i++ {
			at := start.Add(time.Duration(minute) * time.Minute).UnixMilli()
			require.NoError(t, db.Exec(`INSERT INTO public.uns_stream_diagnostic_minute
				(bucket_start,stream_id,version_id,entry_id,status,error_code,shard,inputs,occurrences,zero_outputs,committed_writes,first_at,last_at) VALUES(?,?,1,'entry','failed','error',0,1,1,0,0,?,?)`, at, i, at, at).Error)
		}
	}
	now := start.Add(3 * time.Minute)
	for i := 0; i < 5; i++ {
		_, err := r.PruneStreamDiagnostics(ctx, now, 1, 3)
		require.NoError(t, err)
	}
	var kept []int64
	require.NoError(t, db.Table("public.uns_stream_diagnostic_minute").Order("bucket_start").Pluck("bucket_start", &kept).Error)
	minute := start.Add(2 * time.Minute).UnixMilli()
	require.Equal(t, []int64{minute, minute}, kept)
	var floor int64
	require.NoError(t, db.Table("public.uns_stream_diagnostic_retention").Where("id=1").Pluck("available_from", &floor).Error)
	require.Equal(t, minute, floor)
	// Exercise the production batch size with more than two complete batches.
	require.NoError(t, db.Exec(`INSERT INTO public.uns_stream_run_history
		(run_id,state_revision,stream_id,version_id,entry_id,model,status,duration_ms,occurred_at)
		SELECT 'history-'||n,1,1,1,'entry','program','succeeded',0,? FROM generate_series(1,1025) n`, now.Add(-8*24*time.Hour).UnixMilli()).Error)
	for _, remaining := range []int64{513, 1, 0} {
		more, err := r.PruneStreamDiagnostics(ctx, now, 512, 0)
		require.NoError(t, err)
		require.Equal(t, remaining > 0, more)
		var count int64
		require.NoError(t, db.Table("public.uns_stream_run_history").Count(&count).Error)
		require.Equal(t, remaining, count)
	}
}

func TestStreamRetentionSkipsBusyStreamsAndIsolatesFailedSweeps(t *testing.T) {
	r, store, stream, version := programV2Fixture(t)
	db := store.UnsDB()
	ctx := context.Background()
	now := time.Now()
	sweepAt := now.Add(8 * 24 * time.Hour)
	owner := openOwner(t, r)
	other := stream
	other.ID++
	other.Name = "second-stream"
	require.NoError(t, db.Create(&other).Error)
	for i, s := range []repo.Stream{stream, other} {
		// Two terminal SOURCE failures with verified identities, no frozen output
		// or effects. Give both the same time to exercise the second cursor key.
		rawID := repo.StreamRawMessageID([]byte(strings.Repeat(string(rune('a'+i)), 16)), now.Add(time.Hour))
		id := []string{"a-busy", "z-free"}[i]
		metadata, err := json.Marshal(map[string]any{"phase": "execution", "requestHash": strings.Repeat("a", 64), "usesNATS": true, "replayExpiresAt": repo.StreamRawExpiry(rawID)})
		require.NoError(t, err)
		require.NoError(t, db.Exec(`INSERT INTO public.uns_stream_run(id,stream_id,version_id,source_id,entry_id,model,status,message_id,summary,created_at)
			VALUES (?,?,?,98,'source','program','failed',?,?::jsonb,?)`, id, s.ID, version.ID, rawID, string(metadata), now.UnixMilli()).Error)
		require.NoError(t, db.Exec("UPDATE public.uns_stream_run SET finished_at=? WHERE id=?", now.UnixMilli(), id).Error)
		require.NoError(t, db.Exec("INSERT INTO public.uns_stream_run_owner(run_id,owner_id) VALUES(?,?)", id, owner.ID()).Error)
	}
	// Representative protected historical rows must not enter the expensive
	// dependency joins or dominate access to the two new identifiable failures.
	require.NoError(t, db.Exec(`INSERT INTO public.uns_stream_run(id,stream_id,model,status,created_at)
		SELECT 'protected-'||n,?,'program','processing',? FROM generate_series(1,4000) n`, stream.ID, now.UnixMilli()).Error)
	require.NoError(t, db.Exec("ANALYZE public.uns_stream_run").Error)
	var plan []string
	require.NoError(t, db.Raw("EXPLAIN (ANALYZE,COSTS OFF) "+repo.StreamRetentionPageSQLForTest, int64(0), "", sweepAt.UnixMilli(), 1).Scan(&plan).Error)
	require.Contains(t, strings.Join(plan, "\n"), "idx_stream_diagnostic_run_prune")
	t.Log(strings.Join(plan, "\n"))

	// Break only the Run dependency check in this test's disposable database.
	// The history sweep must have committed even when the second transaction fails.
	require.NoError(t, db.Exec(`INSERT INTO public.uns_stream_run_history
		(run_id,state_revision,stream_id,version_id,entry_id,model,status,duration_ms,occurred_at)
		VALUES ('old-history',1,?,?, 'source','program','failed',1,?)`, stream.ID, version.ID, now.UnixMilli()).Error)
	require.NoError(t, db.Exec("ALTER TABLE public.uns_stream_effect RENAME TO temporarily_unavailable_effect").Error)
	_, err := r.PruneStreamDiagnostics(ctx, sweepAt, 1, 0)
	require.Error(t, err)
	var count int64
	require.NoError(t, db.Table("public.uns_stream_run_history").Where("run_id='old-history'").Count(&count).Error)
	require.Zero(t, count)
	require.NoError(t, db.Exec("ALTER TABLE public.temporarily_unavailable_effect RENAME TO uns_stream_effect").Error)

	locked := db.Begin()
	require.NoError(t, locked.Error)
	t.Cleanup(func() { locked.Rollback() })
	require.NoError(t, locked.Exec("SELECT id FROM public.program_stream_projection WHERE id=? FOR UPDATE", stream.ID).Error)
	for i := 0; i < 2; i++ {
		more, err := r.PruneStreamDiagnostics(ctx, sweepAt, 1, 0)
		require.NoError(t, err)
		require.True(t, more)
	}
	_, err = r.Run(ctx, "a-busy")
	require.NoError(t, err)
	_, err = r.Run(ctx, "z-free")
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)
	require.NoError(t, locked.Rollback().Error)
	for i := 0; i < 3; i++ {
		_, err = r.PruneStreamDiagnostics(ctx, sweepAt, 1, 0)
		require.NoError(t, err)
	}
	_, err = r.Run(ctx, "a-busy")
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)
}

func TestStreamRetentionOnlyDropsExpiredUnclaimedIntervalSlots(t *testing.T) {
	r, store, stream, version := programV2Fixture(t)
	db := store.UnsDB()
	ctx := context.Background()
	now := time.Now()
	start := now.Add(-48 * time.Hour).UnixMilli()
	schedule := repo.ProgramIntervalSchedule{StreamID: stream.ID, VersionID: version.ID, EntryID: "tick", IntervalMs: 1000, FirstDueAt: start, MaxSlots: 1}
	cases := []struct {
		name     string
		maxAge   time.Duration
		sent     bool
		runState string
		keep     bool
	}{
		{"legacy", 0, true, "", true}, {"abandoned", time.Hour, true, "", false}, {"still-deliverable", 72 * time.Hour, true, "", true},
		{"not-published", time.Hour, false, "", true}, {"unknown-outcome", time.Hour, true, "unknown", true}, {"admitted", time.Hour, true, "processing", true},
	}
	var ids []string
	for i, c := range cases {
		schedule.Now = start + int64(i)*schedule.IntervalMs
		schedule.MessageMaxAge = c.maxAge
		slots, err := r.ScheduleProgramInterval(ctx, schedule)
		require.NoError(t, err)
		require.Len(t, slots, 1)
		slot := slots[0]
		ids = append(ids, slot.ID)
		if c.sent {
			require.NoError(t, r.MarkProgramIntervalSent(ctx, slot.ID))
		}
		if c.runState != "" {
			// Existing admitted work is protected regardless of its terminal outcome.
			id := repo.ProgramRunIdentity(slot.ID, stream.ID, version.ID, "tick")
			require.NoError(t, db.Exec(`INSERT INTO public.uns_stream_run(id,stream_id,version_id,entry_id,model,status,message_id,created_at)
			 VALUES(?,?,?,'tick','program',?,?,?)`, id, stream.ID, version.ID, c.runState, slot.ID, start).Error)
		}
	}
	for i := 0; i <= len(cases); i++ {
		_, err := r.PruneStreamDiagnostics(ctx, now, 1, 0)
		require.NoError(t, err)
	}
	for i, c := range cases {
		var count int64
		require.NoError(t, db.Model(&repo.StreamProgramIntervalOutbox{}).Where("id=?", ids[i]).Count(&count).Error)
		require.Equal(t, c.keep, count == 1, c.name)
	}
	// Replaying the original evicted message after GC cannot create a new Run.
	abandoned := ids[1]
	run := repo.StreamRun{ID: repo.ProgramRunIdentity(abandoned, stream.ID, version.ID, "tick"), StreamID: stream.ID, VersionID: version.ID, EntryID: "tick", Model: "program", Status: "processing", MessageID: abandoned, InputResourceRef: "interval", InputReceivedAt: start + 1000, CreatedAt: now.UnixMilli(), Summary: "{}"}
	_, err := r.AdmitProgramV2Run(ctx, run, false)
	require.ErrorIs(t, err, repo.ErrProgramSourceCommitted)
}

func TestBulkSourceReceiptReplayValidatesExistingIdentities(t *testing.T) {
	_, store, stream, version := programV2Fixture(t)
	db := store.UnsDB()
	digest := strings.Repeat("a", 64)
	makeReceipt := func(id string) repo.ProgramSourceReceipt {
		return repo.ProgramSourceReceipt{RunID: id, Fingerprint: digest, Details: repo.ProgramSourceCommitDetails{StreamID: stream.ID, VersionID: version.ID, EntryID: "telemetry", WriteCount: 1}}
	}
	reserve := func(ids ...repo.ProgramSourceReceipt) (created map[string]bool, err error) {
		err = repo.NewUnsMetaRepo(db).SampleWriteTransaction(context.Background(), func(tx *gorm.DB) error {
			var e error
			created, e = repo.ReserveProgramSourceCommits(tx, ids)
			return e
		})
		return
	}
	a, b, c, d := makeReceipt("a"), makeReceipt("b"), makeReceipt("c"), makeReceipt("d")
	got, err := reserve(a, b)
	require.NoError(t, err)
	require.Equal(t, map[string]bool{"a": true, "b": true}, got)
	var compactCount int
	require.NoError(t, db.Raw(`SELECT count(*) FROM public.uns_stream_commit_receipt WHERE id IN ('programSourceCommit:a','programSourceCommit:b') AND NOT jsonb_exists(data,'identity')`).Scan(&compactCount).Error)
	require.Equal(t, 2, compactCount)
	// Mix a legacy receipt carrying an explicit identity and older payload
	// with a compact receipt. Both must recognize their original input.
	require.NoError(t, db.Exec(`UPDATE uns_stream_commit_receipt SET data=jsonb_set(jsonb_set(data,'{payload,writeCount}','"legacy"'),'{identity}',to_jsonb(id)) WHERE id='programSourceCommit:a'`).Error)
	got, err = reserve(a, b, c)
	require.NoError(t, err)
	require.Equal(t, map[string]bool{"c": true}, got)
	b.Fingerprint = strings.Repeat("b", 64)
	_, err = reserve(d, b)
	require.ErrorIs(t, err, repo.ErrConflict)
	seen, err := repo.ProgramSourceCommitted(db, "d", digest)
	require.NoError(t, err)
	require.False(t, seen)
	require.NoError(t, db.Exec(`UPDATE uns_stream_commit_receipt SET data=jsonb_set(data,'{identity}','"programSourceCommit:other"') WHERE id='programSourceCommit:a'`).Error)
	_, err = reserve(a, d)
	require.ErrorIs(t, err, repo.ErrConflict)
}
