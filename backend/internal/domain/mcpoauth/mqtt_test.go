package mcpoauth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"backend/internal/config"
	"backend/internal/contextx"
	"backend/internal/domain/auth"
	"backend/internal/mcpaccess"
	"backend/internal/repo"
	"backend/internal/testkit"
	"backend/internal/types"
	"github.com/stretchr/testify/require"
)

func TestMQTTConsentAndCurrentPermissions(t *testing.T) {
	t.Setenv("TIER0_RUNTIME_MODE", "native")
	testkit.NewTestDB(t)
	ctx := context.Background()
	const resource, redirect = "http://localhost/mcp", "http://127.0.0.1/callback"
	service := New(ctx, auth.New(ctx, "test"), config.MCPConf{PublicURL: resource})
	info, err := service.ResourceMetadata(ctx)
	require.NoError(t, err)
	require.Contains(t, info.(map[string]any)["scopes_supported"], mcpaccess.MQTTManageScope)
	client, err := service.Register(ctx, types.McpOAuthRegisterReq{RedirectUris: []string{redirect}})
	require.NoError(t, err)
	clientID := client.(map[string]any)["client_id"].(string)
	iam := repo.NewIAMRepo(ctx)
	role, err := iam.CreateRole(ctx, "device manager", "", 1)
	require.NoError(t, err)
	update := func(keys ...string) {
		t.Helper()
		require.NoError(t, iam.UpdateRole(ctx, role.ID, role.Name, keys, "", 1))
	}
	update("uns.read", "mqtt.auth.manage", "mqtt.auth.write", "mqtt.auth.delete")
	user, err := iam.CreateUser(ctx, repo.UserCreate{UserName: "mqttmanager", Password: "unused", RoleID: role.ID, UserID: 1, Status: 1})
	require.NoError(t, err)
	session := contextx.Subject{AuthType: "session", UserID: user["userId"].(int64), ResourceKeys: map[string]struct{}{
		"uns.read": {}, "mqtt.auth.manage": {}, "mqtt.auth.write": {}, "mqtt.auth.delete": {},
	}}
	browser := contextx.WithSubject(ctx, session)
	verifier := strings.Repeat("v", 43)
	challenge := sha256.Sum256([]byte(verifier))
	request := types.McpOAuthAuthorizeReq{ClientId: clientID, ResponseType: "code", Resource: resource, RedirectUri: redirect,
		CodeChallengeMethod: "S256", CodeChallenge: base64.RawURLEncoding.EncodeToString(challenge[:]), State: "test"}
	ask := []string{"uns.read", mcpaccess.MQTTManageScope}
	// Omitted scope uses dynamic registration defaults, not implicit consent.
	for _, consent := range [][]string{{"uns.read"}, ask} {
		pending, cookie, err := service.Begin(ctx, request)
		require.NoError(t, err)
		detail, err := service.Request(browser, pending.RequestID, cookie)
		require.NoError(t, err)
		require.Contains(t, detail.(map[string]any)["availableScopes"], mcpaccess.MQTTManageScope)
		decision, err := service.Decide(browser, types.McpOAuthDecisionReq{RequestId: pending.RequestID, Allow: true, Scopes: consent}, cookie)
		require.NoError(t, err)
		callback, err := url.Parse(decision.(map[string]any)["redirectUri"].(string))
		require.NoError(t, err)
		reply, err := service.Exchange(ctx, types.McpOAuthTokenReq{
			GrantType: "authorization_code", ClientId: clientID, Resource: resource, Code: callback.Query().Get("code"), CodeVerifier: verifier, RedirectUri: redirect,
		})
		require.NoError(t, err)
		token := reply.(map[string]any)
		authenticate := func() contextx.Subject {
			t.Helper()
			subject, err := service.Authenticate(httptest.NewRequest("POST", resource, nil), token["access_token"].(string))
			require.NoError(t, err)
			return subject
		}
		subject := authenticate()
		if !has(consent, mcpaccess.MQTTManageScope) {
			require.False(t, mcpaccess.CanManageMQTT(subject))
			require.NotContains(t, subject.ResourceKeys, "mqtt.auth.delete")
			_, err = service.Exchange(ctx, types.McpOAuthTokenReq{GrantType: "refresh_token", ClientId: clientID, Resource: resource, RefreshToken: token["refresh_token"].(string), Scope: strings.Join(ask, " ")})
			require.ErrorContains(t, err, "invalid_scope")
			continue
		}
		require.True(t, mcpaccess.CanManageMQTT(subject))
		require.Contains(t, subject.ResourceKeys, "mqtt.auth.delete")
		update("uns.read", "mqtt.auth.manage", "mqtt.auth.write")
		refreshed, err := service.RefreshSubject(ctx, subject)
		require.NoError(t, err)
		require.True(t, mcpaccess.CanManageMQTT(refreshed))
		require.NotContains(t, refreshed.ResourceKeys, "mqtt.auth.delete")
		update("uns.read", "mqtt.auth.manage")
		require.False(t, mcpaccess.CanManageMQTT(authenticate()))
	}
}
