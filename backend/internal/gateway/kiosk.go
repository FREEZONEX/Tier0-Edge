package gateway

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"sync"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/appinstall"
	domainlicense "backend/internal/domain/license"
	"backend/internal/domain/unsv2"
	"backend/internal/permission"
	"backend/internal/product"
	"backend/internal/repo"
	"backend/internal/runtimeenv"
	"backend/internal/unsref"

	strict "github.com/go-json-experiment/json"
	"github.com/google/uuid"
)

const kioskPrefix = "/__tier0/kiosk/"

//go:embed kiosk/admin.html
var kioskAdminHTML []byte

//go:embed kiosk/screen.html
var kioskScreenHTML []byte

type kioskRuntime interface {
	ResolveKiosk(appID, release string) (port int, root bool, err error)
}

type nativeKiosk struct {
	grants  *repo.KioskRepo
	apps    *repo.AppInstallationRepo
	now     func() time.Time
	mu      sync.Mutex
	pending map[string]kioskPair
	watches map[string]map[context.Context]context.CancelFunc
}

func newNativeKiosk(ctx context.Context) *nativeKiosk {
	return &nativeKiosk{grants: repo.NewKioskRepo(ctx), apps: repo.NewAppInstallationRepo(ctx),
		now: time.Now, pending: make(map[string]kioskPair), watches: make(map[string]map[context.Context]context.CancelFunc)}
}

func kioskJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
func kioskError(w http.ResponseWriter, status int, reason string) {
	kioskJSON(w, status, map[string]string{"error": reason})
}
func kioskPage(w http.ResponseWriter, html []byte) {
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; frame-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(html)
}

func (g *HTTPGateway) serveKiosk(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
	runtime, ok := g.nativeApps.(kioskRuntime)
	if !ok || g.kiosk == nil || !product.ProfileFor(runtimeenv.Edition()).AllowsCapability("app") {
		http.NotFound(w, r)
		return
	}
	if len(g.nativeEntryKey) < 24 {
		kioskError(w, 503, "unavailable")
		return
	}
	transport, ok := g.kioskTransport(r)
	if !ok {
		kioskError(w, 403, "https_required")
		return
	}
	// Exact paths only, including an empty query delimiter. The client cannot
	// supply a target, authority, credentials or an alternate method to the App.
	if r.URL.RawPath != "" || r.URL.RawQuery != "" || r.URL.ForceQuery || r.Header.Get("Upgrade") != "" ||
		r.Method == http.MethodGet && (r.ContentLength != 0 || len(r.TransferEncoding) != 0) {
		kioskError(w, 400, "invalid_request")
		return
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		kioskError(w, 403, "origin")
		return
	}
	if r.Method == http.MethodPost || r.Header.Get("Origin") != "" {
		got, err := canonicalNativeOrigin(r.Header.Get("Origin"))
		if err != nil || got != transport.origin {
			kioskError(w, 403, "origin")
			return
		}
	}
	path := strings.TrimPrefix(r.URL.Path, kioskPrefix)
	lan := transport.peer.IsValid()
	if lan && (path == "" || path == "admin" || path == "admin/apps") {
		kioskError(w, 403, "https_required")
		return
	}
	switch {
	case path == "" && r.Method == http.MethodGet:
		kioskPage(w, kioskScreenHTML)
	case lan && r.Method == http.MethodGet && strings.HasPrefix(path, "screen/"):
		if _, reason := g.kiosk.networkFor(r.Context(), strings.TrimPrefix(path, "screen/"), "", transport.peer); reason != "" {
			kioskNetworkError(w, reason)
			return
		}
		kioskPage(w, kioskScreenHTML)
	case path == "admin" || strings.HasPrefix(path, "admin/"):
		g.kioskAdmin(w, r, path, lan)
	case r.Method == http.MethodPost && (path == "device/pair" || path == "device/renew"):
		var input struct {
			AppID string `json:"appId"`
		}
		if lan {
			if !kioskDecode(w, r, &input) {
				return
			}
		} else if !kioskDecode(w, r, &struct{}{}) {
			return
		}
		network, reason := g.kiosk.networkFor(r.Context(), input.AppID, "", transport.peer)
		if reason != "" {
			if path == "device/renew" && reason == "network_denied" {
				g.kiosk.denyNetworkRenewal(w, r, transport.origin, input.AppID)
				return
			}
			kioskNetworkError(w, reason)
			return
		}
		if path == "device/pair" {
			g.kiosk.pair(w, r, transport.origin, network)
			return
		}
		g.renewKiosk(w, r, runtime, transport.origin, network)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "view/"):
		g.kioskView(w, r, runtime, transport, strings.TrimPrefix(path, "view/"))
	default:
		kioskError(w, 404, "not_found")
	}
}

func kioskDecode(w http.ResponseWriter, r *http.Request, dst any) bool {
	mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	if mt != "application/json" || err != nil || !strings.HasPrefix(strings.TrimSpace(string(raw)), "{") || strict.Unmarshal(raw, dst, strict.RejectUnknownMembers(true)) != nil {
		kioskError(w, 400, "invalid_request")
		return false
	}
	return true
}

