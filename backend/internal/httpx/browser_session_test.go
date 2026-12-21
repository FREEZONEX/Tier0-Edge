package httpx

// 验证 Cookie 属性、可信 HTTPS 判断、旧会话升级、退出及真实 CookieJar 的 HTTP 隔离。
import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestBrowserSessionTransport(t *testing.T) {
	for _, tc := range []struct {
		name, scheme, forwarded string
		tls, trusted, want      bool
	}{
		{name: "plain HTTP"},
		{name: "direct TLS", tls: true, want: true},
		{name: "configured HTTPS", scheme: "https", want: true},
		{name: "forged proxy", forwarded: "https"},
		{name: "trusted proxy", forwarded: "https", trusted: true, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "http://portal.test/", nil)
			r.Header.Set("X-Forwarded-Proto", tc.forwarded)
			if tc.tls {
				r.TLS = &tls.ConnectionState{}
			}
			if tc.trusted {
				r = r.WithContext(WithAuthority(r.Context(), ForwardedProto(r, true), r.Host))
			}
			require.Equal(t, tc.want, BrowserSessionSecure(r, tc.scheme))
		})
	}
}

func TestBrowserSessionAttributesRefreshAndLogout(t *testing.T) {
	expires := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	w := httptest.NewRecorder()
	SetBrowserSession(w, "credential", expires, true)
	cookies := w.Result().Cookies()
	require.Len(t, cookies, 3)
	require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	for _, c := range cookies[:2] {
		require.Equal(t, "/", c.Path)
		require.Empty(t, c.Domain)
		require.True(t, c.Secure)
		require.Equal(t, expires, c.Expires)
		require.Equal(t, http.SameSiteLaxMode, c.SameSite)
	}
	require.Equal(t, BrowserSessionCookie, cookies[0].Name)
	require.True(t, cookies[0].HttpOnly)
	require.Equal(t, BrowserSessionHint, cookies[1].Name)
	require.False(t, cookies[1].HttpOnly)
	require.NotEqual(t, "credential", cookies[1].Value)
	require.Equal(t, -1, cookies[2].MaxAge)

	r := httptest.NewRequest(http.MethodGet, "https://portal.test/api/core/auth/me", nil)
	r.AddCookie(cookies[1])
	w = httptest.NewRecorder()
	RefreshBrowserSession(w, r, "credential", expires, true)
	require.Equal(t, cookies[1].Value, w.Result().Cookies()[1].Value, "refresh preserves per-session reminder state")
	w = httptest.NewRecorder()
	ClearBrowserSession(w, true)
	for _, c := range w.Result().Cookies() {
		require.Equal(t, -1, c.MaxAge)
		require.Empty(t, c.Value)
	}
}

func TestBrowserSessionCookieJarNeverSendsHTTPSCredentialsOverHTTP(t *testing.T) {
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login":
			SetBrowserSession(w, "credential", time.Now().Add(time.Hour), true)
		case "/logout":
			ClearBrowserSession(w, true)
		default:
			c, err := r.Cookie(BrowserSessionCookie)
			if err != nil || c.Value != "credential" {
				w.WriteHeader(http.StatusUnauthorized)
			}
		}
	})
	https := httptest.NewTLSServer(handler)
	defer https.Close()
	plain := httptest.NewServer(handler)
	defer plain.Close()
	client := https.Client()
	client.Jar = jar
	// cookiejar treats loopback as a secure origin even over HTTP. Use the
	// httptest certificate's DNS name and keep all sockets on the test servers.
	client.Transport.(*http.Transport).DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		target := plain.Listener.Addr()
		if addr == "example.com:443" {
			target = https.Listener.Addr()
		}
		return (&net.Dialer{}).DialContext(ctx, network, target.String())
	}
	get := func(path string, want int) {
		t.Helper()
		r, err := client.Get(path)
		require.NoError(t, err)
		r.Body.Close()
		require.Equal(t, want, r.StatusCode)
	}
	get("https://example.com/login", 200)
	get("https://example.com/me", 200)
	get("http://example.com/me", 401)
	u, err := url.Parse("http://example.com")
	require.NoError(t, err)
	require.Empty(t, jar.Cookies(u))
	get("https://example.com/logout", 200)
	get("https://example.com/me", 401)
}
