// 验证 App Stream 管理复用当前主体资源，运行 App、受限 MCP 与无身份凭据不能管理授权。
package unsv2

import (
	"context"
	"encoding/json"
	"testing"

	"backend/internal/contextx"
	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"backend/internal/runtimeenv"
	"backend/internal/testkit"
	"github.com/google/uuid"
	assert "github.com/stretchr/testify/require"
)

func TestAppEnsureProvisionsOnlyItsOwnCollections(t *testing.T) {
	deployment := runtimeenv.BuildDeployment
	runtimeenv.BuildDeployment = runtimeenv.Native
	t.Cleanup(func() { runtimeenv.BuildDeployment = deployment })
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	appID := uuid.NewString()
	app := AppData{Header: Header{SchemaVersion: 1, Name: "Runtime test"}, Status: "active",
		Entry: &AppEntry{BasePath: "/apps/" + appID, Path: "/"}, Collections: []Grant{}}
	raw, err := json.Marshal(app)
	assert.NoError(t, err)
	assert.NoError(t, store.UnsDB().Create(&repo.UnsMeta{Kind: "app", ID: appID, Data: raw, Revision: 1}).Error)
	assert.NoError(t, store.CommonDB().Create(&repo.AppInstallation{AppID: appID, ReleaseID: uuid.NewString(), Manifest: json.RawMessage(`{}`),
		DesiredState: "running", Status: "running", Stage: "ready", CreatedAt: 1, UpdatedAt: 1}).Error)
	key, _, err := repo.NewAPIKeyRepo(ctx).CreateAppDataKey(ctx, "runtime provision", appID, 1, 1, []string{"uns.read", "uns.write"})
	assert.NoError(t, err)
	resources := map[string]struct{}{"uns.read": {}, "uns.write": {}}
	ctx = contextx.WithSubject(ctx, contextx.Subject{UserID: 1, AuthType: "apiKey", APIKeyID: key.ID, KeyType: "app",
		APIKeyUsageType: repo.APIKeyUsageAppData, APIKeyAppID: appID, ResourceKeys: resources})
	metaService := unsmeta.New()
	service := New(metaService, func(_ context.Context, subject contextx.Subject) (contextx.Subject, error) { return subject, nil })
	schema := &unsmeta.Schema{Type: "object", AdditionalProperties: new(bool), Properties: map[string]unsmeta.Schema{"amount": {Type: "integer"}}}
	input := AppCollectionDeclaration{Alias: "orders", Name: "Orders", DirectoryPath: []string{"Warehouse"}, RecordSchema: schema}
	call := func(dryRun bool, declarations ...AppCollectionDeclaration) ([]map[string]any, error) {
		raw, err := json.Marshal(map[string]any{"appId": appID, "dryRun": dryRun, "collections": declarations})
		assert.NoError(t, err)
		response, err := service.Execute(ctx, "appCollectionsEnsure", raw)
		if err != nil {
			return nil, err
		}
		return response.(map[string]any)["results"].([]map[string]any), nil
	}
	results, err := call(true, input)
	assert.NoError(t, err)
	assert.Equal(t, "created", results[0]["status"])
	assert.Nil(t, results[0]["collectionId"])
	id := runtimeAppCollectionResourceID(appID, "collection", "orders")
	_, err = repo.NewUnsMetaRepo(ctx).Get(ctx, id, true, "collection")
	assert.ErrorIs(t, err, repo.ErrNotFound)
	results, err = call(false, input)
	assert.NoError(t, err)
	assert.Equal(t, "created", results[0]["status"])
	assert.Equal(t, id, results[0]["collectionId"])
	_, err = metaService.SaveRecord(ctx, id, "seed", 0, map[string]any{"amount": 9})
	assert.NoError(t, err)
	results, err = call(false, input)
	assert.NoError(t, err)
	assert.Equal(t, "unchanged", results[0]["status"])
	wider := *schema
	wider.Properties = map[string]unsmeta.Schema{"amount": {Type: "integer"}, "note": {Type: "string"}}
	input.RecordSchema = &wider
	input.Indexes = []unsmeta.IndexSpec{{Path: "note"}}
	results, err = call(false, input)
	if fault, ok := err.(*Fault); ok {
		t.Logf("collection widening failure details: %v", fault.Details)
	}
	assert.NoError(t, err)
	assert.Equal(t, "widened", results[0]["status"])
	stored, err := repo.NewUnsMetaRepo(ctx).Record(ctx, id, "seed")
	assert.NoError(t, err)
	assert.JSONEq(t, `{"amount":9}`, string(stored.Data))
	response, err := service.Execute(ctx, "dataAppContext", []byte(`{}`))
	assert.NoError(t, err)
	view := response.(AppContext)
	assert.Equal(t, "ready", view.DataState)
	assert.Equal(t, SyncItems, view.Limits.Transaction.MaxItems)
	assert.Equal(t, []string{"Warehouse"}, view.Collections[0].DirectoryPath)
	assert.Equal(t, appID, view.Collections[0].OwnerAppID)
	replacement, err := json.Marshal(map[string]any{"alias": "orders", "recordSchema": schema, "indexes": []unsmeta.IndexSpec{}, "expectedRevision": results[0]["revision"]})
	assert.NoError(t, err)
	response, err = service.Execute(ctx, "appCollectionsSchemaReplace", replacement)
	assert.NoError(t, err)
	assert.Equal(t, "narrowed", response.(map[string]any)["status"])
	results, err = call(false, input)
	assert.NoError(t, err)
	assert.Equal(t, "unchanged", results[0]["status"])
	assert.Contains(t, results[0]["ignored"], map[string]any{"path": "note", "reason": "RETIRED_PATH", "message": "Index on a retired field is ignored"})
	assert.NoError(t, store.UnsDB().Exec("UPDATE uns_meta SET data=jsonb_set(data,'{collections}','[]'::jsonb),revision=revision+1 WHERE kind='app' AND id=?", appID).Error)
	_, err = call(false, input)
	var fault *Fault
	assert.ErrorAs(t, err, &fault)
	assert.Equal(t, "APP_GRANT_REVOKED", fault.Code)
}

