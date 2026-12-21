package gateway

import (
	pathpkg "path"
	"strings"
)

// Gate both generated APIs (including unauthenticated worker callbacks) and
// saved proxy URLs before dispatch. These services are not initialized.
func retiredComponentPath(path string) bool {
	if path == "/api/core/ai/trusted-hosts" {
		return false // This settings endpoint is used by the active private model transport.
	}
	// Private Agent is served by authenticated go-zero routes, not the retired proxy.
	if suffix, ok := strings.CutPrefix(path, "/api/core/projects/"); ok {
		id, rest, found := strings.Cut(suffix, "/")
		if found && id != "" && strings.HasPrefix(rest, "uns-agent/") && pathpkg.Clean(suffix) == suffix {
			return false
		}
	}
	path = strings.ToLower(strings.TrimRight(path, "/"))
	for _, prefix := range []string{
		"/anchor", "/vision", "/agent-svc", "/aiagent", "/ai-agent",
		"/api/core/anchor", "/api/core/video", "/api/core/vision", "/api/core/ai",
		"/api/internal/ai", "/api/core/projects", "/project",
	} {
		if path == prefix || strings.HasPrefix(path, prefix+"/") {
			return true
		}
	}
	return false
}
