package auth

// 测试目标：通用 OIDC 适配器的 Cookie 隔离、安全属性、浏览器错误跳转和 API 错误映射。
// 完整真实路由登录、原 OAuth/AppGateway 兼容由 internal/handler 的集成测试覆盖。

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"backend/internal/bootstrap"
	"backend/internal/config"
	domainauth "backend/internal/domain/auth"
	respx "backend/internal/httpx"
	"backend/internal/repo"
	"backend/internal/svc"
	"backend/internal/svc/svctest"
	"backend/internal/testkit"
	"backend/internal/types"
	"github.com/stretchr/testify/require"
	"github.com/zeromicro/go-zero/rest/pathvar"
)

func TestOIDCHandlerCookies(t *testing.T) {
	c := &svc.ServiceContext{App: &bootstrap.App{OIDC: domainauth.NewOIDCService(nil, nil, true, "https://customer.example")}}
	for _, name := range []string{oidcStateCookie, oidcBindingCookie} {
		w := httptest.NewRecorder()
		setOIDCCookie(w, c, "oidc_source", name, "browser-binding", 10*time.Minute, http.SameSiteLaxMode)
		cookies := w.Result().Cookies()
		require.Len(t, cookies, 1)
		cookie := cookies[0]
		require.Equal(t, name, cookie.Name)
		require.Equal(t, "/api/core/auth/sso/oidc_source", cookie.Path)
		require.True(t, cookie.HttpOnly)
		require.True(t, cookie.Secure)
		require.Equal(t, http.SameSiteLaxMode, cookie.SameSite)
		require.Equal(t, 600, cookie.MaxAge)
		r := httptest.NewRequest("GET", "/", nil)
		r.AddCookie(cookie)
		require.Equal(t, "browser-binding", oidcCookie(r, name))
		require.Empty(t, oidcCookie(r, "absent"))
		w = httptest.NewRecorder()
		clearOIDCCookie(w, c, "oidc_source", name, http.SameSiteLaxMode)
		cleared := w.Result().Cookies()[0]
		require.Equal(t, cookie.Path, cleared.Path)
		require.True(t, cleared.HttpOnly)
		require.True(t, cleared.Secure)
		require.Equal(t, -1, cleared.MaxAge)
	}
}

func TestOIDCHandlerCallbackAfterSourceChange(t *testing.T) {
	c := svctest.NewTestServiceContext(t)
	c.Config.ExternalLogin = &config.ExternalLoginConf{Enabled: true}
	c.App.OIDC = domainauth.NewOIDCService(c.App.Auth, testkit.NewTestCache(t), true, "https://customer.example")
	ctx := context.Background()
	for _, change := range []string{"disabled", "deleted", "bad-secret"} {
		cmd := domainauth.IdentityProviderCommand{Name: "SSO " + change, Issuer: "https://idp.example", ClientID: "tier0", ClientSecret: "secret", AuthMethod: "client_secret_basic", Enabled: true}
		created, err := c.App.OIDC.SaveIdentityProvider(ctx, cmd)
		require.NoError(t, err)
		id := created["provider"].(map[string]any)["id"].(string)
		want := "disabled"
		switch change {
		case "disabled":
			cmd.ID, cmd.Revision, cmd.Enabled = id, 1, false
			_, err = c.App.OIDC.SaveIdentityProvider(ctx, cmd)
		case "deleted":
			err = c.App.OIDC.DeleteIdentityProvider(ctx, id)
		case "bad-secret":
			want = "unavailable"
			err = repo.GetCommonConn(ctx).Model(&repo.IdentityProvider{}).Where("id = ?", id).Update("client_secret_encrypted", "invalid-ciphertext").Error
		}
		require.NoError(t, err)
		r := pathvar.WithVars(httptest.NewRequest("GET", "/api/core/auth/sso/"+id+"/callback?state=in-flight&code=code", nil), map[string]string{"provider": id})
		r.AddCookie(&http.Cookie{Name: oidcStateCookie, Value: "browser-binding"})
		w := httptest.NewRecorder()
		ExternalSSOCallbackHandler(c)(w, r)
		require.Equal(t, 302, w.Code, change)
		u, err := url.Parse(w.Header().Get("Location"))
		require.NoError(t, err)
		require.Equal(t, want, u.Query().Get("ssoError"), change)
		require.Equal(t, id, u.Query().Get("ssoProvider"))
		cookies := w.Result().Cookies()
		require.Len(t, cookies, 1)
		require.Equal(t, oidcStateCookie, cookies[0].Name)
		require.Equal(t, -1, cookies[0].MaxAge)
	}
}

