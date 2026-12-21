package gateway

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"backend/internal/httpx"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestDesktopEntryOnlyStartsMissingDocumentSessions(t *testing.T) {
	id := uuid.NewString()
	app := "/apps/" + id + "/"
	open := nativeOpenPrefix + id + "/open"
	request := func(path string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("Accept", "text/html")
		return r
	}
	for _, path := range []string{"/", "/launchpad", app, app + "orders/1?stage=ready", open, "/mcp-authorize?requestId=example"} {
		r := request(path)
		require.True(t, desktopEntry(r), path)
		r.AddCookie(&http.Cookie{Name: httpx.BrowserSessionCookie, Value: "other-user"})
		require.False(t, desktopEntry(r), path)
	}
	for _, path := range []string{"/tier0-login", "/settings/security", "/mcp", "/mcp/oauth/authorize",
		"/api/core/mcp/oauth/decision", "/api/core/auth/me", "/native/desktop/access-password",
		"/apps/unknown/", app + "assets/main.js", app + "api/info", app + "?token=x", open + "/extra"} {
		require.False(t, desktopEntry(request(path)), path)
	}
}