func (g *HTTPGateway) kioskAdmin(w http.ResponseWriter, r *http.Request, path string, lan bool) {
	subject, err := g.auth.AuthenticateRequest(r)
	if err != nil || subject.AuthType != "session" || subject.MCPRestricted {
		kioskError(w, 401, "login_required")
		return
	}
	ctx := r.Context()
	k := g.kiosk
	admin, err := g.permission.IsAdmin(ctx, subject)
	if err != nil {
		kioskError(w, 503, "unavailable")
		return
	}
	if !admin || !permission.AllowsResource(subject, "uns.app.manage") {
		kioskError(w, 403, "admin_required")
		return
	}
	switch {
	case r.Method == http.MethodGet && path == "admin":
		kioskPage(w, kioskAdminHTML)
	case r.Method == http.MethodGet && path == "admin/apps":
		rows, err := k.apps.List(ctx)
		if err != nil {
			kioskError(w, 503, "unavailable")
			return
		}
		apps := []map[string]any{}
		for _, row := range rows {
			if row.ReleaseID == "" {
				continue
			}
			views := kioskScopes(row)
			apps = append(apps, map[string]any{"appId": row.AppID, "releaseId": row.ReleaseID, "name": row.Name, "version": row.Version, "views": views})
		}
		kioskJSON(w, 200, map[string]any{"apps": apps})
	case r.Method == http.MethodGet && strings.HasPrefix(path, "admin/grants/"):
		id := strings.TrimPrefix(path, "admin/grants/")
		if !unsref.CanonicalUUID(id) {
			kioskError(w, 400, "invalid_request")
			return
		}
		grants, err := k.grants.List(ctx, id)
		if err != nil {
			kioskError(w, 503, "unavailable")
			return
		}
		row, err := k.apps.Get(ctx, id)
		if err != nil && !errors.Is(err, repo.ErrNotFound) {
			kioskError(w, 503, "unavailable")
			return
		}
		// Historical grants remain revocable after uninstall. Only advertise
		// scopes and version information from a committed, installed release.
		releaseID, version, scopes := "", "", []kioskScope{}
		if err == nil && row.ReleaseID != "" && row.Stage != "uninstalled" {
			releaseID, version, scopes = row.ReleaseID, row.Version, kioskScopes(row)
		}
		policy, err := k.grants.HTTPPolicy(ctx, id, releaseID)
		if err != nil {
			kioskError(w, 503, "unavailable")
			return
		}
		type listedGrant struct {
			repo.KioskGrant
			ScopeChanged bool `json:"scopeChanged"`
		}
		items := make([]listedGrant, 0, len(grants))
		for _, grant := range grants {
			items = append(items, listedGrant{grant, !grantMatchesScope(grant, scopes)})
		}
		kioskJSON(w, 200, map[string]any{
			"appId": id, "releaseId": releaseID, "version": version, "views": scopes,
			"grants": items, "serverTime": k.now().UnixMilli(),
			"httpPolicy": policy, "httpLAN": lan,
		})
	case r.Method == http.MethodPost && path == "admin/http-policy":
		k.setHTTPPolicy(w, r, subject.UserID)
	case r.Method == http.MethodPost && path == "admin/approve":
		g.approveKiosk(w, r, subject)
	case r.Method == http.MethodPost && path == "admin/revoke":
		var input struct {
			AppID string `json:"appId"`
			ID    string `json:"id"`
		}
		if !kioskDecode(w, r, &input) {
			return
		}
		if !unsref.CanonicalUUID(input.AppID) || !unsref.CanonicalUUID(input.ID) {
			kioskError(w, 400, "invalid_request")
			return
		}
		if err := k.grants.Revoke(ctx, input.AppID, input.ID, subject.UserID, k.now().UnixMilli()); err != nil {
			if errors.Is(err, repo.ErrNotFound) {
				kioskError(w, 404, "not_found")
			} else {
				kioskError(w, 503, "unavailable")
			}
			return
		}
		k.disconnect(input.ID)
		kioskJSON(w, 200, map[string]bool{"ok": true})
	default:
		kioskError(w, 404, "not_found")
	}
}

func kioskDigest(raw []byte) string {
	hash := sha256.Sum256(raw)
	return hex.EncodeToString(hash[:])
}

type kioskScope struct {
	appinstall.KioskView
	ScopeHash string `json:"scopeHash"`
}

func kioskScopes(row repo.AppInstallation) []kioskScope {
	views, _ := appinstall.InstalledKioskViews(row.Manifest)
	scopes := make([]kioskScope, 0, len(views))
	for _, view := range views {
		raw, _ := json.Marshal(view)
		scopes = append(scopes, kioskScope{view, kioskDigest(raw)})
	}
	return scopes
}

func grantMatchesScope(grant repo.KioskGrant, scopes []kioskScope) bool {
	for _, s := range scopes {
		if grant.ViewKey == s.Key && grant.ScopeHash == s.ScopeHash {
			return true
		}
	}
	return false
}

