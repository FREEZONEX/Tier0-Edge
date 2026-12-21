package auth

// 测试目标：auth 服务（service.go）的 DB 集成路径。
// 覆盖的正常路径：Login 成功（返回 token/资源键/UI 动作/默认密码标记）、CurrentUser、
// AuthenticateRequest（Bearer/edge_session cookie/token query/OAuth access token）、
// AuthenticateAPIKey、AuthenticateMQTTAPIKey、AuthenticateLegacyMQTTAPIKey。
// 覆盖的异常情况：用户不存在/禁用/密码错误、无凭证、非法 token、API key 无效。
// 说明：svctest 依赖 domain 包（import cycle），此处用 testkit 装配；
// seed 内置 tier0 用户（密码 tier0）。

import (
	"backend/internal/config"
	"backend/internal/infra/cache"
	"context"
	"crypto/sha256"
	"github.com/alicebob/miniredis/v2"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"backend/internal/contextx"
	"backend/internal/repo"
	"backend/internal/testkit"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
)

func newTestAuth(t *testing.T) (*Service, context.Context) {
	t.Helper()
	testkit.NewTestDB(t)
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, UserName: "tier0"})
	return New(ctx, "test-jwt-secret"), ctx
}

func TestAuthLogin(t *testing.T) {
	svc, _ := newTestAuth(t)

	// tier0/tier0 成功
	result, err := svc.Login(context.Background(), "tier0", "tier0")
	require.NoError(t, err)
	require.NotEmpty(t, result.Token)
	require.Equal(t, "tier0", result.User.UserName)
	require.True(t, result.ForceChangePassword) // 默认密码
	require.NotEmpty(t, result.ResourceKeys)
	require.NotNil(t, result.UIActions)

	// 错误密码
	_, err = svc.Login(context.Background(), "tier0", "wrong")
	require.Error(t, err)
	// 用户不存在
	_, err = svc.Login(context.Background(), "ghost", "x")
	require.Error(t, err)
}

func TestAuthCurrentUser(t *testing.T) {
	svc, ctx := newTestAuth(t)
	user, keys, uiActions, forceChange, err := svc.CurrentUser(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, int64(1), user.ID)
	require.NotEmpty(t, keys)
	require.True(t, forceChange)
	require.NotNil(t, uiActions)

	// Access-only authentication must not remove the UI's current password reminder.
	db := repo.GetCommonConn(ctx)
	hash, err := bcrypt.GenerateFromPassword([]byte("changed-password"), bcrypt.MinCost)
	require.NoError(t, err)
	require.NoError(t, db.Model(&repo.User{}).Where("user_id = ?", 1).Updates(map[string]any{"password": string(hash), "is_random_pwd": false}).Error)
	_, _, _, forceChange, err = svc.CurrentUser(ctx, 1)
	require.NoError(t, err)
	require.False(t, forceChange)
	require.NoError(t, db.Model(&repo.User{}).Where("user_id = ?", 1).Update("is_random_pwd", true).Error)
	_, _, _, forceChange, err = svc.CurrentUser(ctx, 1)
	require.NoError(t, err)
	require.True(t, forceChange)

	_, _, _, _, err = svc.CurrentUser(ctx, 999999)
	require.Error(t, err)
}

