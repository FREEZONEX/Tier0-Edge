// 验证 App Stream 管理复用当前主体资源，运行 App、受限 MCP 与无身份凭据不能管理授权。
package unsv2

import (
	"context"
	"testing"

	"backend/internal/contextx"
	"backend/internal/repo"

	assert "github.com/stretchr/testify/require"
)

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
			for _, name := range []string{"streamRequestGrantGet", "streamRequestGrantSet"} {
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

func TestEdgeRejectsAppManagement(t *testing.T) {
	nativeEdgeTestProduct(t)
	actor := contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{"uns.write": {}, "uns.read": {}, "stream.requests.manage": {}, "uns.app.manage": {}, "uns.app.credentials": {}}}
	ctx := contextx.WithSubject(context.Background(), actor)
	service := New(nil, func(_ context.Context, current contextx.Subject) (contextx.Subject, error) { return current, nil })
	for _, name := range []string{"appKeyCreate", "appKeyRevoke", "appStreamPolicyGet", "appStreamPolicyUpdate", "appStreamAccessList", "appCollectionsEnsure", "appCollectionsList", "appCollectionsSchemaReplace", "appCollectionsArchive", "appCollectionsRestore"} {
		assert.False(t, OperationCredentialAllowed(actor, name), name)
		_, err := service.Execute(ctx, name, []byte(`{}`))
		var fault *Fault
		assert.ErrorAs(t, err, &fault, name)
		assert.Equal(t, "FORBIDDEN", fault.Code, name)
	}
}
