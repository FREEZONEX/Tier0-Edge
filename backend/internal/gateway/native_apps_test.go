package gateway

import (
	"backend/internal/domain/auth"
	"backend/internal/permission"
	"backend/internal/repo"
	"backend/internal/testkit"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

type testAppPort int

func (p testAppPort) Resolve(string) (int, error)    { return int(p), nil }
func (p testAppPort) StaticPrefixes(string) []string { return []string{"/assets/"} }
func (p testAppPort) PublicFiles(string) []string {
	return []string{"/app-icon.png", "/brand.webp", "/api/core/example"}
}

type testAppRoute struct {
	testAppPort
	resolutions int
}

func (r *testAppRoute) Upstream(string) (*url.URL, http.Header, error) {
	r.resolutions++
	target := &url.URL{Scheme: "http", Host: net.JoinHostPort("127.0.0.1", fmt.Sprint(int(r.testAppPort)))}
	return target, http.Header{"X-Tier0-Runtime-Token": []string{"test-release-token"}}, nil
}

func TestNativeAppGatewayReadsLiveRoles(t *testing.T) {
	t.Setenv("TIER0_RUNTIME_MODE", "native")
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	authSvc := auth.New(ctx, "test gateway")
	login, err := authSvc.Login(ctx, "tier0", "tier0")
	require.NoError(t, err)
	id := uuid.NewString()
	app := map[string]any{"schemaVersion": 1, "name": "App", "entry": map[string]string{"basePath": "/apps/" + id, "path": "/"}, "roles": []any{}}
	raw, _ := json.Marshal(app)
	require.NoError(t, store.UnsDB().Create(&repo.UnsMeta{Kind: "app", ID: id, Data: raw, Revision: 1}).Error)
	received := make(chan http.Header, 4)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := r.Header.Clone()
		h.Set("X-Test-Path", r.URL.Path)
		h.Set("X-Test-Host", r.Host)
		received <- h
		w.WriteHeader(200)
	}))
	defer upstream.Close()
	route := &testAppRoute{testAppPort: testAppPort(upstream.Listener.Addr().(*net.TCPAddr).Port)}
	g := &HTTPGateway{auth: authSvc, permission: permission.New(ctx), nativeApps: route}
	runtimeResponse := httptest.NewRecorder()
	require.True(t, g.handleNativeApp(runtimeResponse, httptest.NewRequest(http.MethodGet, "/__tier0/runtime.js", nil)))
	require.Equal(t, http.StatusNoContent, runtimeResponse.Code)
	require.Contains(t, runtimeResponse.Header().Get("Content-Type"), "application/javascript")
	require.Empty(t, runtimeResponse.Body.String())
	visit := func(signed bool) int {
		req := httptest.NewRequest("GET", "/apps/"+id+"/assets/test.js", nil)
		if signed {
			req.Header.Set("Authorization", "Bearer "+login.Token)
		}
		req.Header.Set("X-Tier0-Active-Role", "forged")
		req.Header.Set("X-Tier0-Kiosk-View", "forged")
		req.Header.Set("X-App-User-Role", "forged")
		req.Header.Set("X-Tier0-Visitor", "forged")
		req.Header.Set("X-Tier0-Runtime-Token", "forged")
		req.Header.Set("X-Forwarded-Host", "untrusted.example")
		req.Header.Set("Connection", "X-Tier0-Business-Roles, X-Tier0-Active-Role")
		resp := httptest.NewRecorder()
		require.True(t, g.handleNativeApp(resp, req))
		return resp.Code
	}
	require.Equal(t, 401, visit(false))
	require.Equal(t, 200, visit(true))
	h := <-received
	require.Equal(t, 1, route.resolutions)
	require.Equal(t, "test-release-token", h.Get("X-Tier0-Runtime-Token"))
	require.Empty(t, h.Get("Authorization"))
	require.Empty(t, h.Get("X-App-User-Role"))
	require.Empty(t, h.Get("X-Tier0-Active-Role"))
	require.Empty(t, h.Get("X-Tier0-Kiosk-View"))
	require.Equal(t, "deployed", h.Get("X-Tier0-Runtime"))
	require.Equal(t, "/assets/test.js", h.Get("X-Test-Path"))
	require.Equal(t, "example.com", h.Get("X-Test-Host"))
	require.Equal(t, "example.com", h.Get("X-Forwarded-Host"))
	visitor, err := base64.RawURLEncoding.DecodeString(h.Get("X-Tier0-Visitor"))
	require.NoError(t, err)
	var claims map[string]any
	require.NoError(t, json.Unmarshal(visitor, &claims))
	require.Equal(t, id, claims["app"])
	require.Equal(t, "1", claims["ws"])
	require.Equal(t, "1", claims["sub"])
	require.NotEmpty(t, claims["grant"])
	require.NotContains(t, claims, "active_role")
	asset := func(path, referer string, signed bool) (bool, *httptest.ResponseRecorder) {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Referer", referer)
		if signed {
			req.Header.Set("Authorization", "Bearer "+login.Token)
		}
		resp := httptest.NewRecorder()
		return g.handleNativeApp(resp, req), resp
	}
	referer := "http://example.com/apps/" + id + "/"
	handled, assetResponse := asset("/app-icon.png", referer, true)
	require.True(t, handled)
	require.Equal(t, http.StatusTemporaryRedirect, assetResponse.Code)
	require.Equal(t, "/apps/"+id+"/app-icon.png", assetResponse.Header().Get("Location"))
	require.Equal(t, "private, no-store", assetResponse.Header().Get("Cache-Control"))
	require.Contains(t, assetResponse.Header().Get("Vary"), "Referer")
	_, assetResponse = asset("/app-icon.png", referer, false)
	require.Equal(t, 401, assetResponse.Code)
	for _, request := range []struct{ path, referer string }{
		{"/app-icon.png", "http://foreign.example/apps/" + id + "/"},
		{"/private.json", referer}, {"/api/core/example", referer}, {"/app-icon.png", ""},
	} {
		handled, _ := asset(request.path, request.referer, true)
		require.False(t, handled)
	}
	_, assetResponse = asset("/apps/"+id+"/app-icon.png", "", true)
	require.Equal(t, 200, assetResponse.Code)
	require.Equal(t, "/app-icon.png", (<-received).Get("X-Test-Path"))
	require.NoError(t, store.UnsDB().Exec(`UPDATE uns_meta SET data=jsonb_set(data,'{roles}','[{"id":"quality","name":"Quality"}]') WHERE kind='app' AND id=?`, id).Error)
	require.Equal(t, 403, visit(true))
	// A signed-in visitor without a matching role sees the same recovery page
	// as a missing App. The underlying statuses still distinguish the two.
	var deniedPage string
	for _, tc := range []struct {
		appID  string
		status int
	}{{id, http.StatusForbidden}, {uuid.NewString(), http.StatusNotFound}} {
		req := httptest.NewRequest(http.MethodGet, "/apps/"+tc.appID+"/", nil)
		req.Header.Set("Accept", "text/html")
		req.Header.Set("Authorization", "Bearer "+login.Token)
		resp := httptest.NewRecorder()
		require.True(t, g.handleNativeApp(resp, req))
		require.Equal(t, tc.status, resp.Code)
		require.Contains(t, resp.Header().Get("Content-Type"), "text/html")
		require.Contains(t, resp.Body.String(), `href="/launchpad"`)
		if deniedPage == "" {
			deniedPage = resp.Body.String()
		} else {
			require.Equal(t, deniedPage, resp.Body.String())
		}
	}
	_, assetResponse = asset("/app-icon.png", referer, true)
	require.Equal(t, 403, assetResponse.Code)
	require.NoError(t, store.UnsDB().Exec(`INSERT INTO workspace_business_role(role_key,name,user_ids) VALUES ('quality','Quality','["1"]')`).Error)
	require.Equal(t, 200, visit(true))
	h = <-received
	require.Equal(t, "quality", h.Get("X-Tier0-Active-Role"))
	require.Equal(t, "quality", h.Get("X-Tier0-Business-Roles"))
	require.NoError(t, store.UnsDB().Exec("UPDATE workspace_business_role SET user_ids='[]'").Error)
	require.Equal(t, 403, visit(true))
}

