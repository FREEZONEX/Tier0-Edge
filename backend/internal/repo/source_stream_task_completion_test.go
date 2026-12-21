package repo_test

// 真实 PG 验证完成状态的锁顺序、失败回滚、部分失败及恢复注记，不执行脚本或设备调用。
import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestProgramTaskCompletionLocksRunBeforeTask(t *testing.T) {
	store, r, owner, stream, version := recoveryFixture(t)
	task := freezeRecoveryTask(t, r, owner, stream, version, "completion-lock-order")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	blocker := store.UnsDB().WithContext(ctx).Begin()
	require.NoError(t, blocker.Error)
	defer blocker.Rollback()
	require.NoError(t, blocker.Exec(`SELECT id FROM public.uns_stream_run WHERE id=? FOR UPDATE`, task.ID).Error)
	finished, result := make(chan struct{}), make(chan error, 1)
	go func() {
		defer close(finished)
		result <- r.FinishProgramV2Task(ctx, task.ID, "succeeded", `{}`, 1)
	}()
	defer func() { _ = blocker.Rollback(); cancel(); <-finished }()
	require.Eventually(t, func() bool {
		var waiting bool
		err := store.UnsDB().WithContext(ctx).Raw(`SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE datname=current_database() AND wait_event_type='Lock'
			AND query ILIKE '%uns_stream_run%')`).Scan(&waiting).Error
		return err == nil && waiting
	}, 3*time.Second, 10*time.Millisecond)
	// The blocked completion must leave Task available to another transaction.
	require.NoError(t, store.UnsDB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`SET LOCAL lock_timeout='200ms'`).Error; err != nil {
			return err
		}
		return tx.Exec(`SELECT id FROM public.uns_stream_task WHERE id=? FOR UPDATE`, task.ID).Error
	}))
	require.NoError(t, blocker.Rollback().Error)
	require.NoError(t, <-result)
}

func TestProgramTaskCompletionRollsBackRecoveryFailure(t *testing.T) {
	store, r, owner, stream, version := recoveryFixture(t)
	task := freezeRecoveryTask(t, r, owner, stream, version, "completion-rollback")
	ctx := context.Background()
	require.NoError(t, store.UnsDB().Exec(`CREATE FUNCTION public.reject_recovery_completion() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'completion unavailable'; END $$;
		CREATE TRIGGER reject_recovery_completion BEFORE UPDATE OF recovery_state ON public.uns_stream_run_owner
		FOR EACH ROW WHEN(NEW.recovery_state='completed') EXECUTE FUNCTION public.reject_recovery_completion()`).Error)
	require.Error(t, r.FinishProgramV2Task(ctx, task.ID, "succeeded", `{"committed":true}`, 1))
	run, err := r.Run(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, "processing", run.Status)
	stored, err := r.Task(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, "pending", stored.Status)
	require.Equal(t, "pending", recoveryState(t, store, task.ID).RecoveryState)
	require.NoError(t, store.UnsDB().Exec(`DROP TRIGGER reject_recovery_completion ON public.uns_stream_run_owner; DROP FUNCTION public.reject_recovery_completion()`).Error)
	require.NoError(t, r.FinishProgramV2Task(ctx, task.ID, "partial-failure", `{"committed":false}`, 2))
	require.Equal(t, "pending", recoveryState(t, store, task.ID).RecoveryState)
	dueRecovery(t, store, task.ID)
	claim, found, err := r.ClaimProgramOutputRecovery(ctx)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, 1, claim.Attempt)
	require.NoError(t, r.FinishProgramV2Task(ctx, task.ID, "succeeded", `{"committed":true}`, 3))
	state := recoveryState(t, store, task.ID)
	require.Equal(t, "completed", state.RecoveryState)
	require.Equal(t, 1, state.RecoveryAttempts)
	require.Zero(t, state.RecoveryAfter)
	require.Nil(t, state.RecoveryToken)
	run, err = r.Run(ctx, task.ID)
	require.NoError(t, err)
	var summary map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(run.Summary), &summary))
	require.JSONEq(t, `"original"`, string(summary["requestHash"]))
	require.JSONEq(t, `{"state":"completed","attempts":1,"reason":""}`, string(summary["outputRecovery"]))
	require.NoError(t, r.FinishProgramV2Task(ctx, task.ID, "partial-failure", `{}`, 4))
	after, err := r.Run(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, "succeeded", after.Status)
	require.JSONEq(t, run.Summary, after.Summary)
}
