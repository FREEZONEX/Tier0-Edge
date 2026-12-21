package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"backend/internal/appgateway"
	"backend/internal/config"
	domainauth "backend/internal/domain/auth"
	"backend/internal/domain/license"
	"backend/internal/domain/notify"
	"backend/internal/handler"
	"backend/internal/repo"
	"backend/internal/svc"
	"backend/internal/svc/svctest"
	"backend/internal/testkit"
	"backend/internal/testkit/oidctest"
	"github.com/stretchr/testify/require"
	"github.com/zeromicro/go-zero/rest"
	"github.com/zeromicro/go-zero/rest/router"
	"golang.org/x/crypto/bcrypt"
	"net/url"
	"strconv"
	"strings"
)

// 同一真实路由与中间件用于 API 回归和可选 Playwright 验证；无业务 mock 接口。
func TestOIDCIntegration(t *testing.T) {
	c := svctest.NewTestServiceContext(t)
	ctx := context.Background()
	c.App.Notify = notify.New(ctx)
	c.Config.ExternalLogin = &config.ExternalLoginConf{Enabled: true}
	c.App.OIDC = domainauth.NewOIDCService(c.App.Auth, testkit.NewTestCache(t), true, "http://127.0.0.1:5179")
	p := oidctest.New(t)
	srv, err := rest.NewServer(rest.RestConf{})
	require.NoError(t, err)
	handler.RegisterHandlers(srv, c)
	r := router.NewRouter()
	for _, route := range srv.Routes() {
		require.NoError(t, r.Handle(route.Method, route.Path, route.Handler))
	}
	// 语言包通过生产文件读取；测试仅切换 cwd。
	cwd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(filepath.Join(cwd, "../..")))
	t.Cleanup(func() { _ = os.Chdir(cwd) })
	web := httptest.NewUnstartedServer(r)
	if os.Getenv("OIDC_BROWSER_READY") != "" {
		_ = web.Listener.Close()
		web.Listener, err = net.Listen("tcp", "127.0.0.1:17480")
		require.NoError(t, err)
	}
	web.Start()
	t.Cleanup(web.Close)
	if os.Getenv("OIDC_BROWSER_READY") == "" {
		c.App.OIDC = domainauth.NewOIDCService(c.App.Auth, testkit.NewTestCache(t), true, web.URL)
	}
	adminPassword := "tier0"
	if os.Getenv("OIDC_BROWSER_READY") != "" {
		adminPassword = "Test-admin-123!"
		hashed, e := bcrypt.GenerateFromPassword([]byte(adminPassword), bcrypt.MinCost)
		require.NoError(t, e)
		require.NoError(t, repo.GetCommonConn(ctx).Exec("UPDATE sys_user_info SET password = ? WHERE user_id = 1", string(hashed)).Error)
	}
	admin, err := c.App.Auth.Login(ctx, "tier0", adminPassword)
	require.NoError(t, err)
	hash, err := bcrypt.GenerateFromPassword([]byte("Test-password-123!"), bcrypt.MinCost)
	require.NoError(t, err)
	_, err = repo.NewIAMRepo(ctx).CreateUser(ctx, repo.UserCreate{UserName: "sso-operator", Password: string(hash), Status: 1, RoleID: repo.SystemRoleOperatorID})
	require.NoError(t, err)
	operator, err := c.App.Auth.Login(ctx, "sso-operator", "Test-password-123!")
	require.NoError(t, err)
	call := func(method, path, token string, body any) (int, map[string]any) {
		t.Helper()
		raw, _ := json.Marshal(body)
		if body == nil {
			raw = nil
		}
		req, _ := http.NewRequest(method, web.URL+path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, e := web.Client().Do(req)
		require.NoError(t, e)
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	status, self := call("GET", "/api/core/oauth/userinfo", operator.Token, nil)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "sso-operator", self["user_name"])
	for _, token := range []string{admin.Token, operator.Token} {
		code, out := call("GET", "/api/core/auth/me", token, nil)
		require.Equal(t, http.StatusOK, code, out)
		keys := out["data"].(map[string]any)["resourceKeys"]
		code, _ = call("GET", "/api/core/launchpad/projects", token, nil)
		requireOIDCLaunchpadAccess(t, keys, code)
	}
	code, menus := call("GET", "/api/core/iam/menus", admin.Token, nil)
	require.Equal(t, http.StatusOK, code, menus)
	menuJSON, err := json.Marshal(menus["data"])
	require.NoError(t, err)
	require.Equal(t, license.Default().Capabilities()["launchpad"].InstallationSupported, strings.Contains(string(menuJSON), `"resourceKey":"launchpad.view"`))
	path := "/api/core/iam/identity-providers"
	_, apiKey, err := repo.NewAPIKeyRepo(ctx).CreateAPIKey(ctx, "OIDC manager key", 1, 1, "full_access", "external", "personal", []string{"identity.provider.manage"})
	require.NoError(t, err)
	for _, token := range []string{"", "retired-oauth-access-token", apiKey} {
		code, _ := call("GET", path, token, nil)
		require.Equal(t, 401, code)
	}
	code, _ = call("GET", path, operator.Token, nil)
	require.Equal(t, 403, code)
	payload := map[string]any{"name": "Enterprise SSO", "issuer": p.URL, "clientId": p.ClientID, "clientSecret": p.Secret, "authMethod": p.Method, "enabled": true, "allowRegistration": false, "scopes": []string{"openid", "profile", "email"}}
	if os.Getenv("OIDC_BROWSER_READY") != "" {
		payload["allowRegistration"] = true // 预览优先演示客户首次创建账号。
	}
	code, out := call("POST", path, admin.Token, payload)
	require.Equal(t, 200, code, out)
	view := out["data"].(map[string]any)["provider"].(map[string]any)
	id := view["id"].(string)
	code, out = call("GET", path, admin.Token, nil)
	require.Equal(t, 200, code)
	raw, _ := json.Marshal(out)
	require.NotContains(t, string(raw), p.Secret)
	code, out = call("POST", path+"/"+id+"/test", admin.Token, nil)
	require.Equal(t, 200, code, out)
	oidcToken := ""
	if os.Getenv("OIDC_BROWSER_READY") == "" {
		oidcToken = checkOIDCLoginHTTP(t, web.URL, id)
		// 默认 HTTP 回归也通过严格 AD FS 夹具，覆盖完整回调、绑定和再次登录。
		adfs := oidctest.NewADFS(t)
		code, adfsResult := call("POST", path, admin.Token, map[string]any{
			"name": "AD FS HTTP", "issuer": adfs.IssuerURL(), "clientId": adfs.ClientID,
			"clientSecret": adfs.Secret, "authMethod": adfs.Method, "scopes": []string{"openid"},
			"enabled": true, "allowRegistration": false,
		})
		require.Equal(t, http.StatusOK, code, adfsResult)
		adfsView := adfsResult["data"].(map[string]any)["provider"].(map[string]any)
		adfsID := adfsView["id"].(string)
		adfs.RegisterRedirectURI(adfsView["redirectUri"].(string))
		checkADFSAuthorizationErrorHTTP(t, web.URL, adfsID)
		adfsToken := checkOIDCLoginHTTP(t, web.URL, adfsID)
		code, adfsMe := call("GET", "/api/core/auth/me", adfsToken, nil)
		require.Equal(t, http.StatusOK, code, adfsMe)
		require.Equal(t, "operator", adfsMe["data"].(map[string]any)["roleCode"])
		code, _ = call("GET", path, adfsToken, nil)
		require.Equal(t, http.StatusForbidden, code)
	}
	checkLegacyOAuthAndApp(t, c, web, operator.Token, oidcToken)
	if ready := os.Getenv("OIDC_BROWSER_READY"); ready != "" {
		adfs := oidctest.NewADFS(t)
		// 仅浏览器测试使用的独立控制端口，模拟管理员登记客户端回调；不是 AD FS 或产品 API。
		registration := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != "/register-redirect" || r.Header.Get("X-Test-Client-Secret") != adfs.Secret {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			var request struct {
				ProviderID string `json:"providerId"`
			}
			if json.NewDecoder(r.Body).Decode(&request) != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			row, err := repo.NewIdentityProviderRepo(ctx).Get(ctx, request.ProviderID)
			if err != nil || row.Issuer != adfs.IssuerURL() || row.ClientID != adfs.ClientID {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			adfs.RegisterRedirectURI(c.App.OIDC.CallbackURL(row.ID))
			w.WriteHeader(http.StatusNoContent)
		}))
		t.Cleanup(registration.Close)
		data, _ := json.Marshal(map[string]string{"backend": web.URL, "issuer": p.URL, "provider": id, "adfsIssuer": adfs.IssuerURL(), "adfsRegistrationURL": registration.URL + "/register-redirect"})
		require.NoError(t, os.WriteFile(ready, data, 0600))
		duration := 15 * time.Minute
		if value := os.Getenv("OIDC_BROWSER_TIMEOUT"); value != "" {
			var err error
			duration, err = time.ParseDuration(value)
			require.NoError(t, err)
			require.Positive(t, duration)
		}
		timeout := time.NewTimer(duration)
		defer timeout.Stop()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-timeout.C:
				t.Fatal("browser test timed out")
			case <-ticker.C:
				if _, err := os.Stat(ready + ".done"); err == nil {
					return
				}
			}
		}
	}
	payload["revision"] = 1
	payload["enabled"] = false
	code, _ = call("PUT", path+"/"+id, admin.Token, payload)
	require.Equal(t, 200, code)
	code, _ = call("PUT", path+"/"+id, admin.Token, payload)
	require.Equal(t, 409, code)
	code, _ = call("DELETE", path+"/"+id, admin.Token, nil)
	require.Equal(t, 200, code)
	code, _ = call("POST", "/api/core/auth/logout", admin.Token, nil)
	require.Equal(t, 200, code)
	code, _ = call("GET", path, admin.Token, nil)
	require.Equal(t, http.StatusUnauthorized, code) // 退出后 3.0 会话立即撤销。
}

