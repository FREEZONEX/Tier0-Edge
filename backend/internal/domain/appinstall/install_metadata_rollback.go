package appinstall

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"backend/internal/domain/unsmeta"
	"backend/internal/domain/unsv2"
	"backend/internal/repo"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

type installMetadataResource struct {
	kind string
	id   string
}

type installMetadataSnapshot struct {
	appID            string
	appRow           *repo.UnsMeta
	resources        map[installMetadataResource]repo.UnsMeta
	missing          []installMetadataResource
	postRevisions    map[installMetadataResource]int64
	postAppRevision  int64
	postAppData      json.RawMessage
	newCollectionIDs map[string]bool
}

func metadataCollectionID(appID string, metadata *BundleMetadata, collection BundleCollection) string {
	key := "native-app-metadata/" + metadata.Namespace + "/" + collection.Key
	if collection.OwnedByApp {
		key = "native-app-owned/" + appID + "/" + metadata.Namespace + "/" + collection.Key
	}
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(key)).String()
}

func captureInstallMetadataSnapshot(ctx context.Context, appID string, bundle Bundle) (*installMetadataSnapshot, error) {
	snapshot := &installMetadataSnapshot{
		appID:            appID,
		resources:        map[installMetadataResource]repo.UnsMeta{},
		postRevisions:    map[installMetadataResource]int64{},
		newCollectionIDs: map[string]bool{},
	}
	if row, err := repo.NewUnsMetaRepo(ctx).Get(ctx, appID, true, "app"); err == nil {
		copy := row
		snapshot.appRow = &copy
	} else if !errors.Is(err, repo.ErrNotFound) {
		return nil, err
	}
	keys := map[installMetadataResource]bool{}
	add := func(kind, id string) {
		if id == "" {
			return
		}
		keys[installMetadataResource{kind: kind, id: id}] = true
	}
	if manifest := bundle.CloudCollections; manifest != nil {
		active := 0
		for _, c := range manifest.Collections {
			if c.Retired {
				continue
			}
			active++
			add("collection", cloudResourceID(appID, "collection", c.CollectionID))
			for i := range c.DirectoryPath {
				add("directory", cloudResourceID(appID, "directory", joinCloudPath(c.DirectoryPath[:i+1])))
			}
		}
		if active > 0 {
			add("directory", cloudResourceID(appID, "root-directory", ""))
		}
	}
	if metadata := bundle.Metadata; metadata != nil {
		for _, c := range metadata.Collections {
			add("collection", metadataCollectionID(appID, metadata, c))
		}
	}
	for key := range keys {
		row, err := repo.NewUnsMetaRepo(ctx).Get(ctx, key.id, true, key.kind)
		if err == nil {
			snapshot.resources[key] = row
			continue
		}
		if !errors.Is(err, repo.ErrNotFound) {
			return nil, err
		}
		snapshot.missing = append(snapshot.missing, key)
		if key.kind == "collection" {
			snapshot.newCollectionIDs[key.id] = true
		}
	}
	return snapshot, nil
}

func joinCloudPath(parts []string) string {
	if len(parts) == 0 {
		return ""
	}
	out := parts[0]
	for _, part := range parts[1:] {
		out += "/" + part
	}
	return out
}

