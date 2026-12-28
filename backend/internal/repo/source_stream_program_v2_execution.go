package repo

import (
	"context"
	"encoding/json"
	"time"

	"backend/internal/streamexec"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func lockProgramV2Execution(tx *gorm.DB, run StreamRun, activeOnly bool) (StreamVersion, error) {
	var version StreamVersion
	if !validProgramV2Execution(run) {
		return version, ErrInvalidArgument
	}
	var err error
	version, err = NewSourceStreamRepo(tx).standaloneProgramVersion(tx.Statement.Context, run.StreamID, run.VersionID)
	if err != nil {
		return version, err
	}
	if version.ActivatedAt <= 0 {
		return version, ErrConflict
	}
	manifest, err := version.ProgramV2Manifest()
	if err != nil {
		return version, err
	}
	ids, _, _, err := programV2References(manifest)
	if err != nil {
		return version, err
	}
	// Execution reads the immutable version's dependencies. Previous index
	// entries are needed when replacing a Stream's references, not when
	// validating an execution; the Stream row below still fences retirement.
	sources, err := lockProgramV2SourceRows(tx, 0, ids, "SHARE")
	if err != nil {
		return version, err
	}
	if err := validateProgramV2ExecutionSources(version, manifest, sources); err != nil {
		return version, err
	}
	var stream Stream
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id=? AND deleted_at=0", run.StreamID).Take(&stream).Error; err != nil {
		return version, err
	}
	return version, validateProgramV2ExecutionTarget(run, stream, manifest, activeOnly)
}

func validProgramV2Execution(run StreamRun) bool {
	return run.ID != "" && len(run.ID) <= 64 && run.EntryID != "" && len(run.EntryID) <= 128 &&
		run.Model == "program" && run.StreamID > 0 && run.VersionID > 0 &&
		len(run.Summary) <= 1024*1024 && json.Valid([]byte(run.Summary))
}

func validateProgramV2ExecutionSources(version StreamVersion, manifest streamexec.ProgramManifest, sources []Source) error {
	snapshots, err := version.Sources()
	if err != nil {
		return err
	}
	if err := validateProgramV2Snapshots(manifest, sources, snapshots, false); err != nil {
		return err
	}
	return version.validateExecutionSources(sources)
}

func validateProgramV2ExecutionTarget(run StreamRun, stream Stream, manifest streamexec.ProgramManifest, activeOnly bool) error {
	if stream.Model != "program" || stream.SourceID != 0 || stream.Status != "enabled" || (activeOnly && stream.ActiveVersion != run.VersionID) {
		return ErrConflict
	}
	found := false
	for _, entry := range manifest.Entries {
		if entry.ID != run.EntryID {
			continue
		}
		found = true
		if activeOnly && entry.Kind != "request" && entry.Kind != "http-request" && !(entry.Kind == "interval" && run.InputResourceRef == "interval") {
			return ErrConflict
		}
		if entry.Kind == "source-event" || entry.Kind == "http-request" {
			id, _ := programStableID(entry.SourceID)
			if run.SourceID != id {
				return ErrConflict
			}
		} else if run.SourceID != 0 {
			return ErrConflict
		}
	}
	if !found {
		return ErrConflict
	}
	return nil
}

func sameProgramRunIdentity(a, b StreamRun) bool {
	return a.ID == b.ID && a.StreamID == b.StreamID && a.VersionID == b.VersionID && a.EntryID == b.EntryID && a.Model == b.Model && a.SourceID == b.SourceID
}

func programRunRequestHash(summary string) (string, error) {
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(summary), &fields) != nil || fields == nil {
		return "", ErrInvalidArgument
	}
	raw, ok := fields["requestHash"]
	if !ok {
		return "", nil
	}
	var hash string
	if json.Unmarshal(raw, &hash) != nil || hash == "" || len(hash) > 128 {
		return "", ErrInvalidArgument
	}
	return hash, nil
}

