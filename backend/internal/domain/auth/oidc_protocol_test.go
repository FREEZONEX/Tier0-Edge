package auth

// 测试目标：独立通用 OIDC 授权码登录、首次绑定和注册；使用真实签名/发现/换码测试身份源。
// 覆盖：原平台 JWT 兼容、隔离外部身份、注册/角色边界、配置失效、PKCE、nonce、签名与重放拒绝。
// AD FS 协议特征：/adfs 路径、openid、POST/Basic 客户端认证、可选 upn 与缺失个人资料。

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"backend/internal/config"
	"backend/internal/infra/cache"
	"backend/internal/repo"
	"backend/internal/testkit"
	"backend/internal/testkit/oidctest"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
)

func setupOIDCProtocol(t *testing.T, registration bool) (*OIDCService, *oidctest.Provider, IdentityProviderCommand) {
	t.Helper()
	auth, ctx := newTestAuth(t)
	s := NewOIDCService(auth, testkit.NewTestCache(t), true, "http://localhost:18080")
	p := oidctest.New(t)
	cmd := IdentityProviderCommand{Name: "Enterprise SSO", Issuer: p.URL, ClientID: p.ClientID, ClientSecret: p.Secret, AuthMethod: p.Method, Enabled: true, AllowRegistration: registration}
	result, err := s.SaveIdentityProvider(ctx, cmd)
	require.NoError(t, err)
	cmd.ID = result["provider"].(map[string]any)["id"].(string)
	cmd.Revision = 1
	return s, p, cmd
}

func TestOIDCLockOwnerConsumption(t *testing.T) {
	ctx := context.Background()
	for _, driver := range []string{"memory", "redis"} {
		t.Run(driver, func(t *testing.T) {
			var client *cache.Client
			if driver == "redis" {
				client = testkit.NewTestCache(t)
			} else {
				client = cache.Open(config.RedisConf{Driver: driver})
				t.Cleanup(func() { _ = client.Close() })
			}
			s := &OIDCService{cache: client}
			require.NoError(t, client.SetString(ctx, "pending", "ticket", time.Minute))
			releaseFirst, err := s.acquireLock(ctx, "processing", "pending")
			require.NoError(t, err)
			// A second request takes ownership after expiry of the first lease.
			require.NoError(t, client.Del(ctx, "processing"))
			releaseSecond, err := s.acquireLock(ctx, "processing", "pending")
			require.NoError(t, err)
			releaseFirst(true)
			_, err = s.acquireLock(ctx, "processing", "pending")
			require.ErrorIs(t, err, ErrOIDCRegistrationBusy)
			ticket, err := client.GetString(ctx, "pending")
			require.NoError(t, err)
			require.Equal(t, "ticket", ticket)
			releaseSecond(true)
			for _, key := range []string{"processing", "pending"} {
				_, err = client.GetString(ctx, key)
				require.ErrorIs(t, err, cache.ErrNotFound)
			}
		})
	}
}

func completeOIDCCallback(t *testing.T, s *OIDCService, p *oidctest.Provider, id string) OIDCCallbackResult {
	t.Helper()
	ctx := context.Background()
	start, err := s.AuthorizationURL(ctx, id, "/workbench?app=example")
	require.NoError(t, err)
	u, err := url.Parse(start.AuthorizationURL)
	require.NoError(t, err)
	require.Equal(t, "S256", u.Query().Get("code_challenge_method"))
	require.Equal(t, s.CallbackURL(id), u.Query().Get("redirect_uri"))
	require.Contains(t, strings.Fields(u.Query().Get("scope")), "openid")
	state, code := p.Issue(start.AuthorizationURL)
	result, err := s.Callback(ctx, id, state, code, "", start.BrowserBinding)
	require.NoError(t, err)
	return result
}

func assertOIDCPlatformToken(t *testing.T, s *Service, token string, id int64) {
	t.Helper()
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	subject, err := s.AuthenticateRequest(req)
	require.NoError(t, err)
	require.Equal(t, id, subject.UserID)
	require.Equal(t, "session", subject.AuthType)
	claims := jwt.MapClaims{}
	_, _, err = jwt.NewParser().ParseUnverified(token, claims)
	require.NoError(t, err)
	require.NotContains(t, claims, "sid", "OIDC must keep dev platform JWT format")
	require.NotContains(t, claims, "token_use")
}

