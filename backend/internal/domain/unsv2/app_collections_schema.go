package unsv2

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/audit"
	"backend/internal/domain/license"
	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"gorm.io/gorm"
)

func appCollectionRetired(retired *unsmeta.SchemaRetired) map[string]any {
	paths, enums := []string{}, []unsmeta.RetiredEnum{}
	if retired != nil {
		paths = append(paths, retired.Paths...)
		enums = append(enums, retired.EnumValues...)
	}
	return map[string]any{"paths": paths, "enumValues": enums}
}

func (s *Service) appCollectionsSchemaReplace(ctx context.Context, raw json.RawMessage) (any, error) {
	var request struct {
		Alias            string               `json:"alias"`
		RecordSchema     *unsmeta.Schema      `json:"recordSchema"`
		Indexes          *[]unsmeta.IndexSpec `json:"indexes"`
		ExpectedRevision int64                `json:"expectedRevision"`
		Description      *string              `json:"description,omitempty"`
		DryRun           bool                 `json:"dryRun,omitempty"`
	}
	if err := Decode(raw, &request); err != nil {
		return nil, err
	}
	if !unsmeta.ValidID(request.Alias) {
		return nil, invalid("alias", "valid App Collection alias required")
	}
	if request.RecordSchema == nil || request.RecordSchema.Type != "object" {
		return nil, invalid("recordSchema", "closed object schema required")
	}
	if err := request.RecordSchema.Validate(); err != nil {
		return nil, invalid("recordSchema", "schema exceeds the supported shape or limits")
	}
	if path, bad := unsmeta.ClosedSchemaViolation(request.RecordSchema); bad {
		return nil, invalid("recordSchema"+path, "every object must use additionalProperties=false and cannot declare the reserved [] property")
	}
	if request.Indexes == nil {
		return nil, invalid("indexes", "indexes array required")
	}
	if request.ExpectedRevision < 1 {
		return nil, invalid("expectedRevision", "current positive revision required")
	}
	actor, _ := contextx.SubjectFrom(ctx)
	appID := appIdentity(ctx)
	if !license.Default().CapabilityAllowed("app") || actor.AuthType != "apiKey" || actor.APIKeyID <= 0 || actor.KeyType != "app" || actor.MCPRestricted || actor.FleetTask != nil || appID == "" {
		return nil, problem("FORBIDDEN", "App Collection schema replacement requires the platform-issued native App key")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	previewRollback := errors.New("app collection schema preview rollback")
	var result map[string]any
	var name string
	err := repo.MetadataEventTransaction(ctx, repo.GetUnsConn(ctx), func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT pg_advisory_xact_lock(814206108)").Error; err != nil {
			return err
		}
		txCtx, _, _, err := s.appCollectionLifecycleAuthority(repo.WithUnsTransaction(ctx, tx), actor)
		if err != nil {
			return err
		}
		aliases, err := installedAppCollectionAliases(txCtx, appID)
		if err != nil {
			return err
		}
		var owned []repo.UnsMeta
		if err := tx.Where("kind='collection' AND native_owner_app=? AND mount_id IS NULL AND deleted_at=0", appID).Find(&owned).Error; err != nil {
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
			return problem("FORBIDDEN", "Collection alias is not actively owned by this native App")
		}
		if err := appCollectionAccess(txCtx, target.ID, "record:write"); err != nil {
			return err
		}
		changed, err := s.metadata.ReplaceOwnedCollectionSchema(txCtx, appID, target.ID, request.ExpectedRevision, request.RecordSchema, *request.Indexes, request.Description)
		if err != nil {
			var rejected *unsmeta.SchemaReplacementError
			if errors.As(err, &rejected) {
				return &Fault{Code: rejected.Code, Message: "Collection schema transition requires explicit migration or correction of existing records", Details: []map[string]any{rejected.Details}, Repair: "Review the sanitized diagnostics and migrate incompatible records before replacing the schema"}
			}
			return err
		}
		states, err := unsmeta.QueryIndexStates(txCtx, target.ID, changed.Document)
		if err != nil {
			return err
		}
		warnings := []map[string]any{}
		if changed.Status == "narrowed" {
			warnings = append(warnings, map[string]any{"code": "OLD_WRITERS_REJECTED", "message": "running code that still writes the removed structure will receive SCHEMA_MISMATCH"})
		}
		revision := changed.Row.Revision
		if request.DryRun {
			revision = target.Revision
		}
		result = map[string]any{"alias": aliases[target.ID], "collectionId": target.ID, "revision": revision, "status": changed.Status, "retired": appCollectionRetired(changed.Document.Retired), "checkedRecords": changed.CheckedRecords, "warnings": warnings, "indexStatus": unsmeta.IndexStates(states, changed.Document)}
		name = changed.Document.Name
		if _, _, _, err := s.appCollectionLifecycleAuthority(txCtx, actor); err != nil {
			return err
		}
		if request.DryRun {
			return previewRollback
		}
		return nil
	})
	if errors.Is(err, previewRollback) {
		err = nil
	}
	if err != nil {
		return nil, err
	}
	// Persisted by the normal HTTP audit middleware; this records the actual
	// committed or rolled-back preview outcome without copying business values.
	audit.New(ctx).Record(ctx, audit.RecordInput{ScopeType: audit.ScopeTypePlatform, ResType: audit.ResTypeUNS, ResID: result["collectionId"].(string), ResName: name, BusinessType: audit.BizReplace, Detail: map[string]any{"operation": "appCollectionsSchemaReplace", "appId": appID, "alias": result["alias"], "expectedRevision": request.ExpectedRevision, "revision": result["revision"], "status": result["status"], "checkedRecords": result["checkedRecords"], "dryRun": request.DryRun}})
	return result, nil
}
