package sourcestream

// 身份单测覆盖 App、会话与历史摘要的隔离；真实 Key 恢复由外部包集成测试验证。
import (
	"context"
	"encoding/json"
	"testing"

	"backend/internal/contextx"
	"backend/internal/repo"
	"backend/internal/streamexec"
	"github.com/stretchr/testify/require"
)

func requestRecoverySummary(t *testing.T, identity appRequestIdentity) string {
	t.Helper()
	if identity.EntryKind == "" {
		identity.EntryKind = requestEntryRequest
	}
	raw, err := json.Marshal(map[string]any{"requestIdentity": identity})
	require.NoError(t, err)
	return string(raw)
}

func TestRequestRecoveryIdentityBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name     string
		identity appRequestIdentity
		current  contextx.Subject
		allowed  bool
	}{
		{"session", appRequestIdentity{UserID: 7, AuthType: "session"}, contextx.Subject{UserID: 7, AuthType: "session"}, true},
		{"OAuth grant", appRequestIdentity{UserID: 7, AuthType: "mcpOAuth", GrantID: "grant-a", Scopes: []string{"stream.requests.invoke"}}, contextx.Subject{UserID: 7, AuthType: "mcpOAuth", MCPGrantID: "grant-a", MCPRestricted: true, MCPScopes: []string{"stream.requests.invoke"}}, true},
		{"OAuth cannot become session", appRequestIdentity{UserID: 7, AuthType: "mcpOAuth", GrantID: "grant-a", Scopes: []string{"stream.requests.invoke"}}, contextx.Subject{UserID: 7, AuthType: "session"}, false},
		{"OAuth grant changed", appRequestIdentity{UserID: 7, AuthType: "mcpOAuth", GrantID: "grant-a", Scopes: []string{"stream.requests.invoke"}}, contextx.Subject{UserID: 7, AuthType: "mcpOAuth", MCPGrantID: "grant-b", MCPRestricted: true, MCPScopes: []string{"stream.requests.invoke"}}, false},
		{"session changed", appRequestIdentity{UserID: 7, AuthType: "session"}, contextx.Subject{UserID: 8, AuthType: "session"}, false},
		{"empty session", appRequestIdentity{AuthType: "session"}, contextx.Subject{AuthType: "session"}, false},
		{"legacy Key summary", appRequestIdentity{UserID: 7, KeyID: 21, AuthType: "apiKey"}, contextx.Subject{UserID: 7, KeyType: "personal", APIKeyID: 21, AuthType: "apiKey"}, true},
		{"unknown zero-user Key", appRequestIdentity{KeyID: 21, AuthType: "apiKey"}, contextx.Subject{KeyType: "service", APIKeyID: 21, AuthType: "apiKey"}, false},
		{"service became personal", appRequestIdentity{UserID: 7, KeyType: "service", KeyID: 21, AuthType: "apiKey"}, contextx.Subject{UserID: 7, KeyType: "personal", APIKeyID: 21, AuthType: "apiKey"}, false},
		{"App zero-user", appRequestIdentity{AppID: "app-a", KeyType: "app", KeyID: 21, AuthType: "apiKey"}, contextx.Subject{KeyType: "app", APIKeyID: 21, APIKeyAppID: "app-a", APIKeyUsageType: repo.APIKeyUsageAppData, AuthType: "apiKey"}, true},
		{"App binding changed", appRequestIdentity{AppID: "app-a", KeyType: "app", KeyID: 21, AuthType: "apiKey"}, contextx.Subject{KeyType: "app", APIKeyID: 21, APIKeyAppID: "app-b", APIKeyUsageType: repo.APIKeyUsageAppData, AuthType: "apiKey"}, false},
		{"App type changed", appRequestIdentity{AppID: "app-a", KeyType: "app", KeyID: 21, AuthType: "apiKey"}, contextx.Subject{UserID: 7, KeyType: "service", APIKeyID: 21, APIKeyAppID: "app-a", APIKeyUsageType: repo.APIKeyUsageAppData, AuthType: "apiKey"}, false},
		{"Key changed", appRequestIdentity{KeyType: "service", KeyID: 21, AuthType: "apiKey"}, contextx.Subject{KeyType: "service", APIKeyID: 22, AuthType: "apiKey"}, false},
		{"Fleet identity", appRequestIdentity{KeyType: "service", KeyID: 21, AuthType: "apiKey"}, contextx.Subject{KeyType: "service", APIKeyID: 21, AuthType: "apiKey", FleetTask: &contextx.FleetTaskSubject{}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New(nil, nil, "")
			s.SetProgramAuthorityResolver(func(context.Context, repo.ProgramAuthorityRef) (contextx.Subject, error) { return tc.current, nil })
			s.SetRequestAuthorizer(nil, func(context.Context, contextx.Subject) (contextx.Subject, error) { return tc.current, nil })
			_, err := s.restoreAppRequestSubject(context.Background(), requestRecoverySummary(t, tc.identity))
			if tc.allowed {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestRequestOAuthCallerRechecksConsentWithoutImpersonation(t *testing.T) {
	t.Setenv("TIER0_RUNTIME_MODE", "native")
	previous := contextx.Subject{UserID: 7, AuthType: "mcpOAuth", MCPGrantID: "grant-a", MCPRestricted: true, MCPScopes: []string{"stream.requests.invoke"}, ResourceKeys: map[string]struct{}{"stream.requests.invoke": {}}}
	for _, mode := range []string{"current", "scope-removed", "grant-replaced", "write-without-consent"} {
		t.Run(mode, func(t *testing.T) {
			current := previous
			if mode == "scope-removed" {
				current.MCPScopes = nil
			}
			if mode == "grant-replaced" {
				current.MCPGrantID = "grant-b"
			}
			s := New(nil, nil, "")
			s.SetProgramAuthorityResolver(func(_ context.Context, ref repo.ProgramAuthorityRef) (contextx.Subject, error) {
				require.Equal(t, "mcp_oauth", ref.Kind)
				require.Equal(t, "grant-a", ref.GrantID)
				require.Equal(t, previous.MCPScopes, ref.Scopes)
				return current, nil
			})
			ctx := requestCallerContext(streamRequestContext(contextx.WithSubject(context.Background(), previous)), requestEntryRequest)
			err := s.checkRequestCaller(ctx, streamexec.ProgramManifest{}, mode == "write-without-consent")
			if mode == "current" {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, ErrForbidden)
			}
		})
	}
}
