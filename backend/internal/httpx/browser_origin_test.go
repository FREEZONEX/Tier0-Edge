package httpx

// 验证浏览器来源的协议/主机/端口边界，可信代理及非浏览器 Bearer 合同。
import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBrowserSessionWriteOrigin(t *testing.T) {
	for _, tc := range []struct {
		name, method, origin, fetchSite, bearer string
		trusted, want                           bool
	}{
		{name: "same origin", origin: "https://portal.test:8443", want: true},
		{name: "different port", origin: "https://portal.test:32000"},
		{name: "sibling App", origin: "https://app.portal.test:8443"},
		{name: "different scheme", origin: "http://portal.test:8443"},
		{name: "opaque origin", origin: "null"},
		{name: "origin with path", origin: "https://portal.test:8443/path"},
		{name: "same-site metadata", fetchSite: "same-site"},
		{name: "cross-site metadata", fetchSite: "cross-site"},
		{name: "same-origin metadata", fetchSite: "same-origin", want: true},
		{name: "legacy nonbrowser cookie client", want: true},
		{name: "explicit bearer", origin: "https://tool.test", bearer: "Bearer explicit-secret", want: true},
		{name: "read request", method: http.MethodGet, origin: "https://app.test", want: true},
		{name: "preflight", method: http.MethodOptions, origin: "https://app.test", want: true},
		{name: "trusted proxy", origin: "https://public.test", trusted: true, want: true},
		{name: "forged proxy", origin: "https://public.test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			method := tc.method
			if method == "" {
				method = http.MethodPost
			}
			r := httptest.NewRequest(method, "https://portal.test:8443/api/core/auth/logout", nil)
			r.Header.Set("Origin", tc.origin)
			r.Header.Set("Sec-Fetch-Site", tc.fetchSite)
			r.Header.Set("Authorization", tc.bearer)
			r.Header.Set("X-Forwarded-Proto", "https")
			r.Header.Set("X-Forwarded-Host", "public.test")
			if tc.trusted {
				r = r.WithContext(WithAuthority(r.Context(), "https", "public.test:443"))
			}
			r.AddCookie(&http.Cookie{Name: BrowserSessionCookie, Value: "ambient-session"})
			require.Equal(t, tc.want, CheckBrowserSessionOrigin(r) == nil)
		})
	}
}

func TestBrowserOriginCanonicalization(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "https://PORTAL.test/api/core/auth/logout", nil)
	r.Header.Set("Origin", "https://portal.test:443")
	require.NoError(t, CheckBrowserSessionOrigin(r))
	require.True(t, IsBrowserLogout(r))
	r.URL.Path = "/api/core/auth/profile"
	require.False(t, IsBrowserLogout(r))
	r.URL.Path = "/api/core/auth/logout"
	r.Method = http.MethodGet
	require.False(t, IsBrowserLogout(r))
}
