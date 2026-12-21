package gateway

// Gateway 的 Cookie 写入口与核心 API 使用相同来源边界，不能走旧代理路径绕过。
import (
	"net/http"
	"net/http/httptest"
	"testing"

	"backend/internal/config"
	"backend/internal/domain/auth"
	"backend/internal/repo"
	"github.com/stretchr/testify/require"
)

func TestGatewayBrowserOriginGuard(t *testing.T) {
	for _, tc := range []struct {
		name, origin, fetch string
		trusted             bool
		status              int
	}{
		{name: "cross port", origin: "http://internal.test:32000", status: 403},
		{name: "sibling domain", origin: "http://app.test:8080", status: 403},
		{name: "opaque", origin: "null", status: 403},
		{name: "missing origin with same-site metadata", fetch: "same-site", status: 403},
		{name: "forged forwarded host", origin: "https://public.test", status: 403},
		{name: "trusted proxy", origin: "https://public.test", trusted: true, status: 401},
		{name: "same origin still needs login", origin: "http://internal.test:8080", status: 401},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := &HTTPGateway{config: config.GatewayConf{TrustProxyHeaders: tc.trusted}, auth: &auth.Service{}}
			r := httptest.NewRequest(http.MethodPost, "http://internal.test:8080/protected-proxy/action", nil)
			r.Header.Set("Origin", tc.origin)
			r.Header.Set("Sec-Fetch-Site", tc.fetch)
			r.Header.Set("X-Forwarded-Proto", "https")
			r.Header.Set("X-Forwarded-Host", "public.test")
			w := httptest.NewRecorder()
			require.False(t, g.authorizeRoute(w, r, repo.GatewayRoute{AuthPolicy: "login"}))
			require.Equal(t, tc.status, w.Code)
		})
	}
}
