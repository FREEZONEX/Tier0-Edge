// 验证真实系统 Key 的集合、App 授权与运行时数据链，及当前权限撤销边界。
package unsv2_test

import (
	"context"
	"testing"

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

	// Collection permissions do not grant App management, even for a service key.
	a.post(key, "apps:replace", object{"id": "maintenance", "replacement": appDocument([]string{"record:read", "record:write"})}, 403)
	a.post(key, "apps/keys/create", object{"appId": "maintenance", "name": "workload-app"}, 403)
	a.post(key, "apps/keys/revoke", object{"appId": "maintenance", "keyId": "1"}, 403)
	_, err = repo.NewAPIKeyRepo(ctx).UpdateAPIKey(ctx, manager.ID, 0, manager.Name, "full_access", []string{"uns.read", "uns.app.read"})
	require.NoError(t, err)
	a.post(key, "metadata", object{"kind": "directory", "id": "scope-denied", "data": object{"name": "Forbidden"}}, 403)
	a.post(key, "apps:replace", object{"id": "maintenance", "replacement": appDocument([]string{"record:read", "record:write"})}, 403)

}

func TestWorkloadAppStreamPolicyHTTP(t *testing.T) {
	a := newAppAPI(t)
	ctx := context.Background()
	resources := []string{"uns.write", "stream.requests.manage", "stream.requests.read"}
	_, key, err := repo.NewAPIKeyRepo(ctx).CreateAPIKey(ctx, "workload-policy", 0, 1, "full_access", "internal", "service", resources)
	require.NoError(t, err)
	actor, err := a.svc.App.Auth.AuthenticateAPIKey(ctx, key)
	require.NoError(t, err)
	require.Zero(t, actor.UserID)
	id := "8733f02d-3485-43d8-aa4a-f985ff8441ef"
	a.post(key, "app-stream-policy/get", object{"appId": id}, 403)
	a.post(key, "app-stream-policy/update", object{"appId": id, "expectedRevision": 0, "status": "active", "platformPermissions": []string{"stream.requests.read"}}, 403)
	a.post(key, "app-stream-access/list", object{"appId": id}, 403)
}
