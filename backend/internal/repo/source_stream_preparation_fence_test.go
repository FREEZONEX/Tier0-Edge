package repo_test

import (
	"context"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func preparationTask(run repo.StreamRun) repo.StreamTask {
	return repo.StreamTask{ID: run.ID, SourceID: run.SourceID, StreamID: run.StreamID,
		VersionID: run.VersionID, EntryID: run.EntryID, Model: "program",
		Output: `{"value":1e2,"outputs":[]}`, ReceivedAt: time.Now().UnixMilli()}
}

func TestProgramPreparationMetadataGatePrecedesOwnerAndRun(t *testing.T) {
	for _, phase := range []string{"admission", "freeze", "historical-freeze"} {
		t.Run(phase, func(t *testing.T) {
			store, _ := testkit.NewTestDB(t)
			r := repo.NewSourceStreamRepo(store)
			stream, version := ownerProgram(t, r)
			owner := openOwner(t, r)
			run := ownerRun(stream, version, "metadata-first")
			if phase != "admission" {
				var err error
				if phase == "historical-freeze" {
					_, err = r.AdmitProgramV2Run(context.Background(), run, true)
				} else {
					_, err = r.AdmitOwnedProgramV2Run(context.Background(), run, true, owner.ID(), nil)
				}
				require.NoError(t, err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			blocker := store.UnsDB().WithContext(ctx).Begin()
			require.NoError(t, blocker.Error)
			defer blocker.Rollback()
			require.NoError(t, blocker.Exec("SELECT pg_advisory_xact_lock(814206108)").Error)
			finished, result := make(chan struct{}), make(chan error, 1)
			go func() {
				defer close(finished)
				if phase == "admission" {
					_, err := r.AdmitOwnedProgramV2Run(ctx, run, true, owner.ID(), nil)
					result <- err
				} else {
					_, err := r.PutProgramV2Task(ctx, preparationTask(run), run)
					result <- err
				}
			}()
			defer func() { _ = blocker.Rollback(); cancel(); <-finished }()
			require.Eventually(t, func() bool {
				var waiting bool
				err := store.UnsDB().WithContext(ctx).Raw(`SELECT EXISTS(SELECT 1 FROM pg_stat_activity
					WHERE datname=current_database() AND wait_event_type='Lock' AND wait_event='advisory')`).Scan(&waiting).Error
				return err == nil && waiting
			}, 3*time.Second, 10*time.Millisecond)
			// A configuration writer owns the metadata gate. The queued
			// execution must not yet own a later owner/Run row lock.
			require.NoError(t, store.UnsDB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
				if phase == "historical-freeze" {
					return tx.Exec("SELECT id FROM public.uns_stream_run WHERE id=? FOR UPDATE NOWAIT", run.ID).Error
				}
				return tx.Exec("SELECT id FROM public.uns_stream_execution_owner WHERE id=? FOR UPDATE NOWAIT", owner.ID()).Error
			}))
			require.NoError(t, blocker.Rollback().Error)
			select {
			case err := <-result:
				require.NoError(t, err)
			case <-ctx.Done():
				t.Fatal("preparation did not resume after the metadata gate")
			}
		})
	}
}

func TestProgramPreparationRecoveryFailureRollsBackFrozenOutput(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	r, ctx := repo.NewSourceStreamRepo(store), context.Background()
	stream, version := ownerProgram(t, r)
	owner := openOwner(t, r)
	run := ownerRun(stream, version, "freeze-atomic")
	_, err := r.AdmitOwnedProgramV2Run(ctx, run, true, owner.ID(), nil)
	require.NoError(t, err)
	require.NoError(t, store.UnsDB().Exec(`CREATE FUNCTION public.reject_preparation_recovery() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'injected preparation recovery failure'; END $$`).Error)
	require.NoError(t, store.UnsDB().Exec(`CREATE TRIGGER reject_preparation_recovery BEFORE UPDATE ON public.uns_stream_run_owner
		FOR EACH ROW WHEN(NEW.recovery_state='pending' AND OLD.recovery_state='waiting')
		EXECUTE FUNCTION public.reject_preparation_recovery()`).Error)
	_, err = r.PutProgramV2Task(ctx, preparationTask(run), run)
	require.Error(t, err)
	_, err = r.Task(ctx, run.ID)
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)
	var state string
	require.NoError(t, store.UnsDB().Raw("SELECT recovery_state FROM public.uns_stream_run_owner WHERE run_id=?", run.ID).Scan(&state).Error)
	require.Equal(t, "waiting", state)
	require.NoError(t, store.UnsDB().Exec("DROP TRIGGER reject_preparation_recovery ON public.uns_stream_run_owner").Error)
	stored, err := r.PutProgramV2Task(ctx, preparationTask(run), run)
	require.NoError(t, err)
	loaded, err := r.Task(ctx, run.ID)
	require.NoError(t, err)
	require.Equal(t, loaded.Output, stored.Output, "the first caller receives stored JSONB normalization")
	var nullableSource, sameTransaction bool
	require.NoError(t, store.UnsDB().Raw(`SELECT task.source_id IS NULL,task.xmin=binding.xmin
		FROM public.uns_stream_task AS task JOIN public.uns_stream_run_owner AS binding ON binding.run_id=task.id
		WHERE task.id=?`, run.ID).Row().Scan(&nullableSource, &sameTransaction))
	require.True(t, nullableSource, "a standalone execution retains the nullable Source identity")
	require.True(t, sameTransaction)
}