// API key requests and queued-work refresh must observe changes without an auth cache.
func TestAuthAPIKeyAndRefreshReloadAccess(t *testing.T) {
	svc, ctx := newTestAuth(t)
	db := repo.GetCommonConn(ctx)
	key, raw, err := svc.apiKeys.CreateAPIKey(ctx, "reload-access", 1, 1, "full_access", "external", "personal", []string{"uns.page"})
	require.NoError(t, err)
	original, err := svc.AuthenticateAPIKey(ctx, raw)
	require.NoError(t, err)
	require.Contains(t, original.ResourceKeys, "uns.page")
	require.NotEmpty(t, original.UIActions)
	check := func(allowed bool) {
		t.Helper()
		current, authErr := svc.AuthenticateAPIKey(ctx, raw)
		require.NoError(t, authErr)
		refreshed, refreshErr := svc.RefreshSubject(ctx, original)
		require.NoError(t, refreshErr)
		for _, subject := range []contextx.Subject{current, refreshed} {
			_, exists := subject.ResourceKeys["uns.page"]
			require.Equal(t, allowed, exists)
		}
	}
	// The current key scope is re-read, including refresh by non-secret key ID.
	_, err = svc.apiKeys.UpdateAPIKey(ctx, key.ID, 1, "", "full_access", []string{})
	require.NoError(t, err)
	check(false)
	_, err = svc.apiKeys.UpdateAPIKey(ctx, key.ID, 1, "", "full_access", []string{"uns.page"})
	require.NoError(t, err)
	check(true)
	// Resource removal and role membership removal affect the next request.
	require.NoError(t, db.Table("sys_resource_info").Where("resource_key = ?", "uns.page").Update("enabled", 0).Error)
	check(false)
	require.NoError(t, db.Table("sys_resource_info").Where("resource_key = ?", "uns.page").Update("enabled", 1).Error)
	require.NoError(t, db.Table("sys_workspace_user").Where("user_id = ? AND deleted_time = 0", 1).Update("deleted_time", 1).Error)
	check(false)
	refreshed, err := svc.RefreshSubject(ctx, original)
	require.NoError(t, err)
	require.Empty(t, refreshed.UIActions)
	require.NoError(t, db.Table("sys_workspace_user").Where("user_id = ? AND deleted_time = 1", 1).Update("deleted_time", 0).Error)
	check(true)
	// A disabled owner is rejected by both entry points, even with a valid key.
	require.NoError(t, db.Model(&repo.User{}).Where("user_id = ?", 1).Update("status", 0).Error)
	_, err = svc.AuthenticateAPIKey(ctx, raw)
	require.Error(t, err)
	_, err = svc.RefreshSubject(ctx, original)
	require.Error(t, err)
	require.NoError(t, db.Model(&repo.User{}).Where("user_id = ?", 1).Update("status", 1).Error)
	check(true)
	// Revocation is effective immediately for both raw-key and queued-work paths.
	require.NoError(t, svc.apiKeys.DeleteAPIKey(ctx, key.ID, 1))
	_, err = svc.AuthenticateAPIKey(ctx, raw)
	require.Error(t, err)
	_, err = svc.RefreshSubject(ctx, original)
	require.Error(t, err)
}

// 平台工作负载使用已有 owner_id=0 签发模型；当前范围和撤销在所有入口一致生效。
func TestAuthPlatformWorkloadCurrentAuthority(t *testing.T) {
	svc, ctx := newTestAuth(t)
	db := repo.GetCommonConn(ctx)
	key, raw, err := svc.apiKeys.CreateAPIKey(ctx, "platform-workload", 0, 1, "full_access", "internal", "service", []string{"uns.read", "uns.write", "unknown.resource"})
	require.NoError(t, err)
	original, err := svc.AuthenticateAPIKey(ctx, raw)
	require.NoError(t, err)
	require.Zero(t, original.UserID)
	require.Empty(t, original.UserName)
	require.Empty(t, original.UIActions)
	require.NotContains(t, original.ResourceKeys, "unknown.resource")
	original.MCPRestricted, original.MCPScopes, original.MCPGrantID = true, []string{"uns.read"}, "current-consent"
	check := func(read, write bool, mode string) {
		t.Helper()
		current, err := svc.AuthenticateAPIKey(ctx, raw)
		require.NoError(t, err)
		refreshed, err := svc.RefreshSubject(ctx, original)
		require.NoError(t, err)
		require.True(t, refreshed.MCPRestricted)
		require.Equal(t, original.MCPScopes, refreshed.MCPScopes)
		require.Equal(t, original.MCPGrantID, refreshed.MCPGrantID)
		published, err := svc.ResolveProgramAuthority(ctx, repo.ProgramAuthorityRef{Kind: "api_key", ID: key.ID})
		require.NoError(t, err)
		mqtt, err := svc.AuthenticateMQTTAPIKey(ctx, raw)
		require.NoError(t, err)
		rechecked, valid, err := svc.RevalidateMQTTAPIKey(ctx, key.ID)
		require.NoError(t, err)
		require.True(t, valid)
		for i, subject := range []contextx.Subject{current, refreshed, published, mqtt, rechecked} {
			require.Zero(t, subject.UserID)
			require.Equal(t, key.ID, subject.APIKeyID)
			require.Equal(t, "service", subject.KeyType)
			require.Equal(t, mode, subject.APIKeyPermission)
			require.Equal(t, read, contextx.HasResource(subject, "uns.read"))
			// Refresh retains the original read-only MCP consent ceiling.
			require.Equal(t, write && i != 1, contextx.HasResource(subject, "uns.write"))
		}
	}
	check(true, true, "full_access")
	// 无关人员被停用及撤销角色，不影响平台自己的已签发权限。
	require.NoError(t, db.Model(&repo.User{}).Where("user_id=1").Update("status", 0).Error)
	require.NoError(t, db.Table("sys_workspace_user").Where("user_id=1").Update("deleted_time", 1).Error)
	check(true, true, "full_access")
	require.NoError(t, db.Table("sys_resource_info").Where("resource_key=?", "uns.write").Update("enabled", 0).Error)
	check(true, false, "full_access")
	_, err = svc.apiKeys.UpdateAPIKey(ctx, key.ID, 0, "", "read_only", []string{"uns.read"})
	require.NoError(t, err)
	check(true, false, "read_only")
	require.NoError(t, svc.apiKeys.DeleteAPIKey(ctx, key.ID, 0))
	_, err = svc.AuthenticateAPIKey(ctx, raw)
	require.Error(t, err)
	_, err = svc.RefreshSubject(ctx, original)
	require.Error(t, err)
	_, err = svc.ResolveProgramAuthority(ctx, repo.ProgramAuthorityRef{Kind: "api_key", ID: key.ID})
	require.Error(t, err)
	_, err = svc.AuthenticateMQTTAPIKey(ctx, raw)
	require.Error(t, err)
	_, valid, err := svc.RevalidateMQTTAPIKey(ctx, key.ID)
	require.NoError(t, err)
	require.False(t, valid)
}