func (m *Management) provisionInstallDefinition(ctx context.Context, request InstallRequest, bundle Bundle) (*installMetadataSnapshot, error) {
	var snapshot *installMetadataSnapshot
	err := metadataTransaction(ctx, func(ctx context.Context) error {
		var err error
		snapshot, err = captureInstallMetadataSnapshot(ctx, request.AppID, bundle)
		if err != nil {
			return err
		}
		if err := m.provisionDefinitionTx(ctx, request, bundle); err != nil {
			return err
		}
		for _, row := range snapshot.resources {
			key := installMetadataResource{kind: storageKindForRollback(row), id: row.ID}
			current, err := repo.NewUnsMetaRepo(ctx).Get(ctx, key.id, true, key.kind)
			if err == nil {
				snapshot.postRevisions[key] = current.Revision
			} else if !errors.Is(err, repo.ErrNotFound) {
				return err
			}
		}
		for _, key := range snapshot.missing {
			current, err := repo.NewUnsMetaRepo(ctx).Get(ctx, key.id, true, key.kind)
			if err == nil {
				snapshot.postRevisions[key] = current.Revision
			} else if !errors.Is(err, repo.ErrNotFound) {
				return err
			}
		}
		if current, err := repo.NewUnsMetaRepo(ctx).Get(ctx, request.AppID, true, "app"); err == nil {
			snapshot.postAppRevision = current.Revision
			snapshot.postAppData = append(json.RawMessage(nil), current.Data...)
		} else if !errors.Is(err, repo.ErrNotFound) {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return snapshot, nil
}

func storageKindForRollback(row repo.UnsMeta) string {
	kind := row.Kind
	if kind == "folder" {
		kind = "directory"
	}
	if kind == "" {
		kind = row.StorageKind
	}
	return kind
}

func nullableText(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func (m *Management) rollbackInstallMetadata(ctx context.Context, snapshot *installMetadataSnapshot) error {
	if snapshot == nil {
		return nil
	}
	return metadataTransaction(ctx, func(ctx context.Context) error {
		tx := repo.GetUnsConn(ctx).WithContext(ctx)
		now := time.Now().UnixMilli()
		// Remove Collections created by this failed attempt and their data.
		for _, key := range snapshot.missing {
			if key.kind != "collection" {
				continue
			}
			if err := tx.Exec("SELECT set_config('public.collection_storage_write',?,true)", key.id).Error; err != nil {
				return err
			}
			if err := tx.Exec("DELETE FROM public.uns_record WHERE collection_id=?", key.id).Error; err != nil {
				return err
			}
			if err := tx.Exec("DELETE FROM public.uns_sample WHERE collection_id=?", key.id).Error; err != nil {
				return err
			}
			if err := tx.Exec("DELETE FROM public.uns_storage_collection_mapping WHERE collection_id=?", key.id).Error; err != nil {
				return err
			}
			if err := tx.Exec("DELETE FROM public.uns_meta WHERE kind='collection' AND id=?", key.id).Error; err != nil {
				return err
			}
			if err := tx.Exec("DELETE FROM public.uns_meta_revision WHERE kind='collection' AND meta_id=?", key.id).Error; err != nil {
				return err
			}
		}
		// Restore existing Collections/directories to the snapshot definition.
		for key, row := range snapshot.resources {
			var current repo.UnsMeta
			err := tx.Where("kind=? AND id=?", key.kind, key.id).Take(&current).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if expected := snapshot.postRevisions[key]; expected != 0 && current.Revision != expected {
				return fmt.Errorf("metadata resource %s %s changed during failed installation", key.kind, key.id)
			}
			result := tx.Exec(`UPDATE public.uns_meta SET data=?::jsonb, revision=?, updated_at=?,
				native_owner_app=?, native_app_alias=?, native_app_trash_revision=?, deleted_at=?
				WHERE kind=? AND id=? AND revision=?`,
				string(row.Data), current.Revision+1, now,
				nullableText(row.NativeOwnerApp), nullableText(row.NativeAppAlias), row.NativeAppTrashRevision, row.DeletedAt,
				key.kind, key.id, current.Revision)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != 1 {
				return repo.ErrConflict
			}
			if key.kind == "collection" {
				doc, err := unsmeta.ReadCollectionDefinition(ctx, key.id)
				if err != nil {
					return err
				}
				if err := unsmeta.RescheduleCollectionQueryIndexes(ctx, key.id, doc, true); err != nil {
					return err
				}
			}
		}
		// Delete newly created directories only when they are empty.
		for _, key := range snapshot.missing {
			if key.kind != "directory" {
				continue
			}
			result := tx.Exec(`DELETE FROM public.uns_meta d WHERE d.kind='directory' AND d.id=?
				AND NOT EXISTS (SELECT 1 FROM public.uns_meta child WHERE child.kind IN ('collection','directory')
					AND child.deleted_at=0 AND child.data->>'parentId'=?)`, key.id, key.id)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected == 1 {
				if err := tx.Exec("DELETE FROM public.uns_meta_revision WHERE kind='directory' AND meta_id=?", key.id).Error; err != nil {
					return err
				}
			}
		}
		if snapshot.appRow != nil {
			var current repo.UnsMeta
			err := tx.Where("kind='app' AND id=?", snapshot.appID).Take(&current).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			restoreRaw := snapshot.postAppData != nil && bytes.Equal(current.Data, snapshot.postAppData)
			if restoreRaw {
				if err := tx.Exec("UPDATE public.uns_meta SET data=?::jsonb, revision=?, updated_at=? WHERE kind='app' AND id=? AND revision=?",
					string(snapshot.appRow.Data), current.Revision+1, now, snapshot.appID, current.Revision).Error; err != nil {
					return err
				}
				return nil
			}
			// Preserve concurrent administrator changes while removing grants that
			// pointed at Collections created by this failed installation.
			var app unsv2.AppData
			if err := json.Unmarshal(current.Data, &app); err != nil {
				return err
			}
			kept := app.Collections[:0]
			removed := false
			for _, grant := range app.Collections {
				if snapshot.newCollectionIDs[grant.CollectionID] {
					removed = true
					continue
				}
				kept = append(kept, grant)
			}
			if !removed {
				return nil
			}
			app.Collections = kept
			raw, err := json.Marshal(app)
			if err != nil {
				return err
			}
			if err := tx.Exec("UPDATE public.uns_meta SET data=?::jsonb, revision=?, updated_at=? WHERE kind='app' AND id=? AND revision=?",
				string(raw), current.Revision+1, now, snapshot.appID, current.Revision).Error; err != nil {
				return err
			}
		}
		return nil
	})
}
