package appinstall

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/common"
	"backend/internal/domain/unsmeta"
	"backend/internal/domain/unsv2"
	"backend/internal/repo"
	"github.com/google/uuid"
)

// Cloud snapshots are isolated by the local App identity. Source IDs are audit
// identities, never permission to bind to a pre-existing local Collection.
type CloudCollections struct {
	AppName       string `json:"-"`
	FormatVersion int    `json:"formatVersion"`
	ExportedAt    string `json:"exportedAt"`
	Source        struct {
		WorkspaceID string `json:"workspaceId"`
		AppID       string `json:"appId"`
	} `json:"source"`
	Collections []CloudCollection `json:"collections"`
}

type CloudCollection struct {
	CollectionID     string              `json:"collectionId"`
	File             string              `json:"file"`
	OwnerAppID       string              `json:"ownerAppId"`
	OwnedBySourceApp bool                `json:"ownedBySourceApp"`
	Alias            string              `json:"alias"`
	Name             string              `json:"name"`
	Description      string              `json:"description,omitempty"`
	DirectoryPath    []string            `json:"directoryPath"`
	Permissions      []string            `json:"permissions,omitempty"`
	RecordSchema     *unsmeta.Schema     `json:"recordSchema"`
	SampleSchema     *unsmeta.Schema     `json:"sampleSchema,omitempty"`
	Indexes          []unsmeta.IndexSpec `json:"indexes,omitempty"`
	BindingMode      string              `json:"bindingMode,omitempty"`
	RecordCount      int                 `json:"recordCount"`
	ExportedCount    int                 `json:"exportedCount"`
	Truncated        bool                `json:"truncated"`
	TruncatedReason  string              `json:"truncatedReason,omitempty"`
	Records          []cloudRecord       `json:"-"`
	SnapshotSHA256   string              `json:"snapshotSHA256,omitempty"`
	Retired          bool                `json:"retired,omitempty"`
}
type cloudRecord struct {
	ID   string          `json:"id"`
	Data json.RawMessage `json:"data"`
}

func (c CloudCollection) grantPermissions() []string {
	if c.Permissions != nil {
		return c.Permissions
	}
	// Older exports omitted permissions and used ownership to infer access.
	permissions := []string{"record:read"}
	if c.OwnedBySourceApp {
		permissions = append(permissions, "record:delete", "record:write")
	}
	if c.SampleSchema != nil {
		permissions = append(permissions, "sample:read")
		if c.OwnedBySourceApp {
			permissions = append(permissions, "sample:write")
		}
	}
	slices.Sort(permissions)
	return permissions
}

