package repo

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Relation indexes are derived guards, never a second configuration store.
func replaceStreamTopics(tx *gorm.DB, streamID int64, topicIDs []int64) error {
	stream, err := NewSourceStreamRepo(tx).Stream(context.Background(), streamID)
	if err != nil {
		return err
	}
	seen := map[int64]bool{}
	for _, id := range topicIDs {
		if id <= 0 {
			return ErrInvalidArgument
		}
		seen[id] = true
	}
	documents := []string{stream.Document}
	if stream.ActiveVersion > 0 {
		version, err := NewSourceStreamRepo(tx).Version(context.Background(), streamID, stream.ActiveVersion)
		if err != nil {
			return err
		}
		documents = append(documents, version.Document)
	}
	for _, doc := range documents {
		var refs struct {
			TopicIDs []int64 `json:"topicIds"`
			Program  struct {
				Trigger struct {
					TopicIDs []int64 `json:"topicIds"`
				} `json:"trigger"`
			} `json:"program"`
		}
		if err := json.Unmarshal([]byte(doc), &refs); err != nil {
			return err
		}
		for _, id := range append(refs.TopicIDs, refs.Program.Trigger.TopicIDs...) {
			if id <= 0 {
				return ErrInvalidArgument
			}
			seen[id] = true
		}
	}
	if err := tx.Where("stream_id=?", streamID).Delete(&StreamTopic{}).Error; err != nil {
		return err
	}
	for id := range seen {
		if err := tx.Create(&StreamTopic{StreamID: streamID, TopicID: id}).Error; err != nil {
			return err
		}
	}
	return nil
}

func (r *SourceStreamRepo) disableProgramV2(ctx context.Context, id, revision int64, remove bool) (Stream, error) {
	var item Stream
	err := streamRuntimeTransaction(ctx, r.db, false, func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT pg_advisory_xact_lock(?)", int64(846031001)).Error; err != nil {
			return err
		}
		current, err := NewSourceStreamRepo(tx).Stream(ctx, id)
		if err != nil {
			return err
		}
		item, err = disableProgramV2LockedTx(tx, id, revision, current.Model, 0, remove, "stream-disabled-before-output", "")
		return err
	})
	return item, normalizeDBError(err)
}

// The caller owns the Stream row and the metadata gate. expectedVersion fences
// delayed dependency failures from disabling a newer activation.
func disableProgramV2LockedTx(tx *gorm.DB, id, revision int64, model string, expectedVersion int64, remove bool, reason, exceptRunID string) (Stream, error) {
	var item Stream
	q := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id=? AND deleted_at=0", id)
	if expectedVersion > 0 {
		q = q.Where("status='enabled' AND active_version=?", expectedVersion)
	}
	if err := q.Take(&item).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) && expectedVersion > 0 {
			// Retire only stale rows for the observed version; never erase the
			// projection for a newer activation of this Stream.
			return Stream{}, tx.Where("stream_id=? AND version_id=?", id, expectedVersion).Delete(&StreamDependency{}).Error
		}
		return item, err
	}
	if item.Model != model || revision > 0 && item.Revision != revision {
		return item, ErrConflict
	}
	item.Status = "disabled"
	item.PendingVersion = 0
	item.Revision++
	item.UpdatedAt = time.Now().UnixMilli()
	if remove {
		item.DeletedAt = item.UpdatedAt
	}
	if err := tx.Save(&item).Error; err != nil {
		return item, err
	}
	if item.Model == "program" {
		if err := interruptUnpreparedProgramRunsWithReason(tx, item.ID, reason, exceptRunID); err != nil {
			return item, err
		}
		if reason == "STREAM_DEPENDENCY_DELETED" {
			if err := dropDependencyBoundProgramTasks(tx, item.ID, exceptRunID); err != nil {
				return item, err
			}
		}
		// Pending interval slots are not execution receipts. Discard them so a
		// stale timer batch cannot be republished after dependency retirement.
		if err := tx.Model(&StreamProgramIntervalOutbox{}).Where("stream_id=? AND sent_at=0", item.ID).Update("sent_at", -1).Error; err != nil {
			return item, err
		}
	}
	if err := disableProgramOperations(tx, item.ID); err != nil {
		return item, err
	}
	if err := tx.Where("stream_id=?", id).Delete(&StreamDependency{}).Error; err != nil {
		return item, err
	}
	if remove {
		if err := tx.Where("stream_id=?", id).Delete(&StreamSource{}).Error; err != nil {
			return item, err
		}
		return item, tx.Where("stream_id=?", id).Delete(&StreamTopic{}).Error
	}
	if item.Model == "program" {
		manifest, err := item.ProgramV2DraftManifest()
		if err != nil {
			return item, err
		}
		return item, replaceProgramV2References(tx, item, manifest)
	}
	return item, replaceProgramSources(tx, item)
}