func TestAuthPlatformAppAndInvalidWorkloadShapes(t *testing.T) {
	svc, ctx := newTestAuth(t)
	db := repo.GetCommonConn(ctx)
	key, raw, err := svc.apiKeys.CreateAppDataKey(ctx, "platform-App", "application", 0, 1, []string{"uns.read"})
	require.NoError(t, err)
	app, err := svc.AuthenticateAPIKey(ctx, raw)
	require.NoError(t, err)
	require.Zero(t, app.UserID)
	require.Equal(t, "application", app.APIKeyAppID)
	require.Equal(t, "app", app.KeyType)
	current, err := svc.RefreshSubject(ctx, app)
	require.NoError(t, err)
	require.Equal(t, app, current)
	_, err = svc.ResolveProgramAuthority(ctx, repo.ProgramAuthorityRef{Kind: "api_key", ID: key.ID})
	require.Error(t, err)
	_, err = svc.AuthenticateMQTTAPIKey(ctx, raw)
	require.Error(t, err)
	_, valid, err := svc.RevalidateMQTTAPIKey(ctx, key.ID)
	require.NoError(t, err)
	require.False(t, valid)
	// 不能利用 App 标记获得不经过 App-data grant 的工作区身份。
	for _, usage := range []string{"external", "internal", ""} {
		require.NoError(t, db.Table("sys_api_key").Where("id=?", key.ID).Update("usage_type", usage).Error)
		_, err = svc.AuthenticateAPIKey(ctx, raw)
		require.Error(t, err)
		_, err = svc.RefreshSubject(ctx, app)
		require.Error(t, err)
	}
	require.NoError(t, db.Table("sys_api_key").Where("id=?", key.ID).Update("usage_type", repo.APIKeyUsageAppData).Error)
	for _, tc := range []struct {
		column string
		value  any
	}{
		{"app_id", "other-application"}, {"owner_type", "service"}, {"owner_id", int64(1)},
	} {
		t.Run(tc.column, func(t *testing.T) {
			require.NoError(t, db.Table("sys_api_key").Where("id=?", key.ID).Update(tc.column, tc.value).Error)
			_, err := svc.RefreshSubject(ctx, app)
			require.Error(t, err)
			require.NoError(t, db.Table("sys_api_key").Where("id=?", key.ID).Updates(map[string]any{"owner_type": "app", "owner_id": 0, "app_id": "application"}).Error)
		})
	}
	for _, kind := range []string{"personal", "agent", "app"} {
		t.Run("unbound "+kind, func(t *testing.T) {
			_, raw, err := svc.apiKeys.CreateAPIKey(ctx, "invalid-"+kind, 0, 1, "full_access", "external", kind, []string{"uns.read"})
			require.NoError(t, err)
			_, err = svc.AuthenticateAPIKey(ctx, raw)
			require.Error(t, err)
			_, err = svc.AuthenticateMQTTAPIKey(ctx, raw)
			require.Error(t, err)
		})
	}
}

