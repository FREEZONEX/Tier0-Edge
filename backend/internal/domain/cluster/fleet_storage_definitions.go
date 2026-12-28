package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"backend/internal/domain/unsmeta"
	"backend/internal/repo"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type FleetStorageDefinition = unsmeta.CollectionStorageDefinition

// InitialCollectionStorageTarget pins the destination for records imported in
// the same transaction as a new Collection. It does not grant access at Center.
func (s *Service) InitialCollectionStorageTarget(centerID, collectionID string) (string, error) {
	conn, err := s.storageConnection()
	if err != nil || conn.CenterID != centerID {
		return "", repo.ErrStorageDefinitionPending
	}
	return storageMetadataID(conn.NodeID, collectionID), nil
}

func storageMetadataID(node, source string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("fleet-storage-definition/"+node+"/"+source)).String()
}

func (s *Service) confirmStorageDefinition(ctx context.Context, conn storageConnection, def FleetStorageDefinition) (repo.StorageCollectionMapping, error) {
	var m repo.StorageCollectionMapping
	raw, err := s.callStorageConnection(ctx, conn, "storage.definition", "node", def)
	if err != nil {
		return m, err
	}
	if err = json.Unmarshal(raw, &m); err != nil {
		return m, err
	}
	if m.CollectionID != def.CollectionID || m.SourceRevision != def.Revision || m.TargetCollectionID != storageMetadataID(conn.NodeID, def.CollectionID) || m.TargetRevision < 1 {
		return m, ErrInvalid
	}
	return m, nil
}

const storageDefinitionPageSize = 25

type storageDefinitionCandidate struct {
	ID       string
	Revision int64
	repo.StorageCollectionMapping
}

// Changes wake only missing or outdated mappings. Startup, an authenticated
// reconnect and the slow recovery sweep also probe already confirmed mappings.
func (s *Service) runStorageDefinitions(ctx context.Context) {
	w := s.storageSignals()
	ticker := time.NewTicker(storageRecoveryInterval)
	defer ticker.Stop()
	backoff := 30 * time.Second
	var retry <-chan time.Time
	for ctx.Err() == nil {
		check := false
		select {
		case <-ctx.Done():
			return
		case <-w.definition:
		case <-w.verifyDefinitions:
			check = true
		case <-ticker.C:
			check = true
		case <-retry:
			retry = nil
		}
		if _, err := s.storageConnection(); err != nil {
			continue
		}
		err := s.scanStorageDefinitions(ctx, false, check)
		if err != nil && ctx.Err() == nil {
			storageBackfillLog.Errorf(ctx, "Fleet definition synchronization deferred: %v", err)
			if retry == nil {
				retry = time.After(backoff)
				backoff = min(storageRecoveryInterval, 2*backoff)
			}
		} else if retry == nil {
			backoff = 30 * time.Second
		}
	}
}

func (s *Service) syncStorageDefinitions(ctx context.Context, force bool) error {
	return s.scanStorageDefinitions(ctx, force, true)
}

func (s *Service) scanStorageDefinitions(ctx context.Context, force, check bool) error {
	c, err := s.storageConnection()
	if err != nil {
		return err
	}
	var after string
	var firstError error
	for ctx.Err() == nil {
		var rows []storageDefinitionCandidate
		q := repo.StorageSyncCollections(ctx).WithContext(ctx).
			Select("uns_meta.id,uns_meta.revision,m.*").
			Joins("LEFT JOIN uns_storage_collection_mapping m ON m.collection_id=uns_meta.id AND m.center_id=?", c.CenterID).
			Where("uns_meta.id>?", after)
		if !check {
			q = q.Where("(m.collection_id IS NULL OR m.source_revision<>uns_meta.revision OR m.target_collection_id='' OR m.target_revision<=0 OR m.last_error<>'')").
				Where("m.collection_id IS NULL OR m.last_error='' OR m.last_attempt_at<=?", time.Now().Add(-30*time.Second).UnixMilli())
		}
		if err := q.Order("uns_meta.id").Limit(storageDefinitionPageSize).Scan(&rows).Error; err != nil {
			return err
		}
		for _, row := range rows {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			active, e := s.storageConnection()
			if e != nil || active != c {
				return repo.ErrConflict
			}
			single, cancel := context.WithTimeout(ctx, 20*time.Second)
			e = s.syncStorageDefinition(single, c, row)
			cancel()
			if e != nil {
				if force {
					return e
				}
				if firstError == nil {
					firstError = e
				}
				// Keep the last valid revision for offline writes. A stale probe may
				// not mark a later mapping or a replacement Center as failed.
				pending := repo.StorageCollectionMapping{CollectionID: row.ID, CenterID: c.CenterID, LastError: "DEFINITION_SYNC_FAILED", LastAttemptAt: time.Now().UnixMilli()}
				if err := repo.GetUnsConn(ctx).WithContext(ctx).Clauses(clause.OnConflict{
					Columns: []clause.Column{{Name: "collection_id"}}, DoUpdates: clause.AssignmentColumns([]string{"last_error", "last_attempt_at"}),
					Where: clause.Where{Exprs: []clause.Expression{clause.Expr{SQL: "uns_storage_collection_mapping.center_id=EXCLUDED.center_id AND uns_storage_collection_mapping.source_revision=? AND uns_storage_collection_mapping.last_sync_at=?", Vars: []any{row.SourceRevision, row.LastSyncAt}}}},
				}).Create(&pending).Error; err != nil {
					return err
				}
			}
			after = row.ID
		}
		if len(rows) < storageDefinitionPageSize {
			return firstError
		}
	}
	return ctx.Err()
}

