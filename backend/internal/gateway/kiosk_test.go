package gateway

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"backend/internal/domain/appinstall"
	"backend/internal/domain/auth"
	"backend/internal/permission"
	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
)

type kioskFixture struct {
	t            *testing.T
	gateway      *HTTPGateway
	server       *httptest.Server
	admin        *http.Client
	audit        *repo.AuditRepo
	installation repo.AppInstallation
	runtime      *appinstall.Service
	opts         appinstall.Options
	clock        atomic.Int64
}

func (f *kioskFixture) browser() *http.Client {
	jar, err := cookiejar.New(nil)
	require.NoError(f.t, err)
	return &http.Client{Jar: jar, Timeout: 15 * time.Second}
}

func kioskExampleZip(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "display.zip")
	file, err := os.Create(path)
	require.NoError(t, err)
	z := zip.NewWriter(file)
	for _, name := range []string{"meta.json", "package.json", "kiosk.json", "server.mjs", "index.html"} {
		raw, err := os.ReadFile(filepath.Join("../../../runtime/native-app-examples/kiosk-display", name))
		require.NoError(t, err)
		w, err := z.Create(name)
		require.NoError(t, err)
		_, err = w.Write(raw)
		require.NoError(t, err)
	}
	require.NoError(t, z.Close())
	require.NoError(t, file.Close())
	return path
}

