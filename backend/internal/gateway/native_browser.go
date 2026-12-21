package gateway

import (
	"net/http"
	"os"
	"runtime"
	"strings"
	"time"

	"backend/internal/domain/mcpoauth"
	"backend/internal/httpx"
	"backend/internal/nativedesktop"
	"backend/internal/runtimeenv"

	"github.com/google/uuid"
)

// WithDesktopBrowser runs outside proxy header filtering on the primary
// listener only. A new session still goes through the normal App gateway,
// current roles, and the client's separate OAuth consent and PKCE checks.
func WithDesktopBrowser(g *HTTPGateway, oauth *mcpoauth.Service, port int) func(*http.Server) {
	return func(server *http.Server) {
		if !runtimeenv.IsNative() || !runtimeenv.IsEdge() || runtime.GOOS == "linux" || len(os.Getenv(nativedesktop.SecretEnv)) < 32 {
			return
		}
		next := server.Handler
		server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if desktopEntry(r) && nativedesktop.LocalBrowser(r, port) &&
				(r.URL.Path != "/mcp-authorize" || oauth.PendingBrowser(r)) {
				login, err := g.auth.LoginNativeAdmin(r.Context())
				if err != nil {
					http.Error(w, "The local administrator account is unavailable.", http.StatusServiceUnavailable)
					return
				}
				expires, _ := time.Parse(time.RFC3339, login.SessionExpireAt)
				httpx.SetBrowserSession(w, login.Token, expires, httpx.BrowserSessionSecure(r, g.nativeEntryConfig.Scheme))
				r.AddCookie(&http.Cookie{Name: httpx.BrowserSessionCookie, Value: login.Token})
			}
			next.ServeHTTP(w, r)
		})
	}
}

func desktopEntry(r *http.Request) bool {
	if r.Method != http.MethodGet || r.URL.RawPath != "" || strings.Contains(r.URL.Path, "..") {
		return false
	}
	// Never replace an existing identity or silently upgrade stale credentials.
	if _, err := r.Cookie(httpx.BrowserSessionCookie); err == nil {
		return false
	}
	q := r.URL.Query()
	if q.Has("token") || q.Has("access_token") || q.Has("apiKey") {
		return false
	}
	switch path := r.URL.Path; path {
	case "/", "/launchpad", "/launchpad/", "/mcp-authorize":
		return true
	default:
		for _, prefix := range []string{"/apps/", nativeOpenPrefix} {
			if rest, ok := strings.CutPrefix(path, prefix); ok {
				id, _, _ := strings.Cut(rest, "/")
				return uuid.Validate(id) == nil && isNativeAppDocument(r)
			}
		}
		return false
	}
}
