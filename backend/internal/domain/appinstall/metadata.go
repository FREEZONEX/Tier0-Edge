package appinstall

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"

	"backend/internal/contextx"
	"backend/internal/domain/unsmeta"
	"backend/internal/domain/unsv2"
	"backend/internal/permission"
	"backend/internal/repo"
	"github.com/google/uuid"
)

// Namespace and key identify shared local definitions independently of App IDs.
// This deliberately excludes legacy Project, Flow, Role and business records.
type BundleMetadata struct {
	SchemaVersion int                `json:"schemaVersion"`
	Namespace     string             `json:"namespace"`
	Collections   []BundleCollection `json:"collections"`
	Sources       []BundleSource     `json:"sources,omitempty"`
	Streams       []BundleStream     `json:"streams,omitempty"`
}
type BundleCollection struct {
	OwnedByApp  bool                 `json:"ownedByApp,omitempty"`
	Key         string               `json:"key"`
	Alias       string               `json:"alias"`
	Permissions []string             `json:"permissions"`
	Definition  CollectionDefinition `json:"definition"`
}
type CollectionDefinition struct {
	Name         string          `json:"name"`
	Description  string          `json:"description,omitempty"`
	RecordSchema *unsmeta.Schema `json:"recordSchema"`
	SampleSchema *unsmeta.Schema `json:"sampleSchema,omitempty"`
}

func (d CollectionDefinition) document() unsmeta.Document {
	return unsmeta.Document{SchemaVersion: 1, Name: d.Name, Description: d.Description, RecordSchema: d.RecordSchema, SampleSchema: d.SampleSchema}
}

type MetadataPlanChange struct {
	Kind   string `json:"kind"`
	Path   string `json:"path"`
	Before string `json:"before"`
	After  string `json:"after"`
}

type MetadataPlanItem struct {
	Kind          string               `json:"kind"`
	Key           string               `json:"key"`
	ResourceID    string               `json:"resourceId,omitempty"`
	Alias         string               `json:"alias"`
	CollectionID  string               `json:"collectionId"`
	Name          string               `json:"name"`
	Action        string               `json:"action"`
	Permissions   []string             `json:"permissions"`
	Changes       []string             `json:"changes,omitempty"`
	ChangeDetails []MetadataPlanChange `json:"changeDetails,omitempty"`
}

func parseBundleMetadata(raw []byte) (*BundleMetadata, error) {
	var m BundleMetadata
	if err := unsv2.Decode(raw, &m); err != nil {
		return nil, fmt.Errorf("metadata.json: %w", err)
	}
	count := len(m.Collections) + len(m.Sources) + len(m.Streams)
	if m.SchemaVersion != 1 || !unsmeta.ValidID(m.Namespace) || count == 0 || count > 100 {
		return nil, errors.New("metadata.json requires schemaVersion=1, a valid namespace and 1 to 100 resources")
	}
	keys, aliases := map[string]bool{}, map[string]bool{}
	for i := range m.Collections {
		c := &m.Collections[i]
		if !unsmeta.ValidID(c.Key) || !unsmeta.ValidID(c.Alias) || keys[c.Key] || aliases[c.Alias] || len(c.Permissions) == 0 {
			return nil, errors.New("metadata.json: invalid or duplicate collection key/alias, or missing permissions")
		}
		keys[c.Key], aliases[c.Alias] = true, true
		permissions := map[string]bool{}
		for _, p := range c.Permissions {
			switch p {
			case "record:read", "record:write", "record:delete", "sample:read", "sample:write":
			default:
				return nil, fmt.Errorf("metadata.json: unsupported permission %q", p)
			}
			if permissions[p] {
				return nil, errors.New("metadata.json: duplicate permission")
			}
			permissions[p] = true
			if len(p) >= 7 && p[:7] == "sample:" && c.Definition.SampleSchema == nil {
				return nil, errors.New("metadata.json: sample permission requires sampleSchema")
			}
		}
		sort.Strings(c.Permissions)
		c.Definition.RecordSchema = unsmeta.NormalizeSchema(c.Definition.RecordSchema)
		c.Definition.SampleSchema = unsmeta.NormalizeSchema(c.Definition.SampleSchema)
		if err := c.Definition.document().Validate("collection"); err != nil {
			return nil, fmt.Errorf("metadata.json collection %s: %w", c.Key, err)
		}
	}
	if err := validateBundleResources(&m); err != nil {
		return nil, err
	}
	return &m, nil
}

