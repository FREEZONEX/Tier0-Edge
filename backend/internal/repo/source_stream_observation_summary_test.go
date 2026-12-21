package repo_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestSummarizeStreams24hAndCountFailed(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx, r := store.UnsDB(), context.Background(), repo.NewSourceStreamRepo(store)

	manifest, doc := v2RequestManifest(), `{"script":"run"}`
	// Stream 1: discrete active stream with mixed runs + old run outside 24h window.
	s1, err := r.SaveProgramV2(ctx, repo.Stream{Name: "stream-discrete", Model: "program", Document: doc}, 0, manifest)
	require.NoError(t, err)
	s1, v1, err := r.StageProgramV2(ctx, s1.ID, s1.Revision, 0, doc, manifest, []repo.StreamSourceSnapshot{})
	require.NoError(t, err)
	s1, err = r.ActivateStagedProgramV2(ctx, s1.ID, s1.Revision, v1.ID)
	require.NoError(t, err)

	// Stream 2: continuous OPC UA / subscription stream using batch receipts + minute buckets.
	s2, err := r.SaveProgramV2(ctx, repo.Stream{Name: "stream-continuous", Model: "program", Document: doc}, 0, manifest)
	require.NoError(t, err)
	s2, v2, err := r.StageProgramV2(ctx, s2.ID, s2.Revision, 0, doc, manifest, []repo.StreamSourceSnapshot{})
	require.NoError(t, err)
	s2, err = r.ActivateStagedProgramV2(ctx, s2.ID, s2.Revision, v2.ID)
	require.NoError(t, err)

	// Stream 3: draft (activeVersion = 0).
	s3, err := r.SaveProgramV2(ctx, repo.Stream{Name: "stream-draft", Model: "program", Document: doc}, 0, manifest)
	require.NoError(t, err)

	now := time.Now().Truncate(time.Minute)
	require.NoError(t, db.Exec("UPDATE public.uns_stream_diagnostic_retention SET available_from=? WHERE id=1", now.Add(-30*time.Hour).UnixMilli()).Error)

	insertRun := func(id string, streamID, versionID int64, status string, at time.Time) {
		t.Helper()
		created, err := r.ReserveRun(ctx, repo.StreamRun{
			ID:        id,
			StreamID:  streamID,
			VersionID: versionID,
			EntryID:   "collect",
			Model:     "program",
			Status:    status,
			Summary:   `{}`,
			CreatedAt: at.UnixMilli(),
		})
		require.NoError(t, err)
		require.True(t, created)
	}

	// Outside 24h window: ignored for both count and recent strip.
	insertRun("old-fail", s1.ID, v1.ID, "failed", now.Add(-25*time.Hour))
	// The trigger stamps the outcome at insertion, independently of run creation.
	oldOutcome := now.Add(-25 * time.Hour).UnixMilli()
	require.NoError(t, db.Exec("UPDATE public.uns_stream_diagnostic_minute SET bucket_start=?,first_at=?,last_at=? WHERE first_run_id='old-fail'", oldOutcome, oldOutcome, oldOutcome).Error)

	// Inside 24h window for discrete s1: 14 runs -> top 12 ordered older -> latest.
	for i := 0; i < 10; i++ {
		insertRun(fmt.Sprintf("ok-%02d", i), s1.ID, v1.ID, "succeeded", now.Add(-time.Duration(20-i)*time.Minute))
	}
	insertRun("fail-1", s1.ID, v1.ID, "failed", now.Add(-9*time.Minute))
	insertRun("fail-2", s1.ID, v1.ID, "partial-failure", now.Add(-8*time.Minute))
	insertRun("unk-1", s1.ID, v1.ID, "result-unknown", now.Add(-7*time.Minute))
	insertRun("ok-last", s1.ID, v1.ID, "succeeded", now.Add(-6*time.Minute))

	// Continuous s2: pure-source batch receipt populates uns_stream_diagnostic_minute automatically via trigger.
	key := collectorBatchKey(s2.ID, v2.ID, "healthy-batch", now.Add(time.Hour))
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		created, e := repo.ReserveProgramSourceBatch(tx, key, collectorDigest("healthy-batch"), collectorMembers(key, 3))
		require.NoError(t, e)
		require.True(t, created)
		return nil
	}))

	// Multiple entries served by one failed watch produce one acquisition attempt
	// for the release. A retry is a new attempt, including after recovery.
	ids, versions := []int64{s2.ID, s2.ID}, []int64{v2.ID, v2.ID}
	require.NoError(t, r.RecordAcquisitionFailure(ctx, ids, versions, "interrupted", now.Add(-25*time.Hour)))
	require.NoError(t, r.RecordAcquisitionFailure(ctx, ids, versions, "connection", now.Add(-3*time.Minute)))
	require.NoError(t, r.RecordAcquisitionFailure(ctx, ids, versions, "connection", now.Add(-3*time.Minute+time.Second)))
	require.NoError(t, r.RecordAcquisitionFailure(ctx, ids, versions, "interrupted", now.Add(-4*time.Minute)))
	require.NoError(t, r.RecordAcquisitionFailure(ctx, ids, versions, "timeout", now.Add(-2*time.Minute)))
	require.NoError(t, r.RecordAcquisitionFailure(ctx, []int64{s2.ID}, []int64{v1.ID}, "connection", now))

	summaries, err := r.SummarizeStreams24h(ctx, []repo.StreamSummaryTarget{
		{StreamID: s1.ID, VersionID: s1.ActiveVersion, Continuous: false},
		{StreamID: s2.ID, VersionID: s2.ActiveVersion, Continuous: true},
		{StreamID: s3.ID, VersionID: s3.ActiveVersion, Continuous: false},
	}, now.Add(time.Minute))
	require.NoError(t, err)

	sum1 := summaries[s1.ID]
	require.Equal(t, "run", sum1.Granularity)
	require.EqualValues(t, 2, sum1.FailedRuns24h)
	require.Len(t, sum1.RecentRuns, 12)
	require.Equal(t, "ok-02", sum1.RecentRuns[0].RunID)
	require.Equal(t, "succeeded", sum1.RecentRuns[0].Status)
	require.Equal(t, "failed", sum1.RecentRuns[8].Status)
	require.Equal(t, "failed", sum1.RecentRuns[9].Status)
	require.Equal(t, "unknown", sum1.RecentRuns[10].Status)
	require.Equal(t, "ok-last", sum1.RecentRuns[11].RunID)
	require.Less(t, sum1.RecentRuns[0].At, sum1.RecentRuns[11].At)

	sum2 := summaries[s2.ID]
	obs, err := r.ObserveStream(ctx, s2.ID, now.Add(time.Minute))
	require.NoError(t, err)
	require.Equal(t, sum2.AcquisitionFailures24h, obs.Evidence.AcquisitionFailures)
	require.Zero(t, obs.Evidence.FailedRuns)
	issues := make(map[int64]int64)
	for _, minute := range obs.Activity.Minutes {
		if minute.IssueCount > 0 {
			issues[minute.BucketStart] = minute.IssueCount
		}
	}
	require.Equal(t, map[int64]int64{
		now.Add(-4 * time.Minute).UnixMilli(): 1,
		now.Add(-3 * time.Minute).UnixMilli(): 2,
		now.Add(-2 * time.Minute).UnixMilli(): 1,
	}, issues)
	obs, err = r.ObserveStream(ctx, s1.ID, now.Add(time.Minute))
	require.NoError(t, err)
	require.Zero(t, obs.Evidence.AcquisitionFailures)
	require.Equal(t, sum1.FailedRuns24h, obs.Evidence.FailedRuns)
	var runIssues int64
	for _, minute := range obs.Activity.Minutes {
		runIssues += minute.IssueCount
	}
	require.EqualValues(t, 3, runIssues)
	require.EqualValues(t, 4, sum2.AcquisitionFailures24h)
	require.Equal(t, map[string]int64{"connection": 2, "interrupted": 1, "timeout": 1}, sum2.AcquisitionFailuresByReason)
	require.Equal(t, "timeout", sum2.LastAcquisitionFailure)
	require.Zero(t, sum1.AcquisitionFailures24h)
	require.Equal(t, "minute", sum2.Granularity)
	require.EqualValues(t, 0, sum2.FailedRuns24h)
	require.Len(t, sum2.RecentRuns, 1)
	require.Equal(t, "succeeded", sum2.RecentRuns[0].Status)
	require.EqualValues(t, 3, sum2.RecentRuns[0].Succeeded)

	sum3 := summaries[s3.ID]
	require.EqualValues(t, 0, sum3.FailedRuns24h)
	require.Empty(t, sum3.RecentRuns)

	failedCount, err := r.CountFailedStreams24h(ctx, repo.StreamFilter{}, now.Add(time.Minute))
	require.NoError(t, err)
	require.EqualValues(t, 2, failedCount)

	filteredCount, err := r.CountFailedStreams24h(ctx, repo.StreamFilter{Search: "continuous"}, now.Add(time.Minute))
	require.NoError(t, err)
	require.EqualValues(t, 1, filteredCount)
}

