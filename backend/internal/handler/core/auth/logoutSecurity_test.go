package auth

// 真实数据库和处理链路：CSRF 拒绝、旧 JWT/桥撤销、匿名/失效清理及存储故障。
import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"backend/internal/repo"
	"backend/internal/svc/svctest"
	"github.com/stretchr/testify/require"
)

func TestLogoutSecurityAndIndependentSessions(t *testing.T) {
	c := svctest.NewTestServiceContext(t)
	c.Config.AppGateway.Scheme = "https"
	login, err := c.App.Auth.Login(context.Background(), "tier0", "tier0")
	require.NoError(t, err)
	other, err := c.App.Auth.Login(context.Background(), "tier0", "tier0")
	require.NoError(t, err)
	logout := func(token, origin string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "https://portal.test:8443/api/core/auth/logout", nil)
		if token != "" {
			r.AddCookie(&http.Cookie{Name: "edge_session", Value: token})
		}
		r.Header.Set("Origin", origin)
		w := httptest.NewRecorder()
		c.SessionAuth(LogoutHandler(c))(w, r)
		return w
	}
	for _, origin := range []string{"https://portal.test:32000", "https://app.portal.test:8443", "null"} {
		w := logout(login.Token, origin)
		require.Equal(t, 403, w.Code)
		require.Empty(t, w.Result().Cookies(), "CSRF cannot clear the real browser session")
	}
	check := func(token string) int {
		r := httptest.NewRequest(http.MethodGet, "https://portal.test:8443/api/core/auth/me", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		c.SessionAuth(CurrentUserHandler(c))(w, r)
		return w.Code
	}
	require.Equal(t, 200, check(login.Token))
	w := logout(login.Token, "https://portal.test:8443")
	require.Equal(t, 200, w.Code)
	require.Equal(t, 401, check(login.Token))
	_, _, err = c.App.Auth.ValidateMiniEntrySession(context.Background(), login.Token)
	require.Error(t, err)
	require.Equal(t, 200, check(other.Token))
	for _, raw := range []string{login.Token, "invalid-review-only", ""} {
		w := logout(raw, "https://portal.test:8443")
		require.Equal(t, 200, w.Code, "expired, revoked, invalid and absent credentials can finish local logout")
		require.Len(t, w.Result().Cookies(), 3)
		for _, cookie := range w.Result().Cookies() {
			require.Equal(t, -1, cookie.MaxAge)
			require.True(t, cookie.Secure)
		}
	}
	// A temporarily disabled user can clean up and revoke the old credential.
	db := repo.GetCommonConn(context.Background())
	require.NoError(t, db.Model(&repo.User{}).Where("user_id=1").Update("status", 0).Error)
	require.Equal(t, 200, logout(other.Token, "https://portal.test:8443").Code)
	require.NoError(t, db.Model(&repo.User{}).Where("user_id=1").Update("status", 1).Error)
	require.Equal(t, 401, check(other.Token))
}

func TestLogoutDoesNotPretendSuccessWhenStoreUnavailable(t *testing.T) {
	c := svctest.NewTestServiceContext(t)
	login, err := c.App.Auth.Login(context.Background(), "tier0", "tier0")
	require.NoError(t, err)
	db := repo.GetCommonConn(context.Background())
	require.NoError(t, db.Exec("ALTER TABLE sys_browser_session_revocation RENAME TO unavailable_session_revocation").Error)
	t.Cleanup(func() {
		require.NoError(t, db.Exec("ALTER TABLE unavailable_session_revocation RENAME TO sys_browser_session_revocation").Error)
	})
	r := httptest.NewRequest(http.MethodPost, "https://portal.test/api/core/auth/logout", nil)
	r.AddCookie(&http.Cookie{Name: "edge_session", Value: login.Token})
	w := httptest.NewRecorder()
	c.SessionAuth(LogoutHandler(c))(w, r)
	require.Equal(t, 503, w.Code)
	require.Empty(t, w.Result().Cookies())
}

func TestInvalidBearerCannotBypassCookieOriginBoundary(t *testing.T) {
	c := svctest.NewTestServiceContext(t)
	for _, tc := range []struct {
		name, path, body string
		handler          http.HandlerFunc
	}{
		{"logout cleanup", "/api/core/auth/logout", "", c.SessionAuth(LogoutHandler(c))},
		{"public login", "/api/core/auth/login", `{"username":"tier0","password":"tier0"}`, LoginHandler(c)},
		{"SSO complete", "/api/core/auth/sso/oidc_company/complete", "{}", OIDCSSOCompleteHandler(c)},
		{"SSO link", "/api/core/auth/sso/oidc_company/link", "{}", OIDCSSOLinkHandler(c)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "https://portal.test:8443"+tc.path, strings.NewReader(tc.body))
			r.Header.Set("Origin", "https://portal.test:32000")
			r.Header.Set("Authorization", "Bearer invalid-review-only")
			r.Header.Set("Content-Type", "application/json")
			r.AddCookie(&http.Cookie{Name: "edge_session", Value: "expired-qa-cookie"})
			w := httptest.NewRecorder()
			tc.handler(w, r)
			require.Equal(t, 403, w.Code)
			require.Empty(t, w.Result().Cookies())
		})
	}
}