// 历史人员委托 Key 保留当前 owner 与 Key 的交集，不能因类型是 service 而扩权。
func TestAuthDelegatedKeysKeepCurrentOwnerCeiling(t *testing.T) {
	svc, ctx := newTestAuth(t)
	db := repo.GetCommonConn(ctx)
	for _, kind := range []string{"personal", "service", "agent", "app"} {
		t.Run(kind, func(t *testing.T) {
			key, raw, err := svc.apiKeys.CreateAPIKey(ctx, "delegated-"+kind, 1, 1, "full_access", "internal", kind, []string{"uns.read", "uns.write"})
			require.NoError(t, err)
			original, err := svc.AuthenticateAPIKey(ctx, raw)
			require.NoError(t, err)
			require.EqualValues(t, 1, original.UserID)
			require.Contains(t, original.ResourceKeys, "uns.write")
			require.NoError(t, db.Table("sys_workspace_user").Where("user_id=1").Update("deleted_time", 1).Error)
			current, err := svc.AuthenticateAPIKey(ctx, raw)
			require.NoError(t, err)
			require.Empty(t, current.ResourceKeys)
			current, err = svc.RefreshSubject(ctx, original)
			require.NoError(t, err)
			require.Empty(t, current.ResourceKeys)
			require.NoError(t, db.Table("sys_workspace_user").Where("user_id=1").Update("deleted_time", 0).Error)
			// 旧正用户快照没有 KeyType 时仍按同一 owner/App 绑定恢复当前真实类型。
			legacy := original
			legacy.KeyType = ""
			current, err = svc.RefreshSubject(ctx, legacy)
			require.NoError(t, err)
			require.Equal(t, kind, current.KeyType)
			require.NoError(t, db.Table("sys_api_key").Where("id=?", key.ID).Update("owner_id", 0).Error)
			_, err = svc.RefreshSubject(ctx, original)
			require.Error(t, err)
			require.NoError(t, db.Table("sys_api_key").Where("id=?", key.ID).Update("owner_id", 1).Error)
			require.NoError(t, db.Model(&repo.User{}).Where("user_id=1").Update("status", 0).Error)
			_, err = svc.AuthenticateAPIKey(ctx, raw)
			require.Error(t, err)
			_, err = svc.RefreshSubject(ctx, original)
			require.Error(t, err)
			require.NoError(t, db.Model(&repo.User{}).Where("user_id=1").Update("status", 1).Error)
		})
	}
}