func (m *Management) planMetadata(ctx context.Context, appID string, metadata *BundleMetadata) ([]MetadataPlanItem, []unsv2.Change, []unsv2.Grant, error) {
	if metadata == nil {
		return nil, nil, nil, nil
	}
	actor, ok := contextx.SubjectFrom(ctx)
	if !ok || !contextx.HasResource(actor, "uns.read") || !contextx.HasResource(actor, "uns.write") {
		return nil, nil, nil, forbiddenRequest("metadata import requires uns.read and uns.write")
	}
	plan := make([]MetadataPlanItem, 0, len(metadata.Collections))
	changes := []unsv2.Change{}
	grants := []unsv2.Grant{}
	for _, c := range metadata.Collections {
		id := uuid.NewSHA1(uuid.NameSpaceOID, []byte("native-app-metadata/"+metadata.Namespace+"/"+c.Key)).String()
		if c.OwnedByApp {
			id = uuid.NewSHA1(uuid.NameSpaceOID, []byte("native-app-owned/"+appID+"/"+metadata.Namespace+"/"+c.Key)).String()
		}
		action := "reuse"
		doc := c.Definition.document()
		row, err := repo.NewUnsMetaRepo(ctx).Get(ctx, id, true, "collection")
		if errors.Is(err, repo.ErrNotFound) {
			action = "create"
			raw, _ := json.Marshal(doc)
			changes = append(changes, unsv2.Change{OpID: fmt.Sprintf("collection-%d", len(plan)), Action: "meta.create", Kind: "collection", ID: unsv2.Identity{ID: id}, Data: raw})
		} else if err != nil {
			return nil, nil, nil, err
		} else {
			var existing unsmeta.Document
			decodeErr := unsv2.Decode(row.Data, &existing)
			same := decodeErr == nil && cloudCollectionDocumentEquivalent(existing, doc)
			reuse := same
			if !same && c.OwnedByApp && decodeErr == nil {
				reuse, err = reusableInstalledOwnedCollection(ctx, appID, row, existing, doc)
				if err != nil {
					return nil, nil, nil, err
				}
			}
			if row.DeletedAt != 0 || row.MountID != nil || row.NativeAppTrashRevision != 0 || existing.PurgeJobID != "" || decodeErr != nil || !reuse {
				return nil, nil, nil, invalidRequest(fmt.Sprintf("metadata conflict for %s (%s): existing definition differs, is archived or mounted; no data was overwritten", c.Alias, id))
			}
		}
		plan = append(plan, MetadataPlanItem{Kind: "collection", Key: c.Key, ResourceID: id, Alias: c.Alias, CollectionID: id, Name: doc.Name, Action: action, Permissions: c.Permissions})
		grants = append(grants, unsv2.Grant{Alias: c.Alias, CollectionID: id, Permissions: c.Permissions})
	}
	return plan, changes, grants, nil
}

