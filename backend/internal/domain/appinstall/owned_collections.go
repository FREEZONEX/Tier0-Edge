package appinstall

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"backend/internal/domain/unsmeta"
	"backend/internal/domain/unsv2"
	"backend/internal/repo"
)

// Legacy installs kept ownership evidence in the common DB; Collection identity lives in the UNS DB.
func recoverCollectionOwners(ctx context.Context) error {
	var installs []struct {
		AppID    string
		Manifest json.RawMessage
	}
	err := repo.GetCommonConn(ctx).Model(&repo.AppInstallation{}).
		Select("app_id, manifest->'cloudCollections' AS manifest").
		Where("release_id<>'' AND jsonb_typeof(manifest->'cloudCollections')='object'").Find(&installs).Error
	if err != nil {
		return err
	}
	for _, install := range installs {
		var manifest CloudCollections
		if err := json.Unmarshal(install.Manifest, &manifest); err != nil {
			return err
		}
		if err := metadataTransaction(ctx, func(ctx context.Context) error {
			dirs := map[string]string{}
			for _, c := range manifest.Collections {
				parent := cloudResourceID(install.AppID, "root-directory", "")
				dirs[parent] = ""
				for i := range c.DirectoryPath {
					id := cloudResourceID(install.AppID, "directory", strings.Join(c.DirectoryPath[:i+1], "/"))
					dirs[id] = parent
					parent = id
				}
				if !c.OwnedBySourceApp || manifest.Source.AppID == "" || c.OwnerAppID != manifest.Source.AppID {
					continue
				}
				id := cloudResourceID(install.AppID, "collection", c.CollectionID)
				// A Collection recreated after the local App definition may have reused its ID.
				err := repo.GetUnsConn(ctx).Exec(`
					UPDATE uns_meta AS collection SET native_owner_app=?
					WHERE collection.kind='collection' AND collection.id=? AND collection.mount_id IS NULL
					AND collection.native_owner_app IS NULL AND EXISTS (
						SELECT 1 FROM uns_meta WHERE `+repo.NativeAppDefinitions+`
						AND id=? AND created_at>=collection.created_at
					)`, install.AppID, id, install.AppID).Error
				if err != nil {
					return err
				}
			}
			for id, parent := range dirs {
				err := repo.GetUnsConn(ctx).Exec(`UPDATE uns_meta AS directory SET native_owner_app=?
                 WHERE kind='directory' AND id=? AND mount_id IS NULL AND native_owner_app IS NULL
                 AND COALESCE(data->>'parentId','')=? AND EXISTS (
                   SELECT 1 FROM uns_meta WHERE `+repo.NativeAppDefinitions+` AND id=? AND created_at>=directory.created_at
                 )`, install.AppID, id, parent, install.AppID).Error
				if err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	// Older versions archived only active Collections. Complete the suspension for existing trashed Apps.
	var archived []string
	if err := repo.GetUnsConn(ctx).Table("uns_meta").Where(repo.NativeAppDefinitions).Where("deleted_at<>0 AND native_purge_jobs IS NULL").Pluck("id", &archived).Error; err != nil {
		return err
	}
	for _, appID := range archived {
		if err := metadataTransaction(ctx, func(ctx context.Context) error {
			tx := repo.GetUnsConn(ctx)
			if err := tx.Exec(ownedNamespaceTree+`
    UPDATE uns_meta m SET deleted_at=CASE WHEN m.deleted_at=0 THEN app.deleted_at ELSE m.deleted_at END,
      revision=m.revision+1, updated_at=GREATEST(m.updated_at,app.updated_at),
      native_app_trash_revision=CASE WHEN m.deleted_at=0 THEN m.revision+1 ELSE -m.revision END
    FROM tree t, uns_meta app WHERE m.kind=t.kind AND m.id=t.id AND m.native_app_trash_revision=0
      AND app.kind='app' AND app.id=? AND app.deleted_at<>0 AND app.native_purge_jobs IS NULL`, appID, appID).Error; err != nil {
				return err
			}
			var archived []repo.UnsMeta
			if err := tx.Where("native_owner_app=? AND kind IN ('topic','collection') AND deleted_at<>0", appID).Find(&archived).Error; err != nil {
				return err
			}
			dependencies := make([]repo.StreamDependency, 0, len(archived))
			for _, row := range archived {
				dependencies = append(dependencies, repo.StreamDependency{Kind: row.Kind, DependencyID: row.ID})
			}
			return repo.StopProgramStreamsForDependencies(tx, dependencies)
		}); err != nil {
			return err
		}
	}
	return nil
}

// A matching name, ID or grant cannot transfer an existing Collection to an App.
func bindOwnedCollection(ctx context.Context, appID, id string, created bool, aliases ...string) error {
	q := repo.GetUnsConn(ctx).Table("uns_meta").Where("kind='collection' AND mount_id IS NULL AND id=?", id)
	if created {
		if err := q.Update("native_owner_app", appID).Error; err != nil {
			return err
		}
	}
	var row repo.UnsMeta
	if err := repo.GetUnsConn(ctx).WithContext(ctx).Where("kind='collection' AND mount_id IS NULL AND id=?", id).First(&row).Error; err != nil {
		return err
	}
	if row.NativeOwnerApp != appID {
		return invalidRequest("Existing Collection ownership differs from package declaration")
	}
	if len(aliases) == 0 || aliases[0] == "" {
		return nil
	}
	alias := aliases[0]
	if row.NativeAppAlias != "" {
		if !strings.EqualFold(row.NativeAppAlias, alias) {
			return invalidRequest("Existing Collection alias differs from package declaration; review the App alias before replacement")
		}
		return nil
	}
	result := repo.GetUnsConn(ctx).WithContext(ctx).Exec("UPDATE public.uns_meta SET native_app_alias=? WHERE kind='collection' AND id=? AND native_owner_app=? AND native_app_alias IS NULL AND mount_id IS NULL", alias, id, appID)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return repo.ErrConflict
	}
	return nil
}

type ownedMember struct {
	Depth                                       int
	ID, Kind                                    string
	Revision, DeletedAt, NativeAppTrashRevision int64
}

// A directory stays shared if any descendant belongs to someone else, even in trash.
// Walking only owned directories also lets a dedicated subtree inside a shared folder move with its App.
const ownedNamespaceTree = `WITH RECURSIVE owned AS (
 SELECT kind,id,data->>'parentId' AS parent_id, revision,deleted_at,native_app_trash_revision
 FROM uns_meta WHERE native_owner_app=? AND mount_id IS NULL AND kind IN ('directory','collection')
), shared(id) AS (
 SELECT d.id FROM owned d JOIN uns_meta c ON c.data->>'parentId'=d.id
 WHERE d.kind='directory' AND c.kind IN ('directory','topic','collection')
 AND NOT EXISTS (SELECT 1 FROM owned o WHERE o.id=c.id AND o.kind=c.kind)
 UNION
 SELECT d.id FROM shared s JOIN owned child ON child.kind='directory' AND child.id=s.id
 JOIN owned d ON d.kind='directory' AND d.id=child.parent_id
), eligible AS (
 SELECT * FROM owned o WHERE kind='collection' OR NOT EXISTS (SELECT 1 FROM shared s WHERE s.id=o.id)
), tree AS (
 SELECT e.*,0 AS depth FROM eligible e WHERE NOT EXISTS (SELECT 1 FROM eligible p WHERE p.kind='directory' AND p.id=e.parent_id)
 UNION ALL
 SELECT c.*,p.depth+1 FROM tree p JOIN eligible c ON c.parent_id=p.id WHERE p.kind='directory'
) `

func (m *Management) changeOwnedNamespace(ctx context.Context, appID string, restore bool) (map[string][]string, error) {
	tx := repo.GetUnsConn(ctx)
	ctx = unsmeta.WithAppTrashOwner(ctx, appID)
	var rows []ownedMember
	if err := tx.Raw(ownedNamespaceTree+"SELECT * FROM tree ORDER BY depth,kind,id", appID).Scan(&rows).Error; err != nil {
		return nil, err
	}
	roots := map[string][]string{}
	if !restore {
		slices.Reverse(rows)
	}
	for _, row := range rows {
		if row.Depth == 0 {
			roots[row.Kind] = append(roots[row.Kind], row.ID)
		}
		marker := row.NativeAppTrashRevision
		action := ""
		if restore {
			if marker == 0 {
				continue
			}
			if marker == row.Revision && row.DeletedAt != 0 {
				action = "meta.restore"
			}
			marker = 0
		} else if row.DeletedAt == 0 {
			action = "meta.archive"
			marker = row.Revision + 1
		} else if marker == 0 {
			// Negative means this object was already in trash. Preserve its original deletion timestamp on restore.
			marker = -row.Revision
		} else {
			continue
		}
		if action != "" {
			change := unsv2.Change{OpID: row.Kind, Action: action, Kind: row.Kind, ID: unsv2.Identity{ID: row.ID}, ExpectedRevision: row.Revision}
			if _, err := m.uns.Apply(ctx, unsv2.Batch{Mode: "sync", Items: []unsv2.Change{change}}); err != nil {
				return nil, err
			}
		}
		if err := tx.Exec("UPDATE uns_meta SET native_app_trash_revision=? WHERE kind=? AND id=?", marker, row.Kind, row.ID).Error; err != nil {
			return nil, err
		}
	}
	return roots, nil
}
