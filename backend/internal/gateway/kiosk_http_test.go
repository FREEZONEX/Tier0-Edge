package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"backend/internal/repo"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestKioskPrivateNetworks(t *testing.T) {
	for _, values := range [][]string{
		{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "fc00::/7"},
		{" 10.29.7.4/32 ", "192.168.0.0/25", "192.168.0.128/25", "FD12:0::4/128"},
	} {
		parsed, ok := kioskNetworks(values)
		require.True(t, ok)
		require.Len(t, parsed, len(values))
	}
	for _, values := range [][]string{
		{}, {""}, {"192.168.1.1"}, {"10.0.0.0/7"}, {"172.16.0.0/11"}, {"192.168.0.0/15"},
		{"0.0.0.0/0"}, {"127.0.0.0/8"}, {"100.64.0.0/10"}, {"169.254.0.0/16"}, {"192.0.2.1/32"},
		{"fc00::/6"}, {"::/0"}, {"fe80::/64"}, {"::ffff:10.0.0.0/104"}, {"fd00::1/64"},
		{"10.0.0.1/24"}, {"10.0.0.0/24", "10.0.0.5/32"}, {"fd00::/16", "fd00:0::/16"},
		{"10.0.0.0/24", "192.168.1.4/33"}, {"10.0.0.0/24", "2001:db8::/32"},
	} {
		_, ok := kioskNetworks(values)
		require.False(t, ok, "%v", values)
	}
	var many []string
	for i := 0; i < 17; i++ {
		many = append(many, fmt.Sprintf("192.168.1.%d/32", i))
	}
	_, ok := kioskNetworks(many[:16])
	require.True(t, ok)
	_, ok = kioskNetworks(many)
	require.False(t, ok)
}

func TestKioskTransportBoundary(t *testing.T) {
	g := &HTTPGateway{}
	g.config.TrustedProxyCIDRs = "10.1.2.3/32,fe80::1/128"
	require.NoError(t, g.config.PrepareTrustedProxies(true))
	const lan = "http://192.168.8.1:8000"
	const peer = "192.168.8.12:45000"
	for _, tc := range []struct{ origin, remote, header, value, wantOrigin, wantPeer string }{
		{lan, peer, "", "", lan, "192.168.8.12"},
		{"http://[fd03::1]", "[fd03::4]:9988", "", "", "http://[fd03::1]", "fd03::4"},
		{lan, "[::ffff:192.168.8.12]:3300", "", "", lan, "192.168.8.12"},
		{"http://localhost:8000", "[::1]:3000", "", "", "http://localhost:8000", ""},
		{"http://127.0.0.1", peer, "", "", "", ""},
		{"http://localhost", peer, "", "", "", ""},
		{"http://display.local", peer, "", "", "", ""},
		{"http://203.0.113.2", peer, "", "", "", ""},
		{lan, "bad", "", "", "", ""},
		{lan, "203.0.113.1:7000", "", "", "", ""},
		{lan, "[fd03::2%en0]:3000", "", "", "", ""},
		{lan, peer, "X-Forwarded-For", "192.168.8.13", "", ""},
		{lan, peer, "X-Forwarded-Proto", "https", "", ""},
		{lan, peer, "X-Real-IP", "192.168.8.13", "", ""},
		{lan, peer, "Forwarded", "for=192.168.8.13", "", ""},
		{lan, peer, "Via", "1.1 proxy", "", ""},
		{lan, "10.1.2.3:6000", "", "", "", ""},
		{"http://edge.example", "10.1.2.3:6000", "X-Forwarded-Proto", "https", "https://edge.example", ""},
		{"http://edge.example", "[fe80::1%eth0]:6000", "X-Forwarded-Proto", "https", "https://edge.example", ""},
		{"http://edge.example", "[fe80::2%eth0]:6000", "X-Forwarded-Proto", "https", "", ""},
		{"https://edge.example", peer, "", "", "https://edge.example", ""},
	} {
		r := httptest.NewRequest("GET", tc.origin+kioskPrefix, nil)
		r.RemoteAddr = tc.remote
		if tc.header != "" {
			r.Header.Set(tc.header, tc.value)
		}
		checked := false
		g.withEntranceHeaders(func(w http.ResponseWriter, r *http.Request) {
			checked = true
			tr, ok := g.kioskTransport(r)
			require.Equal(t, tc.wantOrigin != "", ok, "%+v", tc)
			if ok {
				require.Equal(t, tc.wantOrigin, tr.origin)
				require.Equal(t, tc.wantPeer != "", tr.peer.IsValid())
				if tr.peer.IsValid() {
					require.Equal(t, tc.wantPeer, tr.peer.String())
				}
			}
		}).ServeHTTP(httptest.NewRecorder(), r)
		require.True(t, checked)
	}
}