func TestResolveProgramAuthorityCurrentIdentity(t *testing.T) {
	svc, ctx := newTestAuth(t)
	db := repo.GetCommonConn(ctx)
	userRef := repo.ProgramAuthorityRef{Kind: "user", ID: 1}
	user, err := svc.ResolveProgramAuthority(ctx, userRef)
	require.NoError(t, err)
	require.Equal(t, "session", user.AuthType)
	require.Zero(t, user.APIKeyID)
	key, _, err := svc.apiKeys.CreateAPIKey(ctx, "publisher", 1, 1, "full_access", "external", "personal", []string{"uns.read"})
	require.NoError(t, err)
	keyRef := repo.ProgramAuthorityRef{Kind: "api_key", ID: key.ID}
	current, err := svc.ResolveProgramAuthority(ctx, keyRef)
	require.NoError(t, err)
	require.Equal(t, key.ID, current.APIKeyID)
	require.Equal(t, "apiKey", current.AuthType)
	require.Equal(t, "personal", current.KeyType)
	require.Equal(t, map[string]struct{}{"uns.read": {}}, current.ResourceKeys, "owner's broader role cannot replace the key scope")
	for _, ref := range []repo.ProgramAuthorityRef{userRef, keyRef} {
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		_, err := svc.ResolveProgramAuthority(cancelled, ref)
		require.ErrorIs(t, err, context.Canceled)
		require.False(t, IsUnauthorized(err), "lookup cancellation is not a confirmed revocation")
	}
	// Simulate an unavailable permissions table while the principal itself exists.
	require.NoError(t, db.Exec("ALTER TABLE public.sys_workspace_user RENAME TO unavailable_workspace_user").Error)
	for _, ref := range []repo.ProgramAuthorityRef{userRef, keyRef} {
		_, err := svc.ResolveProgramAuthority(ctx, ref)
		require.Error(t, err)
		require.False(t, IsUnauthorized(err), "database failure must remain retryable")
	}
	require.NoError(t, db.Exec("ALTER TABLE public.unavailable_workspace_user RENAME TO sys_workspace_user").Error)

	_, err = svc.apiKeys.UpdateAPIKey(ctx, key.ID, 1, "", "read_only", []string{"uns.read"})
	require.NoError(t, err)
	current, err = svc.ResolveProgramAuthority(ctx, keyRef)
	require.NoError(t, err)
	require.Equal(t, "read_only", current.APIKeyPermission)
	for _, field := range []struct {
		table, where, column string
		denied, restored     any
	}{
		{"sys_user_info", "user_id=1", "status", 0, 1},
		{"sys_workspace_user", "user_id=1", "deleted_time", 1, 0},
	} {
		require.NoError(t, db.Table(field.table).Where(field.where).Update(field.column, field.denied).Error)
		for _, ref := range []repo.ProgramAuthorityRef{userRef, keyRef} {
			_, err = svc.ResolveProgramAuthority(ctx, ref)
			require.True(t, IsUnauthorized(err))
		}
		require.NoError(t, db.Table(field.table).Where(field.where).Update(field.column, field.restored).Error)
	}
	// A current key record cannot be reinterpreted as an App/Agent publisher.
	for _, kind := range []string{"app", "agent"} {
		require.NoError(t, db.Model(&repo.APIKey{}).Where("id=?", key.ID).Update("owner_type", kind).Error)
		_, err = svc.ResolveProgramAuthority(ctx, keyRef)
		require.True(t, IsUnauthorized(err))
	}
	require.NoError(t, db.Model(&repo.APIKey{}).Where("id=?", key.ID).Update("owner_type", "personal").Error)
	_, err = svc.apiKeys.UpdateAPIKey(ctx, key.ID, 1, "", "full_access", []string{})
	require.NoError(t, err)
	_, err = svc.ResolveProgramAuthority(ctx, keyRef)
	require.True(t, IsUnauthorized(err))
	require.NoError(t, svc.apiKeys.DeleteAPIKey(ctx, key.ID, 1))
	_, err = svc.ResolveProgramAuthority(ctx, keyRef)
	require.True(t, IsUnauthorized(err))
	for _, ref := range []repo.ProgramAuthorityRef{{Kind: "user"}, {Kind: "user", ID: 999999}, {Kind: "app", ID: 1}, {Kind: "api_key", ID: 999999}} {
		_, err = svc.ResolveProgramAuthority(ctx, ref)
		require.True(t, IsUnauthorized(err))
	}
}

func TestResolveProgramOAuthAuthorityConsentCeiling(t *testing.T) {
	svc, ctx := newTestAuth(t)
	store := repo.NewMcpOAuthRepo(ctx)
	require.NoError(t, store.CreateClient(ctx, repo.McpOAuthClient{ClientID: "publisher-client", Name: "publisher", Enabled: true, RedirectURIs: []byte(`[]`)}))
	grant := repo.McpOAuthGrant{GrantID: "publisher-grant", ClientID: "publisher-client", UserID: 1, Scope: "uns.read uns.stream.manage", ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}
	require.NoError(t, store.CreateGrant(ctx, grant))
	ref := repo.ProgramAuthorityRef{Kind: "mcp_oauth", ID: 1, GrantID: grant.GrantID, Scopes: []string{"uns.read"}}
	current, err := svc.ResolveProgramAuthority(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, "mcpOAuth", current.AuthType)
	require.True(t, current.MCPRestricted)
	require.Equal(t, grant.GrantID, current.MCPGrantID)
	require.Equal(t, []string{"uns.read"}, current.MCPScopes)
	require.Equal(t, map[string]struct{}{"uns.read": {}}, current.ResourceKeys, "current owner/grant rights cannot grow a publication's consent")
	ref.Scopes = []string{"uns.read", "uns.stream.manage"}
	db := repo.GetCommonConn(ctx)
	require.NoError(t, db.Model(&repo.McpOAuthGrant{}).Where("grant_id=?", grant.GrantID).Update("scope", "uns.read").Error)
	current, err = svc.ResolveProgramAuthority(ctx, ref)
	require.NoError(t, err)
	require.False(t, contextx.HasResource(current, "uns.stream.manage"), "current consent can shrink the frozen scope")
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = svc.ResolveProgramAuthority(cancelled, ref)
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, IsUnauthorized(err))
	wrong := ref
	wrong.ID = 2
	_, err = svc.ResolveProgramAuthority(ctx, wrong)
	require.True(t, IsUnauthorized(err))
	for _, field := range []struct {
		table, column    string
		denied, restored any
	}{
		{"sys_mcp_oauth_client", "enabled", false, true},
		{"sys_mcp_oauth_grant", "revoked_at", time.Now().UnixMilli(), int64(0)},
		{"sys_mcp_oauth_grant", "expires_at", time.Now().Add(-time.Second).UnixMilli(), grant.ExpiresAt},
	} {
		query := db.Table(field.table)
		if field.table == "sys_mcp_oauth_client" {
			query = query.Where("client_id=?", grant.ClientID)
		} else {
			query = query.Where("grant_id=?", grant.GrantID)
		}
		require.NoError(t, query.Update(field.column, field.denied).Error)
		_, err = svc.ResolveProgramAuthority(ctx, ref)
		require.True(t, IsUnauthorized(err), field.column)
		require.NoError(t, query.Update(field.column, field.restored).Error)
	}
	require.NoError(t, db.Table("sys_user_info").Where("user_id=1").Update("status", 0).Error)
	_, err = svc.ResolveProgramAuthority(ctx, ref)
	require.True(t, IsUnauthorized(err))
}