// Admission precedes script evaluation, so effects always have an existing
// durable parent intent. A replay may inspect the existing run but cannot
// silently change its entry, version, origin or request hash.
func (r *SourceStreamRepo) AdmitProgramV2Run(ctx context.Context, item StreamRun, activeOnly bool) (bool, error) {
	if item.Status != "processing" {
		return false, ErrInvalidArgument
	}
	if _, err := programRunRequestHash(item.Summary); err != nil {
		return false, err
	}
	created := false
	err := streamRuntimeTransaction(ctx, r.db, false, func(tx *gorm.DB) error {
		var err error
		created, err = admitProgramV2Run(tx, item, activeOnly, nil)
		return err
	})
	return created, normalizeDBError(err)
}

// The owned path already holds the runtime transaction and owner fence. Keep
// admission in that transaction without another savepoint or metadata roundtrip.
func admitProgramV2Run(tx *gorm.DB, item StreamRun, activeOnly bool, binding *programRunOwner) (bool, error) {
	if item.Status != "processing" {
		return false, ErrInvalidArgument
	}
	requestHash, err := programRunRequestHash(item.Summary)
	if err != nil {
		return false, err
	}
	if _, err := lockProgramV2Execution(tx, item, activeOnly); err != nil {
		return false, err
	}
	if !activeOnly {
		if ms := StreamRawExpiry(item.MessageID); ms > 0 && ms <= time.Now().UnixMilli() {
			return false, ErrProgramSourceCommitted
		}
		// Legacy scheduler IDs have no sealed expiry. The original slot keeps
		// its request digest after its successful Run and frozen output retire.
		if item.SourceID == 0 && item.InputResourceRef == "interval" && len(item.MessageID) == 64 {
			var digest string
			if err := tx.Raw(`SELECT coalesce(payload->>'compactedRunHash','') FROM public.uns_stream_interval_outbox
				WHERE id=? AND stream_id=? AND version_id=? AND entry_id=?`, item.MessageID, item.StreamID, item.VersionID, item.EntryID).Scan(&digest).Error; err != nil {
				return false, err
			}
			if digest != "" {
				if digest != requestHash {
					return false, ErrConflict
				}
				return false, ErrProgramSourceCommitted
			}
		}
	}
	if !activeOnly && item.SourceID > 0 {
		committed, err := programSourceCommitted(tx, item.ID, requestHash)
		if err != nil {
			return false, err
		}
		if committed {
			return false, ErrProgramSourceCommitted
		}
	}
	if item.CreatedAt == 0 {
		item.CreatedAt = time.Now().UnixMilli()
	}
	var created bool
	if binding == nil {
		q := insertRuntimeIgnore(tx, &item)
		if q.Error != nil {
			return false, q.Error
		}
		created = q.RowsAffected == 1
	} else {
		created, err = insertOwnedProgramRun(tx, item, *binding)
		if err != nil {
			return false, err
		}
	}
	if created {
		return true, nil
	}
	var old StreamRun
	if err := tx.Where("id=?", item.ID).Take(&old).Error; err != nil {
		return false, err
	}
	if !sameProgramRunIdentity(item, old) {
		return false, ErrConflict
	}
	persistedHash, err := programRunRequestHash(old.Summary)
	if err != nil {
		return false, err
	}
	if requestHash != persistedHash {
		return false, ErrConflict
	}
	return false, nil
}

// Store the evaluated outputs once. Topic commit retries use this task rather
// than running the script (and device effects) again.
func (r *SourceStreamRepo) PutProgramV2Task(ctx context.Context, item StreamTask, run StreamRun) (StreamTask, error) {
	return r.putProgramV2Task(ctx, item, run, nil, 0)
}

// PutCompletedProgramV2Task persists a result that has no output sink to
// commit and marks its Task and Run succeeded in the same transaction.
func (r *SourceStreamRepo) PutCompletedProgramV2Task(ctx context.Context, item StreamTask, run StreamRun, summary string, durationMs int64) (StreamTask, error) {
	incoming, err := programV2TaskCompletion(item.ID, "succeeded", summary, durationMs)
	if err != nil {
		return item, err
	}
	return r.putProgramV2Task(ctx, item, run, incoming, durationMs)
}

