package appgateway

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"backend/internal/config"
	"backend/internal/repo"
)

func TestRewriteLocation(t *testing.T) {
	route := &repo.AppGatewayRoute{
		ContainerHost: "172.18.0.1",
		ContainerPort: 30001,
	}

	tests := []struct {
		name         string
		location     string
		originalHost string
		want         string
	}{
		{
			name:         "http 内部 IP 重定向",
			location:     "http://172.18.0.1:30001/path",
			originalHost: "52.77.190.126:30001",
			want:         "https://52.77.190.126:30001/path",
		},
		{
			name:         "https 内部 IP 根路径",
			location:     "https://172.18.0.1:30001/",
			originalHost: "52.77.190.126:30001",
			want:         "https://52.77.190.126:30001/",
		},
		{
			name:         "子域名模式",
			location:     "http://172.18.0.1:30001/dashboard",
			originalHost: "app-001.localhost",
			want:         "https://app-001.localhost/dashboard",
		},
		{
			name:         "清除 _token 参数",
			location:     "http://172.18.0.1:30001/?_token=abc123",
			originalHost: "52.77.190.126:30001",
			want:         "https://52.77.190.126:30001/",
		},
		{
			name:         "清除 _token 带其他参数",
			location:     "http://172.18.0.1:30001/?foo=bar&_token=abc123",
			originalHost: "52.77.190.126:30001",
			want:         "https://52.77.190.126:30001/?foo=bar",
		},
		{
			name:         "不匹配的内部 IP",
			location:     "http://other-host:8080/path",
			originalHost: "52.77.190.126:30001",
			want:         "http://other-host:8080/path",
		},
		{
			name:         "容器其他 172.18.x.x 地址",
			location:     "http://172.18.0.22:5173/dashboard",
			originalHost: "52.77.190.126:30001",
			want:         "https://52.77.190.126:30001/dashboard",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := rewriteLocation(tt.location, tt.originalHost, route)
			if got != tt.want {
				t.Errorf("rewriteLocation(%q, %q) = %q, want %q", tt.location, tt.originalHost, got, tt.want)
			}
		})
	}
}

func TestModifyResponse(t *testing.T) {
	route := &repo.AppGatewayRoute{
		ContainerHost: "172.18.0.1",
		ContainerPort: 30001,
	}

	resp := &http.Response{
		Header: http.Header{
			"Location": []string{"http://172.18.0.1:30001/"},
		},
	}

	err := modifyResponse(resp, "52.77.190.126:30001", route)
	if err != nil {
		t.Fatalf("modifyResponse returned error: %v", err)
	}
	if got := resp.Header.Get("Location"); got != "https://52.77.190.126:30001/" {
		t.Errorf("Location = %q, want %q", got, "https://52.77.190.126:30001/")
	}
}

func TestRewriteLocationHTTPMode(t *testing.T) {
	route := &repo.AppGatewayRoute{
		ContainerHost: "172.18.0.1",
		ContainerPort: 30001,
	}

	tests := []struct {
		name         string
		location     string
		originalHost string
		want         string
	}{
		{
			name:         "internal redirect uses public http",
			location:     "http://172.18.0.1:30001/path",
			originalHost: "192.0.2.136:30004",
			want:         "http://192.0.2.136:30004/path",
		},
		{
			name:         "same public host https redirect is downgraded",
			location:     "https://192.0.2.136:30004/",
			originalHost: "192.0.2.136:30004",
			want:         "http://192.0.2.136:30004/",
		},
		{
			name:         "token is removed",
			location:     "http://172.18.0.1:30001/?foo=bar&_token=abc123",
			originalHost: "192.0.2.136:30004",
			want:         "http://192.0.2.136:30004/?foo=bar",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := rewriteLocation(tt.location, tt.originalHost, route, "http")
			if got != tt.want {
				t.Errorf("rewriteLocation(%q, %q, http) = %q, want %q", tt.location, tt.originalHost, got, tt.want)
			}
		})
	}
}

func TestModifyResponseHTTPModeCookie(t *testing.T) {
	route := &repo.AppGatewayRoute{
		ContainerHost: "172.18.0.1",
		ContainerPort: 30001,
	}
	req, err := http.NewRequestWithContext(context.WithValue(context.Background(), "token_from_url", "platform-token"), http.MethodGet, "http://192.0.2.136:30004/?_token=platform-token", nil)
	if err != nil {
		t.Fatalf("NewRequestWithContext returned error: %v", err)
	}
	resp := &http.Response{
		Request: req,
		Header: http.Header{
			"Location":   []string{"https://192.0.2.136:30004/"},
			"Set-Cookie": []string{"mes-session=abc; Path=/; HttpOnly; Secure; SameSite=None"},
		},
	}

	err = modifyResponse(resp, "192.0.2.136:30004", route, "http")
	if err != nil {
		t.Fatalf("modifyResponse returned error: %v", err)
	}
	if got := resp.Header.Get("Location"); got != "http://192.0.2.136:30004/" {
		t.Errorf("Location = %q, want %q", got, "http://192.0.2.136:30004/")
	}
	cookies := resp.Header.Values("Set-Cookie")
	if len(cookies) != 2 {
		t.Fatalf("Set-Cookie count = %d, want 2: %v", len(cookies), cookies)
	}
	for _, cookie := range cookies {
		if strings.Contains(cookie, "Secure") {
			t.Errorf("HTTP Set-Cookie should not contain Secure: %q", cookie)
		}
		if strings.Contains(cookie, "SameSite=None") {
			t.Errorf("HTTP Set-Cookie should not contain SameSite=None: %q", cookie)
		}
		if strings.HasPrefix(cookie, "app_auth_token=") && !strings.Contains(cookie, "HttpOnly") {
			t.Errorf("app_auth_token Set-Cookie must carry HttpOnly: %q", cookie)
		}
	}
}