func TestAppOwnedCollectionListAuthorityAndOwnership(t *testing.T) {
	nativeEdgeTestProduct(t)
	store, _ := testkit.NewTestDB(t)
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{"uns.read": {}}})
	service := New(unsmeta.New(), nil)
	appID, otherApp := uuid.NewString(), uuid.NewString()
	activeID, sharedID, externalID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	archivedID := uuid.NewSHA1(uuid.NameSpaceOID, []byte("native-cloud-import/"+appID+"/collection/source-archived")).String()
	schema := &unsmeta.Schema{Type: "object"}
	appData := AppData{Header: Header{SchemaVersion: 1, Name: "Owned list"}, Status: "active", Collections: []Grant{{Alias: "active", CollectionID: activeID, Permissions: []string{"record:read"}}, {Alias: "shared", CollectionID: sharedID, Permissions: []string{"record:read"}}}}
	appRaw, err := json.Marshal(appData)
	assert.NoError(t, err)
	assert.NoError(t, store.UnsDB().Create(&repo.UnsMeta{Kind: "app", ID: appID, Data: appRaw, Revision: 1}).Error)
	for _, c := range []struct {
		id, owner string
		archived  int64
	}{{activeID, appID, 0}, {archivedID, appID, 123}, {sharedID, "", 0}, {externalID, otherApp, 0}} {
		doc, err := json.Marshal(unsmeta.Document{SchemaVersion: 1, Name: c.id, RecordSchema: schema})
		assert.NoError(t, err)
		assert.NoError(t, store.UnsDB().Create(&repo.UnsMeta{Kind: "collection", ID: c.id, Data: doc, Revision: 7, DeletedAt: c.archived}).Error)
		assert.NoError(t, store.UnsDB().Exec("UPDATE uns_meta SET native_owner_app=? WHERE kind='collection' AND id=?", c.owner, c.id).Error)
	}
	manifest := json.RawMessage(`{"cloudCollections":{"collections":[{"collectionId":"source-archived","alias":"archived"}]}}`)
	assert.NoError(t, store.CommonDB().Create(&repo.AppInstallation{AppID: appID, Manifest: manifest, DesiredState: "stopped", Status: "stopped", Stage: "ready", CreatedAt: 1, UpdatedAt: 1}).Error)
	request, err := json.Marshal(map[string]any{"appId": appID})
	assert.NoError(t, err)
	value, err := service.appCollectionsList(ctx, request)
	assert.NoError(t, err)
	items := value.(map[string]any)["collections"].([]map[string]any)
	assert.Len(t, items, 2, "granted shared and foreign-owned Collections are excluded")
	assert.Equal(t, "active", items[0]["alias"])
	assert.Equal(t, false, items[0]["archived"])
	assert.EqualValues(t, 7, items[0]["revision"])
	assert.Equal(t, "archived", items[1]["alias"], "retained install evidence resolves an archived Collection without a grant")
	assert.Equal(t, true, items[1]["archived"])
	assert.Empty(t, items[1]["indexStatus"])
	for _, actor := range []contextx.Subject{
		{UserID: 1, AuthType: "apiKey", KeyType: "app", APIKeyUsageType: repo.APIKeyUsageAppData, APIKeyAppID: appID},
		{UserID: 1, AuthType: "session", MCPRestricted: true},
	} {
		actor.ResourceKeys = map[string]struct{}{"uns.read": {}}
		_, err := service.appCollectionsList(contextx.WithSubject(context.Background(), actor), request)
		assert.Error(t, err)
	}
	key := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, AuthType: "apiKey", KeyType: "app", APIKeyUsageType: repo.APIKeyUsageAppData, APIKeyAppID: appID, ResourceKeys: map[string]struct{}{"uns.read": {}}})
	ensure, err := json.Marshal(map[string]any{"appId": appID, "dryRun": true, "collections": []AppCollectionDeclaration{{Alias: "active", Name: "Active", RecordSchema: schema}}})
	assert.NoError(t, err)
	resolved, err := service.appCollectionsEnsure(key, ensure)
	assert.NoError(t, err)
	result := resolved.(map[string]any)["results"].([]map[string]any)[0]
	assert.Equal(t, "unchanged", result["status"])
	assert.EqualValues(t, 7, result["revision"])
	assert.Empty(t, result["indexStatus"])
	assert.NoError(t, store.UnsDB().Exec("UPDATE uns_meta SET data=jsonb_set(data,'{collections}','[]'::jsonb) WHERE kind='app' AND id=?", appID).Error)
	_, err = service.appCollectionsList(ctx, request)
	var fault *Fault
	assert.ErrorAs(t, err, &fault)
	assert.Equal(t, "UNSUPPORTED_CAPABILITY", fault.Code, "missing alias evidence must never become a guessed display-name alias")
}