func inspectCloudCollections(b Bundle) (*CloudCollections, error) {
	prefix := ""
	if b.root != "." {
		prefix = b.root + "/"
	}
	files := map[string]int{}
	for i, f := range b.files {
		files[strings.TrimPrefix(f.Name, prefix)] = i
	}
	i, exists := files["tier0-collections/manifest.json"]
	if !exists {
		return nil, nil
	}
	if b.Metadata != nil {
		return nil, errors.New("Cloud Collection snapshots and metadata.json cannot both define resources")
	}
	raw, err := readSmall(b.files[i])
	if err != nil {
		return nil, err
	}
	var manifest CloudCollections
	if err := unsv2.Decode(raw, &manifest); err != nil {
		return nil, fmt.Errorf("Collection manifest: %w", err)
	}
	manifest.AppName = b.Name
	if manifest.FormatVersion != 1 || manifest.Source.AppID == "" || manifest.Source.AppID != b.SourceAppID || len(manifest.Collections) > 100 {
		return nil, errors.New("invalid Cloud Collection manifest version, identity or resource budget")
	}
	ids, aliases, paths := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for i := range manifest.Collections {
		c := &manifest.Collections[i]
		c.RecordSchema = unsmeta.NormalizeSchema(c.RecordSchema)
		c.SampleSchema = unsmeta.NormalizeSchema(c.SampleSchema)
		if len(c.Indexes) == 0 {
			c.Indexes = nil
		}
		if c.Retired {
			return nil, errors.New("retired is a platform-internal flag and cannot be declared in a package manifest")
		}
		if c.Alias == "" && !c.OwnedBySourceApp {
			// Cloud permits a shared Collection without an alias. Enterprise grants
			// require one, so use its stable source ID as the local alias.
			c.Alias = c.CollectionID
		}
		alias := strings.ToLower(c.Alias)
		if !unsmeta.ValidID(c.CollectionID) || !unsmeta.ValidID(c.Alias) || ids[c.CollectionID] || aliases[alias] {
			return nil, errors.New("invalid or duplicate Cloud Collection identity or alias")
		}
		ids[c.CollectionID], aliases[alias] = true, true
		if c.RecordCount < c.ExportedCount || !c.Truncated && c.RecordCount != c.ExportedCount || c.ExportedCount < 0 || len(c.DirectoryPath) > 16 {
			return nil, errors.New("Collection snapshot has invalid record counts or exceeds 16 directory levels")
		}
		if c.OwnedBySourceApp && c.OwnerAppID != manifest.Source.AppID {
			return nil, errors.New("Collection ownership does not match the source App")
		}
		if c.Permissions != nil {
			if len(c.Permissions) == 0 {
				return nil, errors.New("Cloud Collection grant must include at least one permission")
			}
			slices.Sort(c.Permissions)
			for i, permission := range c.Permissions {
				switch permission {
				case "record:read", "record:write", "record:delete", "sample:read", "sample:write":
				default:
					return nil, fmt.Errorf("unsupported Cloud Collection permission %q", permission)
				}
				if i > 0 && c.Permissions[i-1] == permission {
					return nil, errors.New("duplicate Cloud Collection permission")
				}
			}
		}
		doc := unsmeta.Document{SchemaVersion: 1, Name: c.Name, Description: c.Description, RecordSchema: c.RecordSchema, SampleSchema: c.SampleSchema, Indexes: c.Indexes}
		if err := doc.Validate("collection"); err != nil {
			return nil, fmt.Errorf("Collection %s: %w", c.Alias, err)
		}
		for _, name := range c.DirectoryPath {
			if err := (unsmeta.Document{SchemaVersion: 1, Name: name}).Validate("folder"); err != nil {
				return nil, errors.New("invalid Collection directory name")
			}
		}
		if c.File == "" {
			if c.ExportedCount != 0 {
				return nil, errors.New("Collection record file is missing")
			}
			continue
		}
		if _, err := safeBundlePath(c.File); err != nil || path.Base(c.File) != c.File || path.Ext(c.File) != ".ndjson" || paths[c.File] {
			return nil, errors.New("Collection records must reference a unique local NDJSON filename")
		}
		paths[c.File] = true
		fileIndex, ok := files["tier0-collections/"+c.File]
		if !ok {
			return nil, errors.New("Collection record file is missing")
		}
		reader, err := b.files[fileIndex].Open()
		if err != nil {
			return nil, err
		}
		err = readCloudRecords(reader, c)
		closeErr := reader.Close()
		if err != nil {
			return nil, fmt.Errorf("Collection %s: %w", c.Alias, err)
		}
		if closeErr != nil {
			return nil, closeErr
		}
	}
	return &manifest, nil
}

const maxCloudRecordLineBytes = 4 << 20

