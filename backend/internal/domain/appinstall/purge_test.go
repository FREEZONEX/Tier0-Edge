package appinstall

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/unsmeta"
	"backend/internal/domain/unsv2"
	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestOwnedCollectionTrashRestoreAndPurge(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	actor := contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{"uns.read": {}, "uns.write": {}, "uns.delete": {}, "uns.app.manage": {}}}
	ctx := contextx.WithSubject(context.Background(), actor)
	uns := unsv2.New(unsmeta.New(), func(context.Context, contextx.Subject) (contextx.Subject, error) { return actor, nil })
	root := t.TempDir()
	m := &Management{root: root, credentials: &Credentials{root: root}, uns: uns, installLocks: map[string]*sync.Mutex{}}
	id := uuid.NewString()
	bundle := cloudTestBundle(t, false)
	// Two explicitly owned snapshots and one shared snapshot all carry actual data.
	first := bundle.CloudCollections.Collections[0]
	first.SampleSchema = first.RecordSchema
	bundle.CloudCollections.Collections[0] = first
	second := first
	second.CollectionID, second.Name, second.Alias = "independent", "Independent", "independent"
	shared := first
	shared.CollectionID, shared.Name, shared.Alias, shared.OwnedBySourceApp = "shared", "Shared", "shared", false
	shared.DirectoryPath = nil
	bundle.CloudCollections.Collections = append(bundle.CloudCollections.Collections, second, shared)
	require.NoError(t, m.provisionDefinition(ctx, InstallRequest{AppID: id}, bundle))
	col := func(key string) string { return cloudResourceID(id, "collection", key) }
	meta := repo.NewUnsMetaRepo(ctx)
	row := func(kind, key string) repo.UnsMeta {
		v, err := meta.Get(ctx, key, true, kind)
		require.NoError(t, err)
		return v
	}
	own := col(first.CollectionID)
	_, err := unsmeta.New().AppendSamples(ctx, own, []unsmeta.SampleInput{{RecordID: "original-id", Time: time.Now().UnixMilli(), Data: map[string]any{"value": 7}}})
	require.NoError(t, err)
	// A separate Namespace archive predates the App archive.
	_, err = unsmeta.New().State(ctx, col("independent"), row("collection", col("independent")).Revision, false, "collection")
	require.NoError(t, err)
	_, err = m.Purge(ctx, id, row("app", id).Revision, "")
	require.ErrorIs(t, err, repo.ErrConflict)
	folder := cloudResourceID(id, "directory", "Factory")
	rootFolder := cloudResourceID(id, "root-directory", "")
	sharedRow := row("collection", col("shared"))
	_, err = unsmeta.New().State(ctx, sharedRow.ID, sharedRow.Revision, false, "collection")
	require.NoError(t, err)
	impact, err := m.TrashImpact(ctx, id)
	require.NoError(t, err)
	require.Len(t, impact.Collections, 2)
	insertRef := func(kind, doc string) string {
		ref := uuid.NewString()
		require.NoError(t, store.UnsDB().Create(&repo.UnsMeta{Kind: kind, ID: ref, Data: json.RawMessage(doc), Revision: 1}).Error)
		return ref
	}
	topic, err := unsmeta.New().Save(ctx, "", "topic", 0, unsmeta.Document{Name: "Readings view", ViewMode: "records", CollectionID: own})
	require.NoError(t, err)
	otherApp := insertRef("app", `{"name":"Reader","collections":[{"collectionId":"`+own+`"}]}`)
	source := insertRef("source", `{"name":"Collector","config":{"streams":{"ua":{"target":{"collectionId":"`+own+`"}}}}}`)
	stream := insertRef("stream", `{"name":"Processor","activeVersion":"3","draftManifest":{"topics":[{"collectionId":"`+own+`","location":"cloud"}]}}`)
	insertRef("source_plan", `{"streamId":"`+stream+`","release":3,"programManifest":{"_unsBindings":[{"collectionId":"`+own+`"}]}}`)
	require.ErrorContains(t, m.SetTrashed(ctx, id, row("app", id).Revision, true, impact.Digest), "impact changed")
	impact, err = m.TrashImpact(ctx, id)
	require.NoError(t, err)
	refs := map[string]string{}
	for _, c := range impact.Collections {
		require.Equal(t, c.ID == col("independent"), c.Archived)
		for _, ref := range c.References {
			require.Equal(t, own, c.ID)
			refs[ref.Kind] = ref.ID
		}
	}
	require.Equal(t, map[string]string{"topic": topic.ID, "app": otherApp, "source": source, "stream": stream}, refs)
	require.NoError(t, m.SetTrashed(ctx, id, row("app", id).Revision, true, impact.Digest))
	require.NotZero(t, row("directory", folder).DeletedAt)
	require.Zero(t, row("directory", rootFolder).DeletedAt)
	for _, v := range []repo.UnsMeta{row("directory", folder), row("collection", own), row("collection", col("independent"))} {
		_, err = unsmeta.New().State(ctx, v.ID, v.Revision, true, v.StorageKind)
		require.ErrorIs(t, err, unsmeta.ErrAppTrashed)
		for _, dry := range []bool{false, true} {
			raw, _ := json.Marshal(map[string]any{"kind": v.StorageKind, "ids": []string{v.ID}, "dryRun": dry})
			_, err = uns.Execute(ctx, "metadataPurge", raw)
			var fault *unsv2.Fault
			require.ErrorAs(t, err, &fault)
			require.Equal(t, "NAMESPACE_APP_TRASHED", fault.Reason)
		}
	}
	require.NotZero(t, row("collection", own).DeletedAt)
	require.Equal(t, sharedRow.ID, row("collection", col("shared")).ID)
	require.NotZero(t, row("collection", col("shared")).DeletedAt)
	conflict, err := unsmeta.New().Save(ctx, uuid.NewString(), "folder", 0, unsmeta.Document{Name: "Factory", ParentID: rootFolder})
	require.NoError(t, err)
	require.Error(t, m.SetTrashed(ctx, id, row("app", id).Revision, false, ""))
	require.NotZero(t, row("collection", own).DeletedAt)
	require.NotZero(t, row("directory", folder).DeletedAt)
	_, err = unsmeta.New().State(ctx, conflict.ID, conflict.Revision, false, "directory")
	require.NoError(t, err)
	require.NoError(t, m.SetTrashed(ctx, id, row("app", id).Revision, false, ""))
	require.Zero(t, row("directory", folder).DeletedAt)
	require.Zero(t, row("collection", own).DeletedAt)
	require.NotZero(t, row("collection", col("independent")).DeletedAt)
	stale := row("app", id).Revision
	require.NoError(t, m.SetTrashed(ctx, id, stale, true, ""))
	_, err = m.Purge(ctx, id, stale, "")
	require.ErrorIs(t, err, repo.ErrConflict)
	denied := contextx.WithSubject(ctx, contextx.Subject{UserID: 1, AuthType: "session"})
	_, err = m.TrashImpact(denied, id)
	require.Error(t, err)
	_, err = m.Purge(denied, id, row("app", id).Revision, "")
	require.Error(t, err)
	require.NoError(t, os.Mkdir(filepath.Join(root, id), 0700))
	// A credential read failure after acceptance leaves the receipt and prevents a partial restore.
	credential := filepath.Join(root, id, "credential.enc")
	require.NoError(t, os.Mkdir(credential, 0700))
	_, err = m.Purge(ctx, id, row("app", id).Revision, "")
	require.Error(t, err)
	require.NotNil(t, row("app", id).NativePurgeJobs)
	require.ErrorIs(t, m.SetTrashed(ctx, id, row("app", id).Revision, false, ""), repo.ErrConflict)
	require.NoError(t, os.Remove(credential))
	jobs, err := m.Purge(ctx, id, row("app", id).Revision, "")
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	_, err = os.Stat(filepath.Join(root, id))
	require.True(t, os.IsNotExist(err))
	_, err = meta.Get(ctx, id, true, "app")
	require.ErrorIs(t, err, repo.ErrNotFound)
	uns.Start(ctx)
	t.Cleanup(uns.Close)
	require.Eventually(t, func() bool {
		task, e := meta.Get(ctx, jobs[0], true, "task")
		var j struct{ Status string }
		return e == nil && json.Unmarshal(task.Data, &j) == nil && j.Status == "succeeded"
	}, 15*time.Second, 100*time.Millisecond)
	_, err = meta.Get(ctx, folder, true, "directory")
	require.ErrorIs(t, err, repo.ErrNotFound)
	require.Zero(t, row("directory", rootFolder).DeletedAt)
	require.Empty(t, row("directory", rootFolder).NativeOwnerApp)
	for _, key := range []string{own, col("independent")} {
		_, err = meta.Get(ctx, key, true, "collection")
		require.ErrorIs(t, err, repo.ErrNotFound)
		var count int64
		require.NoError(t, store.DB().Table("uns_record").Where("collection_id=?", key).Count(&count).Error)
		require.Zero(t, count)
		require.NoError(t, store.DB().Table("uns_sample").Where("collection_id=?", key).Count(&count).Error)
		require.Zero(t, count)
	}
	require.Equal(t, sharedRow.ID, row("collection", col("shared")).ID)
	require.NotZero(t, row("collection", col("shared")).DeletedAt)
	var count int64
	require.NoError(t, store.DB().Table("uns_record").Where("collection_id=?", col("shared")).Count(&count).Error)
	require.Positive(t, count)
}

