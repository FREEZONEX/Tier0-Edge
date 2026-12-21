package appinstall

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"

	"backend/internal/domain/unsmeta"
	"backend/internal/domain/unsv2"
	"backend/internal/repo"
	"backend/internal/unsref"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Record the purge decision and fence every owned Collection before touching
// runtime files or credentials. An interrupted cleanup can resume from this receipt.
func (m *Management) Purge(ctx context.Context, id string, revision int64, impactDigest string) ([]string, error) {
	if !sessionPermission(ctx, "uns.app.manage") {
		return nil, forbiddenRequest("App management permission required")
	}
	if !unsmeta.ValidID(id) || revision <= 0 {
		return nil, invalidRequest("Invalid App identity or revision")
	}
	configLock := m.appLock("configuration/" + id)
	configLock.Lock()
	defer configLock.Unlock()
	lock := m.appLock(id)
	lock.Lock()
	defer lock.Unlock()
	jobs := []string{}
	err := metadataTransaction(ctx, func(ctx context.Context) error {
		tx := repo.GetUnsConn(ctx)
		app, err := lockTrashableApp(ctx, tx, id)
		if err != nil {
			return err
		}
		if app.DeletedAt == 0 || app.Revision != revision {
			return repo.ErrConflict
		}
		if app.NativePurgeJobs != nil {
			return json.Unmarshal(app.NativePurgeJobs, &jobs)
		}
		if err := checkTrashImpact(ctx, id, impactDigest); err != nil {
			return err
		}
		db := repo.GetCommonConn(ctx)
		var pending int64
		if err := db.Model(&repo.AsyncJob{}).Where("job_type=? AND status IN ? AND request_json->>'appId'=?", repo.NativeAppInstallJob, []string{repo.AsyncJobStatusPending, repo.AsyncJobStatusRunning}, id).Count(&pending).Error; err != nil {
			return err
		}
		if pending != 0 {
			return repo.ErrConflict
		}
		roots, err := m.changeOwnedNamespace(ctx, id, false)
		if err != nil {
			return err
		}
		ctx = unsmeta.WithAppTrashOwner(ctx, id)
		for _, kind := range []string{"collection", "directory"} {
			for chunk := range slices.Chunk(roots[kind], unsv2.CollectionPurgeLimit) {
				raw, err := json.Marshal(map[string]any{"kind": kind, "ids": chunk})
				if err != nil {
					return err
				}
				result, err := m.uns.Execute(ctx, "metadataPurge", raw)
				if err != nil {
					return err
				}
				jobs = append(jobs, result.(unsv2.Outcome).JobID)
			}
		}
		// Shared directories survive this App and must not transfer to a future installation with the same ID.
		if err := tx.Exec(`UPDATE uns_meta SET native_owner_app='' WHERE kind='directory' AND native_owner_app=?
            AND COALESCE(data->>'purgeJobId','')=''`, id).Error; err != nil {
			return err
		}
		receipt, err := json.Marshal(jobs)
		if err != nil {
			return err
		}
		return tx.Exec("UPDATE uns_meta SET native_purge_jobs=?::jsonb WHERE kind='app' AND id=?", string(receipt), id).Error
	})
	if err != nil {
		return nil, err
	}
	err = metadataTransaction(ctx, func(ctx context.Context) error {
		tx := repo.GetUnsConn(ctx)
		var app repo.UnsMeta
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where(trashableAppDefinitions).Where("id=? AND revision=? AND deleted_at<>0 AND native_purge_jobs IS NOT NULL", id, revision).Take(&app).Error; err != nil {
			return err
		}
		if err := m.removeArchivedRuntime(ctx, id); err != nil {
			return err
		}
		if err := tx.Where("kind=? AND data->>'type'='streamRequestGrant' AND data->>'appId'=?", repo.RequestGrantKind, id).Delete(&repo.UnsMeta{}).Error; err != nil {
			return err
		}
		return tx.Delete(&app).Error
	})
	return jobs, err
}

func (m *Management) removeArchivedRuntime(ctx context.Context, id string) error {
	row, err := repo.NewAppInstallationRepo(ctx).Get(ctx, id)
	if err != nil && !errors.Is(err, repo.ErrNotFound) {
		return err
	}
	if err == nil && row.OperationID != "" {
		return repo.ErrConflict
	}
	if err == nil && row.Stage != "uninstalled" {
		if err := m.runtime.Uninstall(ctx, id); err != nil {
			return err
		}
	}
	// Runtime files, the saved credential and App images are keyed by the
	// canonical UUID of an installed App. A data identity has none of them:
	// only its issued keys remain to be retired.
	owner := ""
	if unsref.CanonicalUUID(id) {
		if err := m.credentials.Revoke(ctx, id); err != nil {
			return err
		}
		if err := os.RemoveAll(filepath.Join(m.root, id)); err != nil {
			return err
		}
		if owner, err = appMediaOwnerType(id); err != nil {
			return err
		}
	}
	return repo.GetCommonConn(ctx).Transaction(func(tx *gorm.DB) error {
		if err := repo.NewAPIKeyRepo(tx).RetireAppDataKeys(ctx, id); err != nil {
			return err
		}
		if owner != "" {
			if err := tx.Where("owner_type=? AND owner_id=0", owner).Delete(&repo.AssetBinding{}).Error; err != nil {
				return err
			}
		}
		return tx.Where("app_id=?", id).Delete(&repo.AppInstallation{}).Error
	})
}
