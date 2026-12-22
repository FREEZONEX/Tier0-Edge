package appinstall

// 验证 Cloud 快照预检、事务初始化、重导入保留数据和 App grant 隔离。
import (
	"archive/zip"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/audit"
	"backend/internal/domain/unsmeta"
	"backend/internal/domain/unsv2"
	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func cloudTestBundle(t *testing.T, partial bool) Bundle {
	t.Helper()
	files := map[string]string{
		"meta.json":                        `{"name":"Cloud App","appId":"cloud-app"}`,
		"artifact.toml":                    "[[services]]\n[services.production.run]\nargs=['node','server.mjs']\n[services.production.build]\nargs=['sh','-c','npm ci && npm run build && npm prune --omit=dev']\n[static]\nurl_prefixes=['/assets/']\n",
		"package.json":                     `{"name":"cloud-app","scripts":{"build":"node build.mjs"}}`,
		"server.mjs":                       "console.log('test fixture');",
		"public/app-icon.png":              "public asset fixture",
		"tier0-collections/manifest.json":  `{"formatVersion":1,"source":{"workspaceId":"cloud-workspace","appId":"cloud-app"},"collections":[{"collectionId":"cloud-records","file":"records.ndjson","ownerAppId":"cloud-app","ownedBySourceApp":true,"alias":"readings","name":"Readings","directoryPath":["Factory"],"recordSchema":{"type":"object","properties":{"value":{"type":"number"}},"required":["value"],"additionalProperties":false},"indexes":[{"path":"value","unique":true}],"recordCount":1,"exportedCount":1,"truncated":false}]}`,
		"tier0-collections/records.ndjson": "{\"id\":\"original-id\",\"data\":{\"value\":7}}\n",
	}
	if partial {
		manifest := files["tier0-collections/manifest.json"]
		manifest = strings.ReplaceAll(manifest, `"recordCount":1`, `"recordCount":2`)
		files["tier0-collections/manifest.json"] = strings.ReplaceAll(manifest, `"truncated":false`, `"truncated":true,"truncatedReason":"maxRecords"`)
	}
	b, err := InspectBundle(writeCloudTestZip(t, files))
	require.NoError(t, err)
	return b
}

func writeCloudTestZip(t *testing.T, files map[string]string) string {
	t.Helper()
	name := filepath.Join(t.TempDir(), "app.zip")
	file, err := os.Create(name)
	require.NoError(t, err)
	w := zip.NewWriter(file)
	for path, content := range files {
		f, err := w.Create(path)
		require.NoError(t, err)
		_, err = f.Write([]byte(content))
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())
	require.NoError(t, file.Close())
	return name
}

func TestCloudBundleSnapshotValidation(t *testing.T) {
	b := cloudTestBundle(t, false)
	require.Equal(t, "build", b.Runtime.BuildScript)
	require.True(t, b.Runtime.PruneProduction)
	require.Equal(t, []string{"/assets/"}, b.Runtime.StaticPrefixes)
	require.Equal(t, []string{"/app-icon.png"}, b.Runtime.PublicFiles)
	release := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(release, "public"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(release, "public", "app-icon.png"), []byte("public asset fixture"), 0600))
	legacy := b
	legacy.Runtime.PublicFiles = nil
	files, err := resolvePublicFiles(release, legacy)
	require.NoError(t, err)
	require.Equal(t, []string{"/app-icon.png"}, files)
	require.True(t, cloudTestBundle(t, true).CloudCollections.Collections[0].Truncated)
	stored, err := json.Marshal(b.CloudCollections)
	require.NoError(t, err)
	var restored CloudCollections
	require.NoError(t, json.Unmarshal(stored, &restored))
	require.NoError(t, validateCloudSnapshotReplacement(&restored, b.CloudCollections))
	// A Cloud package may add or remove declarations; the snapshot-level check
	// fences source identity and format version.
	restored.Collections = append(restored.Collections, restored.Collections[0])
	restored.Collections[0].SnapshotSHA256 = "different-input"
	restored.Collections[0].RecordCount = 3
	restored.Collections[0].ExportedCount = 2
	restored.Collections[0].Truncated = true
	restored.Collections[0].File = "updated.ndjson"
	require.NoError(t, validateCloudSnapshotReplacement(&restored, b.CloudCollections))
	require.Error(t, validateCloudSnapshotReplacement(nil, b.CloudCollections))
	require.Error(t, validateCloudSnapshotReplacement(b.CloudCollections, nil))
	changed := *b.CloudCollections
	changed.Source.AppID = "another-app"
	require.Error(t, validateCloudSnapshotReplacement(b.CloudCollections, &changed))
	changed = *b.CloudCollections
	changed.FormatVersion = 2
	require.Error(t, validateCloudSnapshotReplacement(b.CloudCollections, &changed))
	for name, mutate := range map[string]func(*CloudCollections){
		"format version":   func(m *CloudCollections) { m.FormatVersion++ },
		"source App":       func(m *CloudCollections) { m.Source.AppID = "another-app" },
		"source workspace": func(m *CloudCollections) { m.Source.WorkspaceID = "another-workspace" },
	} {
		t.Run(name, func(t *testing.T) {
			var changed CloudCollections
			require.NoError(t, json.Unmarshal(stored, &changed))
			mutate(&changed)
			require.Error(t, validateCloudSnapshotReplacement(b.CloudCollections, &changed))
		})
	}
	c := b.CloudCollections.Collections[0]
	require.Len(t, c.Records, 1)
	for _, input := range []string{"", "{\"id\":\"same\",\"data\":{\"value\":\"wrong\"}}", "{\"id\":\"same\",\"data\":{\"value\":1}}\n{\"id\":\"same\",\"data\":{\"value\":2}}"} {
		copy := c
		copy.Records = nil
		require.Error(t, readCloudRecords(strings.NewReader(input), &copy))
	}
}

// Stable identity, alias, ownership and permission evolution is fenced by the
// grant-evolution gate and the per-Collection upgrade decision, no longer by
// the snapshot-level replacement check.
func TestCloudCollectionUpgradeGrantEvolutionFenced(t *testing.T) {
	var stored CloudCollections
	require.NoError(t, json.Unmarshal([]byte(`{"formatVersion":1,"source":{"workspaceId":"w","appId":"cloud-app"},"collections":[{"collectionId":"c1","alias":"a1","name":"N","ownerAppId":"cloud-app","ownedBySourceApp":true,"recordSchema":{"type":"object"},"recordCount":0,"exportedCount":0,"truncated":false}]}`), &stored))
	clone := func() CloudCollections {
		copy := stored
		copy.Collections = append([]CloudCollection(nil), stored.Collections...)
		return copy
	}
	next := clone()
	next.Collections[0].Permissions = []string{"record:read"}
	require.Error(t, validateCloudGrantEvolution(&Bundle{CloudCollections: &stored}, "app-1", &next), "a permission change must be rejected by the evolution gate")
	renamed := clone()
	renamed.Collections[0].Alias = "renamed"
	require.Error(t, validateCloudGrantEvolution(&Bundle{CloudCollections: &stored}, "app-1", &renamed), "an alias change must be rejected by the evolution gate")
	added := clone()
	added.Collections = append(added.Collections, CloudCollection{CollectionID: "c2", Alias: "a2", Name: "New", OwnedBySourceApp: true, OwnerAppID: "cloud-app", RecordSchema: &unsmeta.Schema{Type: "object"}})
	require.NoError(t, validateCloudGrantEvolution(&Bundle{CloudCollections: &stored}, "app-1", &added), "adding an owned declaration is a new grant, not an evolution conflict")
	shared := clone()
	shared.Collections = append(shared.Collections, CloudCollection{CollectionID: "c3", Alias: "a3", Name: "Shared", OwnedBySourceApp: false, RecordSchema: &unsmeta.Schema{Type: "object"}})
	require.Error(t, validateCloudGrantEvolution(&Bundle{CloudCollections: &stored}, "app-1", &shared), "adding a shared declaration during upgrade requires explicit grant review")
}

