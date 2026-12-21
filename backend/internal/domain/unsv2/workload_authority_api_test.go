// 验证真实系统 Key 的集合、App 授权与运行时数据链，及当前权限撤销边界。
package unsv2_test

import (
	"context"
	"encoding/json"
	"testing"

	"backend/internal/contextx"
	"backend/internal/domain/unsv2"
	"backend/internal/repo"
	"github.com/stretchr/testify/require"
)

func TestWorkloadCollectionAndAppGrantsHTTP(t *testing.T) {
	a := newAppAPI(t)
	a.provision()
	ctx := context.Background()
	resources := []string{"uns.read", "uns.write", "uns.delete", "uns.app.manage", "uns.app.read", "uns.app.credentials"}
	manager, key, err := repo.NewAPIKeyRepo(ctx).CreateAPIKey(ctx, "workload-manager", 0, 1, "full_access", "internal", "service", resources)
	require.NoError(t, err)
	actor, err := a.svc.App.Auth.AuthenticateAPIKey(ctx, key)
	require.NoError(t, err)
	require.Zero(t, actor.UserID)
	require.Equal(t, manager.ID, actor.APIKeyID)

	a.apply(a.admin, 200, order("existing", 1, false))
	a.post(key, "metadata", object{"kind": "collection", "id": "workload-created", "data": object{"name": "Workload collection", "recordSchema": object{"type": "object"}}, "idempotencyKey": "workload-create"}, 200)
	a.post(key, "metadata:updateOne", object{"kind": "collection", "filter": object{"_id": "workload-created"}, "update": object{"$set": object{"description": "Managed by system"}}}, 200)
	a.post(key, "metadata:deleteOne", object{"kind": "collection", "filter": object{"_id": "workload-created"}}, 200)
	a.post(key, "metadata:restore", object{"kind": "collection", "items": []object{{"id": "workload-created"}}}, 200)
	stored, err := repo.NewUnsMetaRepo(ctx).Get(ctx, "workload-created", false, "collection")
	require.NoError(t, err)
	require.Contains(t, string(stored.Data), "Managed by system")

	// 系统可管理既有 App 的集合授权，并签发不借用创建人的 App 运行凭据。
	a.post(key, "apps:replace", object{"id": "maintenance", "replacement": appDocument([]string{"record:read", "record:write"})}, 200)
	created := a.post(key, "apps/keys/create", object{"appId": "maintenance", "name": "workload-app"}, 200)
	appKey := created["apiKey"].(string)
	appActor, err := a.svc.App.Auth.AuthenticateAPIKey(ctx, appKey)
	require.NoError(t, err)
	require.Zero(t, appActor.UserID)
	require.Equal(t, "maintenance", appActor.APIKeyAppID)
	read := a.post(appKey, "records/find", object{"collectionId": "orders", "filter": object{"_id": "existing"}}, 200)
	require.Len(t, read["items"], 1)
	require.Equal(t, "Pump existing", read["items"].([]any)[0].(map[string]any)["data"].(map[string]any)["title"])
	a.apply(appKey, 200, order("app-write", 2, true))
	read = a.post(appKey, "records/find", object{"collectionId": "orders", "filter": object{"_id": "app-write"}}, 200)
	require.Equal(t, "Pump app-write", read["items"].([]any)[0].(map[string]any)["data"].(map[string]any)["title"])
	a.post(appKey, "records/find", object{"collectionId": "private"}, 403)
	a.post(appKey, "metadata", object{"kind": "directory", "id": "runtime-metadata", "data": object{"name": "Forbidden"}}, 403)
	a.post(appKey, "apps:replace", object{"id": "maintenance", "replacement": appDocument([]string{"record:read", "record:write"})}, 403)
	a.post(key, "apps:replace", object{"id": "maintenance", "replacement": appDocument([]string{"record:read"})}, 200)
	a.apply(appKey, 403, order("revoked-write", 3, false))

	_, err = repo.NewAPIKeyRepo(ctx).UpdateAPIKey(ctx, manager.ID, 0, manager.Name, "full_access", []string{"uns.read", "uns.app.read"})
	require.NoError(t, err)
	a.post(key, "metadata", object{"kind": "directory", "id": "scope-denied", "data": object{"name": "Forbidden"}}, 403)
	a.post(key, "apps:replace", object{"id": "maintenance", "replacement": appDocument([]string{"record:read", "record:write"})}, 403)
	_, err = repo.NewAPIKeyRepo(ctx).UpdateAPIKey(ctx, manager.ID, 0, manager.Name, "full_access", resources)
	require.NoError(t, err)
	a.post(key, "apps/keys/revoke", object{"appId": "maintenance", "keyId": created["keyId"]}, 200)
	a.post(appKey, "records/find", object{"collectionId": "orders"}, 401)
}