func dropDependencyBoundProgramTasks(tx *gorm.DB, streamID int64, exceptRunID string) error {
	// Discover through the existing run stream_id index, then lock run -> task
	// in the same order as completion/recovery. Never scan or lock tasks first.
	var ids []string
	q := tx.Table("public.uns_stream_run AS run").Select("run.id").
		Joins("JOIN public.uns_stream_task AS task ON task.id=run.id").
		Where("run.stream_id=? AND run.model='program' AND run.status IN ('processing','partial-failure') AND task.model='program' AND task.status IN ('pending','partial-failure')", streamID)
	if exceptRunID != "" {
		q = q.Where("run.id<>?", exceptRunID)
	}
	if err := q.Order("run.id").Pluck("run.id", &ids).Error; err != nil {
		return err
	}
	for _, id := range ids {
		run, task, err := lockProgramTaskCompletion(tx, id)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				continue
			}
			return err
		}
		if task.Model != "program" || task.StreamID != streamID || run.StreamID != streamID ||
			(run.Status != "processing" && run.Status != "partial-failure") ||
			(task.Status != "pending" && task.Status != "partial-failure") {
			continue
		}
		status, err := dependencyTaskTerminalStatus(tx, id, "", run.Status == "partial-failure" || task.Status == "partial-failure")
		if err != nil {
			return err
		}
		q := tx.Model(&StreamTask{}).Where("id=? AND status IN ('pending','partial-failure')", id).Update("status", "dropped")
		if q.Error != nil {
			return q.Error
		}
		if q.RowsAffected != 1 {
			return ErrConflict
		}
		summary, err := dependencyTaskSummary(run.Summary)
		if err != nil {
			return err
		}
		update := tx.Model(&StreamRun{}).Where("id=? AND status IN ('processing','partial-failure')", id).Updates(map[string]any{
			"status": status, "summary": summary,
		})
		if update.Error != nil {
			return update.Error
		}
		if update.RowsAffected != 1 {
			return ErrConflict
		}
		if err := tx.Model(&programRunOwner{}).Where("run_id=?", id).Updates(map[string]any{"recovery_state": "quarantined", "recovery_after": int64(0), "recovery_token": nil}).Error; err != nil {
			return err
		}
	}
	return nil
}

func dependencyTaskTerminalStatus(tx *gorm.DB, runID, requested string, partial bool) (string, error) {
	if requested == "unknown" || partial {
		return "unknown", nil
	}
	var unsafe int64
	if err := tx.Model(&StreamProgramEffect{}).Where("run_id=? AND status IN ('pending','dispatching','unknown')", runID).Count(&unsafe).Error; err != nil {
		return "", err
	}
	if unsafe > 0 {
		return "unknown", nil
	}
	return "failed", nil
}