func (s *Service) syncStorageDefinition(ctx context.Context, c storageConnection, row storageDefinitionCandidate) error {
	known := row.StorageCollectionMapping
	if known.TargetRevision > 0 && known.TargetCollectionID == storageMetadataID(c.NodeID, row.ID) && known.SourceRevision == row.Revision && known.LastSyncAt > 0 {
		// No document crosses the wire when both replicas still have the same revision.
		raw, err := s.callStorageConnection(ctx, c, "storage.definition", "node", map[string]any{"collectionId": row.ID, "revision": row.Revision, "checkRevision": known.TargetRevision})
		if err != nil {
			return err
		}
		var ack struct {
			repo.StorageCollectionMapping
			NeedDefinition bool `json:"needDefinition"`
		}
		if err = json.Unmarshal(raw, &ack); err != nil {
			return err
		}
		if !ack.NeedDefinition {
			if ack.CollectionID != row.ID || ack.SourceRevision != row.Revision || ack.TargetCollectionID != known.TargetCollectionID || ack.TargetRevision != known.TargetRevision {
				return ErrInvalid
			}
			if known.LastError == "" {
				return nil
			}
			return repo.GetUnsConn(ctx).WithContext(ctx).Model(&repo.StorageCollectionMapping{}).
				Where("collection_id=? AND center_id=? AND source_revision=? AND target_revision=? AND target_collection_id=? AND last_attempt_at=?", row.ID, c.CenterID, row.Revision, known.TargetRevision, known.TargetCollectionID, known.LastAttemptAt).
				Updates(map[string]any{"last_error": "", "last_sync_at": time.Now().UnixMilli()}).Error
		}
	}
	// Re-read the selected revision before sending a full document.
	var source repo.UnsMeta
	err := repo.StorageSyncCollections(ctx).WithContext(ctx).Where("id=? AND revision=?", row.ID, row.Revision).Take(&source).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	var doc unsmeta.Document
	if err := json.Unmarshal(source.Data, &doc); err != nil {
		return err
	}
	m, err := s.confirmStorageDefinition(ctx, c, FleetStorageDefinition{CollectionID: row.ID, Revision: row.Revision, Document: doc})
	if err != nil {
		return err
	}
	m.CenterID = c.CenterID
	m.LastSyncAt = time.Now().UnixMilli()
	m.LastAttemptAt = m.LastSyncAt
	m.LastError = ""
	if known.TargetCollectionID == m.TargetCollectionID && known.SourceRevision == m.SourceRevision && known.TargetRevision == m.TargetRevision {
		updated, e := s.refreshStorageCollectionMapping(ctx, c, row.ID, m)
		if e != nil || updated {
			return e
		}
	}
	return repo.GetUnsConn(ctx).WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT pg_advisory_xact_lock(814206108)").Error; err != nil {
			return err
		}
		active, e := s.storageConnection()
		if e != nil || active.CenterID != c.CenterID || active.NodeID != c.NodeID {
			return repo.ErrConflict
		}
		// 注册阶段会清除旧节点映射，阻止并发同步在切换间隙重新写入。
		if job, err := s.loadConnectionSwitch(); err == nil && job.State == "registration" &&
			job.CenterID == c.CenterID && job.NodeID != c.NodeID {
			return repo.ErrConflict
		}
		var selected int64
		if err := repo.StorageSyncCollections(tx).Where("id=? AND revision=?", row.ID, row.Revision).Count(&selected).Error; err != nil || selected == 0 {
			return err
		}
		var existing repo.StorageCollectionMapping
		e = tx.Where("collection_id=?", row.ID).Take(&existing).Error
		if e != nil && !errors.Is(e, gorm.ErrRecordNotFound) {
			return e
		}
		if existing.CenterID == c.CenterID && existing.SourceRevision > m.SourceRevision {
			return nil
		}
		return tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&m).Error
	})
}

// refreshStorageCollectionMapping fills in the first confirmation of an
// already matching mapping. It is a single conditional UPDATE so it cannot
// recreate a mapping removed by a concurrent connection switch or overwrite a
// newer revision, and it never takes the global metadata advisory gate.
func (s *Service) refreshStorageCollectionMapping(ctx context.Context, c storageConnection, collectionID string, m repo.StorageCollectionMapping) (bool, error) {
	active, err := s.storageConnection()
	if err != nil || active.CenterID != c.CenterID || active.NodeID != c.NodeID {
		return false, nil
	}
	result := repo.GetUnsConn(ctx).WithContext(ctx).Exec(`UPDATE public.uns_storage_collection_mapping
		SET last_sync_at=?, last_attempt_at=?
		WHERE collection_id=? AND center_id=? AND target_collection_id=?
		  AND source_revision=? AND target_revision=? AND last_error=''`,
		m.LastSyncAt, m.LastAttemptAt, collectionID, m.CenterID, m.TargetCollectionID, m.SourceRevision, m.TargetRevision)
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected == 1, nil
}

func (s *Service) ReconcileStorageDefinitions(ctx context.Context) {
	_ = s.syncStorageDefinitions(ctx, false)
}