func TestOIDCProtocolLinkPreservesPlatformSessions(t *testing.T) {
	s, p, cmd := setupOIDCProtocol(t, false)
	ctx := context.Background()
	admin, err := s.auth.iam.GetUserByID(ctx, 1)
	require.NoError(t, err)
	account, err := s.auth.iam.CreateUser(ctx, repo.UserCreate{UserName: "existing", Email: "same@example.com", Password: admin.Password, Status: 1, RoleID: repo.SystemRoleOperatorID})
	require.NoError(t, err)
	result := completeOIDCCallback(t, s, p, cmd.ID)
	require.Nil(t, result.Login, "same email must not link an external identity")
	view, err := s.Pending(ctx, cmd.ID, result.PendingTicket, result.PendingBinding)
	require.NoError(t, err)
	require.False(t, view.AllowRegistration)
	require.Equal(t, "/workbench?app=example", view.RedirectURI)
	_, err = s.CompleteRegistration(ctx, cmd.ID, result.PendingTicket, result.PendingBinding, "employee")
	require.ErrorIs(t, err, ErrOIDCRegistrationDisabled)
	_, err = s.UsernameAvailable(ctx, cmd.ID, result.PendingTicket, result.PendingBinding, "employee")
	require.ErrorIs(t, err, ErrOIDCRegistrationDisabled)
	_, err = s.LinkIdentity(ctx, cmd.ID, result.PendingTicket, result.PendingBinding, "existing", "wrong")
	require.ErrorIs(t, err, ErrOIDCLinkUnauthorized)
	login, err := s.LinkIdentity(ctx, cmd.ID, result.PendingTicket, result.PendingBinding, "existing", "tier0")
	require.NoError(t, err)
	require.Equal(t, account["userId"], login.User.ID)
	require.True(t, login.ForceChangePassword)
	assertOIDCPlatformToken(t, s.auth, login.Token, login.User.ID)
	_, err = s.Pending(ctx, cmd.ID, result.PendingTicket, result.PendingBinding)
	require.ErrorIs(t, err, ErrOIDCPendingInvalid)
	again := completeOIDCCallback(t, s, p, cmd.ID)
	require.NotNil(t, again.Login)
	require.Equal(t, login.User.ID, again.Login.User.ID)
	local, err := s.auth.Login(ctx, "tier0", "tier0")
	require.NoError(t, err)
	cmd.Enabled = false
	_, err = s.SaveIdentityProvider(ctx, cmd)
	require.NoError(t, err)
	_, err = s.AuthorizationURL(ctx, cmd.ID, "")
	require.ErrorIs(t, err, ErrOIDCDisabled)
	// Disabling an identity source stops new login only; existing dev sessions are untouched.
	assertOIDCPlatformToken(t, s.auth, login.Token, login.User.ID)
	assertOIDCPlatformToken(t, s.auth, local.Token, 1)
}

func TestOIDCProtocolRegistrationAndIsolation(t *testing.T) {
	s, p, cmd := setupOIDCProtocol(t, true)
	ctx := context.Background()
	p.Claims = map[string]any{"preferred_username": nil, "sub": strings.Repeat("s", oidcSubjectMaxBytes), "name": strings.Repeat("名", oidcNicknameMaxRunes+10), "roles": []string{"admin"}, "groups": []string{"admin"}}
	pending := completeOIDCCallback(t, s, p, cmd.ID)
	available, err := s.UsernameAvailable(ctx, cmd.ID, pending.PendingTicket, pending.PendingBinding, "employee")
	require.NoError(t, err)
	require.True(t, available)
	_, err = s.CompleteRegistration(ctx, cmd.ID, pending.PendingTicket, "wrong-browser", "employee")
	require.ErrorIs(t, err, ErrOIDCPendingInvalid)
	_, err = s.CompleteRegistration(ctx, cmd.ID, pending.PendingTicket, pending.PendingBinding, "x")
	require.ErrorIs(t, err, ErrOIDCUsernameInvalid)
	_, err = s.CompleteRegistration(ctx, cmd.ID, pending.PendingTicket, pending.PendingBinding, "tier0")
	require.ErrorIs(t, err, ErrOIDCUsernameTaken)
	sum := sha256.Sum256([]byte("employee"))
	key := "auth:oidc:username:" + base64.RawURLEncoding.EncodeToString(sum[:])
	require.NoError(t, s.cache.SetString(ctx, key, "another-registration", time.Minute))
	_, err = s.CompleteRegistration(ctx, cmd.ID, pending.PendingTicket, pending.PendingBinding, "employee")
	require.ErrorIs(t, err, ErrOIDCRegistrationBusy)
	require.NoError(t, s.cache.Del(ctx, key))
	login, err := s.CompleteRegistration(ctx, cmd.ID, pending.PendingTicket, pending.PendingBinding, "employee")
	require.NoError(t, err)
	require.NotEqual(t, int64(1), login.User.ID)
	require.NotContains(t, login.ResourceKeys, "identity.provider.manage")
	require.NotContains(t, login.ResourceKeys, "iam.user.view")
	require.False(t, login.ForceChangePassword)
	require.Equal(t, strings.Repeat("名", oidcNicknameMaxRunes), login.User.NickName)
	assertOIDCPlatformToken(t, s.auth, login.Token, login.User.ID)
	_, err = s.CompleteRegistration(ctx, cmd.ID, pending.PendingTicket, pending.PendingBinding, "employee")
	require.ErrorIs(t, err, ErrOIDCPendingInvalid)
	other := cmd
	other.ID, other.Name, other.Revision = "", "Second connection", 0
	result, err := s.SaveIdentityProvider(ctx, other)
	require.NoError(t, err)
	otherID := result["provider"].(map[string]any)["id"].(string)
	otherPending := completeOIDCCallback(t, s, p, otherID)
	require.Nil(t, otherPending.Login, "same issuer/sub in another configured connection must not link")
	_, err = s.Pending(ctx, cmd.ID, otherPending.PendingTicket, otherPending.PendingBinding)
	require.ErrorIs(t, err, ErrOIDCPendingInvalid)
	require.NoError(t, s.DeleteIdentityProvider(ctx, cmd.ID))
	assertOIDCPlatformToken(t, s.auth, login.Token, login.User.ID)
}