func TestNativePackageOwnershipAndLegacyRecovery(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	actor := contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{"uns.read": {}, "uns.write": {}, "uns.delete": {}, "uns.app.manage": {}}}
	ctx := contextx.WithSubject(context.Background(), actor)
	m := &Management{uns: unsv2.New(unsmeta.New(), nil)}
	id := uuid.NewString()
	doc := CollectionDefinition{Name: "Private", RecordSchema: &unsmeta.Schema{Type: "object"}}
	b := Bundle{Name: "Local app", Metadata: &BundleMetadata{SchemaVersion: 1, Namespace: "local", Collections: []BundleCollection{
		{Key: "private", Alias: "private", OwnedByApp: true, Permissions: []string{"record:read"}, Definition: doc},
		{Key: "shared", Alias: "shared", Permissions: []string{"record:read"}, Definition: CollectionDefinition{Name: "Shared", RecordSchema: doc.RecordSchema}},
	}}}
	require.NoError(t, m.provisionDefinition(ctx, InstallRequest{AppID: id}, b))
	require.NoError(t, m.provisionDefinition(ctx, InstallRequest{AppID: id}, b))
	var count int64
	db := store.UnsDB()
	require.NoError(t, db.Table("uns_meta").Where("native_owner_app=?", id).Count(&count).Error)
	require.EqualValues(t, 1, count)
	cloudID := uuid.NewString()
	cloud := cloudTestBundle(t, false)
	require.NoError(t, m.provisionDefinition(ctx, InstallRequest{AppID: cloudID}, cloud))
	target := cloudResourceID(cloudID, "collection", cloud.CloudCollections.Collections[0].CollectionID)
	// Simulate a legacy row and its recorded successful installation.
	require.NoError(t, db.Table("uns_meta").Where("kind='collection' AND id=?", target).Updates(map[string]any{"native_owner_app": nil, "native_app_alias": nil}).Error)
	manifest, err := json.Marshal(cloud)
	require.NoError(t, err)
	require.NoError(t, store.DB().Create(&repo.AppInstallation{AppID: cloudID, ReleaseID: uuid.NewString(), Manifest: manifest, DesiredState: "stopped", Status: "stopped", Stage: "ready", CreatedAt: 1, UpdatedAt: 1}).Error)
	rootID := cloudResourceID(cloudID, "root-directory", "")
	folderID := cloudResourceID(cloudID, "directory", "Factory")
	require.NoError(t, db.Table("uns_meta").Where("kind='directory' AND id IN ?", []string{rootID, folderID}).Update("native_owner_app", nil).Error)
	require.NoError(t, db.Exec("UPDATE uns_meta SET deleted_at=5000 WHERE kind='app' AND id=?", cloudID).Error)
	require.NoError(t, recoverCollectionOwners(ctx))
	var migrated []repo.UnsMeta
	require.NoError(t, db.Where("kind='directory' AND native_owner_app=?", cloudID).Order("id").Find(&migrated).Error)
	require.Len(t, migrated, 2)
	for _, row := range migrated {
		require.EqualValues(t, 5000, row.DeletedAt)
		require.Equal(t, row.Revision, row.NativeAppTrashRevision)
	}
	require.NoError(t, recoverCollectionOwners(ctx))
	var again []repo.UnsMeta
	require.NoError(t, db.Where("kind='directory' AND native_owner_app=?", cloudID).Order("id").Find(&again).Error)
	require.Equal(t, migrated, again)

	require.NoError(t, db.Table("uns_meta").Where("kind='collection' AND id=? AND native_owner_app=?", target, cloudID).Count(&count).Error)
	require.EqualValues(t, 1, count)
	// A newly created row with the same ID is ineligible for migration.
	require.NoError(t, db.Table("uns_meta").Where("kind='collection' AND id=?", target).Update("native_owner_app", "").Error)
	require.NoError(t, recoverCollectionOwners(ctx))
	require.NoError(t, db.Table("uns_meta").Where("kind='collection' AND id=? AND native_owner_app=''", target).Count(&count).Error)
	require.EqualValues(t, 1, count)
}