func dependencyTaskSummary(raw string) (string, error) {
	summary := map[string]any{}
	if json.Unmarshal([]byte(raw), &summary) != nil {
		return "", ErrInvalidArgument
	}
	if summary == nil {
		summary = map[string]any{}
	}
	summary["phase"] = "interrupted"
	summary["error"] = "SourceStream.executionFailed"
	summary["reason"] = "STREAM_DEPENDENCY_DELETED"
	summary["errorCode"] = "STREAM_DEPENDENCY_DELETED"
	encoded, err := json.Marshal(summary)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

func interruptUnpreparedProgramRunsWithReason(tx *gorm.DB, streamID int64, reason, exceptRunID string) error {
	predicate := "stream_id=?"
	args := []any{streamID}
	if exceptRunID != "" {
		predicate += " AND id<>?"
		args = append(args, exceptRunID)
	}
	return interruptUnpreparedRuns(tx, reason, predicate, args...)
}

// Stop only active streams found through the dependency index. The exclusive
// metadata gate serializes this with activation, so no publication advisory
// lock is taken here (which would invert the activation lock order).
func BackfillProgramStreamDependencies(ctx context.Context, db *gorm.DB) error {
	if db == nil {
		return ErrInvalidArgument
	}
	staleSQL := `SELECT DISTINCT d.kind,d.dependency_id FROM public.uns_stream_dependency d
		LEFT JOIN public.uns_meta m ON m.kind=d.kind AND m.id=d.dependency_id
		WHERE d.kind IN ('collection','topic','source') AND (m.id IS NULL OR m.deleted_at<>0)`
	var stale []StreamDependency
	if err := db.WithContext(ctx).Raw(staleSQL).Scan(&stale).Error; err != nil {
		return err
	}
	if len(stale) == 0 {
		return nil
	}
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := LockStreamRuntimeMetadata(tx, true); err != nil {
			return err
		}
		var dependencies []StreamDependency
		if err := tx.Raw(staleSQL).Scan(&dependencies).Error; err != nil {
			return err
		}
		return StopProgramStreamsForDependencies(tx, dependencies)
	})
}

func StopProgramStreamsForDependencies(tx *gorm.DB, dependencies []StreamDependency) error {
	if tx == nil || tx.Statement == nil {
		return ErrInvalidArgument
	}
	byKind := map[string]map[string]bool{}
	for _, dependency := range dependencies {
		if dependency.Kind != "collection" && dependency.Kind != "topic" && dependency.Kind != "source" || dependency.DependencyID == "" {
			continue
		}
		if byKind[dependency.Kind] == nil {
			byKind[dependency.Kind] = map[string]bool{}
		}
		byKind[dependency.Kind][dependency.DependencyID] = true
	}
	if len(byKind) == 0 {
		return nil
	}
	var affected []StreamDependency
	for kind, ids := range byKind {
		values := make([]string, 0, len(ids))
		for id := range ids {
			values = append(values, id)
		}
		sort.Strings(values)
		for start := 0; start < len(values); start += 1000 {
			end := min(start+1000, len(values))
			var rows []StreamDependency
			if err := tx.Model(&StreamDependency{}).Select("DISTINCT stream_id,version_id").
				Where("kind=? AND dependency_id IN ?", kind, values[start:end]).Order("stream_id").Find(&rows).Error; err != nil {
				return err
			}
			affected = append(affected, rows...)
		}
	}
	sort.Slice(affected, func(i, j int) bool {
		if affected[i].StreamID == affected[j].StreamID {
			return affected[i].VersionID < affected[j].VersionID
		}
		return affected[i].StreamID < affected[j].StreamID
	})
	for _, dependency := range affected {
		if _, err := disableProgramV2LockedTx(tx, dependency.StreamID, 0, "program", dependency.VersionID, false, "STREAM_DEPENDENCY_DELETED", ""); err != nil {
			return err
		}
	}
	return nil
}

// The caller holds the disabled Stream row, fencing PutProgramV2Task. Do not
// infer failure from age alone or discard frozen output that can be recovered.
func interruptUnpreparedProgramRuns(tx *gorm.DB, streamID int64) error {
	return interruptUnpreparedProgramRunsWithReason(tx, streamID, "stream-disabled-before-output", "")
}