func TestOIDCProtocolADFS2019MinimalClaims(t *testing.T) {
	auth, ctx := newTestAuth(t)
	s := NewOIDCService(auth, testkit.NewTestCache(t), true, "http://localhost:18080")
	p := oidctest.NewADFS(t)
	result, err := s.SaveIdentityProvider(ctx, IdentityProviderCommand{Name: "AD FS 2019", Issuer: p.IssuerURL(), ClientID: p.ClientID, ClientSecret: p.Secret, AuthMethod: p.Method, Scopes: []string{"openid"}, Enabled: true})
	require.NoError(t, err)
	id := result["provider"].(map[string]any)["id"].(string)
	p.RegisterRedirectURI(s.CallbackURL(id))
	_, err = s.TestIdentityProvider(ctx, id)
	require.NoError(t, err)
	callback := func(t *testing.T) (OIDCCallbackResult, error) {
		t.Helper()
		start, err := s.AuthorizationURL(ctx, id, "/workbench")
		require.NoError(t, err)
		u, err := url.Parse(start.AuthorizationURL)
		require.NoError(t, err)
		require.Equal(t, "/adfs/oauth2/authorize/", u.Path)
		require.Equal(t, "openid", u.Query().Get("scope"))
		require.Equal(t, "S256", u.Query().Get("code_challenge_method"))
		client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		response, err := client.Get(start.AuthorizationURL)
		require.NoError(t, err)
		defer response.Body.Close()
		require.Equal(t, http.StatusFound, response.StatusCode)
		location, err := response.Location()
		require.NoError(t, err)
		return s.Callback(ctx, id, location.Query().Get("state"), location.Query().Get("code"), "", start.BrowserBinding)
	}
	for _, tc := range []struct {
		name     string
		claims   map[string]any
		username string
	}{
		{"preferredUsername", map[string]any{"preferred_username": "preferred.user@example.com", "upn": "adfs.user@example.com"}, "preferred.user"},
		{"upn", map[string]any{"upn": "adfs.user@example.com"}, "adfs.user"},
		{"blankPreferredUsername", map[string]any{"preferred_username": " ", "upn": " adfs.user@example.com "}, "adfs.user"},
		{"displayName", map[string]any{"name": "ADFS User"}, "ADFS-User"},
		{"signedMFA", map[string]any{"amr": []string{"pwd", "mfa"}}, "user"},
		{"noOptionalClaims", nil, "user"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p.Claims = map[string]any{"name": nil, "email": nil, "preferred_username": nil, "upn": nil}
			for key, value := range tc.claims {
				p.Claims[key] = value
			}
			pending, err := callback(t)
			require.NoError(t, err)
			require.Nil(t, pending.Login)
			view, err := s.Pending(ctx, id, pending.PendingTicket, pending.PendingBinding)
			require.NoError(t, err)
			require.Equal(t, tc.username, view.SuggestedUsername)
			require.Equal(t, tc.name == "signedMFA", view.MFAAuthenticated)
			require.Empty(t, view.Email, "a UPN must never be inferred to be a verified contact email")
			if tc.claims["name"] == nil {
				require.Empty(t, view.DisplayName)
			}
		})
	}
	// 缺少所有可选资料仍可绑定已有本地账号。
	admin, err := s.auth.iam.GetUserByID(ctx, 1)
	require.NoError(t, err)
	account, err := s.auth.iam.CreateUser(ctx, repo.UserCreate{UserName: "adfs-local", Password: admin.Password, Status: 1, RoleID: repo.SystemRoleOperatorID})
	require.NoError(t, err)
	pending, err := callback(t)
	require.NoError(t, err)
	login, err := s.LinkIdentity(ctx, id, pending.PendingTicket, pending.PendingBinding, "adfs-local", "tier0")
	require.NoError(t, err)
	require.Equal(t, account["userId"], login.User.ID)
	assertOIDCPlatformToken(t, s.auth, login.Token, login.User.ID)
	p.Claims["upn"] = "renamed.employee@example.com"
	again, err := callback(t)
	require.NoError(t, err)
	require.NotNil(t, again.Login)
	require.Equal(t, login.User.ID, again.Login.User.ID, "a changed UPN must preserve the stable issuer/sub binding")
	p.Claims["upn"] = "another.name@example.com"
	again, err = callback(t)
	require.NoError(t, err)
	require.NotNil(t, again.Login)
	require.Equal(t, login.User.ID, again.Login.User.ID)
	p.Claims["sub"] = "different-employee"
	unlinked, err := callback(t)
	require.NoError(t, err)
	require.Nil(t, unlinked.Login, "the same UPN with a different subject must not inherit the existing account")
	for name, claims := range map[string]map[string]any{
		"accessTokenIssuer":   {"iss": p.URL + "/adfs/services/trust"},
		"accessTokenAudience": {"aud": "urn:microsoft:userinfo"},
	} {
		t.Run(name, func(t *testing.T) {
			p.Claims = claims
			_, err := callback(t)
			require.ErrorIs(t, err, ErrOIDCIdentityInvalid)
		})
	}
}

