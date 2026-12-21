package repo

import "gorm.io/gorm"

// Materialize the Run lock before reading and locking its Task, matching
// recovery's lock order. Only identity, status and the preserved summary are
// needed here; loading the frozen output again is unnecessary.
func lockProgramTaskCompletion(tx *gorm.DB, id string) (StreamRun, StreamTask, error) {
	var state struct {
		Run  StreamRun  `gorm:"embedded;embeddedPrefix:run_"`
		Task StreamTask `gorm:"embedded;embeddedPrefix:task_"`
	}
	query := tx.Raw(`WITH locked_run AS MATERIALIZED (
		SELECT id,model,stream_id,version_id,entry_id,status,summary
		FROM public.uns_stream_run WHERE id=? FOR UPDATE
	), locked_task AS MATERIALIZED (
		SELECT task.model,task.stream_id,task.version_id,task.entry_id,task.status
		FROM public.uns_stream_task AS task JOIN locked_run AS run ON task.id=run.id
		FOR UPDATE OF task
	)
	SELECT run.model AS run_model,run.stream_id AS run_stream_id,run.version_id AS run_version_id,
		run.entry_id AS run_entry_id,run.status AS run_status,run.summary AS run_summary,
		task.model AS task_model,task.stream_id AS task_stream_id,task.version_id AS task_version_id,
		task.entry_id AS task_entry_id,task.status AS task_status
	FROM locked_run AS run CROSS JOIN locked_task AS task`, id).Scan(&state)
	if query.Error != nil {
		return StreamRun{}, StreamTask{}, query.Error
	}
	if query.RowsAffected != 1 {
		return StreamRun{}, StreamTask{}, gorm.ErrRecordNotFound
	}
	return state.Run, state.Task, nil
}

// RETURNING dependencies order the writes Task -> Run -> recovery binding.
// A partial failure keeps recovery pending; successful historical runs need
// no binding. All changes still belong to the caller's business transaction.
func updateProgramTaskCompletion(tx *gorm.DB, id, status, summary string, durationMs int64) error {
	var updated struct {
		TaskRows         int64
		RunRows          int64
		RecoveryAttempts *int
	}
	query := tx.Raw(`WITH completed_task AS (
		UPDATE public.uns_stream_task SET status=?
		WHERE id=? AND model='program' AND status IN ('pending','partial-failure') RETURNING id
	), completed_run AS (
		UPDATE public.uns_stream_run AS run SET status=?,summary=?::jsonb,duration_ms=?
		FROM completed_task AS task
		WHERE run.id=task.id AND run.model='program' AND run.status IN ('processing','partial-failure')
		RETURNING run.id
	), completed_recovery AS (
		UPDATE public.uns_stream_run_owner AS binding
		SET recovery_state='completed',recovery_after=0,recovery_token=NULL
		FROM completed_run AS run WHERE binding.run_id=run.id AND ?::boolean
		RETURNING binding.recovery_attempts
	)
	SELECT (SELECT count(*) FROM completed_task) AS task_rows,
		(SELECT count(*) FROM completed_run) AS run_rows,
		(SELECT recovery_attempts FROM completed_recovery) AS recovery_attempts`,
		status, id, status, summary, durationMs, status == "succeeded").Scan(&updated)
	if query.Error != nil {
		return query.Error
	}
	if updated.TaskRows != 1 || updated.RunRows != 1 {
		return ErrConflict
	}
	if updated.RecoveryAttempts != nil && *updated.RecoveryAttempts > 0 {
		return annotateProgramOutputRecovery(tx, id, "completed", *updated.RecoveryAttempts, "")
	}
	return nil
}