// A data identity is an App definition with grants and keys but no installed
// runtime. It leaves through the same trash as an installed App: trashing
// suspends its keys, restoring resumes them, and permanent deletion retires
// the keys and removes the definition while the granted Collection stays.
func TestDataIdentityTrashRestoreAndPurge(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	keys := map[string]struct{}{"uns.read": {}, "uns.write": {}, "uns.delete": {}, "uns.app.manage": {}, "uns.app.credentials": {}}
	actor := contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: keys}
	ctx := contextx.WithSubject(context.Background(), actor)
	uns := unsv2.New(unsmeta.New(), func(context.Context, contextx.Subject) (contextx.Subject, error) { return actor, nil })
	root := t.TempDir()
	m := &Management{root: root, credentials: &Credentials{root: root}, uns: uns, installLocks: map[string]*sync.Mutex{}}
	const id, collection = "line-reporting", "line-readings"
	execute := func(operation, body string) any {
		t.Helper()
		out, err := uns.Execute(ctx, operation, []byte(body))
		require.NoError(t, err, operation)
		return out
	}
	execute("metadataInsertOne", `{"kind":"collection","id":"`+collection+`","data":{"name":"Line readings","recordSchema":{"type":"object","properties":{"value":{"type":"number"}}}}}`)
	execute("appCreate", `{"dryRun":false,"items":[{"id":"`+id+`","name":"Line reporting"}]}`)
	execute("appGrantsUpdate", `{"dryRun":false,"items":[{"id":"`+id+`","expectedRevision":1,"collections":[{"alias":"readings","collectionId":"`+collection+`","permissions":["record:read"]}]}]}`)
	issued := execute("appKeyCreate", `{"appId":"`+id+`","name":"reporting"}`).(unsv2.AppKeyCreated)
	appKey := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, AuthType: "apiKey", KeyType: "app", APIKeyID: 1, APIKeyAppID: id, APIKeyUsageType: repo.APIKeyUsageAppData, ResourceKeys: keys})
	read := func() error {
		_, err := uns.Execute(appKey, "recordFind", []byte(`{"collectionId":"`+collection+`"}`))
		return err
	}
	revision := func() int64 {
		t.Helper()
		row, err := repo.NewUnsMetaRepo(ctx).Get(ctx, id, true, "app")
		require.NoError(t, err)
		return row.Revision
	}
	trashed := func() []string {
		t.Helper()
		out, err := m.Catalog(ctx, true, false)
		require.NoError(t, err)
		ids := []string{}
		for _, item := range out.(map[string]any)["items"].([]map[string]any) {
			ids = append(ids, item["appId"].(string))
		}
		return ids
	}
	require.NoError(t, read())
	viewer := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{"uns.app.read": {}}})
	require.Error(t, m.SetTrashed(viewer, id, revision(), true, ""))
	impact, err := m.TrashImpact(ctx, id)
	require.NoError(t, err)
	require.Empty(t, impact.Collections, "a granted Collection is not owned by the identity")
	_, err = m.Purge(ctx, id, revision(), impact.Digest)
	require.ErrorIs(t, err, repo.ErrConflict, "permanent deletion requires the trash first")
	require.NoError(t, m.SetTrashed(ctx, id, revision(), true, impact.Digest))
	require.Equal(t, []string{id}, trashed())
	require.Error(t, read(), "a trashed identity cannot read")
	require.NoError(t, m.SetTrashed(ctx, id, revision(), false, ""))
	require.Empty(t, trashed())
	require.NoError(t, read())
	require.NoError(t, m.SetTrashed(ctx, id, revision(), true, impact.Digest))
	jobs, err := m.Purge(ctx, id, revision(), impact.Digest)
	require.NoError(t, err)
	require.Empty(t, jobs)
	_, err = repo.NewUnsMetaRepo(ctx).Get(ctx, id, true, "app")
	require.ErrorIs(t, err, repo.ErrNotFound)
	require.Error(t, read())
	_, err = repo.NewAPIKeyRepo(store).ValidateAPIKeyDetail(ctx, issued.APIKey)
	require.Error(t, err, "issued keys are retired")
	_, err = repo.NewUnsMetaRepo(ctx).Get(ctx, collection, false, "collection")
	require.NoError(t, err, "the granted Collection is kept")
}