func TestProgramPreparationAdmissionAssociationIsAtomic(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	r, ctx := repo.NewSourceStreamRepo(store), context.Background()
	stream, version := ownerProgram(t, r)
	owner := openOwner(t, r)
	run := ownerRun(stream, version, "admission-atomic")
	run.MessageID, run.DurationMs = "original-message", 17
	require.NoError(t, store.UnsDB().Exec(`CREATE FUNCTION public.reject_owner_association() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'injected owner association failure'; END $$;
		CREATE TRIGGER reject_owner_association BEFORE INSERT ON public.uns_stream_run_owner
		FOR EACH ROW EXECUTE FUNCTION public.reject_owner_association()`).Error)
	_, err := r.AdmitOwnedProgramV2Run(ctx, run, true, owner.ID(), []int64{stream.ID})
	require.Error(t, err)
	_, err = r.Run(ctx, run.ID)
	require.ErrorIs(t, err, gorm.ErrRecordNotFound, "failed association must roll back the intent")
	require.NoError(t, store.UnsDB().Exec("DROP TRIGGER reject_owner_association ON public.uns_stream_run_owner").Error)
	created, err := r.AdmitOwnedProgramV2Run(ctx, run, true, owner.ID(), []int64{stream.ID})
	require.NoError(t, err)
	require.True(t, created)
	stored, err := r.Run(ctx, run.ID)
	require.NoError(t, err)
	require.Equal(t, run.ID, stored.ID)
	require.Equal(t, run.MessageID, stored.MessageID)
	require.Equal(t, run.DurationMs, stored.DurationMs)
	require.Equal(t, run.CreatedAt, stored.CreatedAt)
	require.JSONEq(t, run.Summary, stored.Summary)
	var sameTransaction, nullableSource bool
	require.NoError(t, store.UnsDB().Raw(`SELECT run.xmin=binding.xmin,run.source_id IS NULL
		FROM public.uns_stream_run AS run JOIN public.uns_stream_run_owner AS binding ON binding.run_id=run.id
		WHERE run.id=?`, run.ID).Row().Scan(&sameTransaction, &nullableSource))
	require.True(t, sameTransaction)
	require.True(t, nullableSource)
	// A duplicate must not even attempt another association INSERT, adopt the
	// new caller's owner/lineage, or replace the original persisted intent.
	require.NoError(t, store.UnsDB().Exec(`CREATE TRIGGER reject_owner_association BEFORE INSERT ON public.uns_stream_run_owner
		FOR EACH ROW EXECUTE FUNCTION public.reject_owner_association()`).Error)
	otherOwner := openOwner(t, r)
	duplicate := run
	duplicate.MessageID = "replacement-message"
	created, err = r.AdmitOwnedProgramV2Run(ctx, duplicate, true, otherOwner.ID(), []int64{stream.ID + 1})
	require.NoError(t, err)
	require.False(t, created)
	unchanged, err := r.Run(ctx, run.ID)
	require.NoError(t, err)
	require.Equal(t, stored, unchanged)
	lineage, found, err := r.ProgramRunLineage(ctx, run.ID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, []int64{stream.ID}, lineage)
	var ownerID string
	require.NoError(t, store.UnsDB().Raw("SELECT owner_id FROM public.uns_stream_run_owner WHERE run_id=?", run.ID).Scan(&ownerID).Error)
	require.Equal(t, owner.ID(), ownerID)
	duplicate.Summary = `{"requestHash":"replacement"}`
	_, err = r.AdmitOwnedProgramV2Run(ctx, duplicate, true, otherOwner.ID(), nil)
	require.ErrorIs(t, err, repo.ErrConflict)
}