// All traffic remains on loopback. Model separate socket peers at the
// gateway while keeping the same cookie jar when the screen changes subnet.
func (f *kioskFixture) lanPeer(addr string) *kioskFixture {
	f.t.Helper()
	peer := &kioskFixture{t: f.t}
	peer.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") == "http://"+r.Host {
			r.Header.Set("Origin", "http://192.168.10.1:8000")
		}
		r.Host = "192.168.10.1:8000"
		r.RemoteAddr = addr + ":31500"
		f.gateway.withEntranceHeaders(func(w http.ResponseWriter, r *http.Request) {
			if !f.gateway.Handle(w, r) {
				http.NotFound(w, r)
			}
		}).ServeHTTP(w, r)
	}))
	f.t.Cleanup(peer.server.Close)
	return peer
}

func TestKioskHTTPSIndependentOfLAN(t *testing.T) {
	f := newKioskFixture(t)
	server := httptest.NewTLSServer(f.gateway.withEntranceHeaders(func(w http.ResponseWriter, r *http.Request) {
		if !f.gateway.Handle(w, r) {
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	screen := server.Client()
	var err error
	screen.Jar, err = cookiejar.New(nil)
	require.NoError(t, err)
	secure := &kioskFixture{t: t, server: server, installation: f.installation, admin: &http.Client{
		Jar: f.admin.Jar, Transport: screen.Transport, Timeout: 15 * time.Second,
	}}
	id := secure.pair(screen, 0)
	app := f.installation
	require.False(t, secure.call(secure.admin, "admin/grants/"+app.AppID, nil, 200)["httpLAN"].(bool))
	for revision, enabled := range []bool{true, false} {
		cidrs := []string{}
		if enabled {
			cidrs = append(cidrs, "10.0.0.12/32")
		}
		secure.call(secure.admin, "admin/http-policy", map[string]any{
			"appId": app.AppID, "releaseId": app.ReleaseID, "revision": revision, "enabled": enabled, "cidrs": cidrs,
		}, 200)
		require.Equal(t, id, secure.call(screen, "device/renew", struct{}{}, 200)["grantId"])
		secure.call(screen, "view/"+id+"/sample", nil, 200)
	}
}

func TestKioskHTTPPolicyAndScreen(t *testing.T) {
	f := newKioskFixture(t)
	// The management terminal does not have to be in the display subnet.
	console := f.lanPeer("10.20.10.5")
	inside := f.lanPeer("192.168.10.80")
	outside := f.lanPeer("192.168.11.80")
	screen := f.browser()
	local := f.browser()
	localID := f.pair(local, 0)
	app := f.installation
	path := "admin/grants/" + app.AppID
	entry := "screen/" + app.AppID
	device := map[string]string{"appId": app.AppID}
	initial := console.call(f.admin, path, nil, 200)
	require.Equal(t, true, initial["httpLAN"])
	require.Equal(t, false, initial["httpPolicy"].(map[string]any)["enabled"])
	view := initial["views"].([]any)[0].(map[string]any)
	for _, p := range []string{"", "admin", "admin/apps", entry} {
		inside.call(screen, p, nil, 403)
	}
	inside.call(screen, "device/pair", device, 403)
	inside.call(screen, "device/renew", device, 403)
	body := map[string]any{"appId": app.AppID, "releaseId": app.ReleaseID, "revision": 0, "enabled": true, "cidrs": []string{"10.0.0.0/7"}}
	const policy = "admin/http-policy"
	console.call(screen, policy, body, 401)
	require.Equal(t, "invalid_networks", console.call(f.admin, policy, body, 400)["error"])
	body["cidrs"] = []string{"192.168.10.0/24", " FD0A:0::8/128 "}
	for _, key := range []string{"appId", "releaseId", "revision", "enabled", "cidrs"} {
		v := body[key]
		delete(body, key)
		console.call(f.admin, policy, body, 400)
		body[key] = v
	}
	body["releaseId"] = "old"
	console.call(f.admin, policy, body, 409)
	body["releaseId"] = app.ReleaseID
	console.call(f.admin, policy, body, 200)
	require.Equal(t, "policy_changed", console.call(f.admin, policy, body, 409)["error"])
	updated := console.call(f.admin, path, nil, 200)["httpPolicy"].(map[string]any)
	require.Equal(t, []any{"192.168.10.0/24", "fd0a::8/128"}, updated["cidrs"])
	inside.call(screen, "", nil, 403)
	inside.call(screen, entry, nil, 200)
	inside.call(screen, "screen/"+uuid.NewString(), nil, 403)
	inside.call(screen, "device/pair", struct{}{}, 403)
	outside.call(screen, entry, nil, 403)
	outside.call(screen, "device/pair", device, 403)
	code := inside.call(screen, "device/pair", device, 200)["code"]
	approve := map[string]any{"appId": app.AppID, "releaseId": app.ReleaseID, "viewKey": view["key"], "scopeHash": view["scopeHash"], "hours": 0, "name": "Line", "code": code}
	f.call(f.admin, "admin/approve", approve, 409) // another origin
	body["revision"] = 1
	body["cidrs"] = []string{"192.168.10.80/32"}
	console.call(f.admin, policy, body, 200)
	require.Equal(t, "policy_changed", console.call(f.admin, "admin/approve", approve, 409)["error"])
	approve["code"] = inside.call(screen, "device/pair", device, 200)["code"]
	require.NotEqual(t, code, approve["code"])
	console.call(f.admin, "admin/approve", approve, 200)
	renewed := inside.request(screen, "device/renew", device, 200)
	require.Len(t, renewed.Cookies(), 2)
	for _, cookie := range renewed.Cookies() {
		require.True(t, strings.HasSuffix(cookie.Name, "_lan") && nativePlatformCookie(cookie.Name))
		require.True(t, cookie.HttpOnly && !cookie.Secure && cookie.SameSite == http.SameSiteStrictMode)
	}
	var result map[string]any
	require.NoError(t, json.NewDecoder(renewed.Body).Decode(&result))
	renewed.Body.Close()
	id := result["grantId"].(string)
	base := "view/" + id
	inside.call(screen, base+"/sample", nil, 200)
	outside.call(screen, base+"/sample", nil, 403)
	require.Equal(t, "network_denied", outside.call(screen, "device/renew", device, 403)["error"])
	inside.call(screen, "device/renew", map[string]string{"appId": uuid.NewString()}, 403)
	inside.call(screen, "device/renew", device, 200)
	stream := inside.request(screen, base+"/events", nil, 200)
	defer stream.Body.Close()
	line, err := bufio.NewReader(stream.Body).ReadString('\n')
	require.NoError(t, err)
	require.Contains(t, line, "data:")
	body["revision"], body["enabled"], body["cidrs"] = 2, false, []string{}
	console.call(f.admin, policy, body, 200)
	closed := make(chan struct{})
	go func() { _, _ = io.Copy(io.Discard, stream.Body); close(closed) }()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("HTTP disabled but display stream still running")
	}
	inside.call(screen, base+"/sample", nil, 403)
	inside.call(screen, "device/renew", device, 403)
	f.call(local, "view/"+localID+"/sample", nil, 200)
	body["revision"], body["enabled"], body["cidrs"] = 3, true, []string{"192.168.10.0/24"}
	console.call(f.admin, policy, body, 200)
	require.Equal(t, id, inside.call(screen, "device/renew", device, 200)["grantId"])
	console.call(f.admin, "admin/revoke", map[string]string{"appId": app.AppID, "id": id}, 200)
	require.Equal(t, "revoked", inside.call(screen, "device/renew", device, 403)["error"])
	rows, _, err := f.audit.ListAuditLogs(t.Context(), repo.AuditLogFilter{ResType: "App", ResID: app.AppID})
	require.NoError(t, err)
	var denied bool
	for _, row := range rows {
		var detail struct{ Action, Reason string }
		require.NoError(t, json.Unmarshal([]byte(row.DetailJSON), &detail))
		if detail.Action == "kiosk.renewalFailed" && detail.Reason == "network_denied" {
			denied = true
		}
	}
	require.True(t, denied)
}

const screenCIDR = "192.168.10.80/32"

func (f *kioskFixture) setLAN(app repo.AppInstallation, revision int, cidrs ...string) {
	f.t.Helper()
	f.call(f.admin, "admin/http-policy", map[string]any{
		"appId": app.AppID, "releaseId": app.ReleaseID, "revision": revision,
		"enabled": len(cidrs) > 0, "cidrs": append([]string{}, cidrs...),
	}, 200)
}

func (f *kioskFixture) pairLAN(screen *http.Client, app repo.AppInstallation, hours int) string {
	f.t.Helper()
	peer := f.lanPeer("192.168.10.80")
	body := map[string]string{"appId": app.AppID}
	code := peer.call(screen, "device/pair", body, 200)["code"]
	scope := peer.call(f.admin, "admin/grants/"+app.AppID, nil, 200)["views"].([]any)[0].(map[string]any)
	peer.call(f.admin, "admin/approve", map[string]any{
		"appId": app.AppID, "releaseId": app.ReleaseID, "viewKey": scope["key"],
		"scopeHash": scope["scopeHash"], "hours": hours, "name": "Line", "code": code,
	}, 200)
	return peer.call(screen, "device/renew", body, 200)["grantId"].(string)
}

func TestKioskLANChangeApp(t *testing.T) {
	for _, state := range []string{"active", "narrowed", "disabled", "revoked", "expired", "replaced", "uninstalled"} {
		t.Run(state, func(t *testing.T) {
			f := newKioskFixture(t)
			a, b := f.installation, f.installDisplay()
			f.setLAN(a, 0, screenCIDR)
			f.setLAN(b, 0, screenCIDR)
			peer, screen := f.lanPeer("192.168.10.80"), f.browser()
			id := f.pairLAN(screen, a, 1)
			seen := f.now().UnixMilli()
			f.advance(time.Second)
			switch state {
			case "narrowed":
				f.setLAN(a, 1, "192.168.10.81/32")
			case "disabled":
				f.setLAN(a, 1)
			case "revoked":
				f.call(f.admin, "admin/revoke", map[string]string{"appId": a.AppID, "id": id}, 200)
			case "expired":
				f.advance(time.Hour)
			case "replaced":
				_, err := f.runtime.Install(t.Context(), a.AppID, kioskExampleZip(t))
				require.NoError(t, err)
			case "uninstalled":
				require.NoError(t, f.runtime.Uninstall(t.Context(), a.AppID))
			}
			body := map[string]string{"appId": b.AppID}
			// A denied destination must never take over the browser.
			require.Equal(t, "network_denied", f.lanPeer("192.168.10.81").call(screen, "device/renew", body, 403)["error"])
			peer.call(screen, "screen/"+b.AppID, nil, 200)
			status, reason := 401, "unpaired"
			if state == "active" || state == "narrowed" {
				status, reason = 403, "app_mismatch"
			}
			res := peer.request(screen, "device/renew", body, status)
			defer res.Body.Close()
			var result map[string]string
			require.NoError(t, json.NewDecoder(res.Body).Decode(&result))
			require.Equal(t, map[string]string{"error": reason}, result)
			if status == 403 {
				require.Empty(t, res.Cookies())
			} else {
				require.Len(t, res.Cookies(), 2)
				for _, path := range []string{"device/renew", "view/" + id + "/sample"} {
					u, err := url.Parse(peer.server.URL + kioskPrefix + path)
					require.NoError(t, err)
					require.Empty(t, screen.Jar.Cookies(u))
				}
			}
			old, err := f.gateway.kiosk.grants.Get(t.Context(), id)
			require.NoError(t, err)
			require.Equal(t, seen, old.LastSeenAt)
			if state == "active" {
				peer.call(screen, "view/"+id+"/sample", nil, 200)
				require.Equal(t, id, peer.call(screen, "device/renew", map[string]string{"appId": a.AppID}, 200)["grantId"])
			}
			newID := f.pairLAN(screen, b, 0)
			require.NotEqual(t, id, newID)
			peer.call(screen, "view/"+id+"/sample", nil, 401)
			peer.call(screen, "view/"+newID+"/sample", nil, 200)
		})
	}
}

func TestKioskLANGrantBeforePolicy(t *testing.T) {
	f := newKioskFixture(t)
	app := f.installation
	f.setLAN(app, 0, screenCIDR)
	peer, screen := f.lanPeer("192.168.10.80"), f.browser()
	check := func(id, reason string) {
		t.Helper()
		require.Equal(t, reason, peer.call(screen, "view/"+id+"/sample", nil, 403)["error"])
		body := map[string]string{"appId": app.AppID}
		require.Equal(t, reason, peer.call(screen, "device/renew", body, 403)["error"])
	}
	id := f.pairLAN(screen, app, 0)
	f.setLAN(app, 1)
	check(id, "network_denied")
	f.call(f.admin, "admin/revoke", map[string]string{"appId": app.AppID, "id": id}, 200)
	check(id, "revoked")
	f.setLAN(app, 2, screenCIDR)
	id = f.pairLAN(screen, app, 0)
	newer, err := f.runtime.Install(t.Context(), app.AppID, kioskExampleZip(t))
	require.NoError(t, err)
	f.setLAN(newer, 0, screenCIDR)
	check(id, "release_changed")
	id = f.pairLAN(screen, newer, 0)
	require.NoError(t, f.runtime.Uninstall(t.Context(), app.AppID))
	check(id, "release_changed")
}

func TestKioskLANLookupChanges(t *testing.T) {
	f := newKioskFixture(t)
	a, b := f.installation, f.installDisplay()
	f.setLAN(a, 0, screenCIDR)
	f.setLAN(b, 0, screenCIDR)
	peer, screen := f.lanPeer("192.168.10.80"), f.browser()
	id := f.pairLAN(screen, a, 0)

	// Only affect the old installation, after the destination has passed its
	// own policy check. An outage must not cause the browser to lose A.
	db := repo.GetCommonConn(t.Context())
	const callback = "test:kiosk-old-release"
	queries := db.Callback().Query()
	require.NoError(t, queries.After("gorm:query").Register(callback, func(tx *gorm.DB) {
		if row, ok := tx.Statement.Dest.(*repo.AppInstallation); ok && row.AppID == a.AppID {
			tx.AddError(context.DeadlineExceeded)
		}
	}))
	res := peer.request(screen, "device/renew", map[string]string{"appId": b.AppID}, 503)
	defer res.Body.Close()
	require.Empty(t, res.Cookies())
	require.NoError(t, queries.Remove(callback))
	peer.call(screen, "view/"+id+"/sample", nil, 200)

	// Replace the release between the scope lookup and the policy JOIN.
	// Only the first read sees the previous release.
	require.NoError(t, queries.After("gorm:query").Register(callback, func(tx *gorm.DB) {
		if row, ok := tx.Statement.Dest.(*repo.AppInstallation); ok && row.ReleaseID == a.ReleaseID {
			tx.AddError(db.Exec("UPDATE native_app_installation SET release_id=? WHERE app_id=?", uuid.NewString(), a.AppID).Error)
		}
	}))
	require.Equal(t, "release_changed", peer.call(screen, "view/"+id+"/sample", nil, 403)["error"])
	require.NoError(t, queries.Remove(callback))
}

func TestKioskLeaseSecondBoundary(t *testing.T) {
	f := newKioskFixture(t)
	f.clock.Store(f.now().Truncate(time.Second).Add(250 * time.Millisecond).UnixMilli())
	screen := f.browser()
	id := f.pair(screen, 1)
	f.advance(time.Hour - 900*time.Millisecond)
	f.call(screen, "device/renew", struct{}{}, 200)
	f.call(screen, "view/"+id+"/sample", nil, 200)
	f.advance(750 * time.Millisecond)
	require.Equal(t, "expired", f.call(screen, "device/renew", struct{}{}, 403)["error"])
	f.call(screen, "device/renew", struct{}{}, 401)
}

// Run the edit synchronously after validation but before the real database
// transaction. The test does not depend on goroutine scheduling or sleeps.
type kioskEditRuntime struct {
	kioskRuntime
	edit func()
}

func (r kioskEditRuntime) ResolveKiosk(appID, release string) (int, bool, error) {
	port, root, err := r.kioskRuntime.ResolveKiosk(appID, release)
	r.edit()
	return port, root, err
}

func TestKioskLANRenewalConflict(t *testing.T) {
	for _, tc := range []struct {
		edit, reason     string
		status, attempts int
	}{
		{"expand", "", 200, 2},
		{"twice", "policy_changed", 503, 2},
		{"narrow", "network_denied", 403, 1},
		{"replace", "release_changed", 403, 1},
		{"revoke", "revoked", 403, 1},
		{"expire", "expired", 403, 1},
	} {
		t.Run(tc.edit, func(t *testing.T) {
			f := newKioskFixture(t)
			app := f.installation
			f.setLAN(app, 0, screenCIDR)
			peer, screen := f.lanPeer("192.168.10.80"), f.browser()
			id := f.pairLAN(screen, app, 1)
			seen := f.now().UnixMilli()
			f.advance(time.Second)
			const origin = "http://192.168.10.1:8000"
			k := f.gateway.kiosk
			network, reason := k.networkFor(t.Context(), app.AppID, "", netip.MustParseAddr("192.168.10.80"))
			require.Empty(t, reason)
			r := httptest.NewRequestWithContext(t.Context(), "POST", origin+kioskPrefix+"device/renew", nil)
			u, err := url.Parse(peer.server.URL + kioskPrefix + "device/renew")
			require.NoError(t, err)
			for _, cookie := range screen.Jar.Cookies(u) {
				r.AddCookie(cookie)
			}
			attempts := 0
			runtime := kioskEditRuntime{f.runtime, func() {
				attempts++
				require.LessOrEqual(t, attempts, tc.attempts)
				switch tc.edit {
				case "expand", "twice":
					if attempts == 1 || tc.edit == "twice" {
						f.setLAN(app, attempts, screenCIDR, fmt.Sprintf("10.0.0.%d/32", attempts))
					}
				case "replace":
					_, err := f.runtime.Install(t.Context(), app.AppID, kioskExampleZip(t))
					require.NoError(t, err)
				default:
					f.setLAN(app, 1, "192.168.10.81/32")
					if tc.edit == "revoke" {
						f.call(f.admin, "admin/revoke", map[string]string{"appId": app.AppID, "id": id}, 200)
					} else if tc.edit == "expire" {
						f.advance(time.Hour)
					}
				}
			}}
			w := httptest.NewRecorder()
			f.gateway.renewKiosk(w, r, runtime, origin, network)
			require.Equal(t, tc.status, w.Code, w.Body.String())
			require.Equal(t, tc.attempts, attempts)
			var result map[string]any
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
			if tc.status == 200 {
				require.Equal(t, id, result["grantId"])
				seen = f.now().UnixMilli()
			} else {
				require.Equal(t, tc.reason, result["error"])
				if tc.status == 503 || tc.reason == "network_denied" {
					require.Empty(t, w.Result().Cookies())
				} else {
					require.Len(t, w.Result().Cookies(), 2)
					for _, cookie := range w.Result().Cookies() {
						require.Negative(t, cookie.MaxAge)
					}
				}
			}
			row, err := k.grants.Get(t.Context(), id)
			require.NoError(t, err)
			require.Equal(t, seen, row.LastSeenAt)
			rows, _, err := f.audit.ListAuditLogs(t.Context(), repo.AuditLogFilter{ResType: "App", ResID: app.AppID})
			require.NoError(t, err)
			var reasons []string
			for _, log := range rows {
				var detail struct{ Action, Reason string }
				require.NoError(t, json.Unmarshal([]byte(log.DetailJSON), &detail))
				if detail.Action == "kiosk.renewalFailed" {
					reasons = append(reasons, detail.Reason)
				}
			}
			if tc.status == 403 {
				require.Equal(t, []string{tc.reason}, reasons)
			} else {
				require.Empty(t, reasons)
			}
		})
	}
}