// The caller holds the Source row, fencing result preparation for every
// activated version that references it, including historical dependencies.
func replaceProgramDependencyProjection(tx *gorm.DB, stream Stream, version StreamVersion) error {
	if err := tx.Where("stream_id=?", stream.ID).Delete(&StreamDependency{}).Error; err != nil {
		return err
	}
	if stream.Status != "enabled" || stream.DeletedAt != 0 || version.ID <= 0 || version.ActivatedAt <= 0 {
		return nil
	}
	manifest, err := version.ProgramV2Manifest()
	if err != nil {
		return err
	}
	sourceIDs, _, _, err := programV2References(manifest)
	if err != nil {
		return err
	}
	dependencies := map[string]bool{}
	add := func(kind, id string) {
		if id != "" {
			dependencies[kind+"\x00"+id] = true
		}
	}
	for _, id := range sourceIDs {
		add("source", strconv.FormatInt(id, 10))
	}
	for _, topic := range manifest.Topics {
		if topic.Location == "cloud" {
			continue
		}
		if topic.CollectionID != "" {
			add("collection", topic.CollectionID)
		}
		if topic.TopicID != "" {
			add("topic", topic.TopicID)
		}
	}
	bindings, err := version.ProgramV2Bindings()
	if err != nil {
		return err
	}
	for _, binding := range bindings {
		// Only legacy field-view bindings predate the persisted closure; resolve
		// those from retained Topic metadata. New releases already carry it.
		if binding.Reference.Location != "cloud" && binding.CollectionID == "" && binding.TopicBindingHash != "" && len(binding.CollectionDependencies) == 0 {
			bindings, err = FreezeProgramV2Bindings(WithUnsTransaction(tx.Statement.Context, tx), manifest)
			if err != nil {
				return err
			}
			break
		}
	}
	for _, binding := range bindings {
		if binding.Reference.Location == "cloud" {
			continue
		}
		add("collection", binding.CollectionID)
		for _, id := range binding.CollectionDependencies {
			add("collection", id)
		}
	}
	rows := make([]StreamDependency, 0, len(dependencies))
	for key := range dependencies {
		kind, id, _ := strings.Cut(key, "\x00")
		rows = append(rows, StreamDependency{StreamID: stream.ID, Kind: kind, DependencyID: id, VersionID: version.ID})
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Kind == rows[j].Kind {
			return rows[i].DependencyID < rows[j].DependencyID
		}
		return rows[i].Kind < rows[j].Kind
	})
	if len(rows) == 0 {
		return nil
	}
	return tx.Create(&rows).Error
}

// FailProgramV2DependencyDeleted is the runtime safety net. It only disables
// the version observed by the failing execution, then finalizes that run in the
// same transaction. Unknown external effects remain unknown, never canceled.
func (r *SourceStreamRepo) FailProgramV2DependencyDeleted(ctx context.Context, streamID, versionID int64, runID, status, summary string, durationMs int64) error {
	if streamID <= 0 || versionID <= 0 || runID != "" && (status != "failed" && status != "unknown" || !json.Valid([]byte(summary)) || durationMs < 0) {
		return ErrInvalidArgument
	}
	return streamRuntimeTransaction(ctx, r.db, false, func(tx *gorm.DB) error {
		if _, err := disableProgramV2LockedTx(tx, streamID, 0, "program", versionID, false, "STREAM_DEPENDENCY_DELETED", runID); err != nil {
			return err
		}
		if runID == "" {
			return nil
		}
		return finalizeProgramRunDependencyDeleted(tx, streamID, versionID, runID, status, summary, durationMs)
	})
}

