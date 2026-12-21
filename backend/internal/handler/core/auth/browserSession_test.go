package auth

// 真实认证/数据库链路：登录签发、错误密码、提示不可鉴权、旧 Cookie 升级与退出清理。
import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"backend/internal/config"
	domainauth "backend/internal/domain/auth"
	"backend/internal/httpx"
	"backend/internal/repo"
	"backend/internal/svc/svctest"
	"backend/internal/testkit"
	"backend/internal/testkit/oidctest"
	"github.com/stretchr/testify/require"
	"github.com/zeromicro/go-zero/rest/pathvar"
)

func TestBrowserSessionLoginMigrationAndLogout(t *testing.T) {
	c := svctest.NewTestServiceContext(t)
	c.Config.AppGateway.Scheme = "https"
	login := func(password string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "https://portal.test/api/core/auth/login", strings.NewReader(`{"username":"tier0","password":"`+password+`"}`))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		LoginHandler(c)(w, r)
		return w
	}
	bad := login("wrong")
	require.Equal(t, 401, bad.Code)
	require.Empty(t, bad.Result().Cookies())
	ok := login("tier0")
	require.Equal(t, 200, ok.Code)
	cookies := ok.Result().Cookies()
	require.True(t, cookies[0].HttpOnly)
	require.True(t, cookies[0].Secure)
	require.Equal(t, httpx.BrowserSessionCookie, cookies[0].Name)
	call := func(handler http.HandlerFunc, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "https://portal.test/api/core/auth/me", nil)
		for _, cookie := range cookies {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		c.SessionAuth(handler)(w, r)
		return w
	}
	require.Equal(t, 401, call(CurrentUserHandler(c), cookies[1]).Code, "UI hint grants no access")
	me := call(CurrentUserHandler(c), cookies[0])
	require.Equal(t, 200, me.Code)
	require.True(t, me.Result().Cookies()[0].HttpOnly)
	require.True(t, me.Result().Cookies()[0].Secure)
	require.Equal(t, cookies[0].Value, me.Result().Cookies()[0].Value)
	r := httptest.NewRequest(http.MethodPost, "https://portal.test/api/core/auth/logout", nil)
	r.AddCookie(cookies[0])
	logout := httptest.NewRecorder()
	c.SessionAuth(LogoutHandler(c))(logout, r)
	require.Equal(t, 200, logout.Code)
	for _, cookie := range logout.Result().Cookies() {
		require.Equal(t, -1, cookie.MaxAge)
	}
	require.Equal(t, 401, call(CurrentUserHandler(c), cookies[0]).Code, "the old credential is revoked")
}

func TestOIDCCallbackUsesProtectedBrowserSession(t *testing.T) {
	c := svctest.NewTestServiceContext(t)
	c.Config.AppGateway.Scheme = "https"
	c.Config.ExternalLogin = &config.ExternalLoginConf{Enabled: true}
	c.App.OIDC = domainauth.NewOIDCService(c.App.Auth, testkit.NewTestCache(t), true, "https://portal.test")
	idp := oidctest.New(t)
	ctx := t.Context()
	created, err := c.App.OIDC.SaveIdentityProvider(ctx, domainauth.IdentityProviderCommand{
		Name: "Company SSO", Issuer: idp.IssuerURL(), ClientID: idp.ClientID, ClientSecret: idp.Secret,
		AuthMethod: idp.Method, Enabled: true, Scopes: []string{"openid"},
	})
	require.NoError(t, err)
	id := created["provider"].(map[string]any)["id"].(string)
	idp.Claims["sub"] = "returning-employee"
	require.NoError(t, repo.NewIAMRepo(ctx).LinkOIDCIdentity(ctx, 1, repo.OIDCIdentity{
		ProviderID: id, Issuer: idp.IssuerURL(), SubjectID: "returning-employee",
	}))
	start, err := c.App.OIDC.AuthorizationURL(ctx, id, "/launchpad")
	require.NoError(t, err)
	state, code := idp.Issue(start.AuthorizationURL)
	callback := c.App.OIDC.CallbackURL(id) + "?" + url.Values{"state": {state}, "code": {code}}.Encode()
	r := pathvar.WithVars(httptest.NewRequest(http.MethodGet, callback, nil), map[string]string{"provider": id})
	r.AddCookie(&http.Cookie{Name: oidcStateCookie, Value: start.BrowserBinding})
	w := httptest.NewRecorder()
	ExternalSSOCallbackHandler(c)(w, r)
	require.Equal(t, http.StatusFound, w.Code)
	next, err := url.Parse(w.Header().Get("Location"))
	require.NoError(t, err)
	require.Equal(t, "/tier0-login", next.Path)
	require.Equal(t, "/launchpad", next.Query().Get("redirectUri"))
	require.Equal(t, "1", next.Query().Get("ssoComplete"))
	cookies := map[string]*http.Cookie{}
	for _, cookie := range w.Result().Cookies() {
		cookies[cookie.Name] = cookie
	}
	require.Contains(t, cookies, httpx.BrowserSessionHint)
	require.Contains(t, cookies, httpx.BrowserSessionCookie)
	session := cookies[httpx.BrowserSessionCookie]
	require.True(t, session.Secure)
	require.True(t, session.HttpOnly)
	subject, _, err := c.App.Auth.ValidateMiniEntrySession(ctx, session.Value)
	require.NoError(t, err)
	require.Equal(t, int64(1), subject.UserID)
}
