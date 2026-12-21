package gateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"backend/internal/config"
	"backend/internal/domain/auth"
	"backend/internal/infra/cache"
	"backend/internal/permission"
	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestNativeEntryPathsAndCipher(t *testing.T) {
	id := uuid.NewString()
	other := uuid.NewString()
	for _, path := range []string{"//foreign.test/", "https://foreign.test/", "/apps/" + other + "/", "/apps/" + id + "/../" + other, "/%2e%2e/api", "/%252e%252e/api", "/%255capps/test", "/%252f%252fforeign.test/", "/api/./query", "/api/%00query", "/api?x=first\r\nLocation: https://foreign.test/"} {
		t.Run(path, func(t *testing.T) { _, err := safeNativeNext(id, "/", path); require.Error(t, err) })
	}
	next, err := safeNativeNext(id, "/apps/"+id+"/", "/api/query?device=42")
	require.NoError(t, err)
	require.Equal(t, "/apps/"+id+"/api/query?device=42", next)
	next, err = safeNativeNext(id, "/", "/apps/"+id+"/assets/app.js")
	require.NoError(t, err)
	require.Equal(t, "/apps/"+id+"/assets/app.js", next)
	g := &HTTPGateway{nativeEntryKey: strings.Repeat("configuration-key-", 3)}
	grant := nativeEntryGrant{AppID: id, Audience: "https://apps.test:32000", Token: "test-private-session", Expires: time.Now().Add(time.Minute).Unix(), Next: "/"}
	value, err := g.sealNativeEntry(grant, "cookie/"+id+"/"+grant.Audience)
	require.NoError(t, err)
	require.False(t, strings.Contains(value, grant.Token))
	decoded, err := g.openNativeEntry(value, "cookie/"+id+"/"+grant.Audience)
	require.NoError(t, err)
	require.Equal(t, grant, decoded)
	for _, purpose := range []string{"cookie/" + id + "/https://apps.test:32001", "cookie/" + other + "/" + grant.Audience, "ticket/test"} {
		_, err = g.openNativeEntry(value, purpose)
		require.Error(t, err)
	}
	grant.Expires = time.Now().Add(-time.Second).Unix()
	value, err = g.sealNativeEntry(grant, "expired")
	require.NoError(t, err)
	_, err = g.openNativeEntry(value, "expired")
	require.Error(t, err)
}

type nativeEntryTestRuntime struct {
	testAppRoute
	entries   map[string][]string
	rootMount map[string]bool
}

func (r *nativeEntryTestRuntime) EntryURLs(_ context.Context, id, _ string) ([]string, error) {
	return r.entries[id], nil
}

func (r *nativeEntryTestRuntime) ServesAtRoot(id string) bool {
	return r.rootMount[id]
}

