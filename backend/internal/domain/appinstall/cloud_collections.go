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
	"sort"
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
	collections := func(manifest *CloudCollections) []CloudCollection {
		if manifest == nil {
			return nil
		}
		items := append([]CloudCollection(nil), manifest.Collections...)
		for i := range items {
			items[i].Permissions = items[i].grantPermissions()
			items[i].Records = nil
			items[i].File = ""
			items[i].BindingMode = ""
			items[i].SnapshotSHA256 = ""
			items[i].RecordCount = 0
			items[i].ExportedCount = 0
			items[i].Truncated = false
			items[i].TruncatedReason = ""
		}
		sort.Slice(items, func(i, j int) bool { return items[i].CollectionID < items[j].CollectionID })
		return items
	}
	before, _ := json.Marshal(collections(old))
	after, _ := json.Marshal(collections(next))
	if !bytes.Equal(before, after) || old != nil && next != nil && (old.FormatVersion != next.FormatVersion || old.Source != next.Source) {
		return invalidRequest("replacement changes Collection initialization; keep the existing App data or import as a separate App")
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

func (m *Management) previewCloudCollections(ctx context.Context, appID string, manifest *CloudCollections) ([]MetadataPlanItem, error) {
	if manifest == nil {
		return nil, nil
	}
	actor, ok := contextx.SubjectFrom(ctx)
	if !ok || !contextx.HasResource(actor, "uns.read") || !contextx.HasResource(actor, "uns.write") {
		return nil, forbiddenRequest("Collection import requires uns.read and uns.write")
	}
	plan := []MetadataPlanItem{}
	for _, c := range manifest.Collections {
		id := cloudResourceID(appID, "collection", c.CollectionID)
		action := "create"
		row, err := repo.NewUnsMetaRepo(ctx).Get(ctx, id, true, "collection")
		if err == nil {
			var current unsmeta.Document
			if row.DeletedAt != 0 || row.MountID != nil || row.NativeAppTrashRevision != 0 || unsv2.Decode(row.Data, &current) != nil || current.PurgeJobID != "" {
				return nil, invalidRequest("Cloud import target is archived or mounted")
			}
			if c.OwnedBySourceApp && row.NativeOwnerApp != appID {
				return nil, invalidRequest("Existing Collection ownership differs from package declaration")
			}
			parent := cloudResourceID(appID, "root-directory", "")
			if len(c.DirectoryPath) > 0 {
				parent = cloudResourceID(appID, "directory", strings.Join(c.DirectoryPath, "/"))
			}
			declaration := unsmeta.Document{SchemaVersion: 1, Name: c.Name, Description: c.Description, ParentID: parent, RecordSchema: c.RecordSchema, SampleSchema: c.SampleSchema, Indexes: c.Indexes}
			before, _ := json.Marshal(current)
			after, _ := json.Marshal(declaration)
			if !bytes.Equal(before, after) {
				reuse := false
				if c.OwnedBySourceApp {
					reuse, err = reusableInstalledOwnedCollection(ctx, appID, row, current, declaration)
					if err != nil {
						return nil, err
					}
				}
				if !reuse {
					return nil, invalidRequest("Cloud import conflicts with an existing collection: " + id)
				}
			}
			action = "reuse"
		} else if !errors.Is(err, repo.ErrNotFound) {
			return nil, err
		}
		plan = append(plan, MetadataPlanItem{Kind: "collection", Key: c.CollectionID, ResourceID: id, CollectionID: id, Name: c.Name, Alias: c.Alias, Action: action, Permissions: c.grantPermissions()})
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
	if len(manifest.Collections) > 0 {
		if err := m.ensureCloudDirectory(ctx, appID, root, unsmeta.Document{SchemaVersion: 1, Name: string(name) + suffix}); err != nil {
			return nil, err
		}
	}
	for _, c := range manifest.Collections {
		parent := root
		for i, name := range c.DirectoryPath {
			id := cloudResourceID(appID, "directory", strings.Join(c.DirectoryPath[:i+1], "/"))
			doc := unsmeta.Document{SchemaVersion: 1, Name: name, ParentID: parent}
			if err := m.ensureCloudDirectory(ctx, appID, id, doc); err != nil {
				return nil, err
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
			return nil, err
		}
		if c.OwnedBySourceApp {
			if err := bindOwnedCollection(ctx, appID, id, created); err != nil {
				return nil, err
			}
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
		if !bytes.Equal(stored, raw) {
			if kind == "collection" && owner != "" {
				reuse, err := reusableInstalledOwnedCollection(ctx, owner, row, old, doc)
				if err != nil {
					return false, err
				}
				if reuse {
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
	return err == nil, err
}