func TestOIDCProtocolADFSClientAuthentication(t *testing.T) {
	for _, method := range []string{"client_secret_post", "client_secret_basic"} {
		t.Run(method, func(t *testing.T) {
			auth, ctx := newTestAuth(t)
			s := NewOIDCService(auth, testkit.NewTestCache(t), true, "http://localhost:18080")
			p := oidctest.NewADFS(t)
			p.Method = method
			p.Secret = "test+secret&with:100%encoded"
			cmd := IdentityProviderCommand{Name: "AD FS client authentication", Issuer: p.IssuerURL(), ClientID: p.ClientID, ClientSecret: p.Secret, AuthMethod: method, Scopes: []string{"openid"}, Enabled: true}
			result, err := s.SaveIdentityProvider(ctx, cmd)
			require.NoError(t, err)
			cmd.ID = result["provider"].(map[string]any)["id"].(string)
			cmd.Revision = 1
			p.RegisterRedirectURI(s.CallbackURL(cmd.ID))
			_, err = s.TestIdentityProvider(ctx, cmd.ID)
			require.NoError(t, err)
			client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
			authorize := func() (OIDCAuthorizationResult, string, string) {
				t.Helper()
				start, err := s.AuthorizationURL(ctx, cmd.ID, "/workbench")
				require.NoError(t, err)
				response, err := client.Get(start.AuthorizationURL)
				require.NoError(t, err)
				defer response.Body.Close()
				require.Equal(t, http.StatusFound, response.StatusCode)
				location, err := response.Location()
				require.NoError(t, err)
				require.Empty(t, location.Query().Get("error"))
				require.NotEmpty(t, location.Query().Get("state"))
				require.NotEmpty(t, location.Query().Get("code"))
				return start, location.Query().Get("state"), location.Query().Get("code")
			}

			// 特殊字符必须经 OAuth 表单编码后仍还原为原始客户端密钥。
			start, state, code := authorize()
			pending, err := s.Callback(ctx, cmd.ID, state, code, "", start.BrowserBinding)
			require.NoError(t, err)
			require.Nil(t, pending.Login)
			require.NotEmpty(t, pending.PendingTicket)
			_, err = s.Pending(ctx, cmd.ID, pending.PendingTicket, pending.PendingBinding)
			require.NoError(t, err)

			// Discovery 不验证密钥；错误密钥须在真实换码时失败且消费本次 state。
			cmd.ClientSecret = "wrong+secret&with:100%encoded"
			_, err = s.SaveIdentityProvider(ctx, cmd)
			require.NoError(t, err)
			_, err = s.TestIdentityProvider(ctx, cmd.ID)
			require.NoError(t, err)
			start, state, code = authorize()
			failed, err := s.Callback(ctx, cmd.ID, state, code, "", start.BrowserBinding)
			require.ErrorIs(t, err, ErrOIDCIdentityInvalid)
			require.Nil(t, failed.Login)
			require.Empty(t, failed.PendingTicket)
			replayed, err := s.Callback(ctx, cmd.ID, state, code, "", start.BrowserBinding)
			require.ErrorIs(t, err, ErrOIDCStateInvalid)
			require.Nil(t, replayed.Login)
			require.Empty(t, replayed.PendingTicket)
		})
	}
}