func TestWorkloadAppStreamPolicyHTTP(t *testing.T) {
	a := newAppAPI(t)
	ctx := context.Background()
	resources := []string{"uns.write", "stream.requests.manage", "stream.requests.read"}
	manager, key, err := repo.NewAPIKeyRepo(ctx).CreateAPIKey(ctx, "workload-policy", 0, 1, "full_access", "internal", "service", resources)
	require.NoError(t, err)
	actor, err := a.svc.App.Auth.AuthenticateAPIKey(ctx, key)
	require.NoError(t, err)
	require.Zero(t, actor.UserID)
	id := "8733f02d-3485-43d8-aa4a-f985ff8441ef"
	require.NoError(t, a.svc.App.Store.CommonDB().Create(&repo.AppInstallation{AppID: id, Name: "System-managed policy", ReleaseID: "release", Manifest: json.RawMessage(`{}`), Stage: "ready", Status: "running", DesiredState: "running"}).Error)
	view := a.post(key, "app-stream-policy/get", object{"appId": id}, 200)
	require.EqualValues(t, 0, view["revision"])
	request := object{"appId": id, "expectedRevision": 0, "status": "active", "platformPermissions": []string{"stream.requests.read"}, "idempotencyKey": "workload-policy", "dryRun": true}
	require.Equal(t, "validated", a.post(key, "app-stream-policy/update", request, 200)["status"])
	request["dryRun"] = false
	require.Equal(t, "committed", a.post(key, "app-stream-policy/update", request, 200)["status"])
	require.Equal(t, true, a.post(key, "app-stream-policy/update", request, 200)["replayed"])
	expand := object{"appId": id, "expectedRevision": 1, "status": "active", "platformPermissions": []string{"stream.requests.read", "stream.requests.invoke"}, "idempotencyKey": "exceeds-manager", "dryRun": false}
	a.post(key, "app-stream-policy/update", expand, 403)
	_, err = repo.NewAPIKeyRepo(ctx).UpdateAPIKey(ctx, manager.ID, 0, manager.Name, "full_access", []string{"uns.write"})
	require.NoError(t, err)
	a.post(key, "app-stream-policy/get", object{"appId": id}, 403)
	a.post(key, "app-stream-policy/update", request, 403)
	_, err = repo.NewAPIKeyRepo(ctx).UpdateAPIKey(ctx, manager.ID, 0, manager.Name, "full_access", resources)
	require.NoError(t, err)
	revoked := false
	a.svc.App.UnsV2 = unsv2.New(a.svc.App.UnsMeta, func(check context.Context, actor contextx.Subject) (contextx.Subject, error) {
		row, err := repo.NewUnsMetaRepo(check).Get(check, id, false, "app")
		if err != nil {
			return contextx.Subject{}, err
		}
		if row.Revision == 2 && !revoked {
			revoked = true
			_, err = repo.NewAPIKeyRepo(ctx).UpdateAPIKey(ctx, manager.ID, 0, manager.Name, "full_access", []string{"uns.write"})
			if err != nil {
				return contextx.Subject{}, err
			}
		}
		return a.svc.App.Auth.RefreshSubject(check, actor)
	})
	remove := object{"appId": id, "expectedRevision": 1, "status": "disabled", "platformPermissions": []string{}, "idempotencyKey": "workload-commit-recheck", "dryRun": false}
	a.post(key, "app-stream-policy/update", remove, 403)
	require.True(t, revoked, "必须经过写入后的真实权限刷新")
	row, err := repo.NewUnsMetaRepo(ctx).Get(ctx, id, false, "app")
	require.NoError(t, err)
	require.EqualValues(t, 1, row.Revision, "权限在提交前撤销时，策略与回执一起回滚")
}
