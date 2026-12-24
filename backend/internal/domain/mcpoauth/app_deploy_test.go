package mcpoauth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"backend/internal/config"
	"backend/internal/contextx"
	"backend/internal/domain/auth"
	"backend/internal/httpx"
	"backend/internal/mcpaccess"
	"backend/internal/repo"
	"backend/internal/testkit"
	"backend/internal/types"
	"github.com/stretchr/testify/require"
)

func TestAppDeployRequiresSeparateUserConsent(t *testing.T) {
	t.Setenv("TIER0_RUNTIME_MODE", "native")
	testkit.NewTestDB(t)
	ctx := context.Background()
	const resource, redirect = "http://localhost/mcp", "http://127.0.0.1/callback"
	authority := auth.New(ctx, "test")
	service := New(ctx, authority, config.MCPConf{PublicURL: resource})
	user, keys, _, _, err := authority.CurrentUser(ctx, 1)
	require.NoError(t, err)
	session := contextx.Subject{AuthType: "session", UserID: user.ID, ResourceKeys: map[string]struct{}{}}
	for _, key := range keys {
		session.ResourceKeys[key] = struct{}{}
	}
	browser := contextx.WithSubject(ctx, session)

	info, err := service.ResourceMetadata(ctx)
	require.NoError(t, err)
	require.Contains(t, info.(map[string]any)["scopes_supported"], mcpaccess.AppDeployScope)
	require.Contains(t, info.(map[string]any)["scopes_supported"], mcpaccess.AppRolesScope)
	// A client which omits scope during registration and authorization must
	// be able to request the full supported list, without receiving it.
	client, err := service.Register(ctx, types.McpOAuthRegisterReq{RedirectUris: []string{redirect}})
	require.NoError(t, err)
	clientID := client.(map[string]any)["client_id"].(string)
	verifier := strings.Repeat("v", 43)
	challenge := sha256.Sum256([]byte(verifier))
	request := types.McpOAuthAuthorizeReq{
		ClientId: clientID, ResponseType: "code", Resource: resource, RedirectUri: redirect,
		CodeChallengeMethod: "S256", CodeChallenge: base64.RawURLEncoding.EncodeToString(challenge[:]), State: "test",
	}
	deployment := []string{"uns.read", "uns.app.manage", mcpaccess.AppDeployScope}
	withRoles := append(deployment, mcpaccess.AppRolesScope)
	for _, tc := range []struct {
		name, requested string
		consent         []string
		invalid, deploy bool
	}{
		{"existing management grant", "", []string{"uns.read", "uns.app.manage"}, false, false},
		{"read-only client", "uns.read", deployment, true, false},
		{"missing app management", "", []string{"uns.read", mcpaccess.AppDeployScope}, true, false},
		{"explicit deployment", "", deployment, false, true},
		{"roles without deployment", "", []string{"uns.read", "uns.app.manage", mcpaccess.AppRolesScope}, true, false},
		{"roles without app management", "", []string{"uns.read", mcpaccess.AppDeployScope, mcpaccess.AppRolesScope}, true, false},
		{"deployment-only client", strings.Join(deployment, " "), withRoles, true, false},
		{"explicit workspace roles", "", withRoles, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request.Scope = tc.requested
			pending, cookie, err := service.Begin(ctx, request)
			require.NoError(t, err)
			page := httptest.NewRequest(http.MethodGet, pending.Issuer+"/mcp-authorize?requestId="+pending.RequestID, nil)
			require.False(t, service.PendingBrowser(page))
			page.AddCookie(&http.Cookie{Name: cookieName(pending.RequestID), Value: cookie})
			require.True(t, service.PendingBrowser(page))
			page.Host = "127.0.0.1"
			require.False(t, service.PendingBrowser(page))
			page.Host = "localhost"
			detail, err := service.Request(browser, pending.RequestID, cookie)
			require.NoError(t, err)
			options := detail.(map[string]any)["availableScopes"].([]string)
			require.Equal(t, tc.requested != "uns.read", has(options, mcpaccess.AppDeployScope))
			require.Equal(t, tc.requested == "", has(options, mcpaccess.AppRolesScope))
			result, err := service.Decide(browser, types.McpOAuthDecisionReq{
				RequestId: pending.RequestID, Allow: true, Scopes: tc.consent,
			}, cookie)
			if tc.invalid {
				require.ErrorContains(t, err, "invalid_scope")
				return
			}
			require.NoError(t, err)
			require.False(t, service.PendingBrowser(page), "completed consent cannot sign in another browser")
			callback, err := url.Parse(result.(map[string]any)["redirectUri"].(string))
			require.NoError(t, err)
			reply, err := service.Exchange(ctx, types.McpOAuthTokenReq{
				GrantType: "authorization_code", ClientId: clientID, Resource: resource,
				Code: callback.Query().Get("code"), CodeVerifier: verifier, RedirectUri: redirect,
			})
			require.NoError(t, err)
			token := reply.(map[string]any)
			subject, err := service.Authenticate(httptest.NewRequest("POST", resource, nil), token["access_token"].(string))
			require.NoError(t, err)
			require.Equal(t, tc.deploy, mcpaccess.CanDeployApp(subject))
			require.False(t, contextx.HasResource(subject, "uns.write"))
			roles := has(tc.consent, mcpaccess.AppRolesScope)
			require.Equal(t, roles, mcpaccess.CanManageAppRoles(subject))
			if !roles {
				scope := deployment
				if tc.deploy {
					scope = withRoles
				}
				_, err = service.Exchange(ctx, types.McpOAuthTokenReq{
					GrantType: "refresh_token", ClientId: clientID, Resource: resource,
					RefreshToken: token["refresh_token"].(string), Scope: strings.Join(scope, " "),
				})
				require.ErrorContains(t, err, "invalid_scope")
			}
		})
	}
}