// OIDC inherits the platform capability matrix, including unsupported local test hosts.
func requireOIDCLaunchpadAccess(t *testing.T, resourceKeys any, status int) {
	t.Helper()
	if license.Default().Capabilities()["launchpad"].InstallationSupported {
		require.Contains(t, resourceKeys, "launchpad.view")
		require.Equal(t, http.StatusOK, status)
	} else {
		require.NotContains(t, resourceKeys, "launchpad.view")
		require.Equal(t, http.StatusForbidden, status)
	}
}

// 已注册应用请求未获授权的 scope 时，IdP 回调错误不得产生平台会话。
func checkADFSAuthorizationErrorHTTP(t *testing.T, base, providerID string) {
	t.Helper()
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	client := &http.Client{Jar: jar, Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	start, err := client.Get(base + "/api/core/auth/sso/" + providerID + "/start")
	require.NoError(t, err)
	start.Body.Close()
	require.Equal(t, http.StatusFound, start.StatusCode)
	authorize, err := start.Location()
	require.NoError(t, err)
	query := authorize.Query()
	query.Set("scope", "openid profile")
	authorize.RawQuery = query.Encode()
	denied, err := client.Get(authorize.String())
	require.NoError(t, err)
	denied.Body.Close()
	require.Equal(t, http.StatusFound, denied.StatusCode)
	callback, err := denied.Location()
	require.NoError(t, err)
	require.Equal(t, "invalid_scope", callback.Query().Get("error"))
	require.Equal(t, query.Get("state"), callback.Query().Get("state"))
	require.Empty(t, callback.Query().Get("code"))
	for _, expectedError := range []string{"identity_rejected", "invalid_state"} {
		response, err := client.Get(callback.String())
		require.NoError(t, err)
		response.Body.Close()
		require.Equal(t, http.StatusFound, response.StatusCode)
		location, err := response.Location()
		require.NoError(t, err)
		require.Equal(t, expectedError, location.Query().Get("ssoError"))
		require.Empty(t, location.Query().Get("ssoTicket"))
		for _, cookie := range response.Cookies() {
			require.NotEqual(t, "edge_session", cookie.Name)
		}
	}
	me, err := client.Get(base + "/api/core/auth/me")
	require.NoError(t, err)
	me.Body.Close()
	require.Equal(t, http.StatusUnauthorized, me.StatusCode)
}

// 通过真实 start、测试 IdP、callback、pending/link 路由完成首次和再次登录。
func checkOIDCLoginHTTP(t *testing.T, base, providerID string) string {
	t.Helper()
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	client := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	flow := func() *http.Response {
		res, err := client.Get(base + "/api/core/auth/sso/" + providerID + "/start?redirectUri=%2Flaunchpad")
		require.NoError(t, err)
		require.Equal(t, 302, res.StatusCode)
		res.Body.Close()
		res, err = client.Get(res.Header.Get("Location"))
		require.NoError(t, err)
		require.Equal(t, 302, res.StatusCode)
		res.Body.Close()
		res, err = client.Get(res.Header.Get("Location"))
		require.NoError(t, err)
		require.Equal(t, 302, res.StatusCode)
		res.Body.Close()
		return res
	}
	callback := flow()
	location, err := url.Parse(callback.Header.Get("Location"))
	require.NoError(t, err)
	ticket := location.Query().Get("ssoTicket")
	require.NotEmpty(t, ticket)
	request := map[string]string{"ticket": ticket, "username": "sso-operator", "password": "Test-password-123!"}
	body, err := json.Marshal(request)
	require.NoError(t, err)
	res, err := client.Post(base+"/api/core/auth/sso/"+providerID+"/link", "application/json", bytes.NewReader(body))
	require.NoError(t, err)
	defer res.Body.Close()
	var linked map[string]any
	require.NoError(t, json.NewDecoder(res.Body).Decode(&linked))
	require.Equal(t, 200, res.StatusCode, linked)
	token := linked["data"].(map[string]any)["token"].(string)
	require.NotEmpty(t, token)
	callback = flow()
	location, err = url.Parse(callback.Header.Get("Location"))
	require.NoError(t, err)
	require.Equal(t, "1", location.Query().Get("ssoComplete"))
	require.Equal(t, providerID, location.Query().Get("ssoProvider"))
	require.Equal(t, "/launchpad", location.Query().Get("redirectUri"))
	requireOIDCBrowserSession(t, res.Cookies())
	requireOIDCBrowserSession(t, callback.Cookies())
	return token
}

func requireOIDCBrowserSession(t *testing.T, cookies []*http.Cookie) {
	t.Helper()
	var credential, hint *http.Cookie
	for _, cookie := range cookies {
		switch cookie.Name {
		case "edge_session":
			credential = cookie
		case "edge_session_hint":
			hint = cookie
		}
	}
	require.NotNil(t, credential)
	require.NotEmpty(t, credential.Value)
	require.True(t, credential.HttpOnly)
	require.NotNil(t, hint)
	require.NotEmpty(t, hint.Value)
	require.False(t, hint.HttpOnly)
}

// 原有 OAuth 授权、换码与真实 userinfo，以及 AppGateway + PG 项目权限均不替换成 mock。
func checkLegacyOAuthAndApp(t *testing.T, c *svc.ServiceContext, web *httptest.Server, platformToken, oidcToken string) {
	t.Helper()
	ctx := context.Background()
	legacy, err := repo.NewOAuthRepo(ctx).CreateOAuthClient(ctx, repo.OAuthClient{ClientName: "Existing client", RedirectURIs: json.RawMessage(`["https://client.example/callback"]`)})
	require.NoError(t, err)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	query := url.Values{"response_type": {"code"}, "client_id": {legacy.ClientID}, "redirect_uri": {"https://client.example/callback"}, "state": {"legacy-state"}, "scope": {"openid"}}
	req, err := http.NewRequest("GET", web.URL+"/api/core/oauth/authorize?"+query.Encode(), nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+platformToken)
	res, err := client.Do(req)
	require.NoError(t, err)
	require.Equal(t, 302, res.StatusCode)
	res.Body.Close()
	redirect, err := url.Parse(res.Header.Get("Location"))
	require.NoError(t, err)
	require.Equal(t, "legacy-state", redirect.Query().Get("state"))
	form := url.Values{"grant_type": {"authorization_code"}, "code": {redirect.Query().Get("code")}, "client_id": {legacy.ClientID}, "redirect_uri": {"https://client.example/callback"}}
	res, err = client.PostForm(web.URL+"/api/core/oauth/token", form)
	require.NoError(t, err)
	var exchanged map[string]any
	require.NoError(t, json.NewDecoder(res.Body).Decode(&exchanged))
	res.Body.Close()
	require.Equal(t, 200, res.StatusCode, exchanged)
	oauthToken := exchanged["access_token"].(string)
	require.True(t, strings.HasPrefix(oauthToken, "oat_"))
	user, err := repo.NewIAMRepo(ctx).GetUserByUsername(ctx, "sso-operator")
	require.NoError(t, err)
	projects := repo.NewProjectRepo(ctx)
	project, err := projects.CreateProject(ctx, repo.Project{Name: "OIDC compatibility", OwnerUserID: 1})
	require.NoError(t, err)
	app, err := projects.CreateProjectApp(ctx, repo.ProjectApp{ProjectID: project.ID, AppKey: "sso-regression", Name: "App regression", SiteType: "sameOriginStatic", ManifestJSON: json.RawMessage(`{"app_id":"sso-regression"}`)})
	require.NoError(t, err)
	role, err := projects.UpsertProjectRole(ctx, repo.ProjectRole{ProjectID: project.ID, RoleKey: "viewer", Name: "Viewer"})
	require.NoError(t, err)
	require.NoError(t, projects.InsertProjectRoleApps(ctx, project.ID, role.ID, []int64{app.ID}))
	_, err = projects.UpsertProjectMember(ctx, repo.ProjectMemberSave{ProjectID: project.ID, UserID: user.ID, RoleIDs: []int64{role.ID}})
	require.NoError(t, err)
	u, err := url.Parse(web.URL)
	require.NoError(t, err)
	cfg := c.Config
	cfg.Port, err = strconv.Atoi(u.Port())
	require.NoError(t, err)
	gate := appgateway.NewAuth(cfg)
	route := &repo.AppGatewayRoute{ProjectID: project.ID, AppID: "sso-regression"}
	tokens := []string{platformToken, oauthToken}
	if oidcToken != "" {
		tokens = append(tokens, oidcToken)
	}
	for _, token := range tokens {
		for _, transport := range []string{"query", "edge_session", "app_auth_token"} {
			r := httptest.NewRequest("GET", "http://app.example/assets/main.js", nil)
			if transport == "query" {
				r.URL.RawQuery = url.Values{"_token": {token}}.Encode()
			} else {
				r.AddCookie(&http.Cookie{Name: transport, Value: token})
			}
			r.Header.Set("X-Tier0-Business-Roles", "forged-admin")
			w := httptest.NewRecorder()
			require.True(t, gate.Authenticate(w, r, route), w.Body.String())
			require.Equal(t, "viewer", r.Header.Get("X-Tier0-Business-Roles"))
			require.Contains(t, r.Header.Get("user"), "sso-operator")
		}
	}
	admin, err := c.App.Auth.Login(ctx, "tier0", func() string {
		if os.Getenv("OIDC_BROWSER_READY") != "" {
			return "Test-admin-123!"
		}
		return "tier0"
	}())
	require.NoError(t, err)
	r := httptest.NewRequest("GET", "http://app.example/dashboard?_token="+url.QueryEscape(admin.Token), nil)
	w := httptest.NewRecorder()
	require.False(t, gate.Authenticate(w, r, route), "Platform admin cannot bypass project membership")
}
