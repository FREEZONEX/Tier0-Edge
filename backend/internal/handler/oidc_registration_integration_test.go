package handler_test

// 验证新用户完整注册链路：真实 HTTP + OIDC 签名/PKCE + 生产 PG 迁移和权限中间件。
// 覆盖用户名冲突恢复、最低角色、重复登录不重复建号、票据重放和同邮箱不同外部身份。
import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"backend/internal/config"
	domainauth "backend/internal/domain/auth"
	"backend/internal/handler"
	"backend/internal/infra/cache"
	"backend/internal/repo"
	"backend/internal/testkit/oidctest"
	"github.com/stretchr/testify/require"
	"github.com/zeromicro/go-zero/rest"
	"github.com/zeromicro/go-zero/rest/router"
)

func TestOIDCNewAccountHTTP(t *testing.T) {
	c := newOIDCServiceContext(t)
	ctx := context.Background()
	c.Config.ExternalLogin = &config.ExternalLoginConf{Enabled: true}
	p := oidctest.New(t)
	p.Claims = map[string]any{"preferred_username": nil, "roles": []string{"admin"}, "groups": []string{"admin"}, "email": "same@example.com"}
	srv, err := rest.NewServer(rest.RestConf{})
	require.NoError(t, err)
	handler.RegisterHandlers(srv, c)
	routes := router.NewRouter()
	for _, route := range srv.Routes() {
		require.NoError(t, routes.Handle(route.Method, route.Path, route.Handler))
	}
	web := httptest.NewServer(routes)
	t.Cleanup(web.Close)
	memoryCache := cache.Open(config.RedisConf{Driver: "memory"})
	t.Cleanup(func() { _ = memoryCache.Close() })
	c.App.OIDC = domainauth.NewOIDCService(c.App.Auth, memoryCache, true, web.URL)
	newClient := func() *http.Client {
		jar, e := cookiejar.New(nil)
		require.NoError(t, e)
		return &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	call := func(client *http.Client, method, path, token string, body any) (int, http.Header, map[string]any) {
		t.Helper()
		var data []byte
		if body != nil {
			data, err = json.Marshal(body)
			require.NoError(t, err)
		}
		if strings.HasPrefix(path, "/") {
			path = web.URL + path
		}
		req, e := http.NewRequest(method, path, bytes.NewReader(data))
		require.NoError(t, e)
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, e := client.Do(req)
		require.NoError(t, e)
		defer resp.Body.Close()
		raw, e := io.ReadAll(resp.Body)
		require.NoError(t, e)
		out := map[string]any{}
		if len(raw) > 0 && strings.Contains(resp.Header.Get("Content-Type"), "application/json") {
			require.NoError(t, json.Unmarshal(raw, &out))
		}
		return resp.StatusCode, resp.Header, out
	}
	manager := newClient()
	login, err := c.App.Auth.Login(ctx, "tier0", "tier0")
	require.NoError(t, err)
	config := map[string]any{"name": "New employee SSO", "issuer": p.URL, "clientId": p.ClientID, "clientSecret": p.Secret, "authMethod": p.Method, "scopes": []string{"openid", "profile", "email"}, "enabled": true, "allowRegistration": true}
	status, _, result := call(manager, "POST", "/api/core/iam/identity-providers", login.Token, config)
	require.Equal(t, 200, status, result)
	provider := result["data"].(map[string]any)["provider"].(map[string]any)
	id := provider["id"].(string)
	base := "/api/core/auth/sso/" + id
	flow := func(client *http.Client) *url.URL {
		t.Helper()
		status, h, _ := call(client, "GET", base+"/start?redirectUri=%2Flaunchpad", "", nil)
		require.Equal(t, 302, status)
		status, h, _ = call(client, "GET", h.Get("Location"), "", nil)
		require.Equal(t, 302, status)
		status, h, _ = call(client, "GET", h.Get("Location"), "", nil)
		require.Equal(t, 302, status)
		location, e := url.Parse(h.Get("Location"))
		require.NoError(t, e)
		require.Empty(t, location.Query().Get("ssoError"), location.String())
		return location
	}
	countRows := func(table string) int64 {
		t.Helper()
		var n int64
		require.NoError(t, c.App.Store.CommonDB().Table(table).Count(&n).Error)
		return n
	}
	tables := []string{"sys_user_info", "sys_workspace_user", "sys_user_config", "sys_oidc_identity"}
	before := map[string]int64{}
	for _, table := range tables {
		before[table] = countRows(table)
	}
	client := newClient()
	location := flow(client)
	ticket := location.Query().Get("ssoTicket")
	require.NotEmpty(t, ticket)
	status, _, result = call(client, "GET", base+"/pending?ticket="+url.QueryEscape(ticket), "", nil)
	require.Equal(t, 200, status, result)
	pending := result["data"].(map[string]any)
	require.Equal(t, true, pending["allowRegistration"])
	require.Equal(t, "/launchpad", pending["redirectUri"])

	// 原账号名冲突时不得消费 pending，用户可以修改名称继续。
	status, _, result = call(client, "POST", base+"/complete", "", map[string]string{"ticket": ticket, "username": "tier0"})
	require.Equal(t, 409, status, result)
	for _, table := range tables {
		require.Equal(t, before[table], countRows(table), table)
	}
	endpoint, err := url.Parse(web.URL + base + "/complete")
	require.NoError(t, err)
	savedCookies := client.Jar.Cookies(endpoint)
	// 名称为 admin 也必须是普通 Operator，不得继承上游 roles/groups 管理员声明。
	status, h, result := call(client, "POST", base+"/complete", "", map[string]string{"ticket": ticket, "username": "admin"})
	require.Equal(t, 200, status, result)
	requireOIDCBrowserSession(t, (&http.Response{Header: h}).Cookies())
	user := result["data"].(map[string]any)
	userID := int64(user["userId"].(float64))
	token := user["token"].(string)
	require.NotEqual(t, int64(1), userID)
	require.Equal(t, repo.BuiltinRoleOperator, user["roleCode"])
	require.Equal(t, false, user["forceChangePassword"])
	require.Contains(t, strings.Join(h.Values("Set-Cookie"), ";"), "Max-Age=0")
	for _, table := range tables {
		require.Equal(t, before[table]+1, countRows(table), table)
	}
	var roleID int64
	require.NoError(t, c.App.Store.CommonDB().Table("sys_workspace_user").Where("user_id = ?", userID).Select("role_id").Scan(&roleID).Error)
	require.Equal(t, repo.SystemRoleOperatorID, roleID)
	status, _, result = call(client, "GET", "/api/core/auth/me", token, nil)
	require.Equal(t, 200, status)
	require.Equal(t, float64(userID), result["data"].(map[string]any)["userId"])
	keys := result["data"].(map[string]any)["resourceKeys"]
	status, _, result = call(client, "GET", "/api/core/app-runtime/launchpad", token, nil)
	requireOIDCLaunchpadAccess(t, keys, status, result)
	status, _, _ = call(client, "GET", "/api/core/launchpad/projects", token, nil)
	require.Equal(t, http.StatusForbidden, status)
	status, _, result = call(client, "GET", "/api/core/auth/config", token, nil)
	require.Equal(t, 200, status)
	require.Equal(t, repo.DefaultOperatorHomePage, result["data"].(map[string]any)["homePage"])
	for _, path := range []string{"/api/core/iam/users", "/api/core/iam/identity-providers"} {
		status, _, _ = call(client, "GET", path, token, nil)
		require.Equal(t, 403, status, path)
	}
	// 即使恢复成功前的浏览器 Cookie，消费后的注册票据也不能重放。
	replay := newClient()
	replay.Jar.SetCookies(endpoint, savedCookies)
	status, _, result = call(replay, "POST", base+"/complete", "", map[string]string{"ticket": ticket, "username": "replayed-user"})
	require.Equal(t, 400, status, result)
	for _, table := range tables {
		require.Equal(t, before[table]+1, countRows(table), table)
	}
	returning := newClient()
	location = flow(returning)
	require.Equal(t, "1", location.Query().Get("ssoComplete"))
	require.Empty(t, location.Query().Get("ssoTicket"))
	status, _, result = call(returning, "GET", "/api/core/auth/me", "", nil)
	require.Equal(t, 200, status)
	require.Equal(t, float64(userID), result["data"].(map[string]any)["userId"])
	keys = result["data"].(map[string]any)["resourceKeys"]
	status, _, result = call(returning, "GET", "/api/core/app-runtime/launchpad", "", nil)
	requireOIDCLaunchpadAccess(t, keys, status, result)
	status, _, _ = call(returning, "GET", "/api/core/launchpad/projects", "", nil)
	require.Equal(t, http.StatusForbidden, status)
	for _, table := range tables {
		require.Equal(t, before[table]+1, countRows(table), table)
	}

	// 同邮箱不代表同一个外部身份；不同 sub 必须单独创建/绑定。
	p.Claims["sub"] = "employee-second"
	second := newClient()
	location = flow(second)
	secondTicket := location.Query().Get("ssoTicket")
	require.NotEmpty(t, secondTicket)
	status, _, result = call(second, "POST", base+"/complete", "", map[string]string{"ticket": secondTicket, "username": "another-employee"})
	require.Equal(t, 200, status, result)
	require.NotEqual(t, float64(userID), result["data"].(map[string]any)["userId"])
	for _, table := range tables {
		require.Equal(t, before[table]+2, countRows(table), table)
	}

	// 关闭注册后，即使手工提交 complete 也不能创建用户。
	config["revision"] = provider["revision"]
	config["allowRegistration"] = false
	status, _, result = call(manager, "PUT", "/api/core/iam/identity-providers/"+id, login.Token, config)
	require.Equal(t, 200, status, result)
	p.Claims["sub"] = "employee-registration-disabled"
	disabled := newClient()
	location = flow(disabled)
	disabledTicket := location.Query().Get("ssoTicket")
	status, _, result = call(disabled, "GET", base+"/pending?ticket="+url.QueryEscape(disabledTicket), "", nil)
	require.Equal(t, 200, status, result)
	require.Equal(t, false, result["data"].(map[string]any)["allowRegistration"])
	status, _, result = call(disabled, "POST", base+"/complete", "", map[string]string{"ticket": disabledTicket, "username": "blocked-user"})
	require.Equal(t, 403, status, result)
	for _, table := range tables {
		require.Equal(t, before[table]+2, countRows(table), table)
	}
}