// Metadata and the App grant definition commit as one UNS transaction. Runtime
// installation may subsequently fail; definitions and business data are retained
// so an explicit retry can reuse them without overwriting a shared Collection.
func (m *Management) provisionDefinitionTx(ctx context.Context, request InstallRequest, bundle Bundle) error {
	installed, err := installedPackageDefinition(ctx, request.AppID)
	if err != nil {
		return err
	}
	if bundle.CloudCollections != nil && installed != nil {
		if err := validateCloudGrantEvolution(installed, request.AppID, bundle.CloudCollections); err != nil {
			return err
		}
		if request.packageDigest != "" && request.CollectionPlanDigest == "" {
			plan, err := m.previewCloudCollections(ctx, request.AppID, bundle.CloudCollections)
			if err != nil {
				return err
			}
			for _, item := range plan {
				// Legacy clients do not submit collectionPlanDigest. Reuse and
				// add-only plans are safe because they cannot overwrite an existing
				// definition or grant; any update/retain/removal still requires the
				// previewed digest from a current client.
				if item.Action != "reuse" && item.Action != "create" {
					return invalidRequest("Collection plan changed; refresh the page, preview the package again and confirm the updated plan")
				}
			}
		}
	}
	if request.CollectionPlanDigest != "" && bundle.CloudCollections != nil {
		actual, err := cloudCollectionPlanDigest(ctx, request.AppID, request.packageDigest, bundle.CloudCollections)
		if err != nil {
			return err
		}
		if actual != request.CollectionPlanDigest {
			return invalidRequest("Collection plan changed after preview; preview the package again")
		}
	}
	// Capture durable Collection row history before this import can create
	// new Collections. A Collection created by this transaction is a new
	// grant, not a previously revoked grant.
	var lineage map[string]bool
	var ttlArmedBefore map[string]bool
	if bundle.CloudCollections != nil {
		lineage, err = cloudCollectionLineage(ctx, request.AppID, bundle.CloudCollections)
		if err != nil {
			return err
		}
		ttlArmedBefore = map[string]bool{}
		for _, c := range bundle.CloudCollections.Collections {
			if c.Retired {
				continue
			}
			id := cloudResourceID(request.AppID, "collection", c.CollectionID)
			armed, e := unsmeta.RecordTTLTaskArmed(ctx, id)
			if e != nil {
				return e
			}
			ttlArmedBefore[id] = armed
		}
	}
	_, grants, err := m.importMetadata(ctx, request.AppID, bundle.Metadata)
	if err != nil {
		return err
	}
	if bundle.CloudCollections != nil {
		grants, err = m.importCloudCollections(ctx, request.AppID, bundle.CloudCollections)
		if err != nil {
			return err
		}
		for _, c := range bundle.CloudCollections.Collections {
			if c.Retired {
				continue
			}
			id := cloudResourceID(request.AppID, "collection", c.CollectionID)
			doc, e := unsmeta.ReadCollectionDefinition(ctx, id)
			if e != nil {
				return e
			}
			if e := unsmeta.RescheduleCollectionQueryIndexes(ctx, id, doc, true); e != nil {
				return e
			}
			if !ttlArmedBefore[id] {
				if e := unsmeta.SetRecordTTLPending(ctx, id, true); e != nil {
					return e
				}
			}
		}
	}
	if (bundle.Metadata != nil || bundle.CloudCollections != nil) && len(request.Collections) != 0 {
		return invalidRequest("metadata.json defines the App grants; do not also supply collections")
	}
	if bundle.Metadata == nil && bundle.CloudCollections == nil {
		grants = request.Collections
	}
	row, err := repo.NewUnsMetaRepo(ctx).Get(ctx, request.AppID, true, "app")
	if request.MCP != nil && (err == nil && request.MCP.ReplaceAppID == "" || errors.Is(err, repo.ErrNotFound) && request.MCP.ReplaceAppID != "") {
		return repo.ErrConflict
	}
	if run := mcpRunFrom(ctx); run != nil && run.fileID != "" && err == nil && row.Revision != run.definitionRevision {
		return repo.ErrConflict
	}
	var data unsv2.AppData
	action := "meta.create"
	var revision int64
	if errors.Is(err, repo.ErrNotFound) {
		data = unsv2.AppData{Header: unsv2.Header{SchemaVersion: 1, Name: bundle.Name, Description: bundle.Description}, Entry: &unsv2.AppEntry{BasePath: "/apps/" + request.AppID, Path: "/"}, Roles: []unsv2.Role{}, Members: []unsv2.Member{}, Collections: []unsv2.Grant{}, Status: "active"}
		data.Navigation.TopicIDs = []string{}
		data.PlatformPermissions = installedPlatformPermissions(ctx)
	} else if err != nil {
		return err
	} else {
		if row.MountID != nil || row.DeletedAt != 0 {
			return forbiddenRequest("archived or mounted App cannot be installed")
		}
		if err := json.Unmarshal(row.Data, &data); err != nil {
			return err
		}
		if !unsv2.IsNativeAppEntry(row.ID, data) {
			return invalidRequest("Choose a native App as the installation target")
		}
		if bundle.Metadata == nil && len(bundle.Roles) == 0 && len(grants) == 0 {
			return nil
		}
		action, revision = "meta.replace", row.Revision
	}
	bound, err := importRolePlan(ctx, bundle.Roles, request)
	if err != nil {
		return err
	}
	for _, r := range bound {
		found := false
		for i := range data.Roles {
			if data.Roles[i].ID == r.ID {
				if request.MCP == nil {
					data.Roles[i] = r
				}
				found = true
				break
			}
		}
		if !found {
			data.Roles = append(data.Roles, r)
		}
	}
	if action == "meta.create" {
		if grants != nil {
			data.Collections = grants
		}
		grants = nil // Preserve duplicate validation in the UNS domain for manual grants.
	}
	for _, grant := range grants {
		// An unchanged release declaration does not authorize restoring a grant
		// or permission an administrator removed after the original install.
		if installed != nil && packageIdentity(*installed) == packageIdentity(bundle) {
			if previous, exists := packageCollectionGrant(*installed, request.AppID, grant.Alias); exists && equalCollectionGrant(previous, grant) {
				for _, current := range data.Collections {
					if strings.EqualFold(current.Alias, grant.Alias) && current.CollectionID != grant.CollectionID {
						return invalidRequest("existing App grant conflicts with metadata alias: " + grant.Alias)
					}
				}
				continue
			}
		}
		if bundle.CloudCollections != nil {
			known := false
			if installed != nil && installed.CloudCollections != nil {
				for _, prior := range installed.CloudCollections.Collections {
					if cloudResourceID(request.AppID, "collection", prior.CollectionID) != grant.CollectionID {
						continue
					}
					known = true
					if !strings.EqualFold(prior.Alias, grant.Alias) {
						return invalidRequest("existing App grant conflicts with Collection alias: " + grant.Alias)
					}
					break
				}
			}
			// The UNS persistence layer is authoritative for install history.
			// A deterministic Collection row survives a failed common manifest
			// commit, so a previously granted (then revoked) Collection can
			// never be resurrected by a newer package declaration.
			if lineage[grant.CollectionID] {
				known = true
			}
			if !known {
				for _, current := range data.Collections {
					if current.CollectionID == grant.CollectionID || strings.EqualFold(current.Alias, grant.Alias) {
						return invalidRequest("new Collection conflicts with an existing App grant: " + grant.Alias)
					}
				}
			} else {
				found := false
				for _, current := range data.Collections {
					if !strings.EqualFold(current.Alias, grant.Alias) {
						continue
					}
					found = true
					permissions := append([]string(nil), current.Permissions...)
					sort.Strings(permissions)
					if current.CollectionID != grant.CollectionID || !reflect.DeepEqual(permissions, grant.Permissions) {
						return invalidRequest("existing App grant conflicts with metadata alias: " + grant.Alias + "; review the App grants before replacement")
					}
				}
				if !found {
					// A previously declared or provisioned Collection without a
					// current grant was revoked by an administrator. Keep it
					// revoked instead of re-adding the package grant.
					for _, current := range data.Collections {
						if current.CollectionID == grant.CollectionID {
							return invalidRequest("existing App grant conflicts with Collection alias: " + grant.Alias)
						}
					}
					continue
				}
			}
		}
		found := false
		for _, old := range data.Collections {
			if !strings.EqualFold(old.Alias, grant.Alias) {
				continue
			}
			found = true
			permissions := append([]string(nil), old.Permissions...)
			sort.Strings(permissions)
			if old.CollectionID != grant.CollectionID || !reflect.DeepEqual(permissions, grant.Permissions) {
				return invalidRequest("existing App grant conflicts with metadata alias: " + grant.Alias + "; review the App grants before replacement")
			}
		}
		if !found {
			data.Collections = append(data.Collections, grant)
		}
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	changes := []unsv2.Change{{OpID: "app", Action: action, Kind: "app", ID: unsv2.Identity{ID: request.AppID}, ExpectedRevision: revision, Data: raw}}
	_, err = m.uns.Apply(ctx, unsv2.Batch{Mode: "sync", Items: changes})
	if err != nil {
		return fmt.Errorf("save App definition: %w", err)
	}
	return nil
}

// An App written against the shared SDK expects the platform capabilities a
// Cloud App always has: member names, notifications and files. A first install
// grants those the installer holds; later installs keep whatever an
// administrator left, like any other grant.
func installedPlatformPermissions(ctx context.Context) []string {
	subject, ok := contextx.SubjectFrom(ctx)
	if !ok || subject.MCPRestricted {
		return nil
	}
	var granted []string
	for _, key := range unsv2.CloudAppPlatformPermissions() {
		if permission.AllowsResource(subject, key) {
			granted = append(granted, key)
		}
	}
	return granted
}

// Only a previously published install manifest is provenance for reusing runtime
// evolution. Names, deterministic IDs and current data grants do not prove it.
func installedPackageDefinition(ctx context.Context, appID string) (*Bundle, error) {
	installation, err := repo.NewAppInstallationRepo(ctx).Get(ctx, appID)
	if errors.Is(err, repo.ErrNotFound) || err == nil && (installation.ReleaseID == "" || installation.Stage == "uninstalled" || len(installation.Manifest) == 0) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var bundle Bundle
	decoder := json.NewDecoder(bytes.NewReader(installation.Manifest))
	decoder.UseNumber()
	if err := decoder.Decode(&bundle); err != nil {
		return nil, err
	}
	return &bundle, nil
}

func equalCollectionGrant(a, b unsv2.Grant) bool {
	left, right := append([]string(nil), a.Permissions...), append([]string(nil), b.Permissions...)
	sort.Strings(left)
	sort.Strings(right)
	return strings.EqualFold(a.Alias, b.Alias) && a.CollectionID == b.CollectionID && reflect.DeepEqual(left, right)
}

func packageCollectionGrant(bundle Bundle, appID, alias string) (unsv2.Grant, bool) {
	if bundle.CloudCollections != nil {
		for _, c := range bundle.CloudCollections.Collections {
			if !strings.EqualFold(c.Alias, alias) {
				continue
			}
			return unsv2.Grant{Alias: c.Alias, CollectionID: cloudResourceID(appID, "collection", c.CollectionID), Permissions: c.grantPermissions()}, true
		}
	}
	if bundle.Metadata != nil {
		for _, c := range bundle.Metadata.Collections {
			if !strings.EqualFold(c.Alias, alias) {
				continue
			}
			key := "native-app-metadata/" + bundle.Metadata.Namespace + "/" + c.Key
			if c.OwnedByApp {
				key = "native-app-owned/" + appID + "/" + bundle.Metadata.Namespace + "/" + c.Key
			}
			return unsv2.Grant{Alias: c.Alias, CollectionID: uuid.NewSHA1(uuid.NameSpaceOID, []byte(key)).String(), Permissions: c.Permissions}, true
		}
	}
	return unsv2.Grant{}, false
}

func reusableInstalledOwnedCollection(ctx context.Context, appID string, row repo.UnsMeta, current, declaration unsmeta.Document) (bool, error) {
	if row.NativeOwnerApp != appID || row.MountID != nil || row.DeletedAt != 0 || row.NativeAppTrashRevision != 0 || current.PurgeJobID != "" {
		return false, nil
	}
	installed, err := installedPackageDefinition(ctx, appID)
	if err != nil || installed == nil {
		return false, err
	}
	var original *unsmeta.Document
	if installed.CloudCollections != nil {
		for _, c := range installed.CloudCollections.Collections {
			if !c.OwnedBySourceApp || c.OwnerAppID != installed.CloudCollections.Source.AppID || row.ID != cloudResourceID(appID, "collection", c.CollectionID) {
				continue
			}
			parent := cloudResourceID(appID, "root-directory", "")
			if len(c.DirectoryPath) > 0 {
				parent = cloudResourceID(appID, "directory", strings.Join(c.DirectoryPath, "/"))
			}
			doc := unsmeta.Document{SchemaVersion: 1, Name: c.Name, Description: c.Description, ParentID: parent, RecordSchema: c.RecordSchema, SampleSchema: c.SampleSchema, Indexes: c.Indexes}
			original = &doc
		}
	}
	if installed.Metadata != nil {
		for _, c := range installed.Metadata.Collections {
			id := uuid.NewSHA1(uuid.NameSpaceOID, []byte("native-app-owned/"+appID+"/"+installed.Metadata.Namespace+"/"+c.Key)).String()
			if c.OwnedByApp && row.ID == id {
				doc := c.Definition.document()
				original = &doc
			}
		}
	}
	if original == nil {
		return false, nil
	}
	if !cloudCollectionDocumentEquivalent(*original, declaration) || !unsmeta.SchemaWidens(declaration.RecordSchema, current.RecordSchema) {
		return false, nil
	}
	for _, required := range declaration.Indexes {
		found := false
		for _, actual := range current.Indexes {
			if unsmeta.IndexDefinitionKey(actual) == unsmeta.IndexDefinitionKey(required) && actual.ExpireAfterSeconds >= required.ExpireAfterSeconds && (actual.ExpireAfterSeconds == 0) == (required.ExpireAfterSeconds == 0) {
				found = true
				break
			}
		}
		if !found {
			return false, nil
		}
	}
	// Runtime evolution may change only Record schema/indexes and their retired
	// history. Namespace, names, Sample configuration and other metadata stay exact.
	current.RecordSchema, current.Indexes, current.Retired = declaration.RecordSchema, declaration.Indexes, declaration.Retired
	return cloudCollectionDocumentEquivalent(current, declaration), nil
}