func TestProgramPreparationExistingOutputDoesNotInsertAgain(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	r, ctx := repo.NewSourceStreamRepo(store), context.Background()
	stream, version := ownerProgram(t, r)
	owner := openOwner(t, r)
	run := ownerRun(stream, version, "existing-frozen-output")
	_, err := r.AdmitOwnedProgramV2Run(ctx, run, true, owner.ID(), nil)
	require.NoError(t, err)
	task := preparationTask(run)
	stored, err := r.PutProgramV2Task(ctx, task, run)
	require.NoError(t, err)
	require.NoError(t, store.UnsDB().Exec(`CREATE FUNCTION public.reject_output_insert() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'unexpected output insert'; END $$;
		CREATE TRIGGER reject_output_insert BEFORE INSERT ON public.uns_stream_task
		FOR EACH ROW EXECUTE FUNCTION public.reject_output_insert()`).Error)
	task.Output = `{"outputs":[],"value":"different"}`
	for _, status := range []string{"processing", "succeeded", "failed"} {
		require.NoError(t, store.UnsDB().Exec("UPDATE public.uns_stream_run SET status=? WHERE id=?", status, run.ID).Error)
		again, err := r.PutProgramV2Task(ctx, task, run)
		require.NoError(t, err)
		require.Equal(t, stored, again, "frozen output remains authoritative after %s", status)
	}
	require.NoError(t, store.UnsDB().Exec("UPDATE public.uns_stream_run SET source_id=42 WHERE id=?", run.ID).Error)
	_, err = r.PutProgramV2Task(ctx, task, run)
	require.ErrorIs(t, err, repo.ErrConflict, "the locked Run identity must still match")
	require.NoError(t, store.UnsDB().Exec("UPDATE public.uns_stream_run SET source_id=NULL WHERE id=?", run.ID).Error)
	require.NoError(t, store.UnsDB().Exec("DELETE FROM public.uns_stream_task WHERE id=?", run.ID).Error)
	_, err = r.PutProgramV2Task(ctx, task, run)
	require.ErrorIs(t, err, repo.ErrConflict, "a failed intent without frozen output must not gain output")
	require.NoError(t, store.UnsDB().Exec("DELETE FROM public.uns_stream_run_owner WHERE run_id=?", run.ID).Error)
	require.NoError(t, store.UnsDB().Exec("DELETE FROM public.uns_stream_run WHERE id=?", run.ID).Error)
	_, err = r.PutProgramV2Task(ctx, task, run)
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)
}

func TestProgramPreparationReplaySeesCompletionAfterRunLockWait(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	r := repo.NewSourceStreamRepo(store)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	stream, version := ownerProgram(t, r)
	owner := openOwner(t, r)
	run := ownerRun(stream, version, "freeze-completion-race")
	_, err := r.AdmitOwnedProgramV2Run(ctx, run, true, owner.ID(), nil)
	require.NoError(t, err)
	task := preparationTask(run)
	stored, err := r.PutProgramV2Task(ctx, task, run)
	require.NoError(t, err)
	completion := store.UnsDB().WithContext(ctx).Begin()
	require.NoError(t, completion.Error)
	defer completion.Rollback()
	require.NoError(t, repo.NewSourceStreamRepo(completion).FinishProgramV2Task(ctx, run.ID, "succeeded", `{"phase":"uns-commit","targets":[]}`, 17))
	type result struct {
		task repo.StreamTask
		err  error
	}
	finished := make(chan result, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		value, err := r.PutProgramV2Task(ctx, task, run)
		finished <- result{value, err}
	}()
	defer func() {
		_ = completion.Rollback()
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("freeze replay did not leave its Run lock wait")
		}
	}()
	require.Eventually(t, func() bool {
		var waiting bool
		err := store.UnsDB().WithContext(ctx).Raw(`SELECT EXISTS(SELECT 1 FROM pg_stat_activity
			WHERE datname=current_database() AND wait_event_type='Lock'
			AND query LIKE '%uns_stream_run%')`).Scan(&waiting).Error
		return err == nil && waiting
	}, 3*time.Second, 10*time.Millisecond)
	require.NoError(t, completion.Commit().Error)
	value := <-finished
	require.NoError(t, value.err)
	require.Equal(t, "succeeded", value.task.Status)
	require.Equal(t, stored.Output, value.task.Output)
	actual, err := r.Task(ctx, run.ID)
	require.NoError(t, err)
	require.Equal(t, actual, value.task, "return the post-wait committed row, never a pre-wait snapshot")
}