func TestAuthAuthenticateRequest(t *testing.T) {
	svc, _ := newTestAuth(t)

	// 无凭证
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	_, err := svc.AuthenticateRequest(r)
	require.Error(t, err)

	// Bearer token
	result, err := svc.Login(context.Background(), "tier0", "tier0")
	require.NoError(t, err)
	// A cold hint (an existing session after restart) must stay cold across
	// ordinary requests. Only a caller displaying the reminder needs it.
	fingerprint := sha256.Sum256([]byte(result.User.Password))
	key := string(fingerprint[:])
	defaultPasswordHints().Del(key)
	r = httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("Authorization", "Bearer "+result.Token)
	subject, err := svc.AuthenticateRequest(r)
	require.NoError(t, err)
	require.Equal(t, int64(1), subject.UserID)
	require.Equal(t, "session", subject.AuthType)

	// cookie
	r = httptest.NewRequest(http.MethodGet, "/", nil)
	r.AddCookie(&http.Cookie{Name: "edge_session", Value: result.Token})
	subject, err = svc.AuthenticateRequest(r)
	require.NoError(t, err)
	require.Equal(t, int64(1), subject.UserID)

	// token query
	r = httptest.NewRequest(http.MethodGet, "/?token="+result.Token, nil)
	subject, err = svc.AuthenticateRequest(r)
	require.NoError(t, err)
	require.Equal(t, int64(1), subject.UserID)

	_, cached := defaultPasswordHints().Get(key)
	require.False(t, cached)
	_, _, _, remind, err := svc.CurrentUser(r.Context(), subject.UserID)
	require.NoError(t, err)
	require.True(t, remind)
	hint, cached := defaultPasswordHints().Get(key)
	require.True(t, cached)
	require.Equal(t, true, hint)

	// 非法 token
	r = httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("Authorization", "Bearer invalid-token")
	_, err = svc.AuthenticateRequest(r)
	require.Error(t, err)
}

func TestAuthOAuthAccessToken(t *testing.T) {
	svc, ctx := newTestAuth(t)
	oauthRepo := repo.NewOAuthRepo(ctx)

	// 签发 OAuth access token（任意 clientID，token 全局有效）
	token, _, err := oauthRepo.CreateOAuthAccessToken(ctx, "oc_test", 1, "openid", 3600)
	require.NoError(t, err)

	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	subject, err := svc.AuthenticateRequest(r)
	require.NoError(t, err)
	require.Equal(t, int64(1), subject.UserID)
	require.Equal(t, "oauth", subject.AuthType)
}

