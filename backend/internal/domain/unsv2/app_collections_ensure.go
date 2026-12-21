package unsv2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/common"
	"backend/internal/domain/license"
	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	appCollectionQuota             = 128
	appCollectionMaxDirectoryDepth = 16
)

var (
	runtimeCollectionAlias = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,62}$`)
	errAppEnsureNeedsWrite = errors.New("App Collection ensure needs a write transaction")
)

func runtimeAppCollectionResourceID(appID, kind, key string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("native-app-runtime/"+appID+"/"+kind+"/"+key)).String()
}

type AppCollectionDeclaration struct {
	Alias         string              `json:"alias"`
	Name          string              `json:"name"`
	Description   string              `json:"description,omitempty"`
	DirectoryPath []string            `json:"directoryPath,omitempty"`
	RecordSchema  *unsmeta.Schema     `json:"recordSchema"`
	Indexes       []unsmeta.IndexSpec `json:"indexes,omitempty"`
}

// App credentials resolve existing grants and may provision their own local
// Collections. The installer still owns imported resources and initial rows.
func (s *Service) appCollectionsEnsure(ctx context.Context, raw json.RawMessage) (any, error) {
	var request struct {
		Collections []AppCollectionDeclaration `json:"collections"`
		AppID       string                     `json:"appId,omitempty"`
		DryRun      bool                       `json:"dryRun,omitempty"`
	}
	if err := Decode(raw, &request); err != nil {
		return nil, err
	}
	if len(request.Collections) == 0 || len(request.Collections) > appCollectionQuota {
		return nil, invalid("collections", fmt.Sprintf("1 to %d declarations required", appCollectionQuota))
	}
	appID := appIdentity(ctx)
	if appID == "" || (request.AppID != "" && request.AppID != appID) {
		return nil, problem("FORBIDDEN", "App identity must match the authenticated key")
	}
	if err := require(ctx, "uns.read"); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for i, declaration := range request.Collections {
		path := fmt.Sprintf("collections/%d", i)
		alias := strings.ToLower(declaration.Alias)
		if !unsmeta.ValidID(declaration.Alias) || seen[alias] || declaration.RecordSchema == nil || declaration.RecordSchema.Type != "object" {
			return nil, invalid(path, "Unique Collection alias and object recordSchema required")
		}
		seen[alias] = true
		if len(declaration.DirectoryPath) > appCollectionMaxDirectoryDepth {
			return nil, invalid(path+"/directoryPath", fmt.Sprintf("At most %d directory segments allowed", appCollectionMaxDirectoryDepth))
		}
		for _, name := range declaration.DirectoryPath {
			if !validAppCollectionName(name) {
				return nil, invalid(path+"/directoryPath", "Invalid Collection directory name")
			}
		}
		if !validAppCollectionName(declaration.Name) || common.ExceedDescLimit(declaration.Description) {
			return nil, invalid(path, "Invalid Collection name or description")
		}
		if err := declaration.RecordSchema.Validate(); err != nil {
			return nil, invalid(path+"/recordSchema", "Invalid declared schema")
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	actor, _ := contextx.SubjectFrom(ctx)
	results := make([]map[string]any, 0, len(request.Collections))
	ensure := func(txCtx context.Context, tx *gorm.DB, readOnly bool) error {
		results = results[:0]
		appRow, app, err := appDefinitionFor(txCtx, appID, true)
		if err != nil {
			return err
		}
		grants := make(map[string]Grant, len(app.Collections))
		ambiguous := map[string]bool{}
		for _, grant := range app.Collections {
			alias := strings.ToLower(grant.Alias)
			if previous, exists := grants[alias]; exists && previous.CollectionID != grant.CollectionID {
				ambiguous[alias] = true
			}
			grants[alias] = grant
		}
		type indexResult struct {
			collectionID   string
			includeSamples bool
			result         map[string]any
		}
		indexDocs := make(map[string]unsmeta.Document, len(request.Collections))
		var indexResults []indexResult
		queueIndexResult := func(id string, doc unsmeta.Document, includeSamples bool, result map[string]any) {
			indexDocs[id] = doc
			indexResults = append(indexResults, indexResult{id, includeSamples, result})
			results = append(results, result)
		}
		resolveIndexStates := func() error {
			states, err := unsmeta.QueryIndexStatesBatch(txCtx, indexDocs)
			if err != nil {
				return err
			}
			for _, item := range indexResults {
				item.result["indexStatus"] = appEnsureIndexStates(states[item.collectionID], indexDocs[item.collectionID], item.includeSamples)
			}
			clear(indexDocs)
			indexResults = indexResults[:0]
			return nil
		}
		var aliases map[string]string
		var used int64
		changed, addedGrants := false, false
		verifyWriter := func() error {
			if !license.Default().CapabilityAllowed("app") || s.metadata == nil {
				return problem("FORBIDDEN", "Native App provisioning is unavailable")
			}
			current, _, _, err := s.appCollectionLifecycleAuthority(txCtx, actor)
			if err == nil {
				txCtx = current
			}
			return err
		}
		for _, declaration := range request.Collections {
			key := strings.ToLower(declaration.Alias)
			if ambiguous[key] {
				return ensureSchemaConflict(declaration.Alias, "", "", "ALIAS_IN_USE")
			}
			grant, exists := grants[key]
			if !exists {
				if readOnly && !request.DryRun {
					return errAppEnsureNeedsWrite
				}
				if aliases == nil {
					aliases, err = installedAppCollectionAliases(txCtx, appID)
					if err != nil {
						return err
					}
					if err := tx.Model(&repo.UnsMeta{}).Where("kind='collection' AND native_owner_app=?", appID).Count(&used).Error; err != nil {
						return err
					}
				}
				for _, alias := range aliases {
					if strings.EqualFold(alias, declaration.Alias) {
						return problem("APP_GRANT_REVOKED", "App Collection alias is reserved by an existing or revoked grant")
					}
				}
				if !runtimeCollectionAlias.MatchString(declaration.Alias) || len(declaration.DirectoryPath) == 0 {
					return invalid("alias/directoryPath", "A runtime Collection requires a valid alias and nonempty directory path")
				}
				if used >= appCollectionQuota {
					return problem("RESOURCE_LIMIT_EXCEEDED", "App Collection quota reached")
				}
				used++
				if err := verifyWriter(); err != nil {
					return err
				}
				if err := checkAppCollectionDeclaration(declaration.RecordSchema); err != nil {
					return err
				}
				doc := unsmeta.Document{SchemaVersion: 1, Name: declaration.Name, Description: declaration.Description,
					RecordSchema: unsmeta.NormalizeSchema(declaration.RecordSchema), Indexes: declaration.Indexes}
				if err := doc.Validate("collection"); err != nil {
					return invalid("collections", "Invalid Collection schema or indexes")
				}
				if request.DryRun {
					results = append(results, ensureCollectionResult(declaration.Alias, nil, 0, "created", []map[string]any{}, []map[string]any{}))
					continue
				}
				doc.ParentID, err = s.ensureRuntimeAppDirectories(txCtx, appID, app.Name, declaration.DirectoryPath)
				if err != nil {
					return err
				}
				id := runtimeAppCollectionResourceID(appID, "collection", key)
				row, err := s.metadata.Save(txCtx, id, "collection", 0, doc)
				if err != nil {
					return err
				}
				assigned := tx.Exec(`UPDATE public.uns_meta SET native_owner_app=?,native_app_alias=?
					WHERE kind='collection' AND id=? AND mount_id IS NULL AND native_owner_app=''`, appID, declaration.Alias, id)
				if assigned.Error != nil {
					return assigned.Error
				}
				if assigned.RowsAffected != 1 {
					return problem("VERSION_CONFLICT", "Collection ownership changed")
				}
				permissions := []string{"record:read", "record:write"}
				if require(txCtx, "uns.delete") == nil {
					permissions = append(permissions, "record:delete")
				}
				app.Collections = append(app.Collections, Grant{Alias: declaration.Alias, CollectionID: id, Permissions: permissions})
				changed, addedGrants = true, true
				queueIndexResult(id, doc, false, ensureCollectionResult(declaration.Alias, id, row.Revision, "created", []map[string]any{}, []map[string]any{}))
				continue
			}
			if !contains(grant.Permissions, "record:read") {
				return problem("FORBIDDEN", "App Collection requires a read grant")
			}
			row, err := meta(txCtx, "collection", grant.CollectionID, false)
			if err != nil {
				return err
			}
			var doc unsmeta.Document
			if err := decodeNumberJSON(row.Data, &doc); err != nil {
				return err
			}
			if doc.PurgeJobID != "" || row.NativeAppTrashRevision != 0 {
				return problem("CONDITION_FAILED", "Collection is controlled by another lifecycle operation")
			}
			next, widen, ignored, warnings, err := planAppCollectionWidening(row, doc, declaration)
			if err != nil {
				return err
			}
			status := "unchanged"
			if widen {
				if row.NativeOwnerApp != appID || row.MountID != nil || !contains(grant.Permissions, "record:write") {
					return ensureSchemaConflict(declaration.Alias, row.ID, "", "SHARED_SCHEMA_READONLY")
				}
				if readOnly && !request.DryRun {
					return errAppEnsureNeedsWrite
				}
				if err := verifyWriter(); err != nil {
					return err
				}
				if err := checkAppCollectionDeclaration(declaration.RecordSchema); err != nil {
					return err
				}
				status = "widened"
				if !request.DryRun {
					// A second alias can widen the same Collection. Resolve earlier
					// results before changing their index definitions and revision.
					if _, queued := indexDocs[row.ID]; queued {
						if err := resolveIndexStates(); err != nil {
							return err
						}
					}
					row, err = s.metadata.Save(txCtx, row.ID, "collection", row.Revision, next)
					if err != nil {
						return err
					}
					doc, changed = next, true
				}
			}
			queueIndexResult(row.ID, doc, contains(grant.Permissions, "sample:read"), ensureCollectionResult(declaration.Alias, row.ID, row.Revision, status, ignored, warnings))
		}
		if err := resolveIndexStates(); err != nil {
			return err
		}
		if addedGrants {
			if err := updateRuntimeCollectionGrants(tx, appRow, app.Collections); err != nil {
				return err
			}
		}
		if changed {
			return verifyWriter()
		}
		return nil
	}
	err := s.readTx(ctx, func(txCtx context.Context, tx *gorm.DB) error {
		return ensure(txCtx, tx, true)
	})
	if errors.Is(err, errAppEnsureNeedsWrite) {
		// The read snapshot has ended. Acquire the exclusive lock in a fresh
		// transaction and re-evaluate every declaration against current grants.
		release, admitErr := s.admitDataWork(ctx)
		if admitErr != nil {
			return nil, classify(admitErr)
		}
		defer release()
		err = repo.MetadataEventTransaction(ctx, repo.GetUnsConn(ctx), func(tx *gorm.DB) error {
			if err := tx.Exec("SELECT set_config('lock_timeout','2s',true), pg_advisory_xact_lock(814206108)").Error; err != nil {
				return err
			}
			return ensure(repo.WithUnsTransaction(ctx, tx), tx, false)
		})
	}
	if err != nil {
		return nil, classify(err)
	}
	return map[string]any{"appId": appID, "results": results}, nil
}

func validAppCollectionName(name string) bool {
	return name != "" && strings.TrimSpace(name) == name && !common.ExceedNameLimit(name) && !strings.ContainsAny(name, "/\x00")
}

func checkAppCollectionDeclaration(schema *unsmeta.Schema) error {
	if path, bad := unsmeta.ClosedSchemaViolation(schema); bad {
		return invalid("recordSchema/"+path, "App Collection declarations require closed object schemas")
	}
	if path, bad := unsmeta.SchemaEnumOutOfRange(schema); bad {
		return invalid("recordSchema/"+path, "Enum values must satisfy the field bounds")
	}
	return nil
}

func updateRuntimeCollectionGrants(tx *gorm.DB, appRow repo.UnsMeta, grants []Grant) error {
	raw, err := json.Marshal(grants)
	if err != nil {
		return err
	}
	result := tx.Exec(`UPDATE public.uns_meta SET data=jsonb_set(data,'{collections}',?::jsonb,true),
		revision=revision+1,updated_at=? WHERE kind='app' AND id=? AND revision=? AND deleted_at=0`,
		string(raw), time.Now().UnixMilli(), appRow.ID, appRow.Revision)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return problem("VERSION_CONFLICT", "App authority changed")
	}
	return nil
}

func (s *Service) ensureRuntimeAppDirectories(ctx context.Context, appID, appName string, path []string) (string, error) {
	root := runtimeAppCollectionResourceID(appID, "root", "")
	suffix := " · " + root[:8] + " · App"
	name := []rune(appName)
	if len(name) > common.NameMaxLen-len([]rune(suffix)) {
		name = name[:common.NameMaxLen-len([]rune(suffix))]
	}
	parent := ""
	for i, child := range append([]string{string(name) + suffix}, path...) {
		id := root
		if i > 0 {
			id = runtimeAppCollectionResourceID(appID, "directory", strings.Join(path[:i], "/"))
		}
		row, err := meta(ctx, "directory", id, true)
		if errors.Is(err, repo.ErrNotFound) {
			if _, err := s.metadata.Save(ctx, id, "folder", 0, unsmeta.Document{SchemaVersion: 1, Name: child, ParentID: parent}); err != nil {
				return "", err
			}
			assigned := repo.GetUnsConn(ctx).Exec(`UPDATE public.uns_meta SET native_owner_app=?
				WHERE kind='directory' AND id=? AND mount_id IS NULL AND native_owner_app=''`, appID, id)
			if assigned.Error != nil {
				return "", assigned.Error
			}
			if assigned.RowsAffected != 1 {
				return "", problem("VERSION_CONFLICT", "App Collection directory ownership changed")
			}
		} else if err != nil {
			return "", err
		} else {
			var doc unsmeta.Document
			if decodeNumberJSON(row.Data, &doc) != nil || row.DeletedAt != 0 || row.MountID != nil ||
				row.NativeOwnerApp != appID || doc.ParentID != parent || (i > 0 && doc.Name != child) {
				return "", problem("VERSION_CONFLICT", "App Collection directory changed")
			}
		}
		parent = id
	}
	return parent, nil
}

func ensureCollectionResult(alias string, id any, revision int64, status string, ignored, warnings []map[string]any) map[string]any {
	return map[string]any{"alias": alias, "collectionId": id, "revision": revision, "indexStatus": []unsmeta.IndexState{}, "status": status, "warnings": warnings, "ignored": ignored}
}

func appEnsureIndexStates(queryStates []unsmeta.QueryIndexState, doc unsmeta.Document, includeSamples bool) []unsmeta.IndexState {
	states := unsmeta.IndexStates(queryStates, doc)
	if includeSamples {
		return states
	}
	return slices.DeleteFunc(states, func(state unsmeta.IndexState) bool {
		return state.Spec.TargetKind() != "records"
	})
}

func ensureSchemaConflict(alias, id, path, reason string) error {
	return &Fault{Code: "SCHEMA_CONFLICT", Message: "Collection declaration conflicts with the current definition",
		Details: []map[string]any{{"alias": alias, "collectionId": id, "path": path, "reason": reason}}}
}

func planAppCollectionWidening(row repo.UnsMeta, doc unsmeta.Document, declaration AppCollectionDeclaration) (unsmeta.Document, bool, []map[string]any, []map[string]any, error) {
	ignored, warnings := []map[string]any{}, []map[string]any{}
	stripped, retired := unsmeta.SchemaStripRetired(declaration.RecordSchema, doc.RecordSchema, doc.Retired)
	for _, note := range retired {
		ignored = append(ignored, map[string]any{"path": note.Path, "reason": note.Reason})
	}
	joined, conflicts := unsmeta.SchemaJoin(doc.RecordSchema, stripped)
	if len(conflicts) > 0 {
		return doc, false, nil, nil, ensureSchemaConflict(declaration.Alias, row.ID, conflicts[0].Path, conflicts[0].Reason)
	}
	if !unsmeta.SchemaWidens(doc.RecordSchema, joined) {
		return doc, false, nil, nil, ensureSchemaConflict(declaration.Alias, row.ID, "", "JOIN_UNSUPPORTED")
	}
	notes, optional := unsmeta.SchemaDeclarationNotes(stripped, joined)
	for _, note := range notes {
		ignored = append(ignored, map[string]any{"path": note.Path, "reason": note.Reason})
	}
	for _, path := range optional {
		warnings = append(warnings, map[string]any{"path": path, "code": "REQUIRED_NOT_ENFORCED", "message": "The field remains optional for existing producers"})
	}
	if declaration.Name != doc.Name {
		ignored = append(ignored, map[string]any{"path": "name", "reason": "ANNOTATION_NOT_APPLIED", "message": "Existing Collection name is retained"})
	}
	if declaration.Description != "" && declaration.Description != doc.Description {
		ignored = append(ignored, map[string]any{"path": "", "reason": "ANNOTATION_NOT_APPLIED", "message": "Existing Collection description is retained"})
	}
	widened := !unsmeta.SchemaStructurallyEqual(doc.RecordSchema, joined)
	doc.RecordSchema = joined
	doc.Indexes = append([]unsmeta.IndexSpec(nil), doc.Indexes...)
	known := map[string]int{}
	for i, index := range doc.Indexes {
		known[unsmeta.IndexDefinitionKey(index)] = i
	}
	declared := make(map[string]bool, len(declaration.Indexes))
	for _, index := range declaration.Indexes {
		key := unsmeta.IndexDefinitionKey(index)
		declared[key] = true
		path := strings.Join(index.AllPaths(), ",")
		if position, exists := known[key]; exists {
			old := doc.Indexes[position].ExpireAfterSeconds
			switch {
			case index.ExpireAfterSeconds == old:
			case index.ExpireAfterSeconds == 0:
				ignored = append(ignored, map[string]any{"path": path, "reason": "TTL_RETAINED"})
			case index.ExpireAfterSeconds < old:
				return doc, false, nil, nil, ensureSchemaConflict(declaration.Alias, row.ID, path, "TTL_REQUIRES_REPLACE")
			default:
				doc.Indexes[position].ExpireAfterSeconds = index.ExpireAfterSeconds
				widened = true
			}
			continue
		}
		candidate := unsmeta.Document{RecordSchema: joined, SampleSchema: doc.SampleSchema, Indexes: []unsmeta.IndexSpec{index}}
		if err := unsmeta.ValidateIndexes(candidate); err != nil {
			if indexUsesRetiredRecordPath(index, doc.Retired) {
				ignored = append(ignored, map[string]any{"path": path, "reason": "RETIRED_PATH", "message": "Index on a retired field is ignored"})
				continue
			}
			return doc, false, nil, nil, ensureSchemaConflict(declaration.Alias, row.ID, path, "INVALID_INDEX")
		}
		known[key] = len(doc.Indexes)
		doc.Indexes = append(doc.Indexes, index)
		widened = true
	}
	for _, index := range doc.Indexes {
		if !declared[unsmeta.IndexDefinitionKey(index)] {
			ignored = append(ignored, map[string]any{"path": strings.Join(index.AllPaths(), ","), "reason": "UNDECLARED_INDEX"})
		}
	}
	if err := doc.Validate("collection"); err != nil {
		return doc, false, nil, nil, ensureSchemaConflict(declaration.Alias, row.ID, "", "INVALID_SCHEMA_OR_INDEX")
	}
	return doc, widened, ignored, warnings, nil
}

func indexUsesRetiredRecordPath(index unsmeta.IndexSpec, retired *unsmeta.SchemaRetired) bool {
	if retired == nil || index.TargetKind() != "records" {
		return false
	}
	for _, path := range index.AllPaths() {
		parts, err := unsmeta.ParseFieldPath(path)
		if err != nil {
			continue
		}
		for i := range parts {
			if contains(retired.Paths, unsmeta.SchemaPath(parts[:i+1])) {
				return true
			}
		}
	}
	return false
}