func TestNativeAppPathModeThroughMainOrigin(t *testing.T) {
	t.Setenv("TIER0_RUNTIME_MODE", "native")
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	authSvc := auth.New(ctx, "path mode test")
	login, err := authSvc.Login(ctx, "tier0", "tier0")
	require.NoError(t, err)
	id := uuid.NewString()
	raw, _ := json.Marshal(map[string]any{
		"schemaVersion": 1,
		"name":          "Path Mode App",
		"entry":         map[string]string{"basePath": "/apps/" + id, "path": "/"},
		"roles":         []any{},
	})
	require.NoError(t, store.UnsDB().Create(&repo.UnsMeta{Kind: "app", ID: id, Data: raw, Revision: 1}).Error)

	received := make(chan string, 16)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received <- r.URL.RequestURI()
		switch r.URL.Path {
		case "/assets/mounted.js", "/assets/mounted.css", "/brand.webp":
			// Base-aware servers canonicalize static URLs without the query.
			http.Redirect(w, r, "/apps/"+id+r.URL.Path, http.StatusTemporaryRedirect)
			return
		case "/assets/other.js":
			http.Redirect(w, r, "/login", http.StatusTemporaryRedirect)
			return
		case "/assets/external.js":
			http.Redirect(w, r, "https://cdn.example/apps/"+id+r.URL.Path, http.StatusTemporaryRedirect)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	route := &testAppRoute{testAppPort: testAppPort(upstream.Listener.Addr().(*net.TCPAddr).Port)}
	g := &HTTPGateway{auth: authSvc, permission: permission.New(ctx), nativeApps: route}

	for _, tc := range []struct {
		reqPath      string
		wantUpstream string
	}{
		{"/apps/" + id + "/", "/apps/" + id + "/"},
		{"/apps/" + id + "/assets/globals-lFz_ut8J.css", "/assets/globals-lFz_ut8J.css"},
		{"/apps/" + id + "/assets/index-72d7D3ha.js", "/assets/index-72d7D3ha.js"},
		{"/apps/" + id + "/app-icon.png", "/app-icon.png"},
		{"/apps/" + id + "/api/items", "/apps/" + id + "/api/items"},
	} {
		req := httptest.NewRequest(http.MethodGet, "https://192.0.2.24:18443"+tc.reqPath, nil)
		req.Header.Set("Authorization", "Bearer "+login.Token)
		resp := httptest.NewRecorder()
		require.True(t, g.handleNativeApp(resp, req))
		require.Equal(t, http.StatusOK, resp.Code, tc.reqPath)
		require.Equal(t, tc.wantUpstream, <-received, tc.reqPath)
	}

	base := "/apps/" + id
	for _, tc := range []struct {
		method, path string
	}{
		{http.MethodGet, "/assets/mounted.js?v=35"},
		{http.MethodHead, "/assets/mounted.css"},
		{http.MethodGet, "/brand.webp"},
	} {
		req := httptest.NewRequest(tc.method, base+tc.path, nil)
		req.Header.Set("Authorization", "Bearer "+login.Token)
		resp := httptest.NewRecorder()
		require.True(t, g.handleNativeApp(resp, req))
		require.Equal(t, http.StatusOK, resp.Code, tc.path)
		require.Empty(t, resp.Header().Get("Location"))
		require.Len(t, received, 2)
		require.Equal(t, tc.path, <-received)
		require.Equal(t, base+tc.path, <-received)
	}

	for _, tc := range []struct{ method, path, location string }{
		{http.MethodGet, "/assets/other.js", base + "/login"},
		{http.MethodGet, "/assets/external.js", "https://cdn.example" + base + "/assets/external.js"},
		{http.MethodPost, "/assets/mounted.js", base + "/assets/mounted.js"},
	} {
		req := httptest.NewRequest(tc.method, base+tc.path, nil)
		req.Header.Set("Authorization", "Bearer "+login.Token)
		resp := httptest.NewRecorder()
		require.True(t, g.handleNativeApp(resp, req))
		require.Equal(t, http.StatusTemporaryRedirect, resp.Code)
		require.Equal(t, tc.location, resp.Header().Get("Location"))
		require.Len(t, received, 1)
		require.Equal(t, tc.path, <-received)
	}
}