func readCloudRecords(reader io.Reader, collection *CloudCollection) error {
	digest := sha256.New()
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 4096), maxCloudRecordLineBytes)
	seen := map[string]bool{}
	for scanner.Scan() {
		digest.Write(scanner.Bytes())
		digest.Write([]byte{'\n'})
		var record cloudRecord
		if err := unsv2.Decode(scanner.Bytes(), &record); err != nil {
			return err
		}
		if !unsmeta.ValidID(record.ID) || seen[record.ID] || len(collection.Records) >= collection.ExportedCount {
			return errors.New("invalid or duplicate record ID, or incorrect record count")
		}
		var data any
		decoder := json.NewDecoder(bytes.NewReader(record.Data))
		decoder.UseNumber()
		if decoder.Decode(&data) != nil || collection.RecordSchema == nil || !collection.RecordSchema.Accepts(data) {
			return errors.New("record does not match its Collection schema")
		}
		seen[record.ID] = true
		collection.Records = append(collection.Records, record)
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if len(collection.Records) != collection.ExportedCount {
		return errors.New("record count does not match the manifest")
	}
	collection.SnapshotSHA256 = hex.EncodeToString(digest.Sum(nil))
	return nil
}

// Updates keep local business records, so a freshly exported snapshot may differ.
// Compare only the source identity and Collection definitions/grants. Existing
// Collections never replay snapshot rows or workload seeds during replacement.
func validateCloudSnapshotReplacement(old, next *CloudCollections) error {
	if old == nil && next == nil {
		return nil
	}
	if old == nil || next == nil {
		return invalidRequest("replacement cannot add or remove the Cloud Collection manifest; keep the same format or import as a separate App")
	}
	if old.FormatVersion != next.FormatVersion || old.Source != next.Source {
		return invalidRequest("replacement changes Collection source identity; keep the existing App data or import as a separate App")
	}
	return nil
}