func TestCloudDefinitionsOnlyPreservePermissions(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	actor := contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{"uns.read": {}, "uns.write": {}, "uns.delete": {}, "uns.app.manage": {}}}
	ctx := contextx.WithSubject(context.Background(), actor)
	m := &Management{uns: unsv2.New(unsmeta.New(), nil)}
	appID := uuid.NewString()
	files := map[string]string{
		"meta.json":    `{"name":"Cloud App","appId":"cloud-app"}`,
		"package.json": `{"name":"cloud-app","scripts":{"start":"node server.mjs"}}`,
		"tier0-collections/manifest.json": `{"formatVersion":1,"source":{"workspaceId":"cloud-workspace","appId":"cloud-app"},"collections":[
			{"collectionId":"own","file":"","ownerAppId":"cloud-app","ownedBySourceApp":true,"alias":"readonly","name":"Read only","permissions":["record:read"],"recordSchema":{"type":"object"},"recordCount":0,"exportedCount":0,"truncated":false},
			{"collectionId":"shared","file":"","ownerAppId":"other","ownedBySourceApp":false,"alias":"","name":"Shared","permissions":["record:write","record:read"],"bindingMode":"hardcoded_id","recordSchema":{"type":"object","properties":{"value":{"type":"number"}}},"indexes":[{"path":"value"}],"recordCount":0,"exportedCount":0,"truncated":false}
		]}`,
	}
	bundle, err := InspectBundle(writeCloudTestZip(t, files))
	require.NoError(t, err)
	plan, err := m.previewCloudCollections(ctx, appID, bundle.CloudCollections)
	require.NoError(t, err)
	require.Len(t, plan, 2)
	require.Equal(t, []string{"record:read"}, plan[0].Permissions)
	require.Equal(t, "shared", plan[1].Alias)
	require.Equal(t, []string{"record:read", "record:write"}, plan[1].Permissions)
	require.NoError(t, m.provisionDefinition(ctx, InstallRequest{AppID: appID}, bundle))
	// Platform-managed query hints do not enqueue a physical build or delay startup.
	bounded, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	require.NoError(t, waitCloudCollectionIndexes(bounded, appID, bundle.CloudCollections))
	var count int64
	require.NoError(t, store.UnsDB().Table("uns_record").Where("collection_id IN ?", []string{plan[0].CollectionID, plan[1].CollectionID}).Count(&count).Error)
	require.Zero(t, count)
	key := contextx.WithSubject(ctx, contextx.Subject{UserID: actor.UserID, AuthType: "apiKey", KeyType: "app", APIKeyAppID: appID, APIKeyUsageType: repo.APIKeyUsageAppData, ResourceKeys: actor.ResourceKeys})
	insert := func(id string) error {
		_, err := m.uns.Apply(key, unsv2.Batch{Mode: "sync", Items: []unsv2.Change{{
			OpID: "insert", Action: "record.create", CollectionID: unsv2.Identity{ID: id},
			ID: unsv2.Identity{ID: "local"}, Data: json.RawMessage(`{"value":7}`),
		}}})
		return err
	}
	require.ErrorContains(t, insert(plan[0].CollectionID), "no permission")
	require.NoError(t, insert(plan[1].CollectionID))
	manifest := files["tier0-collections/manifest.json"]
	for _, invalid := range []struct{ before, after, errorText string }{
		{`"permissions":["record:read"]`, `"permissions":["unsupported"]`, "unsupported Cloud Collection permission"},
		{`"permissions":["record:read"]`, `"permissions":["record:read","record:read"]`, "duplicate Cloud Collection permission"},
		{`"recordCount":0,"exportedCount":0`, `"recordCount":1,"exportedCount":1`, "Collection record file is missing"},
	} {
		files["tier0-collections/manifest.json"] = strings.Replace(manifest, invalid.before, invalid.after, 1)
		_, err := InspectBundle(writeCloudTestZip(t, files))
		require.ErrorContains(t, err, invalid.errorText)
	}
}

func TestCloudBundleAcceptsMoreThanTenThousandRecordsAcrossCollections(t *testing.T) {
	manifest := cloudTestBundle(t, false).CloudCollections
	first := manifest.Collections[0]
	first.RecordCount, first.ExportedCount = 5_001, 5_001
	second := first
	second.CollectionID, second.Alias, second.File = "other", "other", "other.ndjson"
	manifest.Collections = []CloudCollection{first, second}
	raw, err := json.Marshal(manifest)
	require.NoError(t, err)
	var records strings.Builder
	for i := 0; i < first.ExportedCount; i++ {
		fmt.Fprintf(&records, "{\"id\":\"row-%d\",\"data\":{\"value\":%d}}\n", i, i)
	}
	bundle, err := InspectBundle(writeCloudTestZip(t, map[string]string{
		"meta.json":                        `{"name":"Cloud App","appId":"cloud-app"}`,
		"package.json":                     `{"scripts":{"start":"node server.mjs"}}`,
		"tier0-collections/manifest.json":  string(raw),
		"tier0-collections/records.ndjson": records.String(),
		"tier0-collections/other.ndjson":   records.String(),
	}))
	require.NoError(t, err)
	require.Len(t, bundle.CloudCollections.Collections[0].Records, 5_001)
	require.Len(t, bundle.CloudCollections.Collections[1].Records, 5_001)
}

func TestCloudSnapshotAtomicFailure(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{"uns.read": {}, "uns.write": {}, "uns.delete": {}, "uns.app.manage": {}}})
	m := &Management{uns: unsv2.New(unsmeta.New(), nil)}
	b := cloudTestBundle(t, false)
	b.CloudCollections.Collections[0].Records = append(b.CloudCollections.Collections[0].Records, cloudRecord{ID: "invalid-value", Data: json.RawMessage(`{"value":"wrong type"}`)})
	appID := uuid.NewString()
	require.Error(t, m.provisionDefinition(ctx, InstallRequest{AppID: appID}, b))
	var count int64
	require.NoError(t, store.UnsDB().Table("uns_meta").Where("id IN ?", []string{appID, cloudResourceID(appID, "root-directory", ""), cloudResourceID(appID, "collection", "cloud-records")}).Count(&count).Error)
	require.Zero(t, count)
	require.NoError(t, store.UnsDB().Table("uns_record").Where("collection_id=?", cloudResourceID(appID, "collection", "cloud-records")).Count(&count).Error)
	require.Zero(t, count)
	// A valid snapshot can still conflict with its asynchronous unique index.
	// Such an index must fail the activation gate, never start the workload.
	b.CloudCollections.Collections[0].Records[1].Data = json.RawMessage(`{"value":7}`)
	require.NoError(t, m.provisionDefinition(ctx, InstallRequest{AppID: appID}, b))
	bounded, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	require.Error(t, waitCloudCollectionIndexes(bounded, appID, b.CloudCollections))
	require.NoError(t, unsmeta.ReconcileQueryIndex(ctx))
	require.ErrorContains(t, waitCloudCollectionIndexes(ctx, appID, b.CloudCollections), "index failed")
}

