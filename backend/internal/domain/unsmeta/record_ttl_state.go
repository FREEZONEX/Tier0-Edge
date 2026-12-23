package unsmeta

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"backend/internal/repo"
	"gorm.io/gorm"
)

func recordTTLTaskID(collectionID string, doc Document) (string, bool) {
	indexes := queryIndexes(doc)
	for i := range doc.Indexes {
		if doc.Indexes[i].ExpireAfterSeconds > 0 && i < len(indexes) {
			index := indexes[i]
			return queryIndexID(collectionID, index, queryIndexSchema(doc, index.Kind)), true
		}
	}
	return "", false
}

// SetRecordTTLPending toggles whether a Collection's declared TTL is allowed
// to expire records. App installation marks newly introduced TTL indexes
// pending until the release that declared them is committed and healthy.
func SetRecordTTLPending(ctx context.Context, collectionID string, pending bool) error {
	row, err := repo.NewUnsMetaRepo(ctx).Get(ctx, collectionID, true, "collection")
	if errors.Is(err, repo.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if row.DeletedAt != 0 {
		return nil
	}
	doc, err := decode(row)
	if err != nil {
		return err
	}
	taskID, ok := recordTTLTaskID(collectionID, doc)
	if !ok {
		return nil
	}
	tx := repo.GetUnsConn(ctx).WithContext(ctx)
	for attempt := 0; attempt < 5; attempt++ {
		var taskRow repo.UnsMeta
		err = tx.Where("kind='index_state' AND id=?", taskID).Take(&taskRow).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		var task queryIndexTask
		if err := json.Unmarshal(taskRow.Data, &task); err != nil {
			return err
		}
		if task.TTLPending == pending {
			return nil
		}
		task.TTLPending = pending
		raw, err := json.Marshal(task)
		if err != nil {
			return err
		}
		result := tx.Model(&repo.UnsMeta{}).Where("kind='index_state' AND id=? AND revision=?", taskID, taskRow.Revision).
			Updates(map[string]any{"data": string(raw), "revision": taskRow.Revision + 1, "updated_at": time.Now().UnixMilli()})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 1 {
			return nil
		}
	}
	return repo.ErrConflict
}

// RecordTTLTaskPending reports whether the Collection's current TTL task is
// pending activation. Collections without TTL or without a task return false.
func RecordTTLTaskPending(ctx context.Context, collectionID string) (bool, error) {
	row, err := repo.NewUnsMetaRepo(ctx).Get(ctx, collectionID, true, "collection")
	if errors.Is(err, repo.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if row.DeletedAt != 0 {
		return false, nil
	}
	doc, err := decode(row)
	if err != nil {
		return false, err
	}
	taskID, ok := recordTTLTaskID(collectionID, doc)
	if !ok {
		return false, nil
	}
	var taskRow repo.UnsMeta
	err = repo.GetUnsConn(ctx).WithContext(ctx).Where("kind='index_state' AND id=?", taskID).Take(&taskRow).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var task queryIndexTask
	if err := json.Unmarshal(taskRow.Data, &task); err != nil {
		return false, err
	}
	return task.TTLPending, nil
}

// RecordTTLTaskArmed reports whether an existing Collection has an active
// (non-pending) TTL declaration. Collections without TTL or with an unbuilt
// task return false.
func RecordTTLTaskArmed(ctx context.Context, collectionID string) (bool, error) {
	row, err := repo.NewUnsMetaRepo(ctx).Get(ctx, collectionID, true, "collection")
	if errors.Is(err, repo.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if row.DeletedAt != 0 {
		return false, nil
	}
	doc, err := decode(row)
	if err != nil {
		return false, err
	}
	taskID, ok := recordTTLTaskID(collectionID, doc)
	if !ok {
		return false, nil
	}
	var taskRow repo.UnsMeta
	err = repo.GetUnsConn(ctx).WithContext(ctx).Where("kind='index_state' AND id=?", taskID).Take(&taskRow).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var task queryIndexTask
	if err := json.Unmarshal(taskRow.Data, &task); err != nil {
		return false, err
	}
	return !task.TTLPending, nil
}

func recordTTLTaskPending(tx *gorm.DB, collectionID string, doc Document) (bool, error) {
	taskID, ok := recordTTLTaskID(collectionID, doc)
	if !ok {
		return false, nil
	}
	var taskRow repo.UnsMeta
	err := tx.Where("kind='index_state' AND id=?", taskID).Take(&taskRow).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var task queryIndexTask
	if err := json.Unmarshal(taskRow.Data, &task); err != nil {
		return false, err
	}
	return task.TTLPending, nil
}

// RescheduleCollectionQueryIndexes applies the normal declaration
// reconciliation to the current transaction/connection. Callers inside a
// metadata transaction use it to retry failed declared indexes or retire
// indexes removed by an upgrade.
func RescheduleCollectionQueryIndexes(ctx context.Context, collectionID string, doc Document, retryFailed bool) error {
	return scheduleQueryIndexes(repo.GetUnsConn(ctx).WithContext(ctx), collectionID, doc, retryFailed)
}