func waitCloudCollectionIndexes(ctx context.Context, appID string, manifest *CloudCollections) error {
	if manifest == nil {
		return nil
	}
	docs := make(map[string]unsmeta.Document)
	aliases := make(map[string]string)
	for _, collection := range manifest.Collections {
		if collection.Retired {
			continue
		}
		if len(collection.Indexes) > 0 {
			id := cloudResourceID(appID, "collection", collection.CollectionID)
			docs[id] = unsmeta.Document{RecordSchema: collection.RecordSchema, SampleSchema: collection.SampleSchema, Indexes: collection.Indexes}
			aliases[id] = collection.Alias
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		states, err := unsmeta.QueryIndexStatesBatch(ctx, docs)
		if err != nil {
			return err
		}
		ready := true
		for id, doc := range docs {
			// The same readiness rules apply to SDK initialization and App startup.
			for _, state := range unsmeta.IndexStates(states[id], doc) {
				if state.State == "failed" {
					return invalidRequest("Collection " + aliases[id] + " index failed: " + state.Error)
				}
				ready = ready && state.State == "ready"
			}
		}
		if ready {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func cloudResourceID(appID, kind, source string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("native-cloud-import/"+appID+"/"+kind+"/"+source)).String()
}

func cloudCollectionDeclaresTTL(c CloudCollection) bool {
	for _, index := range c.Indexes {
		if index.ExpireAfterSeconds > 0 {
			return true
		}
	}
	return false
}

// reconcileCloudCollectionTTL disarms TTL rules left in UNS metadata by an
// earlier failed upgrade where the committed installation manifest does not
// declare them. This protects records on instances upgraded to this fix before
// the failed package is retried or reverted.
func reconcileCloudCollectionTTL(ctx context.Context) error {
	var installs []struct {
		AppID    string
		Manifest json.RawMessage
	}
	err := repo.GetCommonConn(ctx).Model(&repo.AppInstallation{}).
		Select("app_id, manifest->'cloudCollections' AS manifest").
		Where("release_id<>'' AND stage<>'uninstalled' AND jsonb_typeof(manifest->'cloudCollections')='object'").Find(&installs).Error
	if err != nil {
		return err
	}
	if len(installs) == 0 {
		return nil
	}
	return metadataTransaction(ctx, func(ctx context.Context) error {
		for _, install := range installs {
			var manifest CloudCollections
			if err := json.Unmarshal(install.Manifest, &manifest); err != nil {
				return err
			}
			for _, c := range manifest.Collections {
				id := cloudResourceID(install.AppID, "collection", c.CollectionID)
				doc, err := unsmeta.ReadCollectionDefinition(ctx, id)
				if errors.Is(err, repo.ErrNotFound) {
					continue
				}
				if err != nil {
					return err
				}
				if doc.TTL() == nil {
					continue
				}
				if cloudCollectionDeclaresTTL(c) {
					continue
				}
				if err := unsmeta.SetRecordTTLPending(ctx, id, true); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// activateCloudCollectionTTL arms TTL cleanup only after the new release has
// passed its health check and the installation manifest has been committed.
func (m *Management) activateCloudCollectionTTL(ctx context.Context, appID string, manifest *CloudCollections) error {
	if manifest == nil {
		return nil
	}
	return metadataTransaction(ctx, func(ctx context.Context) error {
		for _, c := range manifest.Collections {
			if c.Retired || !cloudCollectionDeclaresTTL(c) {
				continue
			}
			id := cloudResourceID(appID, "collection", c.CollectionID)
			if err := unsmeta.SetRecordTTLPending(ctx, id, false); err != nil {
				return err
			}
		}
		return nil
	})
}

func (m *Management) previewCloudCollections(ctx context.Context, appID string, manifest *CloudCollections) ([]MetadataPlanItem, error) {
	if manifest == nil {
		return nil, nil
	}
	actor, ok := contextx.SubjectFrom(ctx)
	if !ok || !contextx.HasResource(actor, "uns.read") || !contextx.HasResource(actor, "uns.write") {
		return nil, forbiddenRequest("Collection import requires uns.read and uns.write")
	}
	plan := []MetadataPlanItem{}
	appGrants := map[string]bool{}
	appPermissions := map[string][]string{}
	appAliases := map[string]string{}
	if appRow, err := repo.NewUnsMetaRepo(ctx).Get(ctx, appID, true, "app"); err == nil {
		if appRow.DeletedAt != 0 || appRow.NativeAppTrashRevision != 0 {
			return nil, invalidRequest(recycleBinAppMessage)
		}
		var app unsv2.AppData
		if err := unsv2.Decode(appRow.Data, &app); err != nil {
			return nil, err
		}
		for _, grant := range app.Collections {
			appGrants[grant.CollectionID] = true
			appPermissions[grant.CollectionID] = append([]string(nil), grant.Permissions...)
			appAliases[strings.ToLower(grant.Alias)] = grant.CollectionID
		}
	} else if !errors.Is(err, repo.ErrNotFound) {
		return nil, err
	}
	planPermissions := func(id string) []string {
		if appGrants[id] {
			return appPermissions[id]
		}
		return []string{}
	}
	installed, err := installedPackageDefinition(ctx, appID)
	if err != nil {
		return nil, err
	}
	if installed != nil {
		if err := validateCloudGrantEvolution(installed, appID, manifest); err != nil {
			return nil, err
		}
	}
	for _, c := range manifest.Collections {
		id := cloudResourceID(appID, "collection", c.CollectionID)
		if c.Retired {
			plan = append(plan, MetadataPlanItem{Kind: "collection", Key: c.CollectionID, ResourceID: id, CollectionID: id, Name: c.Name, Alias: c.Alias, Action: "retain", Permissions: planPermissions(id)})
			continue
		}
		row, err := repo.NewUnsMetaRepo(ctx).Get(ctx, id, true, "collection")
		if errors.Is(err, repo.ErrNotFound) {
			var aliasUsed int64
			if err := repo.GetUnsConn(ctx).WithContext(ctx).Model(&repo.UnsMeta{}).
				Where("kind='collection' AND mount_id IS NULL AND native_owner_app=? AND lower(native_app_alias)=lower(?)", appID, c.Alias).
				Count(&aliasUsed).Error; err != nil {
				return nil, err
			}
			if appGrants[id] || appAliases[strings.ToLower(c.Alias)] != "" || aliasUsed != 0 {
				return nil, cloudPlanConflict(c.Alias, "new Collection conflicts with an existing App grant or alias")
			}
			plan = append(plan, MetadataPlanItem{Kind: "collection", Key: c.CollectionID, ResourceID: id, CollectionID: id, Name: c.Name, Alias: c.Alias, Action: "create", Permissions: c.grantPermissions()})
			continue
		}
		if err != nil {
			return nil, err
		}
		if c.OwnedBySourceApp && row.NativeOwnerApp != appID {
			return nil, cloudPlanConflict(c.Alias, "existing Collection ownership differs from the package declaration")
		}
		if row.NativeAppAlias != "" && !strings.EqualFold(row.NativeAppAlias, c.Alias) {
			return nil, cloudPlanConflict(c.Alias, "the persisted runtime alias differs from the package declaration")
		}
		var current unsmeta.Document
		if row.DeletedAt != 0 || row.MountID != nil || row.NativeAppTrashRevision != 0 || unsv2.Decode(row.Data, &current) != nil || current.PurgeJobID != "" {
			return nil, cloudPlanConflict(c.Alias, "target is archived, mounted or being purged")
		}
		parent := cloudResourceID(appID, "root-directory", "")
		if len(c.DirectoryPath) > 0 {
			parent = cloudResourceID(appID, "directory", strings.Join(c.DirectoryPath, "/"))
		}
		declaration := unsmeta.Document{SchemaVersion: 1, Name: c.Name, Description: c.Description, ParentID: parent, RecordSchema: c.RecordSchema, SampleSchema: c.SampleSchema, Indexes: c.Indexes}
		rawChanges := cloudUpgradeChanges(current, declaration)
		if !appGrants[id] {
			if len(rawChanges) > 0 {
				return nil, cloudPlanConflict(c.Alias, "the App grant was revoked; review the grant before changing this Collection definition")
			}
			plan = append(plan, MetadataPlanItem{Kind: "collection", Key: c.CollectionID, ResourceID: id, CollectionID: id, Name: c.Name, Alias: c.Alias, Action: "retain", Permissions: planPermissions(id)})
			continue
		}
		target := declaration
		if len(rawChanges) > 0 {
			if !c.OwnedBySourceApp {
				return nil, cloudPlanConflict(c.Alias, "only a provenance-verified App-owned Collection may change")
			}
			if installed == nil {
				return nil, cloudPlanConflict(c.Alias, "installed package provenance is unavailable")
			}
			decision, merged := cloudOwnedUpgradeDecision(row, current, declaration, installedOwnedCollection(appID, installed, c.CollectionID), appID)
			if decision != 1 {
				return nil, cloudPlanConflict(c.Alias, "the proposed definition is not a provenance-verified widening of the installed declaration and the current local definition")
			}
			target = *merged
		}
		// The plan shows the verified write target, not the raw package
		// declaration. A local widening without a package change therefore
		// reports reuse, and a narrowed package cannot display a local field as
		// deleted because the merge already preserved it.
		changes := cloudUpgradeChanges(current, target)
		action := "reuse"
		if len(changes) > 0 {
			action = "update"
		}
		plan = append(plan, MetadataPlanItem{Kind: "collection", Key: c.CollectionID, ResourceID: id, CollectionID: id, Name: c.Name, Alias: c.Alias, Action: action, Permissions: c.grantPermissions(), Changes: changes, ChangeDetails: cloudPlanDetails(current, target)})
		if appGrants[id] {
			plan[len(plan)-1].Permissions = planPermissions(id)
		}
	}
	return plan, nil
}

// The caller holds the metadata transaction. A new Collection, its indexes and
// all snapshot rows commit together. Re-imports validate definitions and retain
// existing business data, including edits and deletions made after installation.
func (m *Management) importCloudCollections(ctx context.Context, appID string, manifest *CloudCollections) ([]unsv2.Grant, error) {
	if manifest == nil {
		return nil, nil
	}
	grants := []unsv2.Grant{}
	root := cloudResourceID(appID, "root-directory", "")
	suffix := " · " + appID[:8]
	name := []rune(manifest.AppName)
	if len(name) > common.NameMaxLen-len([]rune(suffix)) {
		name = name[:common.NameMaxLen-len([]rune(suffix))]
	}
	activeCollections := 0
	for _, c := range manifest.Collections {
		if !c.Retired {
			activeCollections++
		}
	}
	if activeCollections > 0 {
		if err := m.ensureCloudRootDirectory(ctx, appID, root, unsmeta.Document{SchemaVersion: 1, Name: string(name) + suffix}); err != nil {
			return nil, fmt.Errorf("create Cloud Collection root directory: %w", err)
		}
	}
	for _, c := range manifest.Collections {
		if c.Retired {
			continue
		}
		parent := root
		for i, name := range c.DirectoryPath {
			id := cloudResourceID(appID, "directory", strings.Join(c.DirectoryPath[:i+1], "/"))
			doc := unsmeta.Document{SchemaVersion: 1, Name: name, ParentID: parent}
			if err := m.ensureCloudDirectory(ctx, appID, id, doc); err != nil {
				return nil, fmt.Errorf("create Cloud Collection directory %s: %w", name, err)
			}
			parent = id
		}
		id := cloudResourceID(appID, "collection", c.CollectionID)
		doc := unsmeta.Document{SchemaVersion: 1, Name: c.Name, Description: c.Description, ParentID: parent, RecordSchema: c.RecordSchema, SampleSchema: c.SampleSchema, Indexes: c.Indexes}
		owner := ""
		if c.OwnedBySourceApp {
			owner = appID
		}
		created, err := m.ensureCloudDefinition(ctx, "collection", id, doc, owner)
		if err != nil {
			return nil, fmt.Errorf("create Cloud Collection %s: %w", c.Alias, err)
		}
		if c.OwnedBySourceApp {
			if err := bindOwnedCollection(ctx, appID, id, created, c.Alias); err != nil {
				return nil, err
			}
		} else if row, e := repo.NewUnsMetaRepo(ctx).Get(ctx, id, true, "collection"); e == nil && row.NativeAppAlias != "" && !strings.EqualFold(row.NativeAppAlias, c.Alias) {
			return nil, invalidRequest("Existing Collection alias differs from package declaration; review the App alias before replacement")
		}
		if created && len(c.Records) > 0 {
			recordsCtx, err := unsmeta.WithInitialCollectionStorage(ctx, id, m.initialStorageTarget)
			if err != nil {
				return nil, err
			}
			for start := 0; start < len(c.Records); {
				end, bytes := start, 0
				for end < len(c.Records) && end-start < 100 && bytes+len(c.Records[end].Data) <= unsv2.MaxBodyBytes/2 {
					bytes += len(c.Records[end].Data)
					end++
				}
				items := []unsv2.Change{}
				for _, r := range c.Records[start:end] {
					items = append(items, unsv2.Change{OpID: fmt.Sprintf("record-%d", len(items)), Action: "record.create", CollectionID: unsv2.Identity{ID: id}, ID: unsv2.Identity{ID: r.ID}, Data: r.Data})
				}
				if _, err := m.uns.Apply(recordsCtx, unsv2.Batch{Mode: "sync", Items: items}); err != nil {
					return nil, err
				}
				start = end
			}
		}
		grants = append(grants, unsv2.Grant{Alias: c.Alias, CollectionID: id, Permissions: c.grantPermissions()})
	}
	return grants, nil
}

func (m *Management) ensureCloudDirectory(ctx context.Context, appID, id string, doc unsmeta.Document) error {
	created, err := m.ensureCloudDefinition(ctx, "directory", id, doc, "")
	if err != nil || !created {
		return err
	}
	return repo.GetUnsConn(ctx).Exec("UPDATE uns_meta SET native_owner_app=? WHERE kind='directory' AND id=?", appID, id).Error
}

// ensureCloudRootDirectory owns the App-level Cloud Collection root. Its name
// follows the App display name, so an App rename updates only that managed
// directory instead of being reported as an unrelated directory conflict.
func (m *Management) ensureCloudRootDirectory(ctx context.Context, appID, id string, doc unsmeta.Document) error {
	row, err := repo.NewUnsMetaRepo(ctx).Get(ctx, id, true, "directory")
	if errors.Is(err, repo.ErrNotFound) {
		return m.ensureCloudDirectory(ctx, appID, id, doc)
	}
	if err != nil {
		return err
	}
	if row.DeletedAt != 0 || row.MountID != nil || row.NativeAppTrashRevision != 0 {
		return invalidRequest("Cloud import conflicts with an existing directory: " + id)
	}
	if row.NativeOwnerApp != "" && row.NativeOwnerApp != appID {
		return invalidRequest("Cloud import conflicts with an existing directory: " + id)
	}
	var old unsmeta.Document
	if unsv2.Decode(row.Data, &old) != nil || old.PurgeJobID != "" {
		return invalidRequest("Cloud import conflicts with an existing directory: " + id)
	}
	if old.ParentID != doc.ParentID || old.SchemaVersion != doc.SchemaVersion {
		return invalidRequest("Cloud import conflicts with an existing directory: " + id)
	}
	changed := old.Name != doc.Name
	if !changed {
		if row.NativeOwnerApp == "" {
			return repo.GetUnsConn(ctx).Exec("UPDATE uns_meta SET native_owner_app=? WHERE kind='directory' AND id=?", appID, id).Error
		}
		return nil
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	if _, err := m.uns.Apply(ctx, unsv2.Batch{Mode: "sync", Items: []unsv2.Change{{OpID: "cloud-root-directory", Action: "meta.replace", Kind: "directory", ID: unsv2.Identity{ID: id}, ExpectedRevision: row.Revision, Data: raw}}}); err != nil {
		return fmt.Errorf("update Cloud Collection root directory: %w", err)
	}
	if row.NativeOwnerApp == "" {
		return repo.GetUnsConn(ctx).Exec("UPDATE uns_meta SET native_owner_app=? WHERE kind='directory' AND id=?", appID, id).Error
	}
	return nil
}

func cloudFailedUndeclaredIndexes(ctx context.Context, id string, old, doc unsmeta.Document, previous *CloudCollection) (unsmeta.Document, error) {
	if len(old.Indexes) == 0 {
		return old, nil
	}
	states, err := unsmeta.QueryIndexStates(ctx, id, old)
	if err != nil {
		return old, err
	}
	failed := map[string]bool{}
	for _, state := range unsmeta.IndexStates(states, old) {
		if state.State == "failed" {
			failed[unsmeta.IndexDefinitionKey(state.Spec)] = true
		}
	}
	ttlPending, err := unsmeta.RecordTTLTaskPending(ctx, id)
	if err != nil {
		return old, err
	}
	declared := func(specs []unsmeta.IndexSpec) map[string]bool {
		out := map[string]bool{}
		for _, spec := range specs {
			out[unsmeta.IndexDefinitionKey(spec)] = true
		}
		return out
	}
	declaresTTL := func(specs []unsmeta.IndexSpec, target unsmeta.IndexSpec) bool {
		key := unsmeta.IndexDefinitionKey(target)
		for _, spec := range specs {
			if spec.ExpireAfterSeconds > 0 && unsmeta.IndexDefinitionKey(spec) == key {
				return true
			}
		}
		return false
	}
	currentDeclared := declared(doc.Indexes)
	var previousSpecs []unsmeta.IndexSpec
	var previousDeclared map[string]bool
	if previous != nil {
		previousSpecs = previous.Indexes
		previousDeclared = declared(previous.Indexes)
	}
	kept := make([]unsmeta.IndexSpec, 0, len(old.Indexes))
	for _, spec := range old.Indexes {
		key := unsmeta.IndexDefinitionKey(spec)
		if spec.ExpireAfterSeconds > 0 {
			if ttlPending {
				// A TTL added by an uncommitted/failed install was never active.
				// Let the current package declaration recreate it (pending again)
				// or leave it removed when reverting to a non-TTL package.
				continue
			}
			if !declaresTTL(doc.Indexes, spec) && !declaresTTL(previousSpecs, spec) {
				// A residual TTL that is neither declared by the committed
				// release nor by the incoming package must not stay destructive.
				continue
			}
		}
		if failed[key] && !currentDeclared[key] && !previousDeclared[key] {
			continue
		}
		kept = append(kept, spec)
	}
	if len(kept) == len(old.Indexes) {
		return old, nil
	}
	old.Indexes = kept
	return old, nil
}

func (m *Management) ensureCloudDefinition(ctx context.Context, kind, id string, doc unsmeta.Document, owner string) (bool, error) {
	raw, err := json.Marshal(doc)
	if err != nil {
		return false, err
	}
	row, err := repo.NewUnsMetaRepo(ctx).Get(ctx, id, true, kind)
	if err == nil {
		var old unsmeta.Document
		if row.DeletedAt != 0 || row.MountID != nil || row.NativeAppTrashRevision != 0 || unsv2.Decode(row.Data, &old) != nil || old.PurgeJobID != "" {
			return false, invalidRequest("Cloud import conflicts with an existing " + kind + ": " + id)
		}
		// Storage omits empty optional arrays (for example indexes: []). Compare
		// the canonical wire definitions, keeping every actual field unchanged.
		stored, err := json.Marshal(old)
		if err != nil {
			return false, err
		}
		if kind == "collection" && cloudCollectionDocumentEquivalent(old, doc) {
			return false, nil
		}
		if !bytes.Equal(stored, raw) {
			if kind == "collection" && owner != "" {
				installed, e := installedPackageDefinition(ctx, owner)
				if e != nil {
					return false, e
				}
				var previous *CloudCollection
				if installed != nil && installed.CloudCollections != nil {
					for i := range installed.CloudCollections.Collections {
						c := &installed.CloudCollections.Collections[i]
						if cloudResourceID(owner, "collection", c.CollectionID) == id && c.OwnedBySourceApp && c.OwnerAppID == installed.CloudCollections.Source.AppID && !c.Retired {
							previous = c
							break
						}
					}
				}
				oldForDecision, e := cloudFailedUndeclaredIndexes(ctx, id, old, doc, previous)
				if e != nil {
					return false, e
				}
				decision, merged := cloudOwnedUpgradeDecision(row, oldForDecision, doc, previous, owner)
				if decision == 1 && merged != nil {
					updated, marshalErr := json.Marshal(merged)
					if marshalErr != nil {
						return false, marshalErr
					}
					if bytes.Equal(stored, updated) {
						return false, nil
					}
					_, e = m.uns.Apply(ctx, unsv2.Batch{Mode: "sync", Items: []unsv2.Change{{OpID: "collection", Action: "meta.replace", Kind: "collection", ID: unsv2.Identity{ID: id}, ExpectedRevision: row.Revision, Data: updated}}})
					if e != nil {
						return false, fmt.Errorf("upgrade Cloud Collection %s: %w", id, e)
					}
					return false, nil
				}
				if reuse, e := reusableInstalledOwnedCollection(ctx, owner, row, old, doc); e != nil {
					return false, e
				} else if reuse {
					return false, nil
				}
			}
			return false, invalidRequest("Cloud import conflicts with an existing " + kind + ": " + id)
		}
		return false, nil
	}
	if !errors.Is(err, repo.ErrNotFound) {
		return false, err
	}
	_, err = m.uns.Apply(ctx, unsv2.Batch{Mode: "sync", Items: []unsv2.Change{{OpID: "resource", Action: "meta.create", Kind: kind, ID: unsv2.Identity{ID: id}, Data: raw}}})
	if err != nil {
		return false, fmt.Errorf("create Cloud %s %s: %w", kind, id, err)
	}
	return true, nil
}