func TestCloudSnapshotInitializationAndReplay(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	actor := contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{"uns.read": {}, "uns.write": {}, "uns.delete": {}, "uns.app.manage": {}}}
	ctx := contextx.WithSubject(context.Background(), actor)
	m := &Management{uns: unsv2.New(unsmeta.New(), nil)}
	b := cloudTestBundle(t, false)
	app := uuid.NewString()
	require.NoError(t, m.provisionDefinition(ctx, InstallRequest{AppID: app}, b))
	id := cloudResourceID(app, "collection", "cloud-records")
	var count int64
	require.NoError(t, store.DB().Table("uns_record").Where("collection_id=?", id).Count(&count).Error)
	require.EqualValues(t, 1, count)
	var originalID string
	require.NoError(t, store.DB().Raw("SELECT id FROM uns_record WHERE collection_id=?", id).Scan(&originalID).Error)
	require.Equal(t, "original-id", originalID)
	key := contextx.WithSubject(ctx, contextx.Subject{UserID: 1, AuthType: "apiKey", KeyType: "app", APIKeyAppID: app, APIKeyUsageType: repo.APIKeyUsageAppData, ResourceKeys: actor.ResourceKeys})
	query := func(pipeline string, max int) map[string]any {
		t.Helper()
		request := []byte(fmt.Sprintf(`{"collectionId":%q,"pipeline":%s,"page":{"mode":"offset","page":1,"size":1},"count":{"max":%d}}`, id, pipeline, max))
		out, err := m.uns.Execute(key, "recordAggregatePipeline", request)
		require.NoError(t, err)
		return out.(map[string]any)
	}
	page := query(`[]`, 1)
	require.Len(t, page["items"], 1)
	require.Equal(t, map[string]any{"count": int64(1), "capped": false}, page["total"])
	_, err := m.uns.Apply(ctx, unsv2.Batch{Mode: "sync", Items: []unsv2.Change{{OpID: "second", Action: "record.create", CollectionID: unsv2.Identity{ID: id}, ID: unsv2.Identity{ID: "second-id"}, Data: json.RawMessage(`{"value":8}`)}}})
	require.NoError(t, err)
	page = query(`[{"$sort":[["value",-1]]},{"$project":{"value":1}}]`, 1)
	require.Len(t, page["items"], 1)
	require.Equal(t, map[string]any{"count": int64(1), "capped": true}, page["total"])
	page = query(`[{"$match":{"value":999}}]`, 10)
	require.Empty(t, page["items"])
	require.Equal(t, map[string]any{"count": int64(0), "capped": false}, page["total"])
	require.NoError(t, unsmeta.ReconcileQueryIndex(ctx))
	require.NoError(t, waitCloudCollectionIndexes(ctx, app, b.CloudCollections))
	counted, err := m.uns.Execute(key, "recordAggregatePipeline", []byte(fmt.Sprintf(`{"collectionId":%q,"pipeline":[],"count":{}}`, id)))
	require.NoError(t, err)
	require.Equal(t, map[string]any{"count": int64(2), "capped": false}, counted.(map[string]any)["total"])
	require.NoError(t, store.DB().Exec("UPDATE uns_record SET data='{}'::jsonb WHERE collection_id=?", id).Error)
	require.NoError(t, m.provisionDefinition(ctx, InstallRequest{AppID: app}, b))
	var data string
	require.NoError(t, store.DB().Raw("SELECT data::text FROM uns_record WHERE collection_id=? AND id='original-id'", id).Scan(&data).Error)
	require.Equal(t, "{}", data)
	// A new export may change existing rows and add rows. Replacement must keep
	// local edits/deletions and must not append the new snapshot's records.
	require.NoError(t, store.DB().Exec("UPDATE uns_record SET deleted_at=now() WHERE collection_id=? AND id='second-id'", id).Error)
	updated := cloudTestBundle(t, false)
	collection := &updated.CloudCollections.Collections[0]
	collection.Records = append(collection.Records, cloudRecord{ID: "second-id", Data: json.RawMessage(`{"value":9}`)}, cloudRecord{ID: "new-export-id", Data: json.RawMessage(`{"value":10}`)})
	collection.RecordCount, collection.ExportedCount = 3, 3
	collection.SnapshotSHA256 = "new-export-snapshot"
	require.NoError(t, validateCloudSnapshotReplacement(b.CloudCollections, updated.CloudCollections))
	require.NoError(t, m.provisionDefinition(ctx, InstallRequest{AppID: app}, updated))
	require.NoError(t, m.provisionDefinition(ctx, InstallRequest{AppID: app}, updated))
	require.NoError(t, store.DB().Table("uns_record").Where("collection_id=?", id).Count(&count).Error)
	require.EqualValues(t, 2, count)
	require.NoError(t, store.DB().Table("uns_record").Where("collection_id=? AND deleted_at IS NULL", id).Count(&count).Error)
	require.EqualValues(t, 1, count)
	require.NoError(t, store.DB().Raw("SELECT data::text FROM uns_record WHERE collection_id=? AND id='original-id'", id).Scan(&data).Error)
	require.Equal(t, "{}", data)
	raw, err := json.Marshal(map[string]any{"collections": []any{map[string]any{"alias": "readings", "name": "Readings", "recordSchema": b.CloudCollections.Collections[0].RecordSchema, "indexes": b.CloudCollections.Collections[0].Indexes}}})
	require.NoError(t, err)
	value, err := m.uns.Execute(key, "appCollectionsEnsure", raw)
	require.NoError(t, err)
	results := value.(map[string]any)["results"].([]map[string]any)
	require.Len(t, results, 1)
	require.Equal(t, "unchanged", results[0]["status"])
	_, err = m.uns.Execute(ctx, "appCollectionsEnsure", raw)
	require.Error(t, err)
	other := uuid.NewString()
	require.NoError(t, m.provisionDefinition(ctx, InstallRequest{AppID: other}, b))
	require.NotEqual(t, id, cloudResourceID(other, "collection", "cloud-records"))
	listRequest, err := json.Marshal(map[string]any{"appId": app})
	require.NoError(t, err)
	listed, err := m.uns.Execute(ctx, "appCollectionsList", listRequest)
	require.NoError(t, err)
	owned := listed.(map[string]any)["collections"].([]map[string]any)
	require.Len(t, owned, 1)
	require.Equal(t, id, owned[0]["collectionId"])
	require.Equal(t, "readings", owned[0]["alias"])
	_, err = m.uns.Execute(key, "appCollectionsList", listRequest)
	require.Error(t, err, "a workload data key cannot use the governance list")
	_, err = m.uns.Execute(key, "recordAggregatePipeline", []byte(fmt.Sprintf(`{"collectionId":%q,"pipeline":[]}`, cloudResourceID(other, "collection", "cloud-records"))))
	require.Error(t, err)
	// Exported explicit empty arrays are omitted when the definition is stored.
	// Replaying that same package must compare JSON definitions, not nil slices.
	emptyIndexes := cloudTestBundle(t, false)
	emptyIndexes.CloudCollections.Collections[0].Indexes = []unsmeta.IndexSpec{}
	emptyApp := uuid.NewString()
	require.NoError(t, m.provisionDefinition(ctx, InstallRequest{AppID: emptyApp}, emptyIndexes))
	require.NoError(t, m.provisionDefinition(ctx, InstallRequest{AppID: emptyApp}, emptyIndexes))
	emptyIndexes.CloudCollections.Collections[0].Indexes = b.CloudCollections.Collections[0].Indexes
	require.Error(t, m.provisionDefinition(ctx, InstallRequest{AppID: emptyApp}, emptyIndexes), "a real index definition change must remain protected")
}

// A first install grants the Cloud App platform capabilities the installer
// holds, and nothing it does not. Reinstalling never restores what an
// administrator removed.
func TestInstallGrantsCloudPlatformPermissions(t *testing.T) {
	testkit.NewTestDB(t)
	keys := map[string]struct{}{"uns.read": {}, "uns.write": {}, "uns.delete": {}, "uns.app.manage": {}, "openapi.base": {}, "platform.users.read": {}}
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: keys})
	m := &Management{uns: unsv2.New(unsmeta.New(), nil)}
	b := cloudTestBundle(t, false)
	app := uuid.NewString()
	granted := func() []string {
		t.Helper()
		row, err := repo.NewUnsMetaRepo(ctx).Get(ctx, app, false, "app")
		require.NoError(t, err)
		var data unsv2.AppData
		require.NoError(t, json.Unmarshal(row.Data, &data))
		return data.PlatformPermissions
	}
	require.NoError(t, m.provisionDefinition(ctx, InstallRequest{AppID: app}, b))
	require.Equal(t, []string{"openapi.base", "platform.users.read"}, granted())
	appKey := contextx.WithSubject(ctx, contextx.Subject{UserID: 1, AuthType: "apiKey", KeyType: "app", APIKeyID: 1, APIKeyAppID: app, APIKeyUsageType: repo.APIKeyUsageAppData, ResourceKeys: keys})
	require.NoError(t, unsv2.CheckAppPlatformPermission(appKey, "platform.users.read"))
	require.Error(t, unsv2.CheckAppPlatformPermission(appKey, "notifications.send"))
	_, err := m.uns.Execute(ctx, "appPlatformPermissionsUpdate", []byte(fmt.Sprintf(`{"dryRun":false,"items":[{"id":%q,"platformPermissions":["openapi.base"]}]}`, app)))
	require.NoError(t, err)
	require.NoError(t, m.provisionDefinition(ctx, InstallRequest{AppID: app}, b))
	require.Equal(t, []string{"openapi.base"}, granted())
}

