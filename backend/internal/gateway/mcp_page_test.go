package gateway

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMCPPagePrefix(t *testing.T) {
	dir := t.TempDir()
	const index = `<!doctype html><head><script src="/runtime-env.js"></script><link href="/assets/main.css"><script src="//cdn.example/file.js"></script></head>`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "index.html"), []byte(index), 0600))
	const endpoint = "https://tier0.example/qa1741/mcp"
	login := "/tier0-login?redirectUri=" + url.QueryEscape("/qa1741/mcp-authorize?requestId=abc")
	for _, tc := range []struct {
		name, path, public, forwarded, prefix string
		trust                                 bool
	}{
		{"configured", "/mcp-authorize?requestId=abc", endpoint, "", "/qa1741", false},
		{"login", login, endpoint, "", "/qa1741", false},
		{"trusted proxy", "/mcp-authorize", "", "/nested/site/", "/nested/site", true},
		{"untrusted proxy", "/mcp-authorize", "", "/qa1741", "", false},
		{"configured wins", "/mcp-authorize", endpoint, "/other", "/qa1741", true},
		{"default", "/mcp-authorize", "http://127.0.0.1:18081/mcp", "", "", false},
		{"unrelated", "/uns", endpoint, "", "", false},
		{"regular login", "/tier0-login", endpoint, "", "", false},
		{"other redirect", "/tier0-login?redirectUri=/other/mcp-authorize", endpoint, "", "", false},
		{"attribute injection", "/mcp-authorize", "", "/bad\"><script>", "", true},
		{"dot segment", "/mcp-authorize", "https://tier0.example/../x/mcp", "", "", false},
		{"double slash", "/mcp-authorize", "https://tier0.example//other/mcp", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var g HTTPGateway
			g.config.WebDir = dir
			g.config.TrustProxyHeaders = tc.trust
			g.SetMCPPublicURL(tc.public)
			r := httptest.NewRequest(http.MethodGet, tc.path, nil)
			r.Header.Set("X-Forwarded-Prefix", tc.forwarded)
			w := httptest.NewRecorder()
			g.serveStatic(w, r)
			require.Equal(t, 200, w.Code)
			if tc.prefix == "" {
				require.Equal(t, index, w.Body.String())
				return
			}
			require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
			require.Contains(t, w.Body.String(), `<meta name="tier0-mcp-prefix" content="`+tc.prefix+`">`)
			require.Contains(t, w.Body.String(), `src="`+tc.prefix+`/runtime-env.js"`)
			require.Contains(t, w.Body.String(), `href="`+tc.prefix+`/assets/main.css"`)
			require.Contains(t, w.Body.String(), `src="//cdn.example/file.js"`)
		})
	}
}