func TestNativeEntryBridgeLiveRolesAndAudience(t *testing.T) {
	t.Setenv("TIER0_RUNTIME_MODE", "native")
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	authSvc := auth.New(ctx, "native bridge test")
	login, err := authSvc.Login(ctx, "tier0", "tier0")
	require.NoError(t, err)
	id, other := uuid.NewString(), uuid.NewString()
	for _, appID := range []string{id, other} {
		raw, _ := json.Marshal(map[string]any{"schemaVersion": 1, "name": "Entry test", "entry": map[string]string{"basePath": "/apps/" + appID, "path": "/"}, "roles": []any{}})
		require.NoError(t, store.UnsDB().Create(&repo.UnsMeta{ID: appID, Kind: "app", Data: raw, Revision: 1}).Error)
	}
	received := make(chan http.Header, 10)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := r.Header.Clone()
		h.Set("Test-Path", r.URL.RequestURI())
		received <- h
		http.SetCookie(w, &http.Cookie{Name: "business", Value: "own", Path: "/api"})
		http.SetCookie(w, &http.Cookie{Name: nativeCookieName(other), Value: "forged", Path: "/"})
		http.SetCookie(w, &http.Cookie{Name: "oidc_sso_binding", Value: "app-value", Path: "/"})
		w.WriteHeader(200)
	}))
	defer upstream.Close()
	runtime := &nativeEntryTestRuntime{testAppRoute: testAppRoute{testAppPort: testAppPort(upstream.Listener.Addr().(*net.TCPAddr).Port)}, entries: map[string][]string{id: {"http://portal.test:32000/", "http://second.test:32000/"}, other: {"http://portal.test:32001/"}}}
	client := cache.Open(config.RedisConf{Driver: "memory"})
	defer client.Close()
	g := &HTTPGateway{auth: authSvc, permission: permission.New(ctx), nativeApps: runtime, nativeEntryStore: client, nativeEntryKey: strings.Repeat("entry-key-", 4), nativeEntryConfig: config.AppGatewayConfig{Scheme: "http", ExternalHost: "portal.test", ExternalPort: 8080, LoginURL: "http://portal.test:8080/login"}}
	issue := func(signed bool, query string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "http://portal.test:8080"+nativeOpenPrefix+id+"/open"+query, nil)
		r.Header.Set("Accept", "text/html")
		if signed {
			r.Header.Set("Authorization", "Bearer "+login.Token)
		}
		w := httptest.NewRecorder()
		g.OpenNativeApp(w, r, id)
		return w
	}
	t.Run("remote Launchpad opens a loopback port App on its platform path", func(t *testing.T) {
		entries := runtime.entries[id]
		t.Cleanup(func() { runtime.entries[id] = entries })
		for _, host := range []string{"127.0.0.1", "[::1]", "localhost"} {
			entry := "http://" + host + ":32000"
			runtime.entries[id] = []string{entry + "/"}
			w := issue(true, "?path="+url.QueryEscape("/orders/42?stage=ready"))
			require.Equal(t, http.StatusSeeOther, w.Code)
			require.Equal(t, "/apps/"+id+"/orders/42?stage=ready", w.Header().Get("Location"))
			require.Equal(t, http.StatusBadRequest, issue(true, "?origin=http%3A%2F%2Fforeign.test").Code)

			// An explicit dedicated entry and a local browser still use the bridge.
			w = issue(true, "?origin="+url.QueryEscape(entry))
			require.Equal(t, http.StatusSeeOther, w.Code)
			require.True(t, strings.HasPrefix(w.Header().Get("Location"), entry+nativeBridgePrefix+id+"#"))
			r := httptest.NewRequest(http.MethodGet, "http://"+host+":8088"+nativeOpenPrefix+id+"/open", nil)
			r.Header.Set("Authorization", "Bearer "+login.Token)
			w = httptest.NewRecorder()
			g.OpenNativeApp(w, r, id)
			require.Equal(t, http.StatusSeeOther, w.Code)
			require.True(t, strings.HasPrefix(w.Header().Get("Location"), entry+nativeBridgePrefix+id+"#"))
		}
	})
	unauth := issue(false, "?origin="+url.QueryEscape("http://second.test:32000")+"&path="+url.QueryEscape("/api/query?q=4"))
	require.Equal(t, 303, unauth.Code)
	loginURL, err := url.Parse(unauth.Header().Get("Location"))
	require.NoError(t, err)
	// Explicit custom login URLs remain supported; the default must match the Web login route.
	require.Equal(t, "/login", loginURL.Path)
	g.nativeEntryConfig.LoginURL = ""
	fallback := issue(false, "?origin="+url.QueryEscape("http://second.test:32000")+"&path="+url.QueryEscape("/api/query?q=4"))
	fallbackURL, err := url.Parse(fallback.Header().Get("Location"))
	require.NoError(t, err)
	require.Empty(t, fallbackURL.Host)
	require.Equal(t, "/tier0-login", fallbackURL.Path)
	require.Equal(t, loginURL.Query().Get("redirectUri"), fallbackURL.Query().Get("redirectUri"))
	relay, err := url.Parse(loginURL.Query().Get("redirectUri"))
	require.NoError(t, err)
	require.Equal(t, "http://second.test:32000", relay.Query().Get("origin"))
	require.Equal(t, "/api/query?q=4", relay.Query().Get("path"))
	require.Equal(t, 400, issue(false, "?origin=http%3A%2F%2Fforeign.test").Code)
	require.Equal(t, 400, issue(false, "?path=%2F%252e%252e%2Fapps%2F"+other).Code)
	issued := issue(true, "")
	require.Equal(t, 303, issued.Code)
	location, err := url.Parse(issued.Header().Get("Location"))
	require.NoError(t, err)
	require.Len(t, location.Fragment, 43)
	require.Empty(t, location.RawQuery)
	require.False(t, strings.Contains(location.String(), login.Token))
	landing := httptest.NewRecorder()
	g.nativeBridgeCallback(landing, httptest.NewRequest(http.MethodGet, "http://portal.test:32000"+nativeBridgePrefix+id, nil), id)
	// no-referrer makes browsers send Origin: null on a navigation form POST.
	require.Equal(t, "same-origin", landing.Header().Get("Referrer-Policy"))
	require.Equal(t, "no-store", landing.Header().Get("Cache-Control"))
	for _, origin := range []string{"", "null", "http://foreign.test"} {
		r := httptest.NewRequest(http.MethodPost, "http://portal.test:32000"+nativeBridgePrefix+id,
			strings.NewReader(url.Values{"ticket": {location.Fragment}}.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", origin)
		denied := httptest.NewRecorder()
		g.nativeBridgeCallback(denied, r, id)
		require.Equal(t, http.StatusForbidden, denied.Code, "origin=%q", origin)
	}
	redeem := func(ticket, origin string) *httptest.ResponseRecorder {
		body := url.Values{"ticket": {ticket}}.Encode()
		r := httptest.NewRequest(http.MethodPost, origin+nativeBridgePrefix+id, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", origin)
		w := httptest.NewRecorder()
		g.nativeBridgeCallback(w, r, id)
		return w
	}
	exchanged := redeem(location.Fragment, "http://portal.test:32000")
	require.Equal(t, 303, exchanged.Code)
	require.Equal(t, "/", exchanged.Header().Get("Location"))
	cookies := exchanged.Result().Cookies()
	require.Len(t, cookies, 1)
	cookie := cookies[0]
	require.True(t, cookie.HttpOnly)
	require.Empty(t, cookie.Domain)
	require.Equal(t, "/", cookie.Path)
	require.False(t, strings.Contains(cookie.Value, login.Token))
	require.Equal(t, 401, redeem(location.Fragment, "http://portal.test:32000").Code)
	visit := func(appID, origin, path string, cookie *http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, origin+path, nil)
		if cookie != nil {
			r.AddCookie(cookie)
		}
		r.Header.Set("Origin", origin)
		r.AddCookie(&http.Cookie{Name: nativeCookieName(other), Value: "unrelated-app-cookie"})
		r.AddCookie(&http.Cookie{Name: "edge_session_hint", Value: "platform-ui-hint"})
		r.AddCookie(&http.Cookie{Name: "oidc_sso_state", Value: "platform-state"})
		r.Header.Set("X-Forwarded-Proto", "forged")
		w := httptest.NewRecorder()
		g.handleDedicatedNativeApp(w, r, appID)
		return w
	}
	response := visit(id, "http://portal.test:32000", "/api/query?device=42", cookie)
	require.Equal(t, 200, response.Code)
	h := <-received
	require.Equal(t, "/apps/"+id+"/api/query?device=42", h.Get("Test-Path"))
	require.Empty(t, h.Get("Cookie"))
	require.Equal(t, "http", h.Get("X-Forwarded-Proto"))
	require.Equal(t, "portal.test:32000", h.Get("X-Forwarded-Host"))
	claimsRaw, err := base64.RawURLEncoding.DecodeString(h.Get("X-Tier0-Visitor"))
	require.NoError(t, err)
	var claims map[string]any
	require.NoError(t, json.Unmarshal(claimsRaw, &claims))
	require.Equal(t, id, claims["app"])
	business := response.Result().Cookies()
	require.Len(t, business, 1)
	require.Equal(t, "business", business[0].Name)
	require.Equal(t, "/", business[0].Path)
	tlsOrigin := "https://portal.test:32000"
	tlsGrant := nativeEntryGrant{AppID: id, Audience: tlsOrigin, Token: login.Token, Expires: time.Now().Add(time.Minute).Unix(), Next: "/"}
	tlsValue, err := g.sealNativeEntry(tlsGrant, "cookie/"+id+"/"+tlsOrigin)
	require.NoError(t, err)
	tlsCookie := &http.Cookie{Name: nativeCookieName(id), Value: tlsValue}
	require.Equal(t, 200, visit(id, tlsOrigin, "/api/query", tlsCookie).Code)
	tlsHeaders := <-received
	require.Equal(t, "https", tlsHeaders.Get("X-Forwarded-Proto"))
	require.Equal(t, "portal.test:32000", tlsHeaders.Get("X-Forwarded-Host"))
	require.Empty(t, tlsHeaders.Get("Cookie"))
	require.Equal(t, 401, visit(id, "http://portal.test:32001", "/api/query", cookie).Code)
	require.Equal(t, 401, visit(other, "http://portal.test:32001", "/api/query", cookie).Code)
	forged := *cookie
	forged.Name = nativeCookieName(other)
	require.Equal(t, 401, visit(other, "http://portal.test:32001", "/api/query", &forged).Code)
	require.Equal(t, 404, visit(id, "http://portal.test:32000", "/apps/"+other+"/", cookie).Code)
	require.Equal(t, 404, visit(id, "http://portal.test:32000", "/%252e%252e/apps/"+other, cookie).Code)
	require.NoError(t, store.UnsDB().Exec(`UPDATE uns_meta SET data=jsonb_set(data,'{roles}','[{"id":"entry_quality","name":"Quality"}]') WHERE id=?`, id).Error)
	require.Equal(t, 403, visit(id, "http://portal.test:32000", "/api/query", cookie).Code)
	require.NoError(t, store.UnsDB().Exec(`INSERT INTO workspace_business_role(role_key,name,user_ids) VALUES ('entry_quality','Quality','["1"]')`).Error)
	require.Equal(t, 200, visit(id, "http://portal.test:32000", "/api/query", cookie).Code)
	<-received
	require.NoError(t, store.UnsDB().Exec(`UPDATE workspace_business_role SET user_ids='[]' WHERE role_key='entry_quality'`).Error)
	require.Equal(t, 403, visit(id, "http://portal.test:32000", "/api/query", cookie).Code)
}

func TestNativeEntryCredentialParsing(t *testing.T) {
	for _, header := range []string{"Bearer test-session", "bearer test-session", "Bearer   test-session  "} {
		request := httptest.NewRequest("GET", "http://portal.test/", nil)
		request.Header.Set("Authorization", header)
		require.Equal(t, "test-session", nativeSessionToken(request))
	}
	for _, origin := range []string{"https://user:secret@portal.test", "https://portal.test/", "https://portal.test?x=1", "//portal.test", "https://portal.test/#fragment"} {
		_, err := canonicalNativeOrigin(origin)
		require.Error(t, err)
	}
	origin, err := canonicalNativeOrigin("https://[::1]:443")
	require.NoError(t, err)
	require.Equal(t, "https://[::1]", origin)
}

func TestNativeEntryPrebuiltRootMount(t *testing.T) {
	t.Setenv("TIER0_RUNTIME_MODE", "native")
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	authSvc := auth.New(ctx, "native prebuilt root mount test")
	login, err := authSvc.Login(ctx, "tier0", "tier0")
	require.NoError(t, err)

	prebuiltID, legacyID, otherID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	for _, appID := range []string{prebuiltID, legacyID, otherID} {
		raw, _ := json.Marshal(map[string]any{
			"schemaVersion": 1,
			"name":          "App",
			"entry":         map[string]string{"basePath": "/apps/" + appID, "path": "/"},
			"roles":         []any{},
		})
		require.NoError(t, store.UnsDB().Create(&repo.UnsMeta{ID: appID, Kind: "app", Data: raw, Revision: 1}).Error)
	}

	received := make(chan http.Header, 10)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := r.Header.Clone()
		h.Set("Test-Path", r.URL.RequestURI())
		received <- h
		if r.URL.Path == "/redirect" || r.URL.Path == "/apps/"+legacyID+"/redirect" {
			w.Header().Set("Location", "/dashboard")
			w.WriteHeader(http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	runtime := &nativeEntryTestRuntime{
		testAppRoute: testAppRoute{testAppPort: testAppPort(upstream.Listener.Addr().(*net.TCPAddr).Port)},
		entries: map[string][]string{
			prebuiltID: {"http://prebuilt.apps.test/"},
			legacyID:   {"http://legacy.apps.test/"},
		},
		rootMount: map[string]bool{
			prebuiltID: true,
		},
	}
	client := cache.Open(config.RedisConf{Driver: "memory"})
	defer client.Close()
	g := &HTTPGateway{
		auth:              authSvc,
		permission:        permission.New(ctx),
		nativeApps:        runtime,
		nativeEntryStore:  client,
		nativeEntryKey:    strings.Repeat("prebuilt-entry-key-", 3),
		nativeEntryConfig: config.AppGatewayConfig{Scheme: "http", ExternalHost: "portal.test", ExternalPort: 8080},
	}

	visit := func(appID, origin, reqPath string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, origin+reqPath, nil)
		r.Header.Set("Authorization", "Bearer "+login.Token)
		r.Header.Set("Origin", origin)
		w := httptest.NewRecorder()
		g.handleDedicatedNativeApp(w, r, appID)
		return w
	}

	// Prebuilt App on dedicated origin forwards "/" directly without "/apps/<id>".
	resp := visit(prebuiltID, "http://prebuilt.apps.test", "/orders?tab=1")
	require.Equal(t, http.StatusOK, resp.Code)
	h := <-received
	require.Equal(t, "/orders?tab=1", h.Get("Test-Path"))
	require.Empty(t, h.Get("X-Forwarded-Prefix"))

	resp = visit(prebuiltID, "http://prebuilt.apps.test", "/assets/app.js")
	require.Equal(t, http.StatusOK, resp.Code)
	require.Equal(t, "/assets/app.js", (<-received).Get("Test-Path"))

	resp = visit(prebuiltID, "http://prebuilt.apps.test", "/")
	require.Equal(t, http.StatusOK, resp.Code)
	require.Equal(t, "/", (<-received).Get("Test-Path"))

	// Upstream Location redirect stays at root instead of being prefixed with "/apps/<id>".
	resp = visit(prebuiltID, "http://prebuilt.apps.test", "/redirect")
	require.Equal(t, http.StatusFound, resp.Code)
	require.Equal(t, "/dashboard", resp.Header().Get("Location"))
	<-received

	// Cross-app path isolation still blocks /apps/<other>.
	require.Equal(t, http.StatusNotFound, visit(prebuiltID, "http://prebuilt.apps.test", "/apps/"+otherID+"/").Code)

	// Legacy non-prebuilt App retains exact historical "/apps/<id>" prefix behavior.
	resp = visit(legacyID, "http://legacy.apps.test", "/orders?tab=1")
	require.Equal(t, http.StatusOK, resp.Code)
	h = <-received
	require.Equal(t, "/apps/"+legacyID+"/orders?tab=1", h.Get("Test-Path"))
	require.Equal(t, "/apps/"+legacyID, h.Get("X-Forwarded-Prefix"))

	resp = visit(legacyID, "http://legacy.apps.test", "/redirect")
	require.Equal(t, http.StatusFound, resp.Code)
	require.Equal(t, "/apps/"+legacyID+"/dashboard", resp.Header().Get("Location"))
	<-received

	// Legacy source App with fallback StaticPrefixes=["/assets/"] strips /apps/<id>
	// on dedicated origins (port/subdomain) so server.mjs serves /assets/* with 200 OK.
	resp = visit(legacyID, "http://legacy.apps.test", "/apps/"+legacyID+"/assets/globals-lFz_ut8J.css")
	require.Equal(t, http.StatusOK, resp.Code)
	require.Equal(t, "/assets/globals-lFz_ut8J.css", (<-received).Get("Test-Path"))

	resp = visit(legacyID, "http://legacy.apps.test", "/apps/"+legacyID+"/assets/index-72d7D3ha.js")
	require.Equal(t, http.StatusOK, resp.Code)
	require.Equal(t, "/assets/index-72d7D3ha.js", (<-received).Get("Test-Path"))
}
