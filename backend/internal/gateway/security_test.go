package gateway

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"backend/internal/repo"
)

func TestIsDeniedTargetSSRFBypasses(t *testing.T) {
	denied := []string{
		"http://localhost:8080",
		"http://localhost.:8080",
		"http://sub.localhost:8080",
		"http://127.0.0.1:8080",
		"http://[::1]:8080",
		"http://[::ffff:127.0.0.1]:8080",
		"http://0.0.0.0:8080",
		"http://[::]:8080",
		"http://10.0.0.1:8080",
		"http://172.16.0.5:8080",
		"http://192.168.1.1:8080",
		"http://169.254.169.254/latest/meta-data/",
		"http://100.100.100.200/latest/meta-data/",
		"http://100.64.0.1:8080",
		"http://[fd00:ec2::254]/latest/meta-data/",
		"http://[fe80::1]:8080",
	}
	for _, raw := range denied {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("parse %q: %v", raw, err)
		}
		if !isDeniedTarget(u) {
			t.Errorf("isDeniedTarget(%q) = false, want true", raw)
		}
	}

	allowed := []string{
		"https://93.184.216.34/api",
		"https://example.com/api",
	}
	for _, raw := range allowed {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("parse %q: %v", raw, err)
		}
		if isDeniedTarget(u) {
			t.Errorf("isDeniedTarget(%q) = true, want false", raw)
		}
	}
}

func TestProxySSRFBlocksNonBuiltinAndPreservesBuiltin(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Frame-Options", "DENY")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer upstream.Close()

	gw := &HTTPGateway{}

	// Non-builtin route targeting loopback must be blocked with 403.
	customRoute := repo.GatewayRoute{
		RouteKey:      "custom-loopback",
		PathPattern:   "/custom/**",
		TargetType:    "reverseProxy",
		TargetUrl:     upstream.URL,
		SystemBuiltin: false,
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/custom/ping", nil)
	gw.proxy(rec, req, customRoute)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-builtin loopback status = %d, want 403", rec.Code)
	}

	// SystemBuiltin route targeting loopback/internal service must keep working.
	builtinRoute := repo.GatewayRoute{
		RouteKey:      "emqx-builtin",
		PathPattern:   "/emqx/**",
		TargetType:    "reverseProxy",
		TargetUrl:     upstream.URL,
		SystemBuiltin: true,
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/emqx/dashboard", nil)
	gw.proxy(rec, req, builtinRoute)
	if rec.Code != http.StatusOK {
		t.Fatalf("builtin route status = %d, want 200", rec.Code)
	}
	// Embedded proxy header relaxation must set SAMEORIGIN + frame-ancestors 'self' (never strip them).
	if got := rec.Header().Get("X-Frame-Options"); got != "SAMEORIGIN" {
		t.Fatalf("embedded X-Frame-Options = %q, want SAMEORIGIN", got)
	}
	if got := rec.Header().Get("Content-Security-Policy"); got != "frame-ancestors 'self'" {
		t.Fatalf("embedded CSP = %q, want frame-ancestors 'self'", got)
	}

	// Upstream error must be sanitized ("bad gateway"), never leaking raw dial tcp errors.
	brokenBuiltin := repo.GatewayRoute{
		RouteKey:      "broken-builtin",
		PathPattern:   "/broken/**",
		TargetType:    "reverseProxy",
		TargetUrl:     "http://127.0.0.1:1",
		SystemBuiltin: true,
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/broken/test", nil)
	gw.proxy(rec, req, brokenBuiltin)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("broken upstream status = %d, want 502", rec.Code)
	}
	if body := strings.TrimSpace(rec.Body.String()); body != "bad gateway" {
		t.Fatalf("broken upstream body = %q, want %q", body, "bad gateway")
	}
}

func TestPrivateAgentDoesNotReopenRetiredComponents(t *testing.T) {
	for _, p := range []string{
		"/api/core/uns-agent/projects",
		"/api/core/ai/trusted-hosts",
		"/api/core/projects/42/uns-agent/sessions",
		"/openapi/v2/projects/42/uns-agent/sessions",
	} {
		if retiredComponentPath(p) {
			t.Errorf("private Agent route is still retired: %s", p)
		}
	}
	for _, p := range []string{
		"/api/core/projects/42/configuration",
		"/api/core/projects/42/uns-agent/../../configuration",
		"/api/core/projects/42/uns-agent-workspace/sessions",
		"/api/core/ai/configs",
		"/api/internal/ai/v1/chat/completions",
		"/agent-svc/health",
	} {
		if !retiredComponentPath(p) {
			t.Errorf("retired route was reopened: %s", p)
		}
	}
}

func TestSecurityHeadersMiddlewareAndMcpAuthorizeTrailingSlash(t *testing.T) {
	// Default headers without HSTS.
	h := SecurityHeadersMiddleware(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodGet, "/api/health", nil))
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q", got)
	}
	if got := rec.Header().Get("Referrer-Policy"); got != "strict-origin-when-cross-origin" {
		t.Fatalf("Referrer-Policy = %q", got)
	}
	if got := rec.Header().Get("X-Frame-Options"); got != "SAMEORIGIN" {
		t.Fatalf("X-Frame-Options = %q", got)
	}
	if got := rec.Header().Get("Content-Security-Policy"); got != "frame-ancestors 'self'" {
		t.Fatalf("CSP = %q", got)
	}
	if got := rec.Header().Get("Strict-Transport-Security"); got != "" {
		t.Fatalf("Strict-Transport-Security should not be set, got %q", got)
	}

	// FRAME_ANCESTORS env extends frame-ancestors.
	t.Setenv("FRAME_ANCESTORS", "https://portal.example.com")
	rec = httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodGet, "/api/health", nil))
	if got := rec.Header().Get("Content-Security-Policy"); got != "frame-ancestors 'self' https://portal.example.com" {
		t.Fatalf("CSP with FRAME_ANCESTORS = %q", got)
	}

	// /mcp-authorize/ (trailing slash) must receive DENY + frame-ancestors 'none'.
	gw := &HTTPGateway{}
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/mcp-authorize/", nil)
	sw := wrapSecurityHeaders(rec)
	gw.handle(sw, req, false)
	sw.WriteHeader(http.StatusOK)
	if got := rec.Header().Get("X-Frame-Options"); got != "DENY" {
		t.Fatalf("/mcp-authorize/ X-Frame-Options = %q, want DENY", got)
	}
	if got := rec.Header().Get("Content-Security-Policy"); got != "frame-ancestors 'none'" {
		t.Fatalf("/mcp-authorize/ CSP = %q, want frame-ancestors 'none'", got)
	}

	// serveStatic must reject TRACE with 405 and Allow: GET, HEAD.
	rec = httptest.NewRecorder()
	gw.serveStatic(rec, httptest.NewRequest(http.MethodTrace, "/", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("serveStatic(TRACE) status = %d, want 405", rec.Code)
	}
	if got := rec.Header().Get("Allow"); got != "GET, HEAD" {
		t.Fatalf("serveStatic(TRACE) Allow = %q, want GET, HEAD", got)
	}
}