func TestCloudOwnedCollectionLifecyclePreservesRevocations(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	resources := map[string]struct{}{"uns.read": {}, "uns.write": {}, "uns.delete": {}, "uns.app.manage": {}}
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: resources})
	service := unsv2.New(unsmeta.New(), func(_ context.Context, actor contextx.Subject) (contextx.Subject, error) {
		actor.ResourceKeys = resources
		return actor, nil
	})
	m := &Management{uns: service}
	b := cloudTestBundle(t, false)
	shared := b.CloudCollections.Collections[0]
	shared.CollectionID, shared.Alias, shared.Name, shared.OwnerAppID, shared.OwnedBySourceApp = "shared-records", "shared", "Shared", "", false
	b.CloudCollections.Collections = append(b.CloudCollections.Collections, shared)
	appID := uuid.NewString()
	require.NoError(t, m.provisionDefinition(ctx, InstallRequest{AppID: appID}, b))
	collectionID := cloudResourceID(appID, "collection", "cloud-records")
	manifest, err := json.Marshal(b)
	require.NoError(t, err)
	require.NoError(t, store.CommonDB().Create(&repo.AppInstallation{AppID: appID, ReleaseID: uuid.NewString(), Manifest: manifest, DesiredState: "running", Status: "running", Stage: "ready", CreatedAt: 1, UpdatedAt: 1}).Error)
	issued, _, err := repo.NewAPIKeyRepo(ctx).CreateAppDataKey(ctx, "lifecycle-key", appID, 1, 1, []string{"uns.read", "uns.write", "uns.delete"})
	require.NoError(t, err)
	key := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, AuthType: "apiKey", APIKeyID: issued.ID, KeyType: "app", APIKeyUsageType: repo.APIKeyUsageAppData, APIKeyAppID: appID, ResourceKeys: resources})
	request := []byte(`{"alias":"readings"}`)
	invoke := func(operation string) (any, error) { return service.Execute(key, operation, request) }
	grants := func() []unsv2.Grant {
		row, err := repo.NewUnsMetaRepo(ctx).Get(ctx, appID, false, "app")
		require.NoError(t, err)
		var app unsv2.AppData
		require.NoError(t, json.Unmarshal(row.Data, &app))
		return app.Collections
	}
	collection := func() repo.UnsMeta {
		row, err := repo.NewUnsMetaRepo(ctx).Get(ctx, collectionID, true, "collection")
		require.NoError(t, err)
		return row
	}
	_, err = service.Execute(ctx, "appCollectionsArchive", request)
	require.Error(t, err, "platform session cannot impersonate a runtime App owner")
	_, err = service.Execute(key, "appCollectionsArchive", []byte(`{"alias":"shared"}`))
	require.Error(t, err, "a shared data grant is never ownership")
	_, err = service.Execute(key, "appCollectionsArchive", []byte(`{"alias":"readings","appId":"another"}`))
	require.Error(t, err, "identity cannot be overridden in the request")
	_, err = invoke("appCollectionsRestore")
	require.Error(t, err, "an active Collection has no archive receipt to restore")
	// Receipt failure must roll back both the Collection and App grants.
	require.NoError(t, store.UnsDB().Exec(`CREATE FUNCTION reject_app_collection_receipt() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.kind='task' AND NEW.data->>'type'='appCollectionArchive' THEN RAISE EXCEPTION 'injected lifecycle receipt failure'; END IF; RETURN NEW; END $$`).Error)
	require.NoError(t, store.UnsDB().Exec(`CREATE TRIGGER reject_app_collection_receipt BEFORE INSERT OR UPDATE ON public.uns_meta FOR EACH ROW EXECUTE FUNCTION reject_app_collection_receipt()`).Error)
	_, err = invoke("appCollectionsArchive")
	require.Error(t, err)
	require.Zero(t, collection().DeletedAt)
	require.Len(t, grants(), 2)
	require.NoError(t, store.UnsDB().Exec(`DROP TRIGGER reject_app_collection_receipt ON public.uns_meta`).Error)
	require.NoError(t, store.UnsDB().Exec(`DROP FUNCTION reject_app_collection_receipt()`).Error)
	archived, err := invoke("appCollectionsArchive")
	require.NoError(t, err)
	require.NotZero(t, collection().DeletedAt)
	require.Len(t, grants(), 1)
	require.Equal(t, "shared", grants()[0].Alias)
	replayed, err := invoke("appCollectionsArchive")
	require.NoError(t, err)
	require.Equal(t, archived, replayed)
	require.NoError(t, store.CommonDB().Table("sys_api_key").Where("id=?", issued.ID).Update("resource_keys", "uns.read,uns.write").Error)
	_, err = invoke("appCollectionsRestore")
	require.Error(t, err, "current key scopes must cover every permission being restored")
	require.Len(t, grants(), 1)
	require.NotZero(t, collection().DeletedAt)
	require.NoError(t, store.CommonDB().Table("sys_api_key").Where("id=?", issued.ID).Update("resource_keys", "uns.read,uns.write,uns.delete").Error)
	_, err = invoke("appCollectionsRestore")
	require.NoError(t, err)
	require.Zero(t, collection().DeletedAt)
	require.Len(t, grants(), 2)
	_, err = invoke("appCollectionsRestore")
	require.NoError(t, err)
	var records int64
	require.NoError(t, store.UnsDB().Table("uns_record").Where("collection_id=?", collectionID).Count(&records).Error)
	require.EqualValues(t, 1, records, "archive/restore never deletes or reseeds records")
	// An administrator's archive cannot acquire a runtime-owned restore proof.
	row := collection()
	_, err = unsmeta.New().State(ctx, collectionID, row.Revision, false, "collection")
	require.NoError(t, err)
	_, err = invoke("appCollectionsRestore")
	require.Error(t, err)
	row = collection()
	_, err = unsmeta.New().State(ctx, collectionID, row.Revision, true, "collection")
	require.NoError(t, err)
	_, err = invoke("appCollectionsArchive")
	require.NoError(t, err)
	// Even an unrelated administrative grant change invalidates restoration;
	// the workload may not rebuild privileges from its original package.
	require.NoError(t, store.UnsDB().Exec("UPDATE uns_meta SET data=jsonb_set(data,'{collections}','[]'::jsonb),revision=revision+1 WHERE kind='app' AND id=?", appID).Error)
	_, err = invoke("appCollectionsRestore")
	require.Error(t, err)
	require.Empty(t, grants())
	require.NotZero(t, collection().DeletedAt)
	require.NoError(t, store.CommonDB().Table("sys_api_key").Where("id=?", issued.ID).Update("status", 0).Error)
	_, err = invoke("appCollectionsRestore")
	require.Error(t, err, "revoked issued key cannot replay a receipt")
}

