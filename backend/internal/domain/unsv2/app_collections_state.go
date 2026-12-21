package unsv2

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/license"
	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// This private task records only grants removed by this lifecycle operation.
// Manifest grants are never an authority for restoration. Revisions fence every
// later administrative change, including a non-runtime archive/restore cycle.
type appCollectionArchiveReceipt struct {
	Type               string  `json:"type"`
	AppID              string  `json:"appId"`
	CollectionID       string  `json:"collectionId"`
	Alias              string  `json:"alias"`
	State              string  `json:"state"`
	AppRevision        int64   `json:"appRevision"`
	CollectionRevision int64   `json:"collectionRevision"`
	Grants             []Grant `json:"grants"`
}

func (s *Service) appCollectionsState(ctx context.Context, operation string, raw json.RawMessage) (any, error) {
	var request struct {
		Alias string `json:"alias"`
	}
	if err := Decode(raw, &request); err != nil {
		return nil, err
	}
	if !unsmeta.ValidID(request.Alias) || operation != "appCollectionsArchive" && operation != "appCollectionsRestore" {
		return nil, invalid("alias", "valid App Collection alias required")
	}
	actor, _ := contextx.SubjectFrom(ctx)
	appID := appIdentity(ctx)
	if !license.Default().CapabilityAllowed("app") || actor.AuthType != "apiKey" || actor.APIKeyID <= 0 || actor.KeyType != "app" || actor.MCPRestricted || actor.FleetTask != nil || appID == "" {
		return nil, problem("FORBIDDEN", "App Collection lifecycle requires the platform-issued native App key")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var result any
	err := repo.MetadataEventTransaction(ctx, repo.GetUnsConn(ctx), func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT pg_advisory_xact_lock(814206108)").Error; err != nil {
			return err
		}
		txCtx, appRow, app, err := s.appCollectionLifecycleAuthority(repo.WithUnsTransaction(ctx, tx), actor)
		if err != nil {
			return err
		}
		aliases, err := installedAppCollectionAliases(txCtx, appID)
		if err != nil {
			return err
		}
		var owned []repo.UnsMeta
		if err := tx.Where("kind='collection' AND native_owner_app=? AND mount_id IS NULL", appID).Order("deleted_at DESC,id").Find(&owned).Error; err != nil {
			return err
		}
		var target *repo.UnsMeta
		for i := range owned {
			if strings.EqualFold(aliases[owned[i].ID], request.Alias) {
				if target != nil {
					return problem("CONDITION_FAILED", "App alias has multiple owned Collections; review its installation metadata")
				}
				target = &owned[i]
			}
		}
		if target == nil {
			return problem("FORBIDDEN", "Collection alias is not owned by this native App")
		}
		var doc unsmeta.Document
		if err := decodeNumberJSON(target.Data, &doc); err != nil {
			return err
		}
		if doc.PurgeJobID != "" || target.NativeAppTrashRevision != 0 {
			return problem("CONDITION_FAILED", "Collection is controlled by another lifecycle operation")
		}
		receiptID := "app-collection-state-" + uuid.NewSHA1(uuid.NameSpaceOID, []byte(appID+"/"+target.ID)).String()
		var receiptRow repo.UnsMeta
		receiptErr := tx.Where("kind='task' AND id=? AND deleted_at=0", receiptID).Take(&receiptRow).Error
		var receipt appCollectionArchiveReceipt
		if receiptErr == nil {
			if decodeNumberJSON(receiptRow.Data, &receipt) != nil || receipt.Type != "appCollectionArchive" || receipt.AppID != appID || receipt.CollectionID != target.ID {
				return problem("CONDITION_FAILED", "Collection lifecycle receipt is invalid")
			}
		} else if !errors.Is(receiptErr, repo.ErrNotFound) {
			return receiptErr
		}
		restore := operation == "appCollectionsRestore"
		desiredState := "archived"
		if restore {
			desiredState = "restored"
		}
		matchesReceipt := receiptErr == nil && receipt.AppRevision == appRow.Revision && receipt.CollectionRevision == target.Revision && strings.EqualFold(receipt.Alias, request.Alias)
		response := func(row repo.UnsMeta) map[string]any {
			return map[string]any{"alias": aliases[row.ID], "collectionId": row.ID, "revision": row.Revision, "archived": row.DeletedAt != 0}
		}
		if (restore && target.DeletedAt == 0 || !restore && target.DeletedAt != 0) && matchesReceipt && receipt.State == desiredState {
			result = response(*target)
			return nil
		}
		if restore {
			if target.DeletedAt == 0 || !matchesReceipt || receipt.State != "archived" || len(receipt.Grants) == 0 {
				return problem("CONDITION_FAILED", "Only this App's unchanged runtime archive may restore its removed grants; request administrative review")
			}
			for _, grant := range receipt.Grants {
				if grant.CollectionID != target.ID || !unsmeta.ValidID(grant.Alias) {
					return problem("CONDITION_FAILED", "Invalid archived App grant")
				}
				for _, permission := range grant.Permissions {
					resource := grantResource(permission)
					if resource == "" {
						return problem("CONDITION_FAILED", "Invalid archived App permission")
					}
					if err := require(txCtx, resource); err != nil {
						return err
					}
				}
				for _, current := range app.Collections {
					if strings.EqualFold(current.Alias, grant.Alias) || current.CollectionID == target.ID {
						return problem("CONDITION_FAILED", "App grants changed after archive")
					}
				}
			}
			app.Collections = append(app.Collections, receipt.Grants...)
		} else {
			if target.DeletedAt != 0 {
				return problem("CONDITION_FAILED", "A non-runtime archive cannot be adopted by this App")
			}
			if err := appCollectionAccess(txCtx, target.ID, "record:write"); err != nil {
				return err
			}
			removed, retained := []Grant{}, []Grant{}
			for _, grant := range app.Collections {
				if grant.CollectionID == target.ID {
					removed = append(removed, grant)
				} else {
					retained = append(retained, grant)
				}
			}
			if len(removed) == 0 {
				return problem("FORBIDDEN", "Collection has no current App grant to archive")
			}
			app.Collections = retained
			receipt = appCollectionArchiveReceipt{Type: "appCollectionArchive", AppID: appID, CollectionID: target.ID, Alias: aliases[target.ID], Grants: removed}
		}
		changed, err := s.metadata.State(txCtx, target.ID, target.Revision, restore, "collection")
		if err != nil {
			return err
		}
		// Preserve every unrelated or server-owned App field; this operation may
		// only remove its target grants or restore the exact removed snapshot.
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(appRow.Data, &fields); err != nil {
			return err
		}
		fields["collections"], err = json.Marshal(app.Collections)
		if err != nil {
			return err
		}
		appJSON, err := json.Marshal(fields)
		if err != nil {
			return err
		}
		now := time.Now().UnixMilli()
		updated := tx.Model(&repo.UnsMeta{}).Where("kind='app' AND id=? AND revision=? AND deleted_at=0", appID, appRow.Revision).Updates(map[string]any{"data": appJSON, "revision": appRow.Revision + 1, "updated_at": now})
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected != 1 {
			return problem("VERSION_CONFLICT", "App authority changed")
		}
		receipt.State, receipt.AppRevision, receipt.CollectionRevision = desiredState, appRow.Revision+1, changed.Revision
		receiptJSON, err := json.Marshal(receipt)
		if err != nil {
			return err
		}
		candidate := repo.UnsMeta{Kind: "task", ID: receiptID, Data: receiptJSON, Revision: receiptRow.Revision + 1, CreatedAt: now, UpdatedAt: now}
		if err := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "kind"}, {Name: "id"}}, DoUpdates: clause.Assignments(map[string]any{"data": receiptJSON, "revision": candidate.Revision, "updated_at": now})}).Create(&candidate).Error; err != nil {
			return err
		}
		if _, _, _, err := s.appCollectionLifecycleAuthority(txCtx, actor); err != nil {
			return err
		}
		result = response(changed)
		return nil
	})
	return result, err
}