func TestOIDCProtocolRejectsInvalidClaimsAndReplay(t *testing.T) {
	s, p, cmd := setupOIDCProtocol(t, false)
	ctx := context.Background()
	for name, claims := range map[string]map[string]any{
		"issuer": {"iss": "https://wrong.example"}, "audience": {"aud": "wrong-client"}, "nonce": {"nonce": "wrong"},
		"expired": {"exp": time.Now().Add(-time.Hour).Unix()}, "emptySubject": {"sub": ""}, "subjectTooLong": {"sub": strings.Repeat("a", oidcSubjectMaxBytes+1)},
		"spacedSubject": {"sub": " employee "}, "azp": {"azp": "wrong"}, "multiAudienceMissingAzp": {"aud": []string{p.ClientID, "other"}},
		"missingIssuedAt": {"iat": nil}, "nullIssuedAt": {"iat": json.RawMessage("null")}, "invalidIssuedAt": {"iat": "not-a-time"},
	} {
		t.Run(name, func(t *testing.T) {
			p.Claims = claims
			start, err := s.AuthorizationURL(ctx, cmd.ID, "")
			require.NoError(t, err)
			state, code := p.Issue(start.AuthorizationURL)
			_, err = s.Callback(ctx, cmd.ID, state, code, "", start.BrowserBinding)
			require.ErrorIs(t, err, ErrOIDCIdentityInvalid)
		})
	}
	p.Claims = map[string]any{"aud": []string{p.ClientID, "other"}, "azp": p.ClientID}
	require.NotEmpty(t, completeOIDCCallback(t, s, p, cmd.ID).PendingTicket)
	p.Claims = map[string]any{}
	t.Run("signature", func(t *testing.T) {
		p.SigningKey = oidctest.New(t).Key
		defer func() { p.SigningKey = nil }()
		start, err := s.AuthorizationURL(ctx, cmd.ID, "")
		require.NoError(t, err)
		state, code := p.Issue(start.AuthorizationURL)
		_, err = s.Callback(ctx, cmd.ID, state, code, "", start.BrowserBinding)
		require.ErrorIs(t, err, ErrOIDCIdentityInvalid)
	})
	t.Run("pkce", func(t *testing.T) {
		start, err := s.AuthorizationURL(ctx, cmd.ID, "")
		require.NoError(t, err)
		u, _ := url.Parse(start.AuthorizationURL)
		q := u.Query()
		q.Set("code_challenge", "wrong-challenge")
		u.RawQuery = q.Encode()
		state, code := p.Issue(u.String())
		_, err = s.Callback(ctx, cmd.ID, state, code, "", start.BrowserBinding)
		require.ErrorIs(t, err, ErrOIDCIdentityInvalid)
	})
	start, err := s.AuthorizationURL(ctx, cmd.ID, "https://evil.example")
	require.NoError(t, err)
	state, code := p.Issue(start.AuthorizationURL)
	_, err = s.Callback(ctx, cmd.ID, state, code, "", "wrong-browser")
	require.ErrorIs(t, err, ErrOIDCStateInvalid)
	_, err = s.Callback(ctx, cmd.ID, state, code, "", start.BrowserBinding)
	require.ErrorIs(t, err, ErrOIDCStateInvalid)
	start, err = s.AuthorizationURL(ctx, cmd.ID, "//evil.example")
	require.NoError(t, err)
	state, code = p.Issue(start.AuthorizationURL)
	result, err := s.Callback(ctx, cmd.ID, state, code, "", start.BrowserBinding)
	require.NoError(t, err)
	require.Empty(t, result.RedirectURI)
	_, err = s.Callback(ctx, cmd.ID, state, code, "", start.BrowserBinding)
	require.ErrorIs(t, err, ErrOIDCStateInvalid)
}