func TestCloudOwnedCollectionSchemaReplacement(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	resources := map[string]struct{}{"uns.read": {}, "uns.write": {}, "uns.delete": {}, "uns.app.manage": {}}
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: resources})
	service := unsv2.New(unsmeta.New(), func(_ context.Context, actor contextx.Subject) (contextx.Subject, error) {
		actor.ResourceKeys = resources
		return actor, nil
	})
	m := &Management{uns: service}
	b := cloudTestBundle(t, false)
	shared := b.CloudCollections.Collections[0]
	shared.CollectionID, shared.Alias, shared.Name, shared.OwnerAppID, shared.OwnedBySourceApp = "shared-records", "shared", "Shared", "", false
	b.CloudCollections.Collections = append(b.CloudCollections.Collections, shared)
	appID := uuid.NewString()
	require.NoError(t, m.provisionDefinition(ctx, InstallRequest{AppID: appID}, b))
	collectionID := cloudResourceID(appID, "collection", "cloud-records")
	manifest, err := json.Marshal(b)
	require.NoError(t, err)
	require.NoError(t, store.CommonDB().Create(&repo.AppInstallation{AppID: appID, ReleaseID: uuid.NewString(), Manifest: manifest, DesiredState: "running", Status: "running", Stage: "ready", CreatedAt: 1, UpdatedAt: 1}).Error)
	issued, _, err := repo.NewAPIKeyRepo(ctx).CreateAppDataKey(ctx, "schema-key", appID, 1, 1, []string{"uns.read", "uns.write", "uns.delete"})
	require.NoError(t, err)
	key := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, AuthType: "apiKey", APIKeyID: issued.ID, KeyType: "app", APIKeyUsageType: repo.APIKeyUsageAppData, APIKeyAppID: appID, ResourceKeys: resources})
	key = audit.New(key).WithState(key)
	metadata := unsmeta.New()
	collection := func() repo.UnsMeta {
		row, err := repo.NewUnsMetaRepo(ctx).Get(ctx, collectionID, true, "collection")
		require.NoError(t, err)
		return row
	}
	document := func() unsmeta.Document {
		doc, err := unsmeta.ReadCollectionDefinition(ctx, collectionID)
		require.NoError(t, err)
		return doc
	}
	schema := func(raw string) *unsmeta.Schema {
		var value unsmeta.Schema
		require.NoError(t, json.Unmarshal([]byte(raw), &value))
		return &value
	}
	wide := schema(`{"type":"object","properties":{"value":{"type":"number"},"legacy":{"type":"string"},"state":{"type":"string","enum":["a","b"]}},"required":["value"],"additionalProperties":false}`)
	narrow := schema(`{"type":"object","properties":{"value":{"type":"number"},"state":{"type":"string","enum":["a"]}},"required":["value"],"additionalProperties":false}`)
	invoke := func(actor context.Context, alias string, next *unsmeta.Schema, indexes []unsmeta.IndexSpec, revision int64, dryRun bool) (map[string]any, error) {
		raw, err := json.Marshal(map[string]any{"alias": alias, "recordSchema": next, "indexes": indexes, "expectedRevision": revision, "dryRun": dryRun})
		require.NoError(t, err)
		out, err := service.Execute(actor, "appCollectionsSchemaReplace", raw)
		if err != nil {
			return nil, err
		}
		return out.(map[string]any), nil
	}
	indexes := document().Indexes
	initial := collection()
	_, err = invoke(ctx, "readings", wide, indexes, initial.Revision, false)
	require.Error(t, err, "session cannot impersonate a runtime App")
	_, err = invoke(key, "shared", wide, indexes, initial.Revision, false)
	require.Error(t, err, "a shared grant is not ownership")
	preview, err := invoke(key, "READINGS", wide, indexes, initial.Revision, true)
	require.NoError(t, err)
	require.Equal(t, "widened", preview["status"])
	require.Equal(t, initial.Revision, preview["revision"])
	require.Equal(t, initial.Data, collection().Data, "preview must roll back the metadata and index task transaction")
	require.Equal(t, true, audit.StateFromContext(key).Record.Detail["dryRun"])
	widened, err := invoke(key, "readings", wide, indexes, initial.Revision, false)
	require.NoError(t, err)
	require.Equal(t, initial.Revision+1, widened["revision"])
	require.NotEmpty(t, widened["indexStatus"], "return actual managed index state")
	unchanged, err := invoke(key, "readings", wide, indexes, collection().Revision, false)
	require.NoError(t, err)
	require.Equal(t, "unchanged", unchanged["status"])
	explicitDefaults := append([]unsmeta.IndexSpec(nil), indexes...)
	explicitDefaults[0].Paths, explicitDefaults[0].Path, explicitDefaults[0].Kind, explicitDefaults[0].Target = []string{"value"}, "", "btree", "records"
	unchanged, err = invoke(key, "readings", wide, explicitDefaults, collection().Revision, false)
	require.NoError(t, err)
	require.Equal(t, "unchanged", unchanged["status"], "index shorthand/default spelling is not a schema change")
	_, err = invoke(key, "readings", wide, indexes, initial.Revision, false)
	require.Error(t, err, "stale expectedRevision cannot replay")
	require.NoError(t, store.CommonDB().Table("sys_api_key").Where("id=?", issued.ID).Update("resource_keys", "uns.read").Error)
	_, err = invoke(key, "readings", wide, indexes, collection().Revision, false)
	require.Error(t, err, "stored issued-key scopes are current authority")
	require.NoError(t, store.CommonDB().Table("sys_api_key").Where("id=?", issued.ID).Update("resource_keys", "uns.read,uns.write,uns.delete").Error)
	_, err = service.Execute(key, "appCollectionsSchemaReplace", []byte(`{"alias":"readings","recordSchema":{"type":"object","properties":{},"additionalProperties":false},"expectedRevision":1}`))
	require.Error(t, err, "indexes is required rather than silently clearing the declaration")
	_, err = service.Execute(key, "appCollectionsSchemaReplace", []byte(`{"alias":"readings","appId":"forged","recordSchema":{"type":"object","properties":{},"additionalProperties":false},"indexes":[],"expectedRevision":1}`))
	require.Error(t, err, "the SDK request cannot override its issued App identity")

	// A metadata failure after index planning must roll back both durable writes.
	beforeFailure := collection()
	var tasksBefore, tasksAfter int64
	require.NoError(t, store.UnsDB().Model(&repo.UnsMeta{}).Where("kind='task'").Count(&tasksBefore).Error)
	require.NoError(t, store.UnsDB().Exec(`CREATE FUNCTION reject_schema_replace() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.kind='collection' THEN RAISE EXCEPTION 'injected schema save failure'; END IF; RETURN NEW; END $$`).Error)
	require.NoError(t, store.UnsDB().Exec(`CREATE TRIGGER reject_schema_replace BEFORE UPDATE ON public.uns_meta FOR EACH ROW EXECUTE FUNCTION reject_schema_replace()`).Error)
	_, err = invoke(key, "readings", wide, append(append([]unsmeta.IndexSpec(nil), indexes...), unsmeta.IndexSpec{Path: "state"}), beforeFailure.Revision, false)
	require.Error(t, err)
	require.Equal(t, beforeFailure.Data, collection().Data)
	require.Equal(t, beforeFailure.Revision, collection().Revision)
	require.NoError(t, store.UnsDB().Model(&repo.UnsMeta{}).Where("kind='task'").Count(&tasksAfter).Error)
	require.Equal(t, tasksBefore, tasksAfter)
	require.NoError(t, store.UnsDB().Exec(`DROP TRIGGER reject_schema_replace ON public.uns_meta`).Error)
	require.NoError(t, store.UnsDB().Exec(`DROP FUNCTION reject_schema_replace()`).Error)

	// General metadata Save remains widen-only, even for a valid narrowing.
	ordinary := document()
	ordinary.RecordSchema = narrow
	_, err = metadata.Save(ctx, collectionID, "collection", collection().Revision, ordinary)
	require.ErrorIs(t, err, unsmeta.ErrSchemaInUse)
	oldWriter, err := metadata.SaveRecord(ctx, collectionID, "old-writer", 0, map[string]any{"value": 8, "legacy": "private business value", "state": "b"})
	require.NoError(t, err)
	_, err = invoke(key, "readings", narrow, indexes, collection().Revision, false)
	var fault *unsv2.Fault
	require.ErrorAs(t, err, &fault)
	require.Equal(t, "SCHEMA_DATA_VIOLATION", fault.Code)
	diagnostics, err := json.Marshal(fault.Details)
	require.NoError(t, err)
	require.Contains(t, string(diagnostics), "old-writer")
	require.NotContains(t, string(diagnostics), "private business value")
	require.NoError(t, metadata.DeleteRecord(ctx, collectionID, oldWriter.ID, oldWriter.Revision))

	// Existing Topic references cannot be invalidated by the verified scan path.
	topicID := uuid.NewString()
	topic, err := metadata.Save(ctx, topicID, "topic", 0, unsmeta.Document{Name: "Schema reference", ParentID: document().ParentID, ViewMode: "fields", Fields: []unsmeta.FieldBinding{{Name: "legacy", CollectionID: collectionID, RecordID: "original-id", Kind: "record", FieldPath: "legacy"}}})
	require.NoError(t, err)
	_, err = invoke(key, "readings", narrow, indexes, collection().Revision, false)
	require.Error(t, err)
	_, err = metadata.State(ctx, topicID, topic.Revision, false, "topic")
	require.NoError(t, err)
	beforeNarrowPreview := collection()
	preview, err = invoke(key, "readings", narrow, indexes, beforeNarrowPreview.Revision, true)
	require.NoError(t, err)
	require.Equal(t, "narrowed", preview["status"])
	require.Equal(t, 1, preview["checkedRecords"])
	require.Equal(t, beforeNarrowPreview.Data, collection().Data)
	require.Nil(t, document().Retired, "preview cannot persist retired paths or enum values")
	narrowed, err := invoke(key, "readings", narrow, indexes, collection().Revision, false)
	require.NoError(t, err)
	require.Equal(t, "narrowed", narrowed["status"])
	require.Equal(t, 1, narrowed["checkedRecords"], "recycled records are validated on restore rather than counted in the active scan")
	require.Equal(t, []string{"legacy"}, document().Retired.Paths)
	require.Equal(t, "state", document().Retired.EnumValues[0].Path)
	require.Equal(t, []any{"b"}, document().Retired.EnumValues[0].Values)
	_, err = metadata.RestoreRecord(ctx, collectionID, oldWriter.ID)
	require.Error(t, err, "recycled incompatible data must not bypass the new schema")
	_, err = metadata.SaveRecord(ctx, collectionID, "old-code", 0, map[string]any{"value": 9, "legacy": "blocked"})
	require.ErrorIs(t, err, unsmeta.ErrData)
	retirement := document().Retired
	ordinary = document()
	ordinary.Retired = nil
	ordinary.Description = "Ordinary metadata update"
	_, err = metadata.Save(ctx, collectionID, "collection", collection().Revision, ordinary)
	require.NoError(t, err)
	require.Equal(t, retirement, document().Retired, "ordinary updates cannot erase retirement history")
	listed, err := service.Execute(ctx, "appCollectionsList", []byte(fmt.Sprintf(`{"appId":%q}`, appID)))
	require.NoError(t, err)
	encodedList, err := json.Marshal(listed)
	require.NoError(t, err)
	require.Contains(t, string(encodedList), `"paths":["legacy"]`)
	_, err = invoke(key, "readings", wide, indexes, collection().Revision, false)
	require.NoError(t, err, "explicit replacement can reintroduce retired declarations")
	require.Nil(t, document().Retired)
	archived, err := metadata.State(ctx, collectionID, collection().Revision, false, "collection")
	require.NoError(t, err)
	_, err = invoke(key, "readings", wide, indexes, archived.Revision, false)
	require.Error(t, err, "schema replacement cannot restore an archived Collection")
	_, err = metadata.State(ctx, collectionID, archived.Revision, true, "collection")
	require.NoError(t, err)
	require.NoError(t, store.UnsDB().Exec("UPDATE public.uns_meta SET native_app_trash_revision=revision WHERE kind='collection' AND id=?", collectionID).Error)
	_, err = invoke(key, "readings", wide, indexes, collection().Revision, false)
	require.Error(t, err, "native lifecycle markers fence schema replacement")
	require.NoError(t, store.UnsDB().Exec("UPDATE public.uns_meta SET native_app_trash_revision=0 WHERE kind='collection' AND id=?", collectionID).Error)

	// Budget enforcement happens before transferring or validating record data.
	require.NoError(t, store.UnsDB().Exec(`INSERT INTO public.uns_record(collection_id,id,data,revision,created_at,updated_at) SELECT ?, 'budget-'||i, jsonb_build_object('value',i+100),1,1,1 FROM generate_series(1,10001) i`, collectionID).Error)
	_, err = invoke(key, "readings", narrow, indexes, collection().Revision, false)
	require.ErrorAs(t, err, &fault)
	require.Equal(t, "SCHEMA_MIGRATION_TOO_LARGE", fault.Code)
	require.NoError(t, store.UnsDB().Exec("DELETE FROM public.uns_record WHERE collection_id=? AND id LIKE 'budget-%'", collectionID).Error)
	require.NoError(t, store.UnsDB().Exec(`INSERT INTO public.uns_record(collection_id,id,data,revision,created_at,updated_at) VALUES (?,'budget-bytes',jsonb_build_object('value',100,'legacy',repeat('x',17*1024*1024)),1,1,1)`, collectionID).Error)
	_, err = invoke(key, "readings", narrow, indexes, collection().Revision, false)
	require.ErrorAs(t, err, &fault)
	require.Equal(t, "SCHEMA_MIGRATION_TOO_LARGE", fault.Code, "byte budget is checked before a large JSON transfer")
	require.NoError(t, store.UnsDB().Exec("DELETE FROM public.uns_record WHERE collection_id=? AND id='budget-bytes'", collectionID).Error)
	// Current grants and issuer status are required; manifest aliases confer no authority.
	require.NoError(t, store.UnsDB().Exec("UPDATE public.uns_meta SET data=jsonb_set(data,'{collections}','[]'::jsonb),revision=revision+1 WHERE kind='app' AND id=?", appID).Error)
	_, err = invoke(key, "readings", narrow, indexes, collection().Revision, false)
	require.Error(t, err)
	require.NoError(t, store.CommonDB().Table("sys_api_key").Where("id=?", issued.ID).Update("status", 0).Error)
	_, err = invoke(key, "readings", wide, indexes, collection().Revision, false)
	require.Error(t, err)
}

