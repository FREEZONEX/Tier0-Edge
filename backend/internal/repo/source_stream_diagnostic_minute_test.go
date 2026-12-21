package repo_test

// 验证分钟统计只记新输入和状态转换，异常可合并、回执批写可重放且不泄漏错误原文。
import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestStreamDiagnosticMinuteOutcomeAndReplay(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	ctx, r := context.Background(), repo.NewSourceStreamRepo(store)
	streamID := int64(91)
	newRun := func(id, status, summary string) {
		t.Helper()
		created, err := r.ReserveRun(ctx, repo.StreamRun{ID: id, StreamID: streamID, VersionID: 7, EntryID: "collect", Model: "program", Status: status, Summary: summary, CreatedAt: time.Now().UnixMilli()})
		require.NoError(t, err)
		require.True(t, created)
	}
	newRun("a", "processing", `{}`)
	newRun("b", "processing", `{}`)
	errorSummary := `{"errorCode":"SOURCE_READ_TIMEOUT","hostError":{"message":"private input"}}`
	done := make(chan error, 2)
	for _, id := range []string{"a", "b"} {
		go func() { done <- r.FinishRun(ctx, id, "failed", errorSummary, 3) }()
	}
	require.NoError(t, <-done)
	require.NoError(t, <-done)
	// Updating the summary (or setting status to its current value) is not a second failure.
	require.NoError(t, db.Exec("UPDATE public.uns_stream_run SET status=status,summary=summary || '{\"new\":true}'::jsonb WHERE id='a'").Error)
	newRun("c", "failed", `{"errorCode":"SCRIPT_TIMEOUT"}`)
	newRun("d", "failed", `{"errorCode":"arbitrary_device_or_private_text"}`)
	newRun("e", "result-unknown", errorSummary)
	newRun("s", "succeeded", `{"phase":"uns-commit","targets":[{"status":"succeeded"}]}`)
	newRun("z", "succeeded", `{"phase":"uns-commit","targets":[]}`)
	newRun("cloud", "succeeded", `{"phase":"uns-commit","commitScope":"localAcceptance","targets":[{"status":"pendingUpload"}]}`)

	type metric struct {
		Status, Code                       string
		Occurrences, Inputs, Empty, Writes int64
	}
	var rows []metric
	require.NoError(t, db.Raw(`SELECT status,error_code AS code,sum(occurrences) AS occurrences,sum(inputs) AS inputs,
		sum(zero_outputs) AS empty,sum(committed_writes) AS writes FROM public.uns_stream_diagnostic_minute
		WHERE stream_id=? GROUP BY status,error_code`, streamID).Scan(&rows).Error)
	require.ElementsMatch(t, []metric{
		{"admitted", "", 0, 2, 0, 0}, {"failed", "SOURCE_READ_TIMEOUT", 2, 0, 0, 0}, {"failed", "SCRIPT_TIMEOUT", 1, 1, 0, 0},
		{"failed", "EXECUTION_FAILED", 1, 1, 0, 0}, {"unknown", "RESULT_UNKNOWN", 1, 1, 0, 0}, {"succeeded", "", 3, 3, 1, 1},
	}, rows)
	var valid bool
	require.NoError(t, db.Raw(`SELECT bool_and(first_at<=last_at AND first_run_id IN ('a','b') AND shard=0)
		FROM public.uns_stream_diagnostic_minute WHERE error_code='SOURCE_READ_TIMEOUT'`).Scan(&valid).Error)
	require.True(t, valid)
	var writesAt, lastInput int64
	require.NoError(t, db.Raw("SELECT max(last_write_at) FROM public.uns_stream_diagnostic_minute WHERE stream_id=?", streamID).Scan(&writesAt).Error)
	require.NoError(t, db.Raw("SELECT max(last_input_at) FROM public.uns_stream_diagnostic_minute WHERE stream_id=?", streamID).Scan(&lastInput).Error)
	var committedAt, latestAdmission int64
	require.NoError(t, db.Raw("SELECT updated_at FROM public.uns_stream_run WHERE id='s'").Scan(&committedAt).Error)
	require.NoError(t, db.Raw("SELECT updated_at FROM public.uns_stream_run WHERE id='cloud'").Scan(&latestAdmission).Error)
	require.Equal(t, committedAt, writesAt)
	require.Equal(t, latestAdmission, lastInput)

	// Split a real batch across two minutes, retry it, then roll a new receipt
	// back. Neither ON CONFLICT nor rollback may increment counters.
	bucket := time.Now().Truncate(time.Minute).Add(-3 * time.Minute).UnixMilli()
	require.NoError(t, db.Exec("UPDATE public.uns_stream_diagnostic_retention SET available_from=? WHERE id=1", bucket).Error)
	fingerprint := strings.Repeat("b", 64)
	writeBatch := func(tx *gorm.DB) error {
		return tx.Exec(`INSERT INTO public.uns_stream_commit_receipt(id,data,revision,created_at,updated_at)
			SELECT 'programSourceCommit:test-'||n, jsonb_build_object('type','programSourceCommit','payload',
			jsonb_build_object('digest',?::text,'streamId',101,'versionId',19,'entryId','source','writeCount',n,
				'visibleRun',n=3,'localAcceptance',n=3)),1,?::bigint+60000*(n/2),?::bigint
			FROM generate_series(0,3) n ON CONFLICT DO NOTHING`, fingerprint, bucket, bucket).Error
	}
	require.NoError(t, db.Transaction(writeBatch))
	require.NoError(t, db.Transaction(writeBatch))
	rollback := fmt.Errorf("rollback test")
	require.ErrorIs(t, db.Transaction(func(tx *gorm.DB) error {
		_, err := repo.ReserveProgramSourceCommit(tx, "rolled-back", fingerprint, repo.ProgramSourceCommitDetails{StreamID: 101, VersionID: 19, EntryID: "source", WriteCount: 9})
		require.NoError(t, err)
		return rollback
	}), rollback)
	var results []struct{ BucketStart, Inputs, Occurrences, Writes, Empty, LastInput, LastWrite int64 }
	require.NoError(t, db.Raw(`SELECT bucket_start,sum(inputs) AS inputs,sum(occurrences) AS occurrences,
		sum(committed_writes) AS writes,sum(zero_outputs) AS empty,max(last_input_at) AS last_input,max(last_write_at) AS last_write
		FROM public.uns_stream_diagnostic_minute WHERE stream_id=101 GROUP BY bucket_start ORDER BY bucket_start`).Scan(&results).Error)
	require.Len(t, results, 2)
	require.EqualValues(t, []int64{bucket, 2, 2, 1, 1, bucket, bucket},
		[]int64{results[0].BucketStart, results[0].Inputs, results[0].Occurrences, results[0].Writes, results[0].Empty, results[0].LastInput, results[0].LastWrite})
	next := bucket + 60000
	require.EqualValues(t, []int64{next, 1, 1, 2, 0, next, next},
		[]int64{results[1].BucketStart, results[1].Inputs, results[1].Occurrences, results[1].Writes, results[1].Empty, results[1].LastInput, results[1].LastWrite})
}