func TestOIDCProtocolConfigurationChangesAndLinkAttempts(t *testing.T) {
	s, p, cmd := setupOIDCProtocol(t, false)
	ctx := context.Background()
	start, err := s.AuthorizationURL(ctx, cmd.ID, "")
	require.NoError(t, err)
	state, code := p.Issue(start.AuthorizationURL)
	pending := completeOIDCCallback(t, s, p, cmd.ID)
	cmd.Name = "Changed configuration"
	_, err = s.SaveIdentityProvider(ctx, cmd)
	require.NoError(t, err)
	cmd.Revision++
	_, err = s.Callback(ctx, cmd.ID, state, code, "", start.BrowserBinding)
	require.ErrorIs(t, err, ErrOIDCStateInvalid)
	_, err = s.Pending(ctx, cmd.ID, pending.PendingTicket, pending.PendingBinding)
	require.ErrorIs(t, err, ErrOIDCPendingInvalid)
	pending = completeOIDCCallback(t, s, p, cmd.ID)
	for i := int64(0); i < oidcLinkMaxAttempts; i++ {
		_, err = s.LinkIdentity(ctx, cmd.ID, pending.PendingTicket, pending.PendingBinding, "tier0", "wrong")
		require.ErrorIs(t, err, ErrOIDCLinkUnauthorized)
	}
	_, err = s.LinkIdentity(ctx, cmd.ID, pending.PendingTicket, pending.PendingBinding, "tier0", "tier0")
	require.ErrorIs(t, err, ErrOIDCLinkAttempts)
	for _, method := range []string{"client_secret_post", "none"} {
		cmd.AuthMethod, p.Method = method, method
		_, err = s.SaveIdentityProvider(ctx, cmd)
		require.NoError(t, err)
		cmd.Revision++
		require.NotEmpty(t, completeOIDCCallback(t, s, p, cmd.ID).PendingTicket)
	}
}

// 服务器端协议端点不得通过重定向把授权码、PKCE verifier 或客户端密钥带到另一地址。
func TestOIDCProtocolRejectsEndpointRedirects(t *testing.T) {
	s, p, cmd := setupOIDCProtocol(t, false)
	ctx := context.Background()
	var requests atomic.Int32
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer destination.Close()
	for _, endpoint := range []string{"/.well-known/openid-configuration", "/token", "/keys"} {
		t.Run(endpoint, func(t *testing.T) {
			p.Redirects = nil
			requests.Store(0)
			if endpoint == "/.well-known/openid-configuration" {
				p.Redirects = map[string]string{endpoint: destination.URL}
				_, err := s.TestIdentityProvider(ctx, cmd.ID)
				require.Error(t, err)
				_, err = s.AuthorizationURL(ctx, cmd.ID, "")
				require.Error(t, err)
			} else {
				start, err := s.AuthorizationURL(ctx, cmd.ID, "")
				require.NoError(t, err)
				state, code := p.Issue(start.AuthorizationURL)
				p.Redirects = map[string]string{endpoint: destination.URL}
				_, err = s.Callback(ctx, cmd.ID, state, code, "", start.BrowserBinding)
				require.ErrorIs(t, err, ErrOIDCIdentityInvalid)
			}
			require.Zero(t, requests.Load(), "must reject redirects before contacting their destination")
		})
	}
}

func TestOIDCProtocolAutomaticRegistration(t *testing.T) {
	s, p, cmd := setupOIDCProtocol(t, true)
	p.Claims["preferred_username"] = "new-employee@example.com"
	first := completeOIDCCallback(t, s, p, cmd.ID)
	require.NotNil(t, first.Login)
	require.Empty(t, first.PendingTicket)
	require.Equal(t, "new-employee", first.Login.User.UserName)
	require.NotContains(t, first.Login.ResourceKeys, "identity.provider.manage")
	again := completeOIDCCallback(t, s, p, cmd.ID)
	require.Equal(t, first.Login.User.ID, again.Login.User.ID)
	p.Claims["sub"] = "different-employee"
	conflict := completeOIDCCallback(t, s, p, cmd.ID)
	require.Nil(t, conflict.Login)
	require.NotEmpty(t, conflict.PendingTicket)
}