func TestCloudRuntimeCollectionsSurvivePackageReplacement(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	resources := map[string]struct{}{"uns.read": {}, "uns.write": {}, "uns.delete": {}, "uns.app.manage": {}}
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: resources})
	service := unsv2.New(unsmeta.New(), func(_ context.Context, actor contextx.Subject) (contextx.Subject, error) { return actor, nil })
	m := &Management{uns: service}
	b := cloudTestBundle(t, false)
	appID := uuid.NewString()
	require.NoError(t, m.provisionDefinition(ctx, InstallRequest{AppID: appID}, b))
	manifest, err := json.Marshal(b)
	require.NoError(t, err)
	require.NoError(t, store.CommonDB().Create(&repo.AppInstallation{AppID: appID, ReleaseID: uuid.NewString(), Manifest: manifest, DesiredState: "running", Status: "running", Stage: "ready", CreatedAt: 1, UpdatedAt: 1}).Error)
	issued, _, err := repo.NewAPIKeyRepo(ctx).CreateAppDataKey(ctx, "release-key", appID, 1, 1, []string{"uns.read", "uns.write", "uns.delete"})
	require.NoError(t, err)
	key := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, AuthType: "apiKey", APIKeyID: issued.ID, KeyType: "app", APIKeyUsageType: repo.APIKeyUsageAppData, APIKeyAppID: appID, ResourceKeys: resources})
	metadata := unsmeta.New()
	importedID := cloudResourceID(appID, "collection", "cloud-records")
	doc, err := unsmeta.ReadCollectionDefinition(ctx, importedID)
	require.NoError(t, err)
	wide := unsmeta.NormalizeSchema(doc.RecordSchema)
	wide.Properties["note"] = unsmeta.Schema{Type: "string"}
	declarations := []unsv2.AppCollectionDeclaration{{Alias: "readings", Name: "Readings", RecordSchema: wide, Indexes: append(append([]unsmeta.IndexSpec(nil), doc.Indexes...), unsmeta.IndexSpec{Path: "note"})}, {Alias: "runtimeOnly", Name: "Runtime only", DirectoryPath: []string{"Runtime"}, RecordSchema: wide}}
	raw, err := json.Marshal(map[string]any{"collections": declarations})
	require.NoError(t, err)
	out, err := service.Execute(key, "appCollectionsEnsure", raw)
	require.NoError(t, err)
	results := out.(map[string]any)["results"].([]map[string]any)
	require.Equal(t, "widened", results[0]["status"])
	require.Equal(t, "created", results[1]["status"])
	runtimeID := results[1]["collectionId"].(string)
	seed, err := metadata.SaveRecord(ctx, runtimeID, "seed", 0, map[string]any{"value": 11, "note": "local seed"})
	require.NoError(t, err)
	imported, err := repo.NewUnsMetaRepo(ctx).Record(ctx, importedID, "original-id")
	require.NoError(t, err)
	_, err = metadata.SaveRecord(ctx, importedID, imported.ID, imported.Revision, map[string]any{"value": 9, "note": "local edit"})
	require.NoError(t, err)
	beforeImported, err := repo.NewUnsMetaRepo(ctx).Get(ctx, importedID, false, "collection")
	require.NoError(t, err)
	beforeRuntime, err := repo.NewUnsMetaRepo(ctx).Get(ctx, runtimeID, false, "collection")
	require.NoError(t, err)
	// The package declaration stays fixed while the export has newer initial rows.
	b.CloudCollections.Collections[0].Records = []cloudRecord{{ID: "original-id", Data: json.RawMessage(`{"value":99}`)}, {ID: "new-seed", Data: json.RawMessage(`{"value":100}`)}}
	plan, err := m.previewCloudCollections(ctx, appID, b.CloudCollections)
	require.NoError(t, err)
	require.Equal(t, "reuse", plan[0].Action)
	require.NoError(t, m.provisionDefinition(ctx, InstallRequest{AppID: appID}, b))
	for _, before := range []repo.UnsMeta{beforeImported, beforeRuntime} {
		after, err := repo.NewUnsMetaRepo(ctx).Get(ctx, before.ID, false, "collection")
		require.NoError(t, err)
		require.Equal(t, before.Data, after.Data)
		require.Equal(t, before.Revision, after.Revision)
		require.Equal(t, before.CreatedAt, after.CreatedAt)
		require.Equal(t, before.UpdatedAt, after.UpdatedAt)
	}
	storedSeed, err := repo.NewUnsMetaRepo(ctx).Record(ctx, runtimeID, "seed")
	require.NoError(t, err)
	require.JSONEq(t, string(seed.Data), string(storedSeed.Data))
	storedSeed.Data = seed.Data // jsonb adds whitespace to its wire representation.
	require.Equal(t, seed, storedSeed)
	storedImport, err := repo.NewUnsMetaRepo(ctx).Record(ctx, importedID, "original-id")
	require.NoError(t, err)
	require.JSONEq(t, `{"value":9,"note":"local edit"}`, string(storedImport.Data))
	_, err = repo.NewUnsMetaRepo(ctx).Record(ctx, importedID, "new-seed")
	require.ErrorIs(t, err, repo.ErrNotFound, "replacement cannot replay snapshot rows")
	out, err = service.Execute(key, "appCollectionsEnsure", raw)
	require.NoError(t, err)
	for _, item := range out.(map[string]any)["results"].([]map[string]any) {
		require.Equal(t, "unchanged", item["status"], "SDK seeds only the created status")
	}
	appRow, err := repo.NewUnsMetaRepo(ctx).Get(ctx, appID, false, "app")
	require.NoError(t, err)
	var app unsv2.AppData
	require.NoError(t, json.Unmarshal(appRow.Data, &app))
	require.Len(t, app.Collections, 2, "runtime-only grants survive the package merge")
	// Keep an administrator's reduced imported grant and unrelated runtime grant.
	for i := range app.Collections {
		if app.Collections[i].CollectionID == importedID {
			app.Collections[i].Permissions = []string{"record:read"}
		}
	}
	appJSON, err := json.Marshal(app)
	require.NoError(t, err)
	require.NoError(t, store.UnsDB().Exec("UPDATE public.uns_meta SET data=?::jsonb,revision=revision+1 WHERE kind='app' AND id=?", string(appJSON), appID).Error)
	require.NoError(t, m.provisionDefinition(ctx, InstallRequest{AppID: appID}, b))
	appRow, err = repo.NewUnsMetaRepo(ctx).Get(ctx, appID, false, "app")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(appRow.Data, &app))
	require.Len(t, app.Collections, 2)
	for _, grant := range app.Collections {
		if grant.CollectionID == importedID {
			require.Equal(t, []string{"record:read"}, grant.Permissions)
		}
	}
	require.NoError(t, store.UnsDB().Exec("UPDATE public.uns_meta SET data=jsonb_set(data,'{collections}',(SELECT jsonb_agg(g) FROM jsonb_array_elements(data->'collections') g WHERE g->>'collectionId'<>?)),revision=revision+1 WHERE kind='app' AND id=?", importedID, appID).Error)
	require.NoError(t, m.provisionDefinition(ctx, InstallRequest{AppID: appID}, b))
	_, err = service.Execute(key, "appCollectionsEnsure", raw)
	var revoked *unsv2.Fault
	require.ErrorAs(t, err, &revoked)
	require.Equal(t, "APP_GRANT_REVOKED", revoked.Code, "install cannot resurrect an administrator's removed grant")
	// Only the unchanged original declaration may reuse runtime evolution.
	changed := b
	copyManifest := *b.CloudCollections
	copyManifest.Collections = append([]CloudCollection(nil), b.CloudCollections.Collections...)
	changed.CloudCollections = &copyManifest
	changed.CloudCollections.Collections[0].Description = "changed package contract"
	_, err = m.previewCloudCollections(ctx, appID, changed.CloudCollections)
	require.Error(t, err, "preview and installation reject the same real conflict")
	require.Error(t, m.provisionDefinition(ctx, InstallRequest{AppID: appID}, changed))
	require.NoError(t, store.UnsDB().Exec("UPDATE public.uns_meta SET native_owner_app=? WHERE kind='collection' AND id=?", uuid.NewString(), importedID).Error)
	require.Error(t, m.provisionDefinition(ctx, InstallRequest{AppID: appID}, b), "manifest cannot transfer a foreign-owned Collection")
}

