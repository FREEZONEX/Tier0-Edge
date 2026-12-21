package repo

import "gorm.io/gorm"

// The caller locks the Run in a preceding statement. A new statement snapshot
// then sees any output or completion committed while that lock was awaited.
// Reading existing output, inserting new output and scheduling recovery share
// one statement without changing the Run -> output -> recovery lock order.
func freezeProgramTask(tx *gorm.DB, item StreamTask, mayInsert bool) (StreamTask, error) {
	var sourceID any
	if item.SourceID != 0 {
		sourceID = item.SourceID
	}
	var stored StreamTask
	q := tx.Raw(`WITH previous_output AS MATERIALIZED (
		SELECT * FROM public.uns_stream_task WHERE id=?
	), frozen_output AS (
		INSERT INTO public.uns_stream_task
			(id,source_id,stream_id,version_id,entry_id,source_revision,model,output,received_at,status,sent_at,created_at)
		SELECT ?,?,?,?,?,?,?,?::jsonb,?,?,?,?
		WHERE ? AND NOT EXISTS (SELECT 1 FROM previous_output)
		RETURNING *
	), chosen_output AS MATERIALIZED (
		SELECT * FROM previous_output UNION ALL SELECT * FROM frozen_output
	), scheduled_recovery AS (
		UPDATE public.uns_stream_run_owner AS binding
		SET recovery_state='pending',recovery_after=`+programRecoveryClockSQL+`+?
		FROM chosen_output AS frozen
		WHERE binding.run_id=frozen.id AND binding.recovery_state='waiting'
		RETURNING binding.run_id
	)
	SELECT frozen.id,frozen.source_id,frozen.stream_id,frozen.version_id,frozen.entry_id,
		frozen.source_revision,frozen.model,frozen.output::text AS output,frozen.received_at,
		frozen.status,frozen.sent_at,frozen.created_at
	FROM chosen_output AS frozen`, item.ID,
		item.ID, sourceID, item.StreamID, item.VersionID,
		item.EntryID, item.SourceRevision, item.Model, item.Output, item.ReceivedAt,
		item.Status, item.SentAt, item.CreatedAt, mayInsert, programOutputRecoveryGrace.Milliseconds()).Scan(&stored)
	if q.Error != nil {
		return StreamTask{}, q.Error
	}
	if q.RowsAffected != 1 || stored.ID == "" ||
		stored.StreamID != item.StreamID || stored.VersionID != item.VersionID ||
		stored.EntryID != item.EntryID || stored.SourceID != item.SourceID || stored.Model != item.Model {
		return StreamTask{}, ErrConflict
	}
	return stored, nil
}
