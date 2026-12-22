package handler

// Native 回环 HTTP 登录继续可用，但认证 Cookie 必须由服务器持有并标记 HttpOnly。
import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"backend/internal/httpx"
	"backend/internal/nativedesktop"
	"backend/internal/svc/svctest"

	"github.com/stretchr/testify/require"
)

func TestNativeDesktopBrowserSession(t *testing.T) {
	c := svctest.NewTestServiceContext(t)
	d := &nativeDesktop{ctx: c}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8088/native/open", nil)
	d.login(w, r, "/")
	require.Equal(t, http.StatusSeeOther, w.Code)
	require.Equal(t, "/", w.Header().Get("Location"))
	cookies := w.Result().Cookies()
	require.Equal(t, httpx.BrowserSessionCookie, cookies[0].Name)
	require.True(t, cookies[0].HttpOnly)
	require.False(t, cookies[0].Secure, "plain loopback deployments retain HTTP compatibility")
	require.Equal(t, httpx.BrowserSessionHint, cookies[1].Name)
}

// The launcher proof authorizes exactly one local password update. A normal
// browser session, a platform sign-in ticket and a forwarded request do not.
func TestNativeDesktopAccessPassword(t *testing.T) {
	c := svctest.NewTestServiceContext(t)
	const host = "127.0.0.1:8088"
	const origin = "http://" + host
	d := &nativeDesktop{ctx: c, host: host, origin: origin, secret: nativeRandom()}
	old, err := c.App.Auth.Login(t.Context(), "tier0", "tier0")
	require.NoError(t, err)
	post := func(handler http.HandlerFunc, path, credential, from, address, body string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, origin+path, strings.NewReader(body))
		r.RemoteAddr = address
		r.Header.Set("Origin", from)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+credential)
		w := httptest.NewRecorder()
		d.local(handler)(w, r)
		return w
	}
	const local = "127.0.0.1:8444"
	const remote = "192.0.2.12:8444"
	const action = nativedesktop.ActionPath + "?action=access-password"
	platformAction := func(platform string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) { d.actionForOS(w, r, platform) }
	}
	require.Equal(t, http.StatusNotFound, post(platformAction("linux"), action, d.secret, "", local, "").Code)
	require.Equal(t, http.StatusOK, post(platformAction("darwin"), action, d.secret, "", local, "").Code)
	tray := platformAction("windows")
	issue := func() string {
		t.Helper()
		w := post(tray, action, d.secret, "", local, "")
		require.Equal(t, http.StatusOK, w.Code)
		var result nativedesktop.Result
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
		link, err := url.Parse(result.URL)
		require.NoError(t, err)
		require.Equal(t, host, link.Host)
		require.Equal(t, nativedesktop.AccessPasswordPath, link.Path)
		require.Empty(t, link.RawQuery)
		require.NotEmpty(t, link.Fragment)
		return link.Fragment
	}
	require.Equal(t, http.StatusForbidden, post(tray, action, old.Token, "", local, "").Code)
	require.Equal(t, http.StatusForbidden, post(tray, action, d.secret, origin, local, "").Code)
	require.Equal(t, http.StatusNotFound, post(tray, action, d.secret, "", remote, "").Code)
	const valid = `{"password":"NewPass12345678"}`
	save := func(proof, from, address, body string) int {
		return post(d.setPassword, nativedesktop.AccessPasswordPath, proof, from, address, body).Code
	}
	first := issue()
	second := issue()
	require.Equal(t, http.StatusForbidden, save(first, origin, local, valid))
	require.Equal(t, http.StatusForbidden, save(old.Token, origin, local, valid))
	require.Equal(t, http.StatusForbidden, save(second, "https://example.org", local, valid))
	require.Equal(t, http.StatusNotFound, save(second, origin, remote, valid))
	require.Equal(t, http.StatusBadRequest, save(second, origin, local, `{"password":"NewPass12345678","userId":2}`))
	require.Equal(t, http.StatusBadRequest, save(second, origin, local, `{"password":"tier0"}`))
	expired := issue()
	d.password.expires = time.Now().Add(-time.Second)
	require.Equal(t, http.StatusForbidden, save(expired, origin, local, valid))
	_, err = c.App.Auth.Login(t.Context(), "tier0", "tier0")
	require.NoError(t, err)
	proof := issue()
	require.Equal(t, http.StatusNoContent, save(proof, origin, local, valid))
	require.Equal(t, http.StatusForbidden, save(proof, origin, local, valid))
	_, err = c.App.Auth.Login(t.Context(), "tier0", "tier0")
	require.Error(t, err)
	updated, err := c.App.Auth.Login(t.Context(), "tier0", "NewPass12345678")
	require.NoError(t, err)
	require.False(t, updated.ForceChangePassword)
	_, err = c.App.Auth.LoginNativeAdmin(t.Context())
	require.NoError(t, err)
}