func TestNativeMetadataRuntimeWideningSurvivesReplacement(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	resources := map[string]struct{}{"uns.read": {}, "uns.write": {}, "uns.delete": {}, "uns.app.manage": {}}
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: resources})
	metadata := unsmeta.New()
	m := &Management{uns: unsv2.New(metadata, nil)}
	appID := uuid.NewString()
	b := Bundle{Name: "Native runtime evolution", Metadata: &BundleMetadata{SchemaVersion: 1, Namespace: "native-evolution", Collections: []BundleCollection{{OwnedByApp: true, Key: "values", Alias: "values", Permissions: []string{"record:read", "record:write"}, Definition: CollectionDefinition{Name: "Values", RecordSchema: &unsmeta.Schema{Type: "object", AdditionalProperties: new(bool), Properties: map[string]unsmeta.Schema{"value": {Type: "number"}}}}}}}}
	require.NoError(t, m.provisionDefinition(ctx, InstallRequest{AppID: appID}, b))
	manifest, err := json.Marshal(b)
	require.NoError(t, err)
	require.NoError(t, store.CommonDB().Create(&repo.AppInstallation{AppID: appID, ReleaseID: uuid.NewString(), Manifest: manifest, DesiredState: "running", Status: "running", Stage: "ready", CreatedAt: 1, UpdatedAt: 1}).Error)
	id := uuid.NewSHA1(uuid.NameSpaceOID, []byte("native-app-owned/"+appID+"/native-evolution/values")).String()
	doc, err := unsmeta.ReadCollectionDefinition(ctx, id)
	require.NoError(t, err)
	doc.RecordSchema.Properties["note"] = unsmeta.Schema{Type: "string"}
	doc.Indexes = []unsmeta.IndexSpec{{Path: "note"}}
	_, err = metadata.Save(ctx, id, "collection", 1, doc)
	require.NoError(t, err)
	record, err := metadata.SaveRecord(ctx, id, "business", 0, map[string]any{"value": 7, "note": "retained"})
	require.NoError(t, err)
	before, err := repo.NewUnsMetaRepo(ctx).Get(ctx, id, false, "collection")
	require.NoError(t, err)
	plan, err := m.previewMetadata(ctx, appID, b.Metadata)
	require.NoError(t, err)
	require.Equal(t, "reuse", plan[0].Action)
	require.NoError(t, m.provisionDefinition(ctx, InstallRequest{AppID: appID}, b))
	after, err := repo.NewUnsMetaRepo(ctx).Get(ctx, id, false, "collection")
	require.NoError(t, err)
	require.Equal(t, before, after, "native metadata also retains the evolved definition and all timestamps")
	stored, err := repo.NewUnsMetaRepo(ctx).Record(ctx, id, record.ID)
	require.NoError(t, err)
	require.JSONEq(t, string(record.Data), string(stored.Data))
	require.Equal(t, record.Revision, stored.Revision)
	// Compatibility is unavailable without durable prior installation evidence.
	require.NoError(t, store.CommonDB().Model(&repo.AppInstallation{}).Where("app_id=?", appID).Update("manifest", "{}").Error)
	require.Error(t, m.provisionDefinition(ctx, InstallRequest{AppID: appID}, b))
}

func multiTableCloudBundle(t *testing.T) Bundle {
	t.Helper()
	makeNDJSON := func(prefix string, count int) string {
		var sb strings.Builder
		for i := 1; i <= count; i++ {
			fmt.Fprintf(&sb, "{\"id\":\"%s-%d\",\"data\":{\"value\":%d}}\n", prefix, i, i)
		}
		return sb.String()
	}
	files := map[string]string{
		"meta.json":     `{"name":"Lab Multi Table","appId":"lab-multi-app"}`,
		"artifact.toml": "[[services]]\n[services.production.run]\nargs=['node','server.mjs']\n[static]\nurl_prefixes=['/assets/']\n",
		"package.json":  `{"name":"lab-multi-app"}`,
		"server.mjs":    "console.log('ok');",
		"tier0-collections/manifest.json": `{
			"formatVersion": 1,
			"source": {"workspaceId": "cloud-ws", "appId": "lab-multi-app"},
			"collections": [
				{"collectionId": "products", "file": "products.ndjson", "ownerAppId": "lab-multi-app", "ownedBySourceApp": true, "alias": "products", "name": "Products", "directoryPath": ["Lab"], "recordSchema": {"type": "object", "properties": {"value": {"type": "number"}}, "required": ["value"], "additionalProperties": false}, "recordCount": 4, "exportedCount": 4, "truncated": false},
				{"collectionId": "sites", "file": "sites.ndjson", "ownerAppId": "lab-multi-app", "ownedBySourceApp": true, "alias": "sites", "name": "Product Sites", "directoryPath": ["Lab"], "recordSchema": {"type": "object", "properties": {"value": {"type": "number"}}, "required": ["value"], "additionalProperties": false}, "recordCount": 8, "exportedCount": 8, "truncated": false},
				{"collectionId": "empty_logs", "file": "empty_logs.ndjson", "ownerAppId": "lab-multi-app", "ownedBySourceApp": true, "alias": "emptyLogs", "name": "Empty Logs", "directoryPath": ["Lab"], "recordSchema": {"type": "object", "properties": {"value": {"type": "number"}}, "additionalProperties": false}, "recordCount": 0, "exportedCount": 0, "truncated": false}
			]
		}`,
		"tier0-collections/products.ndjson":   makeNDJSON("prod", 4),
		"tier0-collections/sites.ndjson":      makeNDJSON("site", 8),
		"tier0-collections/empty_logs.ndjson": "",
	}
	b, err := InspectBundle(writeCloudTestZip(t, files))
	require.NoError(t, err)
	return b
}