func TestOIDCHandlerErrors(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
	}{
		{domainauth.ErrOIDCDisabled, 404}, {domainauth.ErrOIDCStateInvalid, 400}, {domainauth.ErrOIDCIdentityInvalid, 400}, {domainauth.ErrOIDCPendingInvalid, 400}, {domainauth.ErrOIDCUsernameInvalid, 400},
		{domainauth.ErrOIDCLinkUnauthorized, 401}, {domainauth.ErrOIDCRegistrationDisabled, 403}, {domainauth.ErrOIDCLinkAttempts, 429}, {domainauth.ErrOIDCIdentityConflict, 409}, {domainauth.ErrOIDCUsernameTaken, 409}, {domainauth.ErrOIDCRegistrationBusy, 409},
		{fmt.Errorf("%w: upstream credentials", domainauth.ErrOIDCUnavailable), 503},
	} {
		var result *respx.HTTPError
		require.ErrorAs(t, oidcHTTPError(tc.err), &result)
		require.Equal(t, tc.status, result.Status)
		if tc.status == 503 {
			require.Equal(t, domainauth.ErrOIDCUnavailable.Error(), result.Msg)
		}
	}
	for _, tc := range []struct {
		err  error
		code string
	}{
		{domainauth.ErrOIDCDisabled, "disabled"}, {domainauth.ErrOIDCStateInvalid, "invalid_state"}, {domainauth.ErrOIDCIdentityInvalid, "identity_rejected"}, {domainauth.ErrOIDCIdentityConflict, "identity_conflict"}, {errors.New("upstream details"), "unavailable"},
	} {
		w := httptest.NewRecorder()
		redirectOIDCError(w, httptest.NewRequest("GET", "/", nil), "oidc_source", tc.err)
		require.Equal(t, 302, w.Code)
		require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		u, err := url.Parse(w.Header().Get("Location"))
		require.NoError(t, err)
		require.Equal(t, "/tier0-login", u.Path)
		require.Equal(t, tc.code, u.Query().Get("ssoError"))
		require.Equal(t, "oidc_source", u.Query().Get("ssoProvider"))
		require.NotContains(t, u.String(), "upstream")
	}
}

func TestOIDCRegistrationRequiresBrowserOrigin(t *testing.T) {
	for _, handler := range []http.HandlerFunc{OIDCSSOCompleteHandler(nil), OIDCSSOLinkHandler(nil)} {
		r := httptest.NewRequest(http.MethodPost, "https://platform.example/", strings.NewReader("{}"))
		r.Header.Set("Origin", "https://sibling.example")
		w := httptest.NewRecorder()
		handler(w, r)
		require.Equal(t, http.StatusForbidden, w.Code)
		require.Empty(t, w.Result().Cookies())
	}
}

func TestOIDCHandlerInvalidRequest(t *testing.T) {
	for _, handler := range []http.HandlerFunc{OIDCSSOCompleteHandler(nil), OIDCSSOLinkHandler(nil)} {
		r := httptest.NewRequest("POST", "/", strings.NewReader("{broken"))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler(w, r)
		require.Equal(t, 400, w.Code)
		require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		require.Equal(t, "no-referrer", w.Header().Get("Referrer-Policy"))
	}
	var req types.ExternalSSOCompleteReq
	w := httptest.NewRecorder()
	require.False(t, parseOIDCRequest(w, httptest.NewRequest("POST", "/", strings.NewReader("{broken")), &req))
}