func TestAuthAPIKeyPaths(t *testing.T) {
	svc, ctx := newTestAuth(t)
	apiKeys := repo.NewAPIKeyRepo(ctx)

	// 创建 API key（带 resource key，否则 ResourceKeys 为空）
	_, raw, err := apiKeys.CreateAPIKey(ctx, "test-key", 1, 1, "full_access", "external", "personal", []string{"uns.page"})
	require.NoError(t, err)
	require.NotEmpty(t, raw)

	// AuthenticateAPIKey
	subject, err := svc.AuthenticateAPIKey(ctx, raw)
	require.NoError(t, err)
	require.Equal(t, int64(1), subject.UserID)
	require.Equal(t, "apiKey", subject.AuthType)
	require.Equal(t, "test-key", subject.APIKeyName)
	require.NotEmpty(t, subject.ResourceKeys)

	// AuthenticateMQTTAPIKey
	subject, err = svc.AuthenticateMQTTAPIKey(ctx, raw)
	require.NoError(t, err)
	require.Equal(t, "apiKey", subject.AuthType)
	require.Equal(t, int64(1), subject.UserID)

	// 空 key
	_, err = svc.AuthenticateAPIKey(ctx, "")
	require.Error(t, err)
	_, err = svc.AuthenticateMQTTAPIKey(ctx, "")
	require.Error(t, err)

	// 非法 key
	_, err = svc.AuthenticateAPIKey(ctx, "invalid-key")
	require.Error(t, err)
}

func TestAuthLegacyMQTTAPIKey(t *testing.T) {
	svc, ctx := newTestAuth(t)

	// 非 t0_ 前缀
	_, err := svc.AuthenticateLegacyMQTTAPIKey(ctx, "sk-test")
	require.Error(t, err)

	// t0_ 但 app_api_keys 未注册
	_, err = svc.AuthenticateLegacyMQTTAPIKey(ctx, "t0_not_registered")
	require.Error(t, err)

	// 注册应用 key 后：legacy 路径先命中 app_api_keys 存在性检查，
	// 随后二次校验 sys_api_key（workspace-encoded key）；测试未插入
	// sys_api_key 记录，因此仍返回 unauthorized。此处锁定"存在性检查通过、
	// 进入二次校验"的边界：不再因 app key 缺失而提前返回。
	appKeys := repo.NewAppApiKeyRepo(ctx)
	require.NoError(t, appKeys.Insert(ctx, &repo.AppApiKey{
		AppID:     "app-1",
		Name:      "default",
		ApiKey:    "t0_legacy_valid",
		ProjectID: 1,
	}))
	_, err = svc.AuthenticateLegacyMQTTAPIKey(ctx, "t0_legacy_valid")
	require.Error(t, err)
}

func TestAuthUsesDefaultPasswordRealHash(t *testing.T) {
	hash, err := bcrypt.GenerateFromPassword([]byte("tier0"), bcrypt.MinCost)
	require.NoError(t, err)
	require.True(t, UsesDefaultPassword(repo.User{Password: string(hash)}))
	// 注意：bcrypt 只读固定长度，尾部追加字符不会改变比对结果；
	// 用真正不同的密码生成 hash 才不匹配。
	otherHash, err := bcrypt.GenerateFromPassword([]byte("tier0x"), bcrypt.MinCost)
	require.NoError(t, err)
	require.False(t, UsesDefaultPassword(repo.User{Password: string(otherHash)}))
}

func TestMiniEntryUsesExistingSessionWithOptionalPasswordReminder(t *testing.T) {
	service, ctx := newTestAuth(t)
	r := miniredis.RunT(t)
	client := cache.Open(config.RedisConf{Addr: r.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	login, err := service.Login(ctx, "tier0", "tier0")
	require.NoError(t, err)
	require.True(t, login.ForceChangePassword, "the initial-password reminder remains available")
	subject, expires, err := service.ValidateMiniEntrySession(ctx, login.Token)
	require.NoError(t, err)
	require.Equal(t, int64(1), subject.UserID)
	originalExpiry, err := time.Parse(time.RFC3339, login.SessionExpireAt)
	require.NoError(t, err)
	require.True(t, expires.Equal(originalExpiry), "handoff must not extend login lifetime")
	grant := MiniEntryGrant{Token: login.Token, ProjectID: 1, AppID: 2}
	ticket, err := service.CreateMiniEntry(ctx, client, grant)
	require.NoError(t, err)
	require.True(t, miniTicketPattern.MatchString(ticket))
	require.Equal(t, miniEntryTTL, r.TTL(miniEntryKey(ticket)))
	_, err = service.CreateMiniEntry(ctx, client, grant)
	require.Error(t, err, "immediate duplicate issuance should be throttled")
	got, err := service.TakeMiniEntry(ctx, client, ticket)
	require.NoError(t, err)
	require.Equal(t, grant, got)
	_, err = service.TakeMiniEntry(ctx, client, ticket)
	require.Error(t, err)
}
