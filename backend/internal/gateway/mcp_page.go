package gateway

import (
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"

	"backend/internal/httpx"
)

// SetMCPPublicURL uses the same external endpoint as the OAuth issuer.
func (g *HTTPGateway) SetMCPPublicURL(endpoint string) { g.mcpPublicURL = endpoint }

var mcpPagePrefix = regexp.MustCompile(`^(/[A-Za-z0-9._~-]+)+$`)
var pageAsset = regexp.MustCompile(`( (src|href)=")/([^/"])`)

// Only the two OAuth entry pages need an external mount path. Never use
// redirectUri, requestId or an arbitrary browser path as an API destination.
func (g *HTTPGateway) serveMCPPage(w http.ResponseWriter, r *http.Request, indexPath string) bool {
	if r.URL.Path != "/mcp-authorize" && r.URL.Path != "/tier0-login" {
		return false
	}
	var prefix string
	if g.mcpPublicURL != "" {
		u, err := url.Parse(g.mcpPublicURL)
		if err != nil || !strings.HasSuffix(u.Path, "/mcp") {
			return false
		}
		prefix = strings.TrimSuffix(u.Path, "/mcp")
	} else if g.config.TrustProxyHeaders {
		prefix = httpx.ProxyPrefixFrom(httpx.WithProxyPrefix(r.Context(), r.Header.Get("X-Forwarded-Prefix")))
	}
	if !mcpPagePrefix.MatchString(prefix) || strings.Contains(prefix+"/", "/./") || strings.Contains(prefix+"/", "/../") {
		return false
	}
	if r.URL.Path == "/tier0-login" {
		target, _, _ := strings.Cut(r.URL.Query().Get("redirectUri"), "?")
		if target != prefix+"/mcp-authorize" {
			return false
		}
	}
	page, err := os.ReadFile(indexPath)
	if err != nil {
		http.Error(w, "frontend unavailable", http.StatusInternalServerError)
		return true
	}
	// The proxy may only expose this prefix, including runtime-env and Vite assets.
	html := pageAsset.ReplaceAllString(string(page), "${1}"+prefix+"/${3}")
	html = strings.Replace(html, "<head>", `<head><meta name="tier0-mcp-prefix" content="`+prefix+`">`, 1)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodHead {
		_, _ = w.Write([]byte(html))
	}
	return true
}
