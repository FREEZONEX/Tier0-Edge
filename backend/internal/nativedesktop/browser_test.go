package nativedesktop

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDesktopBrowserNavigation(t *testing.T) {
	request := func() *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/launchpad", nil)
		r.Host = "127.0.0.1:18080"
		r.RemoteAddr = "127.0.0.1:49999"
		r.Header.Set("Sec-Fetch-Mode", "navigate")
		r.Header.Set("Sec-Fetch-Site", "none")
		r.Header.Set("Sec-Fetch-Dest", "document")
		return r
	}
	require.True(t, directNavigation(request(), 18080))
	r := request()
	r.Host = "localhost:18080"
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	require.True(t, directNavigation(r, 18080))
	require.False(t, directNavigation(r, 18081))
	r.Host = "edge-lan.test:18080"
	require.False(t, directNavigation(r, 18080))
	r = request()
	r.RemoteAddr = "192.0.2.12:49999"
	require.False(t, LocalBrowser(r, 18080))
	for header, value := range map[string]string{
		"Sec-Fetch-Dest": "iframe", "Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "cors",
		"Origin": "http://127.0.0.1:18081", "X-Forwarded-For": "127.0.0.1", "Forwarded": "for=127.0.0.1",
		"Via": "proxy", "X-Real-IP": "127.0.0.1", "Authorization": "Bearer client", "Sec-Purpose": "prefetch",
	} {
		r := request()
		r.Header.Set(header, value)
		require.False(t, directNavigation(r, 18080), header)
	}
}