func TestProxyIsolatesPlatformCookiesAndTokenQuery(t *testing.T) {
	var upstreamCookies []*http.Cookie
	var upstreamRawCookie string
	var upstreamQuery string
	var upstreamAuth string

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCookies = r.Cookies()
		upstreamRawCookie = r.Header.Get("Cookie")
		upstreamQuery = r.URL.RawQuery
		upstreamAuth = r.Header.Get("Authorization")
		// Attempt to spoof platform cookies alongside a legitimate app cookie.
		w.Header().Add("Set-Cookie", "edge_session=spoofed; Path=/")
		w.Header().Add("Set-Cookie", "edge_session_hint=spoofed; Path=/")
		w.Header().Add("Set-Cookie", "app_auth_token=spoofed; Path=/")
		w.Header().Add("Set-Cookie", "oidc_sso_state=spoofed; Path=/")
		w.Header().Add("Set-Cookie", "microsoft_sso_nonce=spoofed; Path=/")
		w.Header().Add("Set-Cookie", "tier0_native_1234=spoofed; Path=/")
		w.Header().Add("Set-Cookie", "app_session=legit-app; Path=/; HttpOnly")
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	host, portStr, err := net.SplitHostPort(upstream.Listener.Addr().String())
	if err != nil {
		t.Fatalf("SplitHostPort: %v", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("Atoi: %v", err)
	}

	proxy := NewProxy(nil, config.AppGatewayConfig{Scheme: "https"})
	route := &repo.AppGatewayRoute{ContainerHost: host, ContainerPort: port}

	req := httptest.NewRequest(http.MethodGet, "https://app.example.com/dashboard?view=grid&_token=secret-jwt&tab=2", nil)
	req = req.WithContext(context.WithValue(req.Context(), "token_from_url", "secret-jwt"))
	req.Header.Set("Authorization", "Bearer app-api-token")
	req.AddCookie(&http.Cookie{Name: "edge_session", Value: "platform-jwt"})
	req.AddCookie(&http.Cookie{Name: "edge_session_hint", Value: "1"})
	req.AddCookie(&http.Cookie{Name: "app_auth_token", Value: "old-gateway-jwt"})
	req.AddCookie(&http.Cookie{Name: "oidc_sso_state", Value: "state-1"})
	req.AddCookie(&http.Cookie{Name: "microsoft_sso_state", Value: "ms-1"})
	req.AddCookie(&http.Cookie{Name: "tier0_native_abc", Value: "sealed"})
	req.AddCookie(&http.Cookie{Name: "mes_pref", Value: "dark"})
	req.AddCookie(&http.Cookie{Name: "app_sid", Value: "xyz"})

	rec := httptest.NewRecorder()
	proxy.ServeHTTP(rec, req, route)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	// Request isolation: only app-owned cookies reach upstream; _token stripped; Authorization untouched.
	if upstreamQuery != "view=grid&tab=2" {
		t.Errorf("upstream query = %q, want %q", upstreamQuery, "view=grid&tab=2")
	}
	if upstreamAuth != "Bearer app-api-token" {
		t.Errorf("upstream Authorization = %q, want preserved", upstreamAuth)
	}
	if len(upstreamCookies) != 2 {
		t.Fatalf("upstream cookies = %d (%q), want 2", len(upstreamCookies), upstreamRawCookie)
	}
	gotNames := map[string]string{}
	for _, c := range upstreamCookies {
		gotNames[c.Name] = c.Value
	}
	if gotNames["mes_pref"] != "dark" || gotNames["app_sid"] != "xyz" {
		t.Errorf("unexpected forwarded cookies: %v", gotNames)
	}

	// Response isolation: spoofed platform Set-Cookie headers dropped; app cookie kept;
	// gateway's own HttpOnly app_auth_token appended.
	respCookies := rec.Header().Values("Set-Cookie")
	if len(respCookies) != 2 {
		t.Fatalf("response Set-Cookie count = %d, want 2: %v", len(respCookies), respCookies)
	}
	if respCookies[0] != "app_session=legit-app; Path=/; HttpOnly" {
		t.Errorf("unexpected app Set-Cookie: %q", respCookies[0])
	}
	wantGatewayCookie := "app_auth_token=secret-jwt; Path=/; Max-Age=300; HttpOnly; Secure; SameSite=None"
	if respCookies[1] != wantGatewayCookie {
		t.Errorf("gateway Set-Cookie = %q, want %q", respCookies[1], wantGatewayCookie)
	}
}

func TestProxyPreservesTokenQueryWhenNotConsumedByGateway(t *testing.T) {
	var upstreamQuery string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamQuery = r.URL.RawQuery
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	host, portStr, _ := net.SplitHostPort(upstream.Listener.Addr().String())
	port, _ := strconv.Atoi(portStr)
	proxy := NewProxy(nil, config.AppGatewayConfig{Scheme: "http"})
	route := &repo.AppGatewayRoute{ContainerHost: host, ContainerPort: port}

	req := httptest.NewRequest(http.MethodGet, "http://app.example.com/?_token=app-owned&foo=bar", nil)
	rec := httptest.NewRecorder()
	proxy.ServeHTTP(rec, req, route)

	if upstreamQuery != "_token=app-owned&foo=bar" {
		t.Errorf("upstream query = %q, want untouched when token_from_url is absent", upstreamQuery)
	}
}