func newKioskFixture(t *testing.T) *kioskFixture {
	t.Helper()
	t.Setenv("TIER0_RUNTIME_MODE", "native")
	store, _ := testkit.NewTestDB(t)
	ctx := t.Context()
	node, err := exec.LookPath("node")
	require.NoError(t, err)
	f := &kioskFixture{t: t, audit: repo.NewAuditRepo(store)}
	f.clock.Store(time.Now().UnixMilli())
	f.opts = appinstall.Options{Root: filepath.Join(t.TempDir(), "apps"), Tools: appinstall.Tools{Node: node}, ConfigurationKey: uuid.NewString(), Repository: repo.NewAppInstallationRepo(store), Validate: func(ctx context.Context, id string) error {
		_, err := repo.NewUnsMetaRepo(ctx).Get(ctx, id, false, "app")
		return err
	}}
	f.runtime, err = appinstall.New(ctx, f.opts)
	require.NoError(t, err)
	t.Cleanup(func() { f.runtime.Close() })
	f.installation = f.installDisplay()
	a := auth.New(ctx, uuid.NewString())
	login, err := a.LoginNativeAdmin(ctx)
	require.NoError(t, err)
	f.gateway = &HTTPGateway{auth: a, permission: permission.New(ctx), nativeApps: f.runtime, nativeEntryKey: f.opts.ConfigurationKey, kiosk: newNativeKiosk(ctx)}
	f.gateway.kiosk.now = f.now
	f.server = httptest.NewServer(f.gateway.withEntranceHeaders(func(w http.ResponseWriter, r *http.Request) {
		if !f.gateway.Handle(w, r) {
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.server.Close)
	u, err := url.Parse(f.server.URL)
	require.NoError(t, err)
	f.admin = f.browser()
	f.admin.Jar.SetCookies(u, []*http.Cookie{{Name: "edge_session", Value: login.Token, Path: "/"}})
	return f
}

func (f *kioskFixture) installDisplay() repo.AppInstallation {
	t := f.t
	t.Helper()
	ctx := t.Context()
	appID := uuid.NewString()
	definition, err := json.Marshal(map[string]any{"schemaVersion": 1, "name": "Display", "entry": map[string]string{"basePath": "/apps/" + appID, "path": "/display"}, "roles": []any{}})
	require.NoError(t, err)
	require.NoError(t, repo.GetUnsConn(ctx).Create(&repo.UnsMeta{ID: appID, Kind: "app", Revision: 1, Data: definition}).Error)
	app, err := f.runtime.Install(ctx, appID, kioskExampleZip(t))
	require.NoError(t, err)
	return app
}

func (f *kioskFixture) now() time.Time          { return time.UnixMilli(f.clock.Load()) }
func (f *kioskFixture) advance(d time.Duration) { f.clock.Add(d.Milliseconds()) }

func (f *kioskFixture) request(c *http.Client, path string, body any, want int) *http.Response {
	t := f.t
	t.Helper()
	method := http.MethodGet
	var data []byte
	if body != nil {
		method = http.MethodPost
		var err error
		data, err = json.Marshal(body)
		require.NoError(t, err)
	}
	req, err := http.NewRequest(method, f.server.URL+kioskPrefix+path, bytes.NewReader(data))
	require.NoError(t, err)
	if body != nil {
		req.Header.Set("Origin", f.server.URL)
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.Do(req)
	require.NoError(t, err)
	if res.StatusCode != want {
		defer res.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(res.Body, 512))
		t.Fatalf("%s %s got %d want %d: %s", method, path, res.StatusCode, want, raw)
	}
	return res
}
func (f *kioskFixture) call(c *http.Client, path string, body any, want int) map[string]any {
	f.t.Helper()
	res := f.request(c, path, body, want)
	defer res.Body.Close()
	var result map[string]any
	if res.Header.Get("Content-Type") != "" && strings.HasPrefix(res.Header.Get("Content-Type"), "application/json") {
		require.NoError(f.t, json.NewDecoder(res.Body).Decode(&result))
	}
	return result
}
func (f *kioskFixture) approval(c *http.Client, hours int) map[string]any {
	t := f.t
	t.Helper()
	pair := f.call(c, "device/pair", struct{}{}, 200)
	require.Len(t, pair["code"], 10)
	pending := f.call(c, "device/renew", struct{}{}, 202)
	require.Equal(t, pair["code"], pending["code"])
	apps := f.call(f.admin, "admin/apps", nil, 200)["apps"].([]any)
	require.Len(t, apps, 1)
	app := apps[0].(map[string]any)
	views := app["views"].([]any)
	require.Len(t, views, 1)
	view := views[0].(map[string]any)
	require.Equal(t, "line", view["key"])
	require.Equal(t, f.installation.AppID, app["appId"])
	return map[string]any{"appId": app["appId"], "releaseId": app["releaseId"], "viewKey": "line", "scopeHash": view["scopeHash"], "code": pair["code"], "name": "Line 1", "hours": hours}
}
func (f *kioskFixture) pair(c *http.Client, hours int) string {
	f.t.Helper()
	approval := f.approval(c, hours)
	f.call(f.admin, "admin/approve", approval, 200)
	f.call(f.admin, "admin/approve", approval, 409)
	grant := f.call(c, "device/renew", struct{}{}, 200)
	require.Equal(f.t, "/display", grant["entryPath"])
	return grant["grantId"].(string)
}

func TestKioskAdminGrantSnapshot(t *testing.T) {
	f := newKioskFixture(t)
	app := f.installation
	path := "admin/grants/" + app.AppID
	f.call(f.browser(), path, nil, 401)
	f.call(f.admin, "admin/grants/invalid", nil, 400)
	// An uncommitted candidate must not expose its version or scope.
	candidate := repo.AppInstallation{
		AppID: uuid.NewString(), Stage: "failed", DesiredState: "stopped", Status: "failed",
		Version: app.Version, Manifest: app.Manifest,
	}
	require.NoError(t, repo.GetCommonConn(t.Context()).Create(&candidate).Error)
	for _, id := range []string{uuid.NewString(), candidate.AppID} {
		require.Equal(t, map[string]any{
			"appId": id, "releaseId": "", "version": "", "views": []any{},
			"httpLAN": false, "httpPolicy": map[string]any{"enabled": false, "cidrs": []any{}, "revision": float64(0)},
			"grants": []any{}, "serverTime": float64(f.now().UnixMilli()),
		}, f.call(f.admin, "admin/grants/"+id, nil, 200))
	}

	// One per-App request contains the same scope reviewed in the standalone UI.
	listed := f.call(f.admin, "admin/apps", nil, 200)["apps"].([]any)[0].(map[string]any)
	snapshot := f.call(f.admin, path, nil, 200)
	require.Equal(t, map[string]any{
		"appId": app.AppID, "releaseId": app.ReleaseID, "version": app.Version, "views": listed["views"],
		"httpLAN": false, "httpPolicy": map[string]any{"enabled": false, "cidrs": []any{}, "revision": float64(0)},
		"grants": []any{}, "serverTime": float64(f.now().UnixMilli()),
	}, snapshot)
	view := snapshot["views"].([]any)[0].(map[string]any)
	screen := f.browser()
	pair := f.call(screen, "device/pair", struct{}{}, 200)
	approval := map[string]any{
		"appId": snapshot["appId"], "releaseId": snapshot["releaseId"], "viewKey": view["key"],
		"scopeHash": view["scopeHash"], "code": pair["code"], "hours": 0, "name": "Line 1",
	}
	f.call(f.admin, "admin/approve", approval, 200)
	id := f.call(screen, "device/renew", struct{}{}, 200)["grantId"]
	f.call(screen, path, nil, 401)
	f.advance(2 * time.Second)
	snapshot = f.call(f.admin, path, nil, 200)
	require.Equal(t, float64(f.now().UnixMilli()), snapshot["serverTime"])
	item := snapshot["grants"].([]any)[0].(map[string]any)
	require.Equal(t, id, item["id"])
	require.Equal(t, false, item["scopeChanged"])
	for _, field := range []string{"origin", "deviceHash", "scopeHash", "code"} {
		require.NotContains(t, item, field)
	}

	// A stale release cannot be paired again. Its grant remains revocable.
	require.NoError(t, f.runtime.Uninstall(t.Context(), app.AppID))
	snapshot = f.call(f.admin, path, nil, 200)
	require.Equal(t, app.AppID, snapshot["appId"])
	require.Equal(t, "", snapshot["releaseId"])
	require.Equal(t, "", snapshot["version"])
	require.Equal(t, []any{}, snapshot["views"])
	item = snapshot["grants"].([]any)[0].(map[string]any)
	require.Equal(t, id, item["id"])
	require.Equal(t, true, item["scopeChanged"])
	approval["code"] = f.call(f.browser(), "device/pair", struct{}{}, 200)["code"]
	require.Equal(t, "release_changed", f.call(f.admin, "admin/approve", approval, 409)["error"])
	f.call(f.admin, "admin/revoke", map[string]any{"appId": app.AppID, "id": id}, 200)
	item = f.call(f.admin, path, nil, 200)["grants"].([]any)[0].(map[string]any)
	require.Equal(t, float64(f.now().UnixMilli()), item["revokedAt"])
}

func TestKioskPairRenewAndRestore(t *testing.T) {
	f := newKioskFixture(t)
	screen := f.browser()
	f.call(screen, "device/renew", struct{}{}, 401)
	id := f.pair(screen, 0)
	path := "view/" + id
	doc := f.request(screen, path+"/display", nil, 200)
	require.Contains(t, doc.Header.Get("Content-Security-Policy"), "sandbox allow-scripts")
	page, err := io.ReadAll(doc.Body)
	doc.Body.Close()
	require.NoError(t, err)
	require.Contains(t, string(page), "tier0-ready")
	sample := f.call(screen, path+"/sample", nil, 200)
	require.Positive(t, sample["at"])
	f.call(f.browser(), path+"/display", nil, 401)
	f.call(screen, "admin/apps", nil, 401)
	f.call(screen, "admin/revoke", map[string]string{"appId": f.installation.AppID, "id": id}, 401)
	f.call(screen, path+"/history", nil, 403)
	f.call(screen, path+"/sample", struct{}{}, 404)
	for _, suffix := range []string{"/sample?mode=write", "/sample?", "/s%61mple", "/sample%2Fmore"} {
		f.call(screen, path+suffix, nil, 400)
	}
	// Move the gateway's clock only. No renewed lease is accepted implicitly.
	f.advance(5 * time.Minute)
	f.call(screen, path+"/sample", nil, 401)
	// Rebuild the application service and authorization service from persistent
	// data. Retain only the browser's persistent cookie, not its old lease.
	f.runtime.Close()
	f.runtime, err = appinstall.New(t.Context(), f.opts)
	require.NoError(t, err)
	require.NoError(t, f.runtime.Restore(t.Context()))
	f.gateway.BindNativeApps(f.runtime)
	f.gateway.kiosk = newNativeKiosk(t.Context())
	f.gateway.kiosk.now = f.now
	resumed := f.browser()
	u, err := url.Parse(f.server.URL + kioskPrefix + "device/renew")
	require.NoError(t, err)
	cookies := screen.Jar.Cookies(u)
	require.Len(t, cookies, 1)
	require.Equal(t, kioskDeviceCookie, cookies[0].Name)
	resumed.Jar.SetCookies(u, cookies)
	for _, elapsed := range []time.Duration{12 * time.Hour, 13 * time.Hour} {
		f.advance(elapsed)
		result := f.call(resumed, "device/renew", struct{}{}, 200)
		require.Equal(t, id, result["grantId"])
		next := f.call(resumed, path+"/sample", nil, 200)
		require.Greater(t, next["at"].(float64), sample["at"].(float64))
	}
	grants := f.call(f.admin, "admin/grants/"+f.installation.AppID, nil, 200)["grants"].([]any)
	require.Len(t, grants, 1)
	detail := grants[0].(map[string]any)
	require.NotContains(t, detail, "deviceHash")
	require.Equal(t, float64(f.now().UnixMilli()), detail["lastSeenAt"])
	require.Equal(t, false, detail["scopeChanged"])
}

func TestKioskRenewalAuditOnPageReload(t *testing.T) {
	f := newKioskFixture(t)
	screen := f.browser()
	id := f.pair(screen, 1)
	k := f.gateway.kiosk
	grant, err := k.grants.Get(t.Context(), id)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, kioskPrefix+"device/renew", nil)
	cancel()

	// A canceled lookup during page reload must not report a service outage.
	w := httptest.NewRecorder()
	k.renewalDenied(w, r, grant, "unavailable")
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	require.Empty(t, w.Header().Values("Set-Cookie"))
	// A known denial still requires an audit record if the client goes away.
	f.advance(time.Hour)
	_, reason := k.check(t.Context(), grant, grant.Origin)
	require.Equal(t, "expired", reason)
	w = httptest.NewRecorder()
	k.renewalDenied(w, r, grant, reason)
	require.Equal(t, http.StatusForbidden, w.Code)
	rows, _, err := f.audit.ListAuditLogs(t.Context(), repo.AuditLogFilter{ResType: "App", ResID: grant.AppID})
	require.NoError(t, err)
	var reasons []string
	for _, row := range rows {
		var detail struct{ Action, Reason string }
		require.NoError(t, json.Unmarshal([]byte(row.DetailJSON), &detail))
		if detail.Action == "kiosk.renewalFailed" {
			reasons = append(reasons, detail.Reason)
		}
	}
	require.Equal(t, []string{"expired"}, reasons)
}

func TestKioskSingleScreenRevocation(t *testing.T) {
	f := newKioskFixture(t)
	a, b := f.browser(), f.browser()
	first, second := f.pair(a, 0), f.pair(b, 0)
	f.call(a, "view/"+second+"/sample", nil, 401)
	open := func(c *http.Client, id string) (io.ReadCloser, *bufio.Reader) {
		res := f.request(c, "view/"+id+"/events", nil, 200)
		reader := bufio.NewReader(res.Body)
		line, err := reader.ReadString('\n')
		require.NoError(t, err)
		require.Contains(t, line, "data:")
		return res.Body, reader
	}
	left, _ := open(a, first)
	defer left.Close()
	right, reader := open(b, second)
	defer right.Close()
	f.call(f.admin, "admin/revoke", map[string]string{"appId": f.installation.AppID, "id": first}, 200)
	closed := make(chan struct{})
	go func() { _, _ = io.Copy(io.Discard, left); close(closed) }()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("revoked stream was not closed")
	}
	f.call(a, "view/"+first+"/sample", nil, 403)
	require.Equal(t, "revoked", f.call(a, "device/renew", struct{}{}, 403)["error"])
	f.call(b, "device/renew", struct{}{}, 200)
	f.call(b, "view/"+second+"/sample", nil, 200)
	_, err := reader.ReadString('\n')
	require.NoError(t, err)
	line, err := reader.ReadString('\n')
	require.NoError(t, err)
	require.Contains(t, line, "data:")
	f.call(f.admin, "admin/apps", nil, 200)
}

func TestKioskTimeAndApprovalBoundaries(t *testing.T) {
	f := newKioskFixture(t)
	screen := f.browser()
	approval := f.approval(screen, 1)
	f.call(screen, "admin/approve", approval, 401)
	hash, err := bcrypt.GenerateFromPassword([]byte("test-only"), bcrypt.MinCost)
	require.NoError(t, err)
	_, err = repo.NewIAMRepo(t.Context()).CreateUser(t.Context(), repo.UserCreate{UserName: "operator", Password: string(hash), UserID: 1, RoleID: 2, Status: 1})
	require.NoError(t, err)
	login, err := f.gateway.auth.Login(t.Context(), "operator", "test-only")
	require.NoError(t, err)
	operator := f.browser()
	u, err := url.Parse(f.server.URL)
	require.NoError(t, err)
	operator.Jar.SetCookies(u, []*http.Cookie{{Name: "edge_session", Value: login.Token, Path: "/"}})
	f.call(operator, "admin/approve", approval, 403)
	f.call(operator, "admin/apps", nil, 403)
	f.call(operator, "admin/grants/"+f.installation.AppID, nil, 403)
	f.call(operator, "admin/http-policy", map[string]any{"appId": f.installation.AppID, "releaseId": f.installation.ReleaseID,
		"enabled": true, "revision": 0, "cidrs": []string{"10.1.2.0/24"}}, 403)
	db := repo.GetUnsConn(t.Context())
	require.NoError(t, db.Exec(`UPDATE uns_meta SET data=jsonb_set(data,'{roles}','[{"id":"quality","name":"Quality"}]') WHERE kind='app' AND id=?`, f.installation.AppID).Error)
	f.call(f.admin, "admin/approve", approval, 403)
	require.NoError(t, db.Exec(`UPDATE uns_meta SET data=jsonb_set(data,'{roles}','[]') WHERE kind='app' AND id=?`, f.installation.AppID).Error)
	f.call(f.admin, "admin", nil, 200)
	for field, value := range map[string]any{"viewKey": "hidden", "scopeHash": "changed", "releaseId": "earlier"} {
		old := approval[field]
		approval[field] = value
		f.call(f.admin, "admin/approve", approval, 409)
		approval[field] = old
	}
	delete(approval, "hours")
	f.call(f.admin, "admin/approve", approval, 400)
	approval["hours"] = 1
	f.advance(kioskPairTTL)
	f.call(f.admin, "admin/approve", approval, 409)
	f.call(screen, "device/renew", struct{}{}, 401)
	id := f.pair(screen, 1)
	f.advance(time.Hour - time.Second)
	f.call(screen, "device/renew", struct{}{}, 200)
	f.call(screen, "view/"+id+"/sample", nil, 200)
	f.advance(time.Second)
	f.call(screen, "view/"+id+"/sample", nil, 401)
	require.Equal(t, "expired", f.call(screen, "device/renew", struct{}{}, 403)["error"])
	f.call(screen, "device/renew", struct{}{}, 401)
}

func TestKioskReleaseAndAvailability(t *testing.T) {
	f := newKioskFixture(t)
	c := f.browser()
	id := f.pair(c, 0)
	ctx := t.Context()
	app := f.installation
	require.NoError(t, f.runtime.Stop(ctx, app.AppID))
	require.Equal(t, "app_unavailable", f.call(c, "device/renew", struct{}{}, 503)["error"])
	f.call(c, "view/"+id+"/sample", nil, 503)
	require.NoError(t, f.runtime.Start(ctx, app.AppID))
	require.Equal(t, id, f.call(c, "device/renew", struct{}{}, 200)["grantId"])
	f.call(c, "view/"+id+"/sample", nil, 200)
	// A change to the declaration alone must never widen an existing grant,
	// even if a control-plane edit were to leave the release ID unchanged.
	changed := bytes.Replace(app.Manifest, []byte("/sample"), []byte("/history"), 1)
	require.NotEqual(t, app.Manifest, changed)
	db := repo.GetCommonConn(ctx)
	update := func(raw []byte) {
		require.NoError(t, db.Exec("UPDATE native_app_installation SET manifest=?::jsonb WHERE app_id=?", string(raw), app.AppID).Error)
	}
	update(changed)
	f.call(c, "view/"+id+"/history", nil, 403)
	require.Equal(t, "view_removed", f.call(c, "device/renew", struct{}{}, 403)["error"])
	update([]byte("{}"))
	require.Empty(t, f.call(f.admin, "admin/apps", nil, 200)["apps"].([]any)[0].(map[string]any)["views"])
	snapshot := f.call(f.admin, "admin/grants/"+app.AppID, nil, 200)
	require.Equal(t, app.ReleaseID, snapshot["releaseId"])
	require.Equal(t, []any{}, snapshot["views"])
	require.Equal(t, true, snapshot["grants"].([]any)[0].(map[string]any)["scopeChanged"])
	update(app.Manifest)
	second := f.pair(c, 0)
	newer, err := f.runtime.Install(ctx, app.AppID, kioskExampleZip(t))
	require.NoError(t, err)
	require.NotEqual(t, app.ReleaseID, newer.ReleaseID)
	_, _, err = f.runtime.ResolveKiosk(app.AppID, app.ReleaseID)
	require.Error(t, err)
	f.call(c, "view/"+second+"/sample", nil, 403)
	require.Equal(t, "release_changed", f.call(c, "device/renew", struct{}{}, 403)["error"])
}

func TestKioskOriginAndCookieBoundary(t *testing.T) {
	f := newKioskFixture(t)
	visit := func(host, origin string, status int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest("POST", host+kioskPrefix+"device/pair", strings.NewReader("{}"))
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		require.True(t, f.gateway.Handle(w, r))
		require.Equal(t, status, w.Code)
		return w
	}
	visit("http://display.example", "http://display.example", 403)
	visit("https://display.example", "", 403)
	visit("https://display.example", "null", 403)
	visit("https://display.example", "https://display.example:8443", 403)
	cookies := visit("https://display.example", "https://display.example", 200).Result().Cookies()
	require.Len(t, cookies, 2)
	for _, c := range cookies {
		require.True(t, c.Secure && c.HttpOnly && c.SameSite == http.SameSiteStrictMode)
		require.Empty(t, c.Domain)
		require.True(t, nativePlatformCookie(c.Name))
		require.NotEqual(t, "edge_session", c.Name)
		require.Contains(t, []string{kioskPrefix + "device/", kioskPrefix + "view/"}, c.Path)
	}
}

type testKioskPort struct{ testAppPort }

func (p testKioskPort) ResolveKiosk(string, string) (int, bool, error) {
	return int(p.testAppPort), true, nil
}

func TestKioskProxyIsolation(t *testing.T) {
	f := newKioskFixture(t)
	c := f.browser()
	id := f.pair(c, 0)
	requests := make(chan http.Header, 4)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Header.Clone()
		w.Header().Set("Set-Cookie", "upstream=value")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		switch r.URL.Path {
		case "/sample":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"source":"local"}`)
		case "/events":
			w.Header().Set("Content-Type", "text/html")
		case "/display":
			http.Redirect(w, r, "/sample", http.StatusTemporaryRedirect)
		}
	}))
	defer upstream.Close()
	f.gateway.BindNativeApps(testKioskPort{testAppPort(upstream.Listener.Addr().(*net.TCPAddr).Port)})
	prefix := "view/" + id
	req, err := http.NewRequest(http.MethodGet, f.server.URL+kioskPrefix+prefix+"/sample", nil)
	require.NoError(t, err)
	req.AddCookie(&http.Cookie{Name: "unrelated", Value: "test"})
	for _, key := range []string{"User", "Authorization", "X-Api-Key", "X-Tier0-Kiosk-View", "X-Tier0-Visitor", "X-Tier0-Active-Role", "Last-Event-ID"} {
		req.Header.Set(key, "untrusted")
	}
	res, err := c.Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	require.Equal(t, 200, res.StatusCode)
	require.Empty(t, res.Cookies())
	require.Empty(t, res.Header.Get("Access-Control-Allow-Origin"))
	received := <-requests
	require.Equal(t, "line", received.Get("X-Tier0-Kiosk-View"))
	for _, key := range []string{"User", "Cookie", "Authorization", "X-Api-Key", "X-Tier0-Visitor", "X-Tier0-Active-Role", "Last-Event-ID"} {
		require.Empty(t, received.Get(key), key)
	}
	f.call(c, prefix+"/events", nil, 502)
	f.call(c, prefix+"/display", nil, 502)
	require.Len(t, requests, 2, "do not follow upstream redirects")
}

// A mounted MCP login and the root-only kiosk endpoints share one gateway.
func TestKioskAndMCPPagePrefix(t *testing.T) {
	f := newKioskFixture(t)
	g := f.gateway
	g.config.WebDir = t.TempDir()
	g.config.TrustProxyHeaders = true
	g.config.TrustedProxyCIDRs = "10.1.2.3/32"
	require.NoError(t, g.config.PrepareTrustedProxies(true))
	const index = `<head><script src="/runtime-env.js"></script></head>`
	require.NoError(t, os.WriteFile(filepath.Join(g.config.WebDir, "index.html"), []byte(index), 0600))
	entry := g.withEntranceHeaders(func(w http.ResponseWriter, r *http.Request) {
		if !g.Handle(w, r) {
			g.serveStatic(w, r)
		}
	})
	page := func(peer, path string) string {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.RemoteAddr = peer
		r.Header.Set("X-Forwarded-Prefix", "/proxy")
		w := httptest.NewRecorder()
		entry.ServeHTTP(w, r)
		require.Equal(t, http.StatusOK, w.Code)
		return w.Body.String()
	}
	const proxy = "10.1.2.3:54321"
	require.Contains(t, page(proxy, "/mcp-authorize"), `src="/proxy/runtime-env.js"`)
	require.Equal(t, index, page("192.0.2.10:54321", "/mcp-authorize"))
	g.SetMCPPublicURL("https://tier0.example/site/mcp")
	for _, path := range []string{"/mcp-authorize", "/tier0-login?redirectUri=" + url.QueryEscape("/site/mcp-authorize?requestId=abc")} {
		require.Contains(t, page(proxy, path), `src="/site/runtime-env.js"`)
	}
	require.Equal(t, index, page(proxy, "/tier0-login"))
	require.Equal(t, index, page(proxy, "/app"))

	screen := f.browser()
	id := f.pair(screen, 0)
	f.advance(5 * time.Minute)
	require.Equal(t, id, f.call(screen, "device/renew", struct{}{}, 200)["grantId"])
	require.Positive(t, f.call(screen, "view/"+id+"/sample", nil, 200)["at"])
}