func TestAppStreamManagerUsesOwnAuthority(t *testing.T) {
	nativeEdgeTestProduct(t)
	for _, tc := range []struct {
		name    string
		actor   contextx.Subject
		allowed bool
	}{
		{"session", contextx.Subject{UserID: 1, AuthType: "session"}, true},
		{"personal", contextx.Subject{UserID: 1, AuthType: "apiKey", APIKeyID: 1, KeyType: "personal", APIKeyPermission: repo.APIKeyPermissionFull}, true},
		{"agent", contextx.Subject{UserID: 1, AuthType: "apiKey", APIKeyID: 1, KeyType: "agent", APIKeyPermission: repo.APIKeyPermissionFull}, true},
		{"service without user", contextx.Subject{AuthType: "apiKey", APIKeyID: 1, KeyType: "service", APIKeyPermission: repo.APIKeyPermissionFull}, true},
		{"personal without user", contextx.Subject{AuthType: "apiKey", APIKeyID: 1, KeyType: "personal", APIKeyPermission: repo.APIKeyPermissionFull}, false},
		{"service readonly", contextx.Subject{AuthType: "apiKey", APIKeyID: 1, KeyType: "service", APIKeyPermission: repo.APIKeyPermissionRead}, false},
		{"App runtime", contextx.Subject{AuthType: "apiKey", APIKeyID: 1, KeyType: "app", APIKeyUsageType: repo.APIKeyUsageAppData, APIKeyAppID: "orders", APIKeyPermission: repo.APIKeyPermissionFull}, false},
		{"bound legacy service", contextx.Subject{UserID: 1, AuthType: "apiKey", APIKeyID: 1, KeyType: "service", APIKeyAppID: "orders", APIKeyPermission: repo.APIKeyPermissionFull}, false},
		{"unknown credential", contextx.Subject{UserID: 1, AuthType: "apiKey", APIKeyID: 1, KeyType: "unknown", APIKeyPermission: repo.APIKeyPermissionFull}, false},
		{"MCP consent restriction", contextx.Subject{UserID: 1, AuthType: "session", MCPRestricted: true}, false},
		{"Fleet runtime", contextx.Subject{AuthType: "fleetTask", FleetTask: &contextx.FleetTaskSubject{Scope: "runtime.execute"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.actor.ResourceKeys = map[string]struct{}{"uns.write": {}, "stream.requests.manage": {}}
			ctx := contextx.WithSubject(context.Background(), tc.actor)
			err := appStreamPolicyManager(ctx)
			for _, name := range []string{"appStreamPolicyGet", "appStreamPolicyUpdate", "streamRequestGrantGet", "streamRequestGrantSet", "appStreamAccessList"} {
				operation, ok := FindResourceOperation(name)
				assert.True(t, ok)
				assert.Equal(t, tc.allowed, ResourceAllowed(ctx, operation), name)
			}
			if !tc.allowed {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
			delete(tc.actor.ResourceKeys, "stream.requests.manage")
			assert.Error(t, appStreamPolicyManager(contextx.WithSubject(context.Background(), tc.actor)), "身份不能补足缺失的资源权限")
		})
	}
}