func TestDeploymentProtocol(t *testing.T) {
	for _, tc := range []struct {
		name, public, scheme, want string
	}{
		{"direct HTTPS", "", "https", "https://example.org/mcp"},
		{"explicit HTTP", "http://example.org/site/mcp", "http", "http://example.org/site/mcp"},
		{"reject implicit plaintext", "", "http", ""},
		{"reject downgrade", "https://example.org/mcp", "http", ""},
		{"reject HTTP issuer on TLS", "http://example.org/mcp", "https", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := httpx.WithAuthority(t.Context(), tc.scheme, "example.org")
			resource, _, err := endpoints(ctx, config.MCPConf{PublicURL: tc.public})
			if tc.want == "" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, resource)
		})
	}
}

func TestAppDeploymentRequiresCurrentAdmin(t *testing.T) {
	testkit.NewTestDB(t)
	ctx := t.Context()
	iam := repo.NewIAMRepo(ctx)
	user, err := iam.CreateUser(ctx, repo.UserCreate{UserName: "deploy-test", RoleID: repo.SystemRoleAdminID, UserID: 1, Password: "unused", Status: 1})
	require.NoError(t, err)
	id := user["userId"].(int64)
	scopes := []string{"uns.read", "uns.app.manage", mcpaccess.AppDeployScope, mcpaccess.AppRolesScope}
	require.Equal(t, scopes, adminAppScopes(ctx, id, scopes))
	role, err := iam.CreateRole(ctx, "MCP deployer", "", 1)
	require.NoError(t, err)
	require.NoError(t, iam.UpdateRole(ctx, role.ID, role.Name, []string{"uns.read", "uns.app.read", "uns.app.manage", "uns.app.credentials", "asset.file.upload"}, "", 1))
	_, err = iam.UpdateUser(ctx, repo.UserUpdate{UserID: id, Status: 1, RoleID: role.ID, HasRole: true, ActorID: 1})
	require.NoError(t, err)
	require.Equal(t, []string{"uns.read", "uns.app.manage"}, adminAppScopes(ctx, id, scopes))
}