func (r *SourceStreamRepo) putProgramV2Task(ctx context.Context, item StreamTask, run StreamRun, completion map[string]json.RawMessage, durationMs int64) (StreamTask, error) {
	if item.ID != run.ID || item.EntryID != run.EntryID || item.StreamID != run.StreamID || item.VersionID != run.VersionID || item.SourceID != run.SourceID || item.Model != "program" ||
		!json.Valid([]byte(item.Output)) || len(item.Output) > streamexec.MaxProgramDataBytes {
		return item, ErrInvalidArgument
	}
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := guardProgramRunOwnerWithMetadata(tx, run.ID); err != nil {
			return err
		}
		if _, err := lockProgramV2Execution(tx, run, false); err != nil {
			return err
		}
		var admitted StreamRun
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id=?", run.ID).Take(&admitted).Error; err != nil {
			return err
		}
		if !sameProgramRunIdentity(run, admitted) {
			return ErrConflict
		}
		candidate := item
		candidate.Status, candidate.CreatedAt = "pending", time.Now().UnixMilli()
		// JSONB normalizes nested JSON and numbers. First commit and recovery
		// must both consume this persisted representation, including checkpoints.
		frozen, err := freezeProgramTask(tx, candidate, admitted.Status == "processing")
		if err != nil {
			return err
		}
		item = frozen
		if completion != nil {
			if frozen.Status == "pending" && admitted.Status == "processing" {
				if err := finishLockedProgramV2Task(tx, admitted, completion, durationMs); err != nil {
					return err
				}
			} else if err := finishProgramV2Task(tx, item.ID, "succeeded", completion, durationMs); err != nil {
				return err
			}
			item.Status = "succeeded"
		}
		return nil
	})
	return item, normalizeDBError(err)
}

// finishLockedProgramV2Task completes a freshly frozen Task whose Run row is
// already locked by the same transaction. It preserves finishProgramV2Task's
// summary merge rules without another row-lock round trip.
func finishLockedProgramV2Task(tx *gorm.DB, run StreamRun, incoming map[string]json.RawMessage, durationMs int64) error {
	if run.Model != "program" || run.Status != "processing" {
		return ErrConflict
	}
	var original map[string]json.RawMessage
	if json.Unmarshal([]byte(run.Summary), &original) != nil || original == nil {
		return ErrInvalidArgument
	}
	if hash, ok := original["requestHash"]; ok {
		if replacement, present := incoming["requestHash"]; present && !sameProgramDocument(string(hash), string(replacement)) {
			return ErrConflict
		}
		incoming["requestHash"] = hash
	}
	if expiry, ok := original["replayExpiresAt"]; ok {
		incoming["replayExpiresAt"] = expiry
	}
	encoded, err := json.Marshal(incoming)
	if err != nil || len(encoded) > 1024*1024 {
		return ErrInvalidArgument
	}
	return updateProgramTaskCompletion(tx, run.ID, "succeeded", string(encoded), durationMs)
}

// ResolveProgramV2PreparationFailure is only called by the execution owner
// after its result-persistence attempt has returned. It must not be used as an
// age-based or replay-based takeover of an execution that may still be live.
func (r *SourceStreamRepo) ResolveProgramV2PreparationFailure(ctx context.Context, run StreamRun) (StreamTask, bool, error) {
	var task StreamTask
	recovered := false
	err := streamRuntimeTransaction(ctx, r.db, false, func(tx *gorm.DB) error {
		var admitted StreamRun
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id=?", run.ID).Take(&admitted).Error; err != nil {
			return err
		}
		if run.Model != "program" || !sameProgramRunIdentity(run, admitted) {
			return ErrConflict
		}
		expected, err := programRunRequestHash(run.Summary)
		if err != nil {
			return err
		}
		actual, err := programRunRequestHash(admitted.Summary)
		if err != nil {
			return err
		}
		if expected != actual {
			return ErrConflict
		}
		err = tx.Where("id=?", run.ID).Take(&task).Error
		if err == nil {
			if task.Model != "program" || task.StreamID != run.StreamID || task.VersionID != run.VersionID || task.EntryID != run.EntryID || task.SourceID != run.SourceID {
				return ErrConflict
			}
			recovered = true
			return nil
		}
		if err != gorm.ErrRecordNotFound {
			return err
		}
		return interruptUnpreparedRuns(tx, "output-not-persisted", "id=?", run.ID)
	})
	return task, recovered, normalizeDBError(err)
}