// Recheck both the persisted issued key and current principal authority after
// waiting for the metadata lock, and again immediately before the commit.
func (s *Service) appCollectionLifecycleAuthority(ctx context.Context, ceiling contextx.Subject) (context.Context, repo.UnsMeta, AppData, error) {
	deny := func() (context.Context, repo.UnsMeta, AppData, error) {
		return ctx, repo.UnsMeta{}, AppData{}, problem("FORBIDDEN", "Native App lifecycle authority is unavailable or revoked")
	}
	if s.refresh == nil {
		return deny()
	}
	current, err := s.refresh(ctx, ceiling)
	if err != nil || current.AuthType != "apiKey" || current.APIKeyID != ceiling.APIKeyID || current.APIKeyAppID != ceiling.APIKeyAppID || current.APIKeyUsageType != repo.APIKeyUsageAppData || current.KeyType != "app" || current.MCPRestricted || current.FleetTask != nil {
		return deny()
	}
	issued, err := repo.NewAPIKeyRepo(ctx).ValidateAPIKeyByIDDetail(ctx, ceiling.APIKeyID)
	if err != nil || issued.KeyType != "app" || issued.UsageType != repo.APIKeyUsageAppData || issued.AppID != ceiling.APIKeyAppID || issued.OwnerID != current.UserID {
		return deny()
	}
	keys := map[string]struct{}{}
	for resource := range ceiling.ResourceKeys {
		if contextx.HasResource(current, resource) && contains(issued.ResourceKeys, resource) {
			keys[resource] = struct{}{}
		}
	}
	current.ResourceKeys = keys
	ctx = contextx.WithSubject(ctx, current)
	if err := require(ctx, "uns.write"); err != nil {
		return ctx, repo.UnsMeta{}, AppData{}, err
	}
	row, app, err := appDefinitionFor(ctx, ceiling.APIKeyAppID, true)
	if err != nil || row.MountID != nil || app.Status == "disabled" || !IsNativeAppEntry(row.ID, app) {
		return deny()
	}
	installation, err := repo.NewAppInstallationRepo(ctx).Get(ctx, row.ID)
	if err != nil || installation.ReleaseID == "" || installation.Stage == "uninstalled" {
		return deny()
	}
	return ctx, row, app, nil
}
