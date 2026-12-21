package unsmeta

import (
	"context"
	"encoding/json"
	"time"

	"backend/internal/repo"
	"gorm.io/gorm"
)

// TryCreatePrelockedLocalRecords writes only validated, absent identities in a
// pure local create batch. A nil result requests the ordinary per-item path,
// which owns the original diagnostic and operation index.
func (s *Service) TryCreatePrelockedLocalRecords(ctx context.Context, tx *gorm.DB, collectionID string, ids []string, values []map[string]any) ([]repo.UnsRecord, error) {
	scope := scopedRecordWriter(ctx, tx)
	if scope == nil || len(ids) < 2 || len(ids) != len(values) || !ValidID(collectionID) {
		return nil, nil
	}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if !ValidID(id) || seen[id] || !scope.locked[repo.UnsRecordLock{CollectionID: collectionID, RecordID: id}] {
			return nil, nil
		}
		seen[id] = true
	}
	doc, err := writableRecordDocument(ctx, tx, collectionID)
	if err != nil || doc.RecordSchema == nil {
		return nil, nil
	}
	policy, err := repo.CollectionStorage(tx, collectionID)
	if err != nil {
		return nil, err
	}
	if policy.Mode != "local" {
		return nil, nil
	}
	// Existing rows, including tombstones, must retain their ordinary revision,
	// lease and ownership errors. Absent identities are already advisory-locked.
	var existing []string
	if err := tx.Unscoped().Model(&repo.UnsRecord{}).Select("id").Where("collection_id=? AND id IN ?", collectionID, ids).Scan(&existing).Error; err != nil {
		return nil, err
	}
	if len(existing) != 0 {
		return nil, nil
	}
	now := time.Now().UnixMilli()
	creates := make([]repo.UnsRecord, len(ids))
	events := make([]repo.MetadataResourceEvent, len(ids))
	for i, value := range values {
		if value == nil {
			return nil, nil
		}
		if _, reserved := value["_id"]; reserved {
			return nil, nil
		}
		if _, reserved := value["_meta"]; reserved {
			return nil, nil
		}
		if _, reason := doc.RecordSchema.Explain(value); reason != "" {
			return nil, nil
		}
		if doc.SampleSchemaMode == RecordSampleSchemaMode {
			if _, err := doc.EffectiveSampleSchema(value); err != nil {
				return nil, nil
			}
		}
		// Match SaveRecord's normalized JSON and fresh Record fields, without
		// accepting source, lease or revision fields from the caller's models.
		raw, err := json.Marshal(value)
		if err != nil || len(raw) > repo.MaxCollectionStorageValueBytes {
			return nil, nil
		}
		creates[i] = repo.UnsRecord{CollectionID: collectionID, ID: ids[i], Data: raw, Revision: 1, CreatedAt: now, UpdatedAt: now}
		events[i] = repo.MetadataResourceEvent{MessageID: programOutputID("record", 1, collectionID, ids[i]), CollectionID: collectionID, RecordID: ids[i],
			ReceivedAt: now, Data: IngestValue{RecordID: ids[i], Record: value, Time: now}, Change: "record"}
	}
	if safe, err := canBatchRecordCreates(tx); err != nil || !safe {
		return nil, err
	}
	// Use the event-aware transaction wrapper and a real savepoint: both SQL
	// changes and pending notification buffers disappear before diagnostic replay.
	nested := tx.Session(&gorm.Session{})
	nested.Config.DisableNestedTransaction = false
	err = repo.MetadataEventTransaction(tx.Statement.Context, nested, func(savepoint *gorm.DB) error {
		if err := repo.WriteProgramRecords(savepoint, creates, nil, now); err != nil {
			return err
		}
		return repo.EnqueueCollectionEventBatch(ctx, savepoint, collectionID, events)
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		// A canceled/failed rollback cannot support diagnostic replay. Preserve
		// the original failure rather than replace it with an aborted-tx error.
		if check := tx.Exec("SELECT 1").Error; check != nil {
			return nil, err
		}
		return nil, nil
	}
	return creates, nil
}

func canBatchRecordCreates(tx *gorm.DB) (bool, error) {
	// Hold the trigger set stable while checking for custom behavior that can
	// distinguish a multi-row statement from the original per-item writes.
	if err := tx.Exec(`LOCK TABLE public.uns_record IN ROW EXCLUSIVE MODE`).Error; err != nil {
		return false, err
	}
	var custom bool
	if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM pg_trigger t
	 WHERE t.tgrelid='public.uns_record'::regclass AND NOT t.tgisinternal AND t.tgenabled<>'D' AND (t.tgtype & 4)=4
	 AND NOT ((t.tgname='aa_sync_mount_readonly' AND t.tgfoid='public.sync_mount_write_guard()'::regprocedure)
	 OR (t.tgname='uns_collection_storage_record' AND t.tgfoid='public.uns_collection_storage_guard()'::regprocedure)
	 OR (t.tgname='uns_record_fixed_references' AND t.tgfoid='public.check_fixed_data_references()'::regprocedure)
	 OR (t.tgname='uns_record_constraints_lock' AND t.tgfoid='public.lock_record_constraints()'::regprocedure)
	 OR (t.tgname='uns_record_identity_lock' AND t.tgfoid='public.lock_data_record_identity()'::regprocedure)
	 OR (t.tgname='uns_record_change_capture' AND t.tgfoid='public.capture_uns_record_change()'::regprocedure)))`).Scan(&custom).Error; err != nil {
		return false, err
	}
	return !custom, nil
}