func finalizeProgramRunDependencyDeleted(tx *gorm.DB, streamID, versionID int64, runID, status, summary string, durationMs int64) error {
	var existing StreamRun
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id=?", runID).Take(&existing).Error; err != nil {
		return err
	}
	if existing.StreamID != streamID || existing.VersionID != versionID || existing.Model != "program" {
		return ErrConflict
	}
	if existing.Status == "failed" || existing.Status == "unknown" {
		return nil // concurrent archive/disable already finalized this run.
	}
	if existing.Status != "processing" && existing.Status != "partial-failure" {
		return ErrConflict
	}
	var task StreamTask
	taskErr := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id=?", runID).Take(&task).Error
	if taskErr != nil && !errors.Is(taskErr, gorm.ErrRecordNotFound) {
		return taskErr
	}
	if taskErr == nil {
		if task.Model != "program" || task.StreamID != streamID || task.VersionID != versionID || task.EntryID != existing.EntryID {
			return ErrConflict
		}
		if task.Status == "succeeded" {
			return ErrConflict
		}
		if task.Status != "pending" && task.Status != "partial-failure" {
			return ErrConflict
		}
		effective, err := dependencyTaskTerminalStatus(tx, runID, status, existing.Status == "partial-failure" || task.Status == "partial-failure")
		if err != nil {
			return err
		}
		// Task -> Run -> recovery binding, with rows already locked Run -> Task.
		q := tx.Model(&StreamTask{}).Where("id=? AND status IN ('pending','partial-failure')", runID).Update("status", "dropped")
		if q.Error != nil {
			return q.Error
		}
		if q.RowsAffected != 1 {
			return ErrConflict
		}
		update := tx.Model(&StreamRun{}).Where("id=? AND status IN ('processing','partial-failure')", runID).Updates(map[string]any{
			"status": effective, "summary": summary, "duration_ms": durationMs,
		})
		if update.Error != nil {
			return update.Error
		}
		if update.RowsAffected != 1 {
			return ErrConflict
		}
		return tx.Model(&programRunOwner{}).Where("run_id=?", runID).Updates(map[string]any{"recovery_state": "quarantined", "recovery_after": int64(0), "recovery_token": nil}).Error
	}
	effective := status
	if existing.Status == "partial-failure" && effective == "failed" {
		effective = "unknown"
	}
	q := tx.Model(&StreamRun{}).Where("id=? AND stream_id=? AND version_id=? AND model='program' AND status IN ('processing','partial-failure')", runID, streamID, versionID).
		Updates(map[string]any{"status": effective, "summary": summary, "duration_ms": durationMs})
	if q.Error != nil {
		return q.Error
	}
	if q.RowsAffected == 1 {
		return nil
	}
	return ErrConflict
}

func interruptUnpreparedSourceRuns(tx *gorm.DB, sourceID int64, reason string) error {
	manifest, err := json.Marshal([]map[string]int64{{"sourceId": sourceID}})
	if err != nil {
		return err
	}
	return interruptUnpreparedRuns(tx, reason, "version_id IN (SELECT id FROM public.program_version_projection WHERE source_manifest @> ?::jsonb)", string(manifest))
}

func interruptUnpreparedRuns(tx *gorm.DB, reason, predicate string, args ...any) error {
	var runs []StreamRun
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where(predicate, args...).
		Where("model='program' AND status='processing' AND NOT EXISTS (SELECT 1 FROM public.uns_stream_task task WHERE task.id=public.uns_stream_run.id)").
		Find(&runs).Error; err != nil {
		return err
	}
	for _, run := range runs {
		var summary map[string]any
		if err := json.Unmarshal([]byte(run.Summary), &summary); err != nil {
			return ErrInvalidArgument
		}
		if summary == nil {
			summary = map[string]any{}
		}
		summary["phase"] = "interrupted"
		summary["error"] = "SourceStream.executionFailed"
		summary["reason"] = reason
		if reason == "STREAM_DEPENDENCY_DELETED" {
			summary["errorCode"] = reason
		}
		summary["interruptedAt"] = time.Now().UnixMilli()
		encoded, err := json.Marshal(summary)
		if err != nil {
			return err
		}
		q := tx.Model(&StreamRun{}).Where("id=? AND status='processing'", run.ID).
			Updates(map[string]any{"status": "unknown", "summary": string(encoded)})
		if q.Error != nil {
			return q.Error
		}
		if q.RowsAffected != 1 {
			return ErrConflict
		}
	}
	return nil
}