// Per-target receipts may be retried independently. Never allow a late partial
// failure to roll back a completed task, or lose the original request hash.
func (r *SourceStreamRepo) FinishProgramV2Task(ctx context.Context, id, status, summary string, durationMs int64) error {
	incoming, err := programV2TaskCompletion(id, status, summary, durationMs)
	if err != nil {
		return err
	}
	return streamRuntimeTransaction(ctx, r.db, false, func(tx *gorm.DB) error { return finishProgramV2Task(tx, id, status, incoming, durationMs) })
}

// CompleteProgramV2Task shares the UNS business transaction and its metadata
// gate. It starts no savepoint and never opens an independently committed write.
func (r *SourceStreamRepo) CompleteProgramV2Task(ctx context.Context, id, status, summary string, durationMs int64) error {
	if r.db == nil || r.db.Statement == nil {
		return ErrInvalidArgument
	}
	if _, ok := r.db.Statement.ConnPool.(gorm.TxCommitter); !ok {
		return ErrInvalidArgument
	}
	incoming, err := programV2TaskCompletion(id, status, summary, durationMs)
	if err != nil {
		return err
	}
	return finishProgramV2Task(r.db.WithContext(ctx), id, status, incoming, durationMs)
}

func programV2TaskCompletion(id, status, summary string, durationMs int64) (map[string]json.RawMessage, error) {
	if id == "" || len(id) > 64 || (status != "succeeded" && status != "partial-failure") || durationMs < 0 || len(summary) > 1024*1024 {
		return nil, ErrInvalidArgument
	}
	var incoming map[string]json.RawMessage
	if json.Unmarshal([]byte(summary), &incoming) != nil || incoming == nil {
		return nil, ErrInvalidArgument
	}
	return incoming, nil
}

func finishProgramV2Task(tx *gorm.DB, id, status string, incoming map[string]json.RawMessage, durationMs int64) error {
	run, task, err := lockProgramTaskCompletion(tx, id)
	if err != nil {
		return err
	}
	if run.Model != "program" || task.Model != "program" || task.EntryID != run.EntryID || task.StreamID != run.StreamID || task.VersionID != run.VersionID {
		return ErrConflict
	}
	if task.Status == "succeeded" || run.Status == "succeeded" {
		return completeProgramOutputRecovery(tx, id)
	}
	if (task.Status != "pending" && task.Status != "partial-failure") || (run.Status != "processing" && run.Status != "partial-failure") {
		return ErrConflict
	}
	var original map[string]json.RawMessage
	if json.Unmarshal([]byte(run.Summary), &original) != nil || original == nil {
		return ErrInvalidArgument
	}
	if hash, ok := original["requestHash"]; ok {
		if replacement, present := incoming["requestHash"]; present && !sameProgramDocument(string(hash), string(replacement)) {
			return ErrConflict
		}
		incoming["requestHash"] = hash
	}
	if expiry, ok := original["replayExpiresAt"]; ok {
		incoming["replayExpiresAt"] = expiry
	}
	encoded, err := json.Marshal(incoming)
	if err != nil || len(encoded) > 1024*1024 {
		return ErrInvalidArgument
	}
	return updateProgramTaskCompletion(tx, id, status, string(encoded), durationMs)
}