func (k *nativeKiosk) scope(ctx context.Context, grant repo.KioskGrant) (appinstall.KioskView, string) {
	var empty appinstall.KioskView
	if !domainlicense.Default().CapabilityAllowed("app") {
		return empty, "unavailable"
	}
	row, err := k.apps.Get(ctx, grant.AppID)
	if err != nil && !errors.Is(err, repo.ErrNotFound) {
		return empty, "unavailable"
	}
	if row.ReleaseID == "" || row.ReleaseID != grant.ReleaseID || row.Stage == "uninstalled" {
		return empty, "release_changed"
	}
	for _, scope := range kioskScopes(row) {
		if scope.Key == grant.ViewKey && scope.ScopeHash == grant.ScopeHash {
			return scope.KioskView, ""
		}
	}
	return empty, "view_removed"
}

func (g *HTTPGateway) approveKiosk(w http.ResponseWriter, r *http.Request, actor contextx.Subject) {
	k := g.kiosk
	var input struct {
		AppID     string `json:"appId"`
		ReleaseID string `json:"releaseId"`
		ViewKey   string `json:"viewKey"`
		ScopeHash string `json:"scopeHash"`
		Code      string `json:"code"`
		Name      string `json:"name"`
		Hours     *int   `json:"hours"`
	}
	if !kioskDecode(w, r, &input) {
		return
	}
	input.Name = strings.TrimSpace(input.Name)
	if !unsref.CanonicalUUID(input.AppID) || input.ReleaseID == "" || input.ViewKey == "" ||
		input.Name == "" || len([]rune(input.Name)) > 64 || strings.ContainsAny(input.Name, "\n\r\x00") ||
		input.Hours == nil || *input.Hours < 0 || *input.Hours > 8760 {
		kioskError(w, 400, "invalid_request")
		return
	}
	// Approval requires the same live membership and business role as opening
	// the App. A display itself never inherits the approver's identity.
	allowed, _, err := g.permission.Allow(r.Context(), actor, "gateway", http.MethodGet, "/apps/"+input.AppID+"/")
	if err != nil {
		kioskError(w, 503, "unavailable")
		return
	}
	if !allowed {
		kioskError(w, 403, "app_access_required")
		return
	}
	if _, err := unsv2.ResolveNativeAppRoles(r.Context(), input.AppID, actor.UserID); err != nil {
		if errors.Is(err, unsv2.ErrNativeAppAccess) || errors.Is(err, repo.ErrNotFound) {
			kioskError(w, 403, "app_access_required")
		} else {
			kioskError(w, 503, "unavailable")
		}
		return
	}
	grant := repo.KioskGrant{AppID: input.AppID, ReleaseID: input.ReleaseID, ViewKey: input.ViewKey, Name: input.Name, CreatedBy: actor.UserID}
	grant.ScopeHash = input.ScopeHash
	_, reason := k.scope(r.Context(), grant)
	if reason != "" {
		if reason == "unavailable" {
			kioskError(w, 503, reason)
		} else {
			kioskError(w, 409, reason)
		}
		return
	}
	code := strings.ToUpper(strings.TrimSpace(input.Code))
	k.mu.Lock()
	pair, ok := k.pending[code]
	k.mu.Unlock()
	now := k.now()
	origin, err := canonicalNativeOrigin(r.Header.Get("Origin"))
	if err != nil || !ok || origin != pair.origin || !now.Before(pair.expires) {
		kioskError(w, 409, "code_expired")
		return
	}
	if pair.network.peer.IsValid() {
		if pair.network.appID != grant.AppID || pair.network.releaseID != grant.ReleaseID {
			kioskError(w, 409, "code_expired")
			return
		}
		current, reason := k.networkFor(r.Context(), grant.AppID, grant.ReleaseID, pair.network.peer)
		if reason != "" {
			kioskNetworkError(w, reason)
			return
		}
		if current != pair.network {
			kioskError(w, 409, "policy_changed")
			return
		}
	}
	grant.ID = uuid.NewString()
	grant.Origin, grant.DeviceHash = pair.origin, pair.hash
	grant.CreatedAt = now.UnixMilli()
	if *input.Hours != 0 {
		grant.ExpiresAt = now.Add(time.Duration(*input.Hours) * time.Hour).UnixMilli()
	}
	// The unique device hash settles concurrent confirmations atomically.
	if pair.network.peer.IsValid() {
		err = k.grants.CreateWithHTTPPolicy(r.Context(), grant, pair.network.revision)
	} else {
		err = k.grants.Create(r.Context(), grant)
	}
	if err != nil {
		if errors.Is(err, repo.ErrConflict) && pair.network.peer.IsValid() {
			kioskError(w, 409, "policy_changed")
			return
		}
		if errors.Is(err, repo.ErrDuplicate) || errors.Is(err, repo.ErrConflict) {
			kioskError(w, 409, "conflict")
		} else {
			kioskError(w, 503, "unavailable")
		}
		return
	}
	k.mu.Lock()
	delete(k.pending, code)
	k.mu.Unlock()
	kioskJSON(w, 200, map[string]bool{"ok": true})
}
