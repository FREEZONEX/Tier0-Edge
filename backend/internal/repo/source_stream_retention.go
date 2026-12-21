package repo

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"gorm.io/gorm"
)

const (
	streamSuccessRetention    = 24 * time.Hour
	streamDiagnosticRetention = 7 * 24 * time.Hour
)

// PruneStreamDiagnostics limits each table independently. The caller can drain
// backlog promptly without keeping a transaction open across batches.
func (r *SourceStreamRepo) PruneStreamDiagnostics(ctx context.Context, now time.Time, limit, capacity int) (bool, error) {
	if limit <= 0 || limit > 1000 || capacity < 0 || now.IsZero() {
		return false, ErrInvalidArgument
	}
	more := false
	var failures []error
	for _, sweep := range []struct {
		name string
		run  func(*gorm.DB) (bool, error)
	}{
		{"tier0.stream.diagnostic.retention", func(tx *gorm.DB) (bool, error) { return pruneStreamDiagnosticTables(tx, now, limit, capacity) }},
		{"tier0.stream.completed.retention", func(tx *gorm.DB) (bool, error) { return scanCompletedProgramRuns(tx, now, limit) }},
		{"tier0.stream.interval.retention", func(tx *gorm.DB) (bool, error) { return pruneUnclaimedIntervals(tx, now, limit) }},
	} {
		batchCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		var backlog bool
		err := r.db.WithContext(batchCtx).Transaction(func(tx *gorm.DB) error {
			var leader bool
			if err := tx.Raw("SELECT pg_try_advisory_xact_lock(hashtextextended(?,0))", sweep.name).Scan(&leader).Error; err != nil || !leader {
				return err
			}
			var err error
			backlog, err = sweep.run(tx)
			return err
		}, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		cancel()
		if err != nil {
			failures = append(failures, err)
		} else {
			more = more || backlog
		}
	}
	return more, errors.Join(failures...)
}

func pruneStreamDiagnosticTables(tx *gorm.DB, now time.Time, limit, capacity int) (bool, error) {
	more := false
	end := now.Truncate(time.Minute)
	floor := end.Add(-streamDiagnosticRetention).UnixMilli()
	if capacity > 0 {
		// Indexed one-position probe, run infrequently, restricted to closed
		// minutes. Drop the entire boundary minute so counts remain complete.
		var capacityFloor int64
		if err := tx.Raw(`SELECT bucket_start+60000 FROM public.uns_stream_diagnostic_minute
				WHERE bucket_start>=? AND bucket_start<? ORDER BY bucket_start DESC LIMIT 1 OFFSET ?`,
			floor, end.UnixMilli(), capacity).Scan(&capacityFloor).Error; err != nil {
			return false, err
		}
		floor = max(floor, capacityFloor)
	}
	if err := tx.Exec(`UPDATE public.uns_stream_diagnostic_retention SET available_from=?
			WHERE id=1 AND available_from<?`, floor, floor).Error; err != nil {
		return false, err
	}
	cutoff := now.Add(-streamSuccessRetention).UnixMilli()
	for _, sweep := range []struct {
		sql  string
		args []any
	}{
		{`DELETE FROM public.uns_stream_diagnostic_minute WHERE ctid IN (
				SELECT ctid FROM public.uns_stream_diagnostic_minute WHERE bucket_start <
				(SELECT available_from FROM public.uns_stream_diagnostic_retention WHERE id=1)
				ORDER BY bucket_start LIMIT ? FOR UPDATE SKIP LOCKED)`, []any{limit}},
		{`DELETE FROM public.uns_stream_run_history WHERE ctid IN (
				SELECT ctid FROM public.uns_stream_run_history WHERE occurred_at < ? LIMIT ? FOR UPDATE SKIP LOCKED)`, []any{end.Add(-streamDiagnosticRetention).UnixMilli(), limit}},
		{`DELETE FROM public.uns_stream_commit_receipt WHERE ctid IN (
				SELECT ctid FROM public.uns_stream_commit_receipt
				WHERE data->>'type'='programSourceCommit' AND jsonb_exists(data->'payload','replayExpiresAt')
				AND jsonb_typeof(data->'payload'->'replayExpiresAt')='number'
				AND data->'payload'->'replayExpiresAt' > '0'::jsonb AND data->'payload'->'replayExpiresAt' <= to_jsonb(?::bigint)
				AND data->'payload'->'localAcceptance'='false'::jsonb AND NOT (data->'payload' @> '{"visibleRun":true}')
				AND created_at < ? ORDER BY created_at,id LIMIT ? FOR UPDATE SKIP LOCKED)`, []any{now.UnixMilli(), cutoff, limit}},
		{`DELETE FROM public.uns_stream_batch_receipt WHERE ctid IN (
				SELECT ctid FROM public.uns_stream_batch_receipt
				WHERE created_at<? AND replay_expires_at>0 AND replay_expires_at<=? AND local_inputs=0 AND pending_events IS NULL
				ORDER BY created_at LIMIT ? FOR UPDATE SKIP LOCKED)`, []any{cutoff, now.UnixMilli(), limit}},
		{`UPDATE public.uns_stream_batch_receipt SET run_ids=''::bytea,outcomes='{}'::smallint[],
				local_inputs=0,zero_outputs=0,committed_writes=0 WHERE ctid IN (
				SELECT ctid FROM public.uns_stream_batch_receipt WHERE created_at<? AND replay_expires_at<=0
				AND batch_id LIKE 'raw2.%' AND pending_events IS NULL AND input_count>0
				ORDER BY created_at LIMIT ? FOR UPDATE SKIP LOCKED)`, []any{cutoff, limit}},
		// Only the interval scheduler generates raw1 slot IDs. A discarded
		// slot never supplies a recovery payload. Its cursor remains durable.
		{`DELETE FROM public.uns_stream_interval_outbox WHERE ctid IN (
				SELECT ctid FROM public.uns_stream_interval_outbox
				WHERE sent_at=-1 AND id LIKE 'raw1.%' AND due_at < ? LIMIT ? FOR UPDATE SKIP LOCKED)`, []any{cutoff, limit}},
	} {
		q := tx.Exec(sweep.sql, sweep.args...)
		if q.Error != nil {
			return false, q.Error
		}
		more = more || q.RowsAffected >= int64(limit)
	}
	return more, nil
}

const streamRetentionPageSQL = `SELECT id, finished_at FROM public.uns_stream_run
	WHERE model='program' AND status IN ('failed','succeeded') AND summary @> '{"usesNATS":true}'
	AND (jsonb_exists(summary,'replayExpiresAt') OR (source_id IS NULL AND input_resource_ref='interval' AND length(message_id)=64))
	AND (finished_at,id)>(?,?) AND finished_at<? ORDER BY finished_at,id LIMIT ?`

// A PubAck can be followed by broker eviction before admission. Fence against
// the same Stream lock used for admission, then check the expected Run's PK in
// a fresh snapshot. A transaction admitted before expiry is visible by then.
func pruneUnclaimedIntervals(tx *gorm.DB, now time.Time, limit int) (bool, error) {
	type position struct {
		ID    string
		DueAt int64
	}
	var cursor position
	if err := tx.Raw("SELECT slot_scan_id AS id,slot_scan_due_at AS due_at FROM public.uns_stream_diagnostic_retention WHERE id=1").Scan(&cursor).Error; err != nil {
		return false, err
	}
	var page []StreamProgramIntervalOutbox
	if err := tx.Raw(`SELECT id,due_at,stream_id,version_id,entry_id FROM public.uns_stream_interval_outbox
		WHERE sent_at>0 AND id LIKE 'raw1.%' AND (due_at,id)>(?,?) AND due_at<? ORDER BY due_at,id LIMIT ?`,
		cursor.DueAt, cursor.ID, now.Add(-streamSuccessRetention).UnixMilli(), limit).Scan(&page).Error; err != nil {
		return false, err
	}
	candidates := make(map[string]string)
	var streamIDs []int64
	for _, slot := range page {
		expiry := StreamRawExpiry(slot.ID)
		if expiry == 0 || expiry > now.UnixMilli() {
			continue
		}
		digest := programIdentityDigest("program-interval-v2", slot.StreamID, slot.VersionID, slot.EntryID, slot.DueAt)
		if StreamRawMessageID(digest[:], time.UnixMilli(expiry)) != slot.ID {
			continue
		}
		candidates[slot.ID] = ProgramRunIdentity(slot.ID, slot.StreamID, slot.VersionID, slot.EntryID)
		streamIDs = append(streamIDs, slot.StreamID)
	}
	var deleted int64
	if len(candidates) > 0 {
		var streams []int64
		if err := tx.Raw(`SELECT id FROM public.program_stream_projection WHERE id IN ? ORDER BY id FOR UPDATE SKIP LOCKED`, streamIDs).Scan(&streams).Error; err != nil {
			return false, err
		}
		if len(streams) > 0 {
			pairs, err := json.Marshal(candidates)
			if err != nil {
				return false, err
			}
			q := tx.Exec(`DELETE FROM public.uns_stream_interval_outbox slot USING jsonb_each_text(?::jsonb) pair(slot_id,run_id)
				WHERE slot.id=pair.slot_id AND slot.stream_id IN ? AND slot.sent_at>0
				AND NOT EXISTS (SELECT FROM public.uns_stream_run r WHERE r.id=pair.run_id)`, string(pairs), streams)
			if q.Error != nil {
				return false, q.Error
			}
			deleted = q.RowsAffected
		}
	}
	next := position{}
	if len(page) == limit {
		last := page[len(page)-1]
		next = position{last.ID, last.DueAt}
	}
	if next != cursor {
		if err := tx.Exec("UPDATE public.uns_stream_diagnostic_retention SET slot_scan_due_at=?,slot_scan_id=? WHERE id=1", next.DueAt, next.ID).Error; err != nil {
			return false, err
		}
	}
	// Protected and long-lived rows still advance the cursor. A page without
	// reclaimable orphans can wait for the next ordinary maintenance tick.
	return len(page) == limit && deleted > 0, nil
}

// Move past busy Streams and protected Runs; a subsequent sweep revisits them.
// The expensive dependency checks only ever see this finite, index-ordered page.
func scanCompletedProgramRuns(tx *gorm.DB, now time.Time, limit int) (bool, error) {
	type position struct {
		ID         string
		FinishedAt int64
	}
	var cursor position
	if err := tx.Raw("SELECT run_scan_id AS id,run_scan_finished_at AS finished_at FROM public.uns_stream_diagnostic_retention WHERE id=1").Scan(&cursor).Error; err != nil {
		return false, err
	}
	cutoff := now.Add(-streamSuccessRetention).UnixMilli()
	var page []position
	if err := tx.Raw(streamRetentionPageSQL, cursor.FinishedAt, cursor.ID, cutoff, limit).Scan(&page).Error; err != nil {
		return false, err
	}
	if len(page) > 0 {
		ids := make([]string, len(page))
		for i, row := range page {
			ids[i] = row.ID
		}
		if _, err := pruneCompletedProgramRuns(tx, cutoff, now.UnixMilli(), ids); err != nil {
			return false, err
		}
	}
	next := position{}
	if len(page) == limit {
		next = page[len(page)-1]
	}
	if next != cursor {
		if err := tx.Exec("UPDATE public.uns_stream_diagnostic_retention SET run_scan_finished_at=?,run_scan_id=? WHERE id=1", next.FinishedAt, next.ID).Error; err != nil {
			return false, err
		}
	}
	return len(page) == limit, nil
}

// Lock Streams before Runs, as admission and output finalization do. In
// particular a simultaneous legacy redelivery must see either the original Run
// or the interval slot's compacted request digest, never an unclaimed input.
func pruneCompletedProgramRuns(tx *gorm.DB, cutoff, now int64, page []string) (int, error) {
	type completed struct {
		ID, MessageID  string
		Legacy, IsSlot bool
	}
	var rows []completed
	err := tx.Raw(`WITH eligible AS MATERIALIZED (
		SELECT r.id,r.stream_id,r.message_id,
		       NOT jsonb_exists(r.summary,'replayExpiresAt') AS legacy, slot.id IS NOT NULL AS is_slot
		FROM public.uns_stream_run r
		LEFT JOIN public.uns_stream_task t ON t.id=r.id
		JOIN public.uns_stream_run_owner o ON o.run_id=r.id
		LEFT JOIN public.uns_stream_interval_outbox slot ON slot.id=r.message_id AND slot.sent_at>0
		  AND (slot.stream_id,slot.version_id,slot.entry_id,slot.due_at)=(r.stream_id,r.version_id,r.entry_id,r.input_received_at)
		WHERE r.id IN ? AND r.model='program' AND r.finished_at<? AND r.created_at<?
		AND r.summary @> '{"usesNATS":true}'
		AND r.summary->>'requestHash' ~ '^[0-9a-f]{64}$'
		AND coalesce(r.summary->>'commitScope','') <> 'localAcceptance'
		AND ((r.status='succeeded' AND t.status='succeeded' AND t.model='program' AND o.recovery_state='completed'
		AND (t.stream_id,t.version_id,t.entry_id)=(r.stream_id,r.version_id,r.entry_id)
		AND r.summary->>'phase'='uns-commit' AND jsonb_typeof(r.summary->'targets')='array'
		AND NOT EXISTS (SELECT FROM jsonb_array_elements(CASE WHEN jsonb_typeof(r.summary->'targets')='array'
		  THEN r.summary->'targets' ELSE '[]'::jsonb END) target WHERE coalesce(target->>'status','')<>'succeeded'))
		OR (r.status='failed' AND r.finished_at<? AND r.summary->>'phase'='execution'
		    AND jsonb_exists(r.summary,'replayExpiresAt') AND t.id IS NULL AND o.recovery_state='waiting' AND o.recovery_attempts=0))
		AND r.rollout_binding_identity='' AND NOT EXISTS (SELECT FROM public.uns_stream_effect e WHERE e.run_id=r.id)
		AND NOT EXISTS (SELECT FROM public.uns_collection_storage_outbox q
		  WHERE q.event_type='stream.cloud-output.deliver' AND q.payload->>'runId'=r.id)
		AND ((r.message_id LIKE 'raw1.%' AND jsonb_typeof(r.summary->'replayExpiresAt')='number'
		  AND r.summary->'replayExpiresAt'>'0'::jsonb AND r.summary->'replayExpiresAt' <= to_jsonb(?::bigint)
		  AND (r.source_id>0 OR slot.id IS NOT NULL))
		  OR (r.source_id IS NULL AND r.input_resource_ref='interval' AND length(r.message_id)=64
		  AND slot.id IS NOT NULL AND NOT jsonb_exists(r.summary,'replayExpiresAt')))
	), streams AS MATERIALIZED (
		SELECT p.id FROM public.program_stream_projection p WHERE p.id IN (SELECT stream_id FROM eligible)
		ORDER BY p.id FOR UPDATE SKIP LOCKED
	)
	SELECT e.id,e.message_id,e.legacy,e.is_slot FROM eligible e JOIN streams s ON s.id=e.stream_id
	JOIN public.uns_stream_run r ON r.id=e.id ORDER BY e.id FOR UPDATE OF r SKIP LOCKED`, page, cutoff, cutoff, now-streamDiagnosticRetention.Milliseconds(), now).Scan(&rows).Error
	if err != nil || len(rows) == 0 {
		return 0, err
	}
	ids := make([]string, 0, len(rows))
	receiptIDs := make([]string, 0, 2*len(rows))
	newMessages := make([]string, 0, len(rows))
	var legacyRuns []string
	for _, row := range rows {
		if row.Legacy {
			legacyRuns = append(legacyRuns, row.ID)
		} else {
			if expiry := StreamRawExpiry(row.MessageID); expiry == 0 || expiry > now {
				continue
			}
			if row.IsSlot {
				newMessages = append(newMessages, row.MessageID)
			}
		}
		ids = append(ids, row.ID)
		receiptIDs = append(receiptIDs, runtimeTaskID("programMetadataCommit", row.ID), runtimeTaskID("programCheckpointCommit", row.ID))
	}
	if len(ids) == 0 {
		return 0, nil
	}
	if len(legacyRuns) > 0 {
		q := tx.Exec(`UPDATE public.uns_stream_interval_outbox s SET payload=jsonb_set(s.payload,'{compactedRunHash}',r.summary->'requestHash')
			FROM public.uns_stream_run r WHERE r.id IN ? AND s.id=r.message_id AND s.sent_at>0`, legacyRuns)
		if q.Error != nil {
			return 0, q.Error
		}
		if q.RowsAffected != int64(len(legacyRuns)) {
			return 0, ErrConflict
		}
	}
	for _, stmt := range []struct {
		sql  string
		keys []string
	}{
		{"DELETE FROM public.uns_stream_commit_receipt WHERE id IN ? AND data->>'type' IN ('programMetadataCommit','programCheckpointCommit')", receiptIDs},
		{"DELETE FROM public.uns_stream_run_owner WHERE run_id IN ?", ids},
		{"DELETE FROM public.uns_stream_task WHERE id IN ?", ids},
		{"DELETE FROM public.uns_stream_run WHERE id IN ?", ids},
		{"DELETE FROM public.uns_stream_interval_outbox WHERE id IN ? AND sent_at>0", newMessages},
	} {
		if len(stmt.keys) > 0 {
			if err := tx.Exec(stmt.sql, stmt.keys).Error; err != nil {
				return 0, err
			}
		}
	}
	return len(ids), nil
}