func TestStreamDiagnosticDrilldown(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx, r := store.UnsDB(), context.Background(), repo.NewSourceStreamRepo(store)
	const stream, version = int64(51), int64(9)
	const entry = "collect"
	err := db.Exec(`INSERT INTO uns_stream_run(id,stream_id,version_id,entry_id,model,status,summary,created_at)
        SELECT id,stream_id,version_id,'collect','program',status,'{}'::jsonb,1
        FROM (VALUES ('a',51,9,'failed'),('b',51,9,'failed'),('c',51,9,'partial-failure'),
        ('ok',51,9,'succeeded'),('pending',51,9,'running'),('unknown',51,9,'unknown'),('old-version',51,8,'failed'),('other-stream',52,9,'failed')) v(id,stream_id,version_id,status)`).Error
	require.NoError(t, err)
	var bucket int64
	require.NoError(t, db.Raw("SELECT bucket_start FROM uns_stream_diagnostic_minute WHERE first_run_id='a' OR first_run_id='b' ORDER BY bucket_start DESC LIMIT 1").Scan(&bucket).Error)
	at := time.UnixMilli(bucket).Add(2 * time.Second)
	for _, delta := range []time.Duration{0, time.Second, -25 * time.Hour} {
		require.NoError(t, r.RecordAcquisitionFailure(ctx, []int64{stream}, []int64{version}, "timeout", at.Add(delta)))
	}
	filter := repo.StreamDiagnosticFilter{Scope: "issues24h", Bucket: bucket}
	issues, count, err := r.DiagnosticGroups(ctx, stream, version, filter, 1, 10)
	require.NoError(t, err)
	require.EqualValues(t, 4, count)
	var found bool
	for i, issue := range issues {
		paged, total, err := r.DiagnosticGroups(ctx, stream, version, filter, i+1, 1)
		require.NoError(t, err)
		require.Equal(t, count, total)
		require.Equal(t, []repo.StreamDiagnosticGroup{issue}, paged)
		if issue.Status == "acquisition-failed" {
			found = true
			require.Equal(t, "timeout", issue.ErrorCode)
			require.EqualValues(t, 2, issue.Occurrences)
			require.Equal(t, at.UnixMilli(), issue.FirstAt)
			require.Equal(t, at.Add(time.Second).UnixMilli(), issue.LastAt)
			require.Empty(t, issue.FirstRunID)
		}
	}
	require.True(t, found)
	filter.Scope = "failures24h"
	rows, total, err := r.DiagnosticGroups(ctx, stream, version, filter, 1, 10)
	require.NoError(t, err)
	require.EqualValues(t, 2, total)
	require.EqualValues(t, 3, rows[0].Occurrences+rows[1].Occurrences)
	filter.Scope = "minute"
	rows, total, err = r.DiagnosticGroups(ctx, stream, version, filter, 1, 10)
	require.NoError(t, err)
	require.EqualValues(t, 5, total)
	require.Len(t, rows, 5)
	require.ElementsMatch(t, issues, rows[:4])
	require.Equal(t, "succeeded", rows[4].Status)
	filter.Group = &repo.StreamDiagnosticGroupKey{EntryID: entry, Status: "failed", ErrorCode: "EXECUTION_FAILED"}
	receipts, err := r.DiagnosticReceipts(ctx, stream, version, filter, 1, 1)
	require.NoError(t, err)
	require.EqualValues(t, 2, receipts.Total)
	require.NotNil(t, receipts.Group)
	require.EqualValues(t, 2, receipts.Group.Occurrences)
	require.Len(t, receipts.List, 1)
	require.Equal(t, receipts.Group.LastAt, receipts.List[0].At)
	next, err := r.DiagnosticReceipts(ctx, stream, version, filter, 2, 1)
	require.NoError(t, err)
	require.Len(t, next.List, 1)
	require.NotEqual(t, receipts.List[0].ID, next.List[0].ID)
	require.NoError(t, db.Exec("DELETE FROM uns_stream_run WHERE id=?", receipts.List[0].ID).Error)
	receipts, err = r.DiagnosticReceipts(ctx, stream, version, filter, 1, 20)
	require.NoError(t, err)
	require.EqualValues(t, 1, receipts.Total)
	require.NotNil(t, receipts.Group)
	require.EqualValues(t, 2, receipts.Group.Occurrences, "pruning a receipt must not reduce the occurrence count")
	filter.Group = &repo.StreamDiagnosticGroupKey{EntryID: entry, Status: "succeeded"}
	receipts, err = r.DiagnosticReceipts(ctx, stream, version, filter, 1, 20)
	require.NoError(t, err)
	require.EqualValues(t, 1, receipts.Total)
	require.Equal(t, "ok", receipts.List[0].ID)
	filter.Bucket -= time.Minute.Milliseconds()
	receipts, err = r.DiagnosticReceipts(ctx, stream, version, filter, 1, 20)
	require.NoError(t, err)
	require.Zero(t, receipts.Total)
	require.Nil(t, receipts.Group)
}
