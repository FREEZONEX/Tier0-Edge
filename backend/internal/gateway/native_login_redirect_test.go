package gateway

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"backend/internal/config"
	"backend/internal/domain/auth"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestNativeLoginDocumentReturn(t *testing.T) {
	t.Setenv("APP_GATEWAY_LOGIN_URL", "")
	t.Setenv("ENTRANCE_URL", "")
	id := uuid.NewString()
	main := "http://127.0.0.1:8088"
	app := "http://127.0.0.1:30001"
	base := "/apps/" + id
	open := nativeOpenPrefix + id + "/open"
	g := &HTTPGateway{
		auth:              &auth.Service{},
		nativeApps:        &nativeEntryTestRuntime{entries: map[string][]string{id: {app + "/"}}},
		nativeEntryConfig: nativeEntryGatewayConfig(config.AppGatewayConfig{Scheme: "http", ExternalHost: "127.0.0.1"}, main),
	}
	get := func(endpoint, accept string, dedicated bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, endpoint, nil)
		r.Header.Set("Accept", accept)
		w := httptest.NewRecorder()
		if dedicated {
			g.handleDedicatedNativeApp(w, r, id)
		} else {
			require.True(t, g.Handle(w, r))
		}
		return w
	}
	location := func(w *httptest.ResponseRecorder) *url.URL {
		require.Equal(t, http.StatusSeeOther, w.Code)
		require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		require.Equal(t, "no-referrer", w.Header().Get("Referrer-Policy"))
		u, err := url.Parse(w.Header().Get("Location"))
		require.NoError(t, err)
		return u
	}
	t.Run("mounted link keeps its filters on the browser origin", func(t *testing.T) {
		login := location(get(main+base+"/orders/42?token=private&stage=ready&stage=active", "text/html", false))
		require.Empty(t, login.Host)
		require.Equal(t, "/tier0-login", login.Path)
		require.Equal(t, base+"/orders/42?stage=ready&stage=active", login.Query().Get("redirectUri"))
	})
	t.Run("dedicated link returns through the main listener's public port", func(t *testing.T) {
		relay := location(get(app+"/orders/42?access_token=private&stage=ready", "text/html", true))
		require.Equal(t, main, relay.Scheme+"://"+relay.Host)
		require.Equal(t, open, relay.Path)
		require.Equal(t, "/orders/42?stage=ready", relay.Query().Get("path"))
		require.Equal(t, app, relay.Query().Get("origin"))
		login := location(get(relay.String(), "text/html", false))
		require.Empty(t, login.Host)
		require.Equal(t, "/tier0-login", login.Path)
		returnTo, err := url.Parse(login.Query().Get("redirectUri"))
		require.NoError(t, err)
		require.Empty(t, returnTo.Host)
		require.Equal(t, relay.Path, returnTo.Path)
		require.Equal(t, relay.Query(), returnTo.Query())
	})
	t.Run("data and asset requests retain authentication statuses", func(t *testing.T) {
		for _, endpoint := range []string{main + base + "/api/orders", main + base + "/assets/styles.css", main + open} {
			w := get(endpoint, "application/json", false)
			require.Equal(t, http.StatusUnauthorized, w.Code)
			require.Empty(t, w.Header().Get("Location"))
		}
		w := get(app+"/api/orders", "text/html", true)
		require.Equal(t, http.StatusUnauthorized, w.Code)
		require.Empty(t, w.Header().Get("Location"))
	})
}

func TestNativeEntryPortUsesMatchingPlatformOrigin(t *testing.T) {
	c := config.AppGatewayConfig{Scheme: "http", ExternalHost: "portal.test"}
	require.Equal(t, 8088, nativeEntryGatewayConfig(c, "http://portal.test:8088/").ExternalPort)
	require.Zero(t, nativeEntryGatewayConfig(c, "http://sync.test:8088").ExternalPort)
	require.Zero(t, nativeEntryGatewayConfig(c, "https://portal.test:8088").ExternalPort)
	c.ExternalPort = 9100
	require.Equal(t, 9100, nativeEntryGatewayConfig(c, "http://portal.test:8088").ExternalPort)
}

func TestNativePathEntryUsesMainRequestAuthority(t *testing.T) {
	// A path-mode installation resolves its /apps/<id>/ against this origin.
	// The public AppGateway port can be unset behind a reverse proxy.
	g := HTTPGateway{nativeEntryConfig: config.AppGatewayConfig{Scheme: "http", ExternalHost: "portal.test"}}
	r := httptest.NewRequest(http.MethodGet, "http://portal.test:8088"+nativeOpenPrefix+uuid.NewString()+"/open", nil)
	require.Equal(t, "http://portal.test:8088", g.nativeMainOrigin(r))
}
