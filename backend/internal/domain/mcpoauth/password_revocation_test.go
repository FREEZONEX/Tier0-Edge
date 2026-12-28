// 验证主动改密、管理员重置和桌面重置同时失效旧会话、授权码、访问与刷新令牌。
// 使用真实的同意和换码流程，覆盖旧请求、重新授权及其他用户不受影响的边界。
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
	"backend/internal/domain/iam"
	"backend/internal/domain/oauth"
	"backend/internal/repo"
	"backend/internal/testkit"
	"backend/internal/types"

	"github.com/stretchr/testify/require"
)

func TestPasswordChangeRevokesOAuth(t *testing.T) {
	testkit.NewTestDB(t)
	ctx := t.Context()
	const resource, redirect = "http://localhost/mcp", "http://127.0.0.1/callback"
	authority := auth.New(ctx, "test")
	users := iam.New(ctx)
	mcp := New(ctx, authority, config.MCPConf{PublicURL: resource})
	app := oauth.New(ctx)
	client, err := mcp.Register(ctx, types.McpOAuthRegisterReq{RedirectUris: []string{redirect}})
	require.NoError(t, err)
	clientID := client.(map[string]any)["client_id"].(string)
	created, err := app.CreateClient(ctx, oauth.ClientCommand{ClientName: "App", RedirectURIs: []string{redirect}, UserID: 1})
	require.NoError(t, err)
	appID := created["client"].(repo.OAuthClient).ClientID
	verifier := strings.Repeat("v", 43)
	challenge := sha256.Sum256([]byte(verifier))
	mcpRequest := httptest.NewRequest("POST", resource, nil)
	authenticate := func(raw string) (contextx.Subject, error) {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("Authorization", "Bearer "+raw)
		return authority.AuthenticateRequest(r)
	}
	approve := func(browser context.Context) (types.McpOAuthTokenReq, error) {
		t.Helper()
		pending, cookie, err := mcp.Begin(ctx, types.McpOAuthAuthorizeReq{
			ClientId: clientID, ResponseType: "code", Resource: resource, RedirectUri: redirect,
			CodeChallengeMethod: "S256", CodeChallenge: base64.RawURLEncoding.EncodeToString(challenge[:]), State: "test",
		})
		require.NoError(t, err)
		result, err := mcp.Decide(browser, types.McpOAuthDecisionReq{
			RequestId: pending.RequestID, Allow: true, Scopes: []string{"uns.read"},
		}, cookie)
		if err != nil {
			return types.McpOAuthTokenReq{}, err
		}
		callback, err := url.Parse(result.(map[string]any)["redirectUri"].(string))
		require.NoError(t, err)
		return types.McpOAuthTokenReq{
			GrantType: "authorization_code", ClientId: clientID, Resource: resource,
			Code: callback.Query().Get("code"), CodeVerifier: verifier, RedirectUri: redirect,
		}, nil
	}
	type credentials struct {
		session, access, appAccess string
		subject, delegated         contextx.Subject
		code, refresh              types.McpOAuthTokenReq
		appRequest                 oauth.AuthorizeCommand
		appCode                    oauth.TokenCommand
	}
	issue := func(name, password string) credentials {
		t.Helper()
		login, err := authority.Login(ctx, name, password)
		require.NoError(t, err)
		c := credentials{session: login.Token}
		c.subject, err = authenticate(c.session)
		require.NoError(t, err)
		browser := contextx.WithSubject(ctx, c.subject)
		code, err := approve(browser)
		require.NoError(t, err)
		reply, err := mcp.Exchange(ctx, code)
		require.NoError(t, err)
		tokens := reply.(map[string]any)
		c.access = tokens["access_token"].(string)
		c.delegated, err = mcp.Authenticate(mcpRequest, c.access)
		require.NoError(t, err)
		c.refresh = types.McpOAuthTokenReq{
			GrantType: "refresh_token", ClientId: clientID, Resource: resource, RefreshToken: tokens["refresh_token"].(string),
		}
		c.code, err = approve(browser)
		require.NoError(t, err)

		c.appRequest = oauth.AuthorizeCommand{ResponseType: "code", UserID: login.User.ID, ClientID: appID, RedirectURI: redirect}
		appCode := func() oauth.TokenCommand {
			t.Helper()
			result, err := app.Authorize(browser, c.appRequest)
			require.NoError(t, err)
			return oauth.TokenCommand{GrantType: "authorization_code", ClientID: appID, RedirectURI: redirect, Code: result["code"].(string)}
		}
		token, err := app.Token(ctx, appCode())
		require.NoError(t, err)
		c.appAccess = token["accessToken"].(string)
		appSubject, err := authenticate(c.appAccess)
		require.NoError(t, err)
		require.Equal(t, c.subject.PasswordVersion, appSubject.PasswordVersion)
		c.appCode = appCode()
		return c
	}
	checkRevoked := func(c credentials) {
		t.Helper()
		for _, raw := range []string{c.session, c.appAccess} {
			_, err := authenticate(raw)
			require.True(t, auth.IsUnauthorized(err))
		}
		_, err := mcp.Authenticate(mcpRequest, c.access)
		require.ErrorContains(t, err, "invalid_token")
		_, err = mcp.RefreshSubject(ctx, c.delegated)
		require.ErrorContains(t, err, "invalid_grant")
		for _, req := range []types.McpOAuthTokenReq{c.code, c.refresh} {
			_, err = mcp.Exchange(ctx, req)
			require.ErrorContains(t, err, "invalid_grant")
		}
		_, err = app.Token(ctx, c.appCode)
		require.ErrorIs(t, err, oauth.ErrInvalidCode)

		// 已经通过中间件的旧请求也不得在改密后完成授权。
		stale := contextx.WithSubject(ctx, c.subject)
		_, err = approve(stale)
		require.Error(t, err)
		_, err = app.Authorize(stale, c.appRequest)
		require.Error(t, err)
	}

	_, err = users.CreateUser(ctx, iam.UserSaveCommand{
		Username: "alice", Password: "first-pass", Enabled: true, RoleList: []iam.UserRoleCommand{{RoleID: repo.SystemRoleAdminID}}, UserID: 1,
	})
	require.NoError(t, err)
	alice := issue("alice", "first-pass")
	admin := issue("tier0", "tier0")
	require.NoError(t, users.ChangeCurrentUserPassword(ctx, iam.CurrentUserPasswordCommand{
		UserID: alice.subject.UserID, OldPassword: "first-pass", NewPassword: "second-pass",
	}))
	checkRevoked(alice)
	alice = issue("alice", "second-pass")
	require.NoError(t, users.ResetUserPassword(ctx, iam.UserPasswordResetCommand{UserID: alice.subject.UserID, ActorID: 1, Password: "third-pass"}))
	checkRevoked(alice)
	_, err = authenticate(admin.appAccess)
	require.NoError(t, err)
	_, err = mcp.Authenticate(mcpRequest, admin.access)
	require.NoError(t, err)
	require.NoError(t, users.SetNativeAdminPassword(ctx, "desktop-pass"))
	checkRevoked(admin)
	issue("tier0", "desktop-pass")
}