func TestCloudCollectionsInitialInstallFleetStorageFIFO(t *testing.T) {
	resources := map[string]struct{}{"uns.read": {}, "uns.write": {}, "uns.delete": {}, "uns.app.manage": {}}
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: resources})

	t.Run("member node all-collections queues definition before record creates per table FIFO", func(t *testing.T) {
		store, _ := testkit.NewTestDB(t)
		db := store.UnsDB()
		require.NoError(t, repo.SaveGlobalStorage(db, repo.GlobalStoragePolicy{ID: "edge", CenterID: "qa-center", Mode: "both", Revision: 1}))
		require.NoError(t, repo.SaveStorageSyncScope(db, repo.StorageSyncScope{ID: "edge", Mode: "all", CollectionIDs: []string{}, Revision: 1}))

		m := &Management{uns: unsv2.New(unsmeta.New(), nil)}
		appID := uuid.NewString()
		b := multiTableCloudBundle(t)

		productsID := cloudResourceID(appID, "collection", "products")
		sitesID := cloudResourceID(appID, "collection", "sites")
		emptyID := cloudResourceID(appID, "collection", "empty_logs")
		targets := map[string]string{
			productsID: uuid.NewString(),
			sitesID:    uuid.NewString(),
		}
		var resolved []string
		m.BindInitialStorageTarget(func(centerID, collectionID string) (string, error) {
			require.Equal(t, "qa-center", centerID)
			resolved = append(resolved, collectionID)
			target, ok := targets[collectionID]
			require.True(t, ok, "unexpected target resolution for %s", collectionID)
			return target, nil
		})

		require.NoError(t, m.provisionDefinition(ctx, InstallRequest{AppID: appID}, b))
		require.ElementsMatch(t, []string{productsID, sitesID}, resolved)

		for id, want := range map[string]int64{productsID: 4, sitesID: 8, emptyID: 0} {
			var count int64
			require.NoError(t, db.Model(&repo.UnsRecord{}).Where("collection_id = ?", id).Count(&count).Error)
			require.Equal(t, want, count, "collection %s record count", id)
		}

		var queued []repo.OutboxEvent
		require.NoError(t, db.Table("uns_collection_storage_outbox").Order("id").Find(&queued).Error)
		require.Len(t, queued, 1+4+1+8, "expected 1 definition + 4 records + 1 definition + 8 records, none for empty table")

		byAggregate := map[string][]repo.OutboxEvent{}
		for _, ev := range queued {
			byAggregate[ev.AggregateID] = append(byAggregate[ev.AggregateID], ev)
		}
		require.Len(t, byAggregate, 2, "each non-empty table must have its own FIFO aggregate")

		seenCollections := map[string]int{}
		for aggID, events := range byAggregate {
			require.Equal(t, repo.CollectionStorageDefinitionAggregate, events[0].AggregateType)
			var def repo.CollectionStorageDelivery
			require.NoError(t, json.Unmarshal(events[0].Payload, &def))
			require.Equal(t, "definition", def.Kind)
			require.Equal(t, "qa-center", def.Policy.CenterID)
			require.Equal(t, targets[def.Policy.CollectionID], def.Policy.TargetCollectionID)

			for _, recEvent := range events[1:] {
				require.Equal(t, aggID, recEvent.AggregateID)
				var delivery repo.CollectionStorageDelivery
				require.NoError(t, json.Unmarshal(recEvent.Payload, &delivery))
				require.Equal(t, "create", delivery.Kind)
				require.Equal(t, def.Policy.CollectionID, delivery.Policy.CollectionID)
				require.Equal(t, "qa-center", delivery.Policy.CenterID)
				require.Equal(t, def.Policy.TargetCollectionID, delivery.Policy.TargetCollectionID)
			}
			seenCollections[def.Policy.CollectionID] = len(events) - 1
		}
		require.Equal(t, map[string]int{productsID: 4, sitesID: 8}, seenCollections)
	})

	t.Run("center or standalone local mode succeeds without initial storage target binding", func(t *testing.T) {
		store, _ := testkit.NewTestDB(t)
		db := store.UnsDB()
		m := &Management{uns: unsv2.New(unsmeta.New(), nil)}
		appID := uuid.NewString()
		b := multiTableCloudBundle(t)

		require.NoError(t, m.provisionDefinition(ctx, InstallRequest{AppID: appID}, b))

		for key, want := range map[string]int64{"products": 4, "sites": 8, "empty_logs": 0} {
			var count int64
			require.NoError(t, db.Model(&repo.UnsRecord{}).Where("collection_id = ?", cloudResourceID(appID, "collection", key)).Count(&count).Error)
			require.Equal(t, want, count)
		}
		var outboxCount int64
		require.NoError(t, db.Table("uns_collection_storage_outbox").Count(&outboxCount).Error)
		require.Zero(t, outboxCount)
	})

	t.Run("member node without bound initial storage target fails closed and rolls back", func(t *testing.T) {
		store, _ := testkit.NewTestDB(t)
		db := store.UnsDB()
		require.NoError(t, repo.SaveGlobalStorage(db, repo.GlobalStoragePolicy{ID: "edge", CenterID: "qa-center", Mode: "both", Revision: 1}))
		require.NoError(t, repo.SaveStorageSyncScope(db, repo.StorageSyncScope{ID: "edge", Mode: "all", CollectionIDs: []string{}, Revision: 1}))

		m := &Management{uns: unsv2.New(unsmeta.New(), nil)}
		appID := uuid.NewString()
		b := multiTableCloudBundle(t)

		err := m.provisionDefinition(ctx, InstallRequest{AppID: appID}, b)
		require.ErrorIs(t, err, repo.ErrStorageDefinitionPending)

		var recordCount, outboxCount, metaCount int64
		require.NoError(t, db.Model(&repo.UnsRecord{}).Count(&recordCount).Error)
		require.Zero(t, recordCount)
		require.NoError(t, db.Table("uns_collection_storage_outbox").Count(&outboxCount).Error)
		require.Zero(t, outboxCount)
		require.NoError(t, db.Model(&repo.UnsMeta{}).Where("kind = 'collection' AND id IN ?", []string{
			cloudResourceID(appID, "collection", "products"),
			cloudResourceID(appID, "collection", "sites"),
			cloudResourceID(appID, "collection", "empty_logs"),
		}).Count(&metaCount).Error)
		require.Zero(t, metaCount)
	})

	t.Run("member node multi-batch >100 records queues single definition and re-import skips when created is false", func(t *testing.T) {
		store, _ := testkit.NewTestDB(t)
		db := store.UnsDB()
		require.NoError(t, repo.SaveGlobalStorage(db, repo.GlobalStoragePolicy{ID: "edge", CenterID: "qa-center", Mode: "both", Revision: 1}))
		require.NoError(t, repo.SaveStorageSyncScope(db, repo.StorageSyncScope{ID: "edge", Mode: "all", CollectionIDs: []string{}, Revision: 1}))

		var ndjson strings.Builder
		const totalRecords = 125
		for i := 1; i <= totalRecords; i++ {
			fmt.Fprintf(&ndjson, "{\"id\":\"row-%03d\",\"data\":{\"value\":%d}}\n", i, i)
		}
		bundle, err := InspectBundle(writeCloudTestZip(t, map[string]string{
			"meta.json":     `{"name":"Large Batch App","appId":"large-batch-app"}`,
			"artifact.toml": "[[services]]\n[services.production.run]\nargs=['node','server.mjs']\n[static]\nurl_prefixes=['/assets/']\n",
			"package.json":  `{"name":"large-batch-app"}`,
			"server.mjs":    "console.log('ok');",
			"tier0-collections/manifest.json": fmt.Sprintf(`{
				"formatVersion": 1,
				"source": {"workspaceId": "cloud-ws", "appId": "large-batch-app"},
				"collections": [
					{"collectionId": "readings", "file": "readings.ndjson", "ownerAppId": "large-batch-app", "ownedBySourceApp": true, "alias": "readings", "name": "Readings", "directoryPath": ["Batch"], "recordSchema": {"type": "object", "properties": {"value": {"type": "number"}}, "required": ["value"], "additionalProperties": false}, "recordCount": %d, "exportedCount": %d, "truncated": false}
				]
			}`, totalRecords, totalRecords),
			"tier0-collections/readings.ndjson": ndjson.String(),
		}))
		require.NoError(t, err)

		m := &Management{uns: unsv2.New(unsmeta.New(), nil)}
		appID := uuid.NewString()
		collectionID := cloudResourceID(appID, "collection", "readings")
		targetID := uuid.NewString()
		resolveCalls := 0
		m.BindInitialStorageTarget(func(centerID, cid string) (string, error) {
			require.Equal(t, "qa-center", centerID)
			require.Equal(t, collectionID, cid)
			resolveCalls++
			return targetID, nil
		})

		// First install: 125 records split into 2 Apply batches (100 + 25),
		// must enqueue exactly 1 definition followed by 125 creates under one AggregateID.
		require.NoError(t, m.provisionDefinition(ctx, InstallRequest{AppID: appID}, bundle))
		require.Equal(t, 1, resolveCalls, "multi-batch collection must resolve initial storage target once")

		var recordCount int64
		require.NoError(t, db.Model(&repo.UnsRecord{}).Where("collection_id = ?", collectionID).Count(&recordCount).Error)
		require.EqualValues(t, totalRecords, recordCount)

		var queued []repo.OutboxEvent
		require.NoError(t, db.Table("uns_collection_storage_outbox").Order("id").Find(&queued).Error)
		require.Len(t, queued, 1+totalRecords, "expected exactly 1 definition + 125 record creates")
		require.Equal(t, repo.CollectionStorageDefinitionAggregate, queued[0].AggregateType)

		var def repo.CollectionStorageDelivery
		require.NoError(t, json.Unmarshal(queued[0].Payload, &def))
		require.Equal(t, "definition", def.Kind)
		require.Equal(t, targetID, def.Policy.TargetCollectionID)

		for i, ev := range queued[1:] {
			require.Equal(t, queued[0].AggregateID, ev.AggregateID, "record event %d must share FIFO aggregate", i)
			var delivery repo.CollectionStorageDelivery
			require.NoError(t, json.Unmarshal(ev.Payload, &delivery))
			require.Equal(t, "create", delivery.Kind)
			require.Equal(t, collectionID, delivery.Policy.CollectionID)
			require.Equal(t, targetID, delivery.Policy.TargetCollectionID)
		}

		// Re-import (created == false): must skip WithInitialCollectionStorage and record replay.
		resolveCalls = 0
		require.NoError(t, m.provisionDefinition(ctx, InstallRequest{AppID: appID}, bundle))
		require.Zero(t, resolveCalls, "re-import with created==false must not call initialStorageTarget")

		var outboxAfter int64
		require.NoError(t, db.Table("uns_collection_storage_outbox").Count(&outboxAfter).Error)
		require.EqualValues(t, 1+totalRecords, outboxAfter, "re-import must not enqueue duplicate definition or record events")

		require.NoError(t, db.Model(&repo.UnsRecord{}).Where("collection_id = ?", collectionID).Count(&recordCount).Error)
		require.EqualValues(t, totalRecords, recordCount)
	})
}
