package gateway

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/base64"
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"backend/internal/domain/appinstall"
	"backend/internal/repo"

	"github.com/zeromicro/go-zero/core/logx"
)

const (
	kioskDeviceCookie = nativeBridgeCookiePrefix + "kiosk_device"
	kioskLeaseCookie  = nativeBridgeCookiePrefix + "kiosk_view"
	kioskLeaseTTL     = 5 * time.Minute
	kioskDeviceTTL    = 180 * 24 * time.Hour
	kioskPairTTL      = 5 * time.Minute
)

// Until an administrator confirms the code there is no persistent grant.
// Losing this small, bounded table on restart only invalidates unpaired codes.
type kioskPair struct {
	origin, hash string
	expires      time.Time
	network      kioskNetwork
}

// Cookies are not scoped to ports. Avoid shadowing a Secure cookie if the
// same browser also visits the gateway over HTTPS on the same IP address.
func kioskCookieName(origin, name string) string {
	if u, err := url.Parse(origin); err == nil && u.Scheme == "http" && !nativeLoopbackHost(u.Hostname()) {
		return name + "_lan"
	}
	return name
}

func setKioskCookie(w http.ResponseWriter, origin, name, value string, maxAge int) {
	path := kioskPrefix + "device/"
	if name == kioskLeaseCookie {
		path = kioskPrefix + "view/"
	}
	http.SetCookie(w, &http.Cookie{Name: kioskCookieName(origin, name), Value: value, Path: path, MaxAge: maxAge, HttpOnly: true, Secure: strings.HasPrefix(origin, "https://"), SameSite: http.SameSiteStrictMode})
}

func kioskDeviceHash(origin, raw string) string {
	return kioskDigest([]byte(origin + "\x00" + raw))
}

func (k *nativeKiosk) pair(w http.ResponseWriter, r *http.Request, origin string, network kioskNetwork) {
	now := k.now()
	var current string
	if c, err := r.Cookie(kioskCookieName(origin, kioskDeviceCookie)); err == nil {
		current = kioskDeviceHash(origin, c.Value)
	}
	k.mu.Lock()
	for code, pair := range k.pending {
		if !now.Before(pair.expires) {
			delete(k.pending, code)
			continue
		}
		if pair.hash == current && pair.network == network {
			k.mu.Unlock()
			kioskJSON(w, 200, map[string]any{"code": code, "expiresAt": pair.expires.UnixMilli()})
			return
		}
	}
	if len(k.pending) >= 256 {
		k.mu.Unlock()
		kioskError(w, 429, "busy")
		return
	}
	// The display code only identifies a pending browser. It is never accepted
	// as a credential by the renewal or view endpoints.
	var secret [32]byte
	var random [8]byte
	rand.Read(secret[:])
	rand.Read(random[:])
	raw := base64.RawURLEncoding.EncodeToString(secret[:])
	code := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(random[:])[:10]
	if _, exists := k.pending[code]; exists {
		k.mu.Unlock()
		kioskError(w, 503, "unavailable")
		return
	}
	expires := now.Add(kioskPairTTL)
	k.pending[code] = kioskPair{origin: origin, hash: kioskDeviceHash(origin, raw), expires: expires, network: network}
	k.mu.Unlock()
	setKioskCookie(w, origin, kioskDeviceCookie, raw, 86400)
	setKioskCookie(w, origin, kioskLeaseCookie, "", -1)
	kioskJSON(w, 200, map[string]any{"code": code, "expiresAt": expires.UnixMilli()})
}

func (k *nativeKiosk) pendingCode(hash string, network kioskNetwork) (string, time.Time) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for code, pair := range k.pending {
		if pair.hash == hash && pair.network == network && k.now().Before(pair.expires) {
			return code, pair.expires
		}
	}
	return "", time.Time{}
}

func (k *nativeKiosk) check(ctx context.Context, grant repo.KioskGrant, origin string) (appinstall.KioskView, string) {
	var empty appinstall.KioskView
	now := k.now().UnixMilli()
	switch {
	case grant.Origin != origin || grant.RevokedAt != 0:
		return empty, "revoked"
	case grant.CreatedAt > now || grant.ExpiresAt != 0 && now >= grant.ExpiresAt:
		return empty, "expired"
	}
	return k.scope(ctx, grant)
}

type kioskAccess struct {
	grant   repo.KioskGrant
	view    appinstall.KioskView
	network kioskNetwork
}

func (k *nativeKiosk) checkedGrant(ctx context.Context, id, appID, origin string) (kioskAccess, string) {
	var a kioskAccess
	grant, err := k.grants.Get(ctx, id)
	if errors.Is(err, repo.ErrNotFound) {
		return a, "revoked"
	}
	if err != nil {
		return a, "unavailable"
	}
	if grant.AppID != appID {
		return a, "revoked"
	}
	view, reason := k.check(ctx, grant, origin)
	return kioskAccess{grant: grant, view: view}, reason
}

// Reads and conflicted renewals must revalidate the grant before interpreting
// a missing policy. A replaced release no longer has a current policy.
func (k *nativeKiosk) recheck(ctx context.Context, id, appID, origin string, peer netip.Addr) (kioskAccess, string) {
	a, reason := k.checkedGrant(ctx, id, appID, origin)
	if reason != "" {
		return a, reason
	}
	a.network, reason = k.networkFor(ctx, appID, a.grant.ReleaseID, peer)
	if reason == "network_denied" {
		// A replacement or revocation may have committed between the two
		// lookups. Refine the denial only, never turn it into an approval.
		if _, latest := k.checkedGrant(ctx, id, appID, origin); latest != "" {
			return a, latest
		}
	}
	return a, reason
}

func clearKioskCookies(w http.ResponseWriter, origin string) {
	setKioskCookie(w, origin, kioskDeviceCookie, "", -1)
	setKioskCookie(w, origin, kioskLeaseCookie, "", -1)
}

func (k *nativeKiosk) renewalDenied(w http.ResponseWriter, r *http.Request, grant repo.KioskGrant, reason string) {
	status := http.StatusForbidden
	audit := reason
	if reason == "unavailable" || reason == "app_unavailable" {
		status = http.StatusServiceUnavailable
		audit = "unavailable"
	} else if reason != "network_denied" {
		clearKioskCookies(w, grant.Origin)
	}
	// Reloading a screen can cancel an in-flight lookup. A canceled lookup
	// alone is not evidence of a service outage. Keep confirmed denials
	// auditable even when the client disconnects before the write completes.
	if reason == "unavailable" && errors.Is(r.Context().Err(), context.Canceled) {
		kioskError(w, status, reason)
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Second)
	defer cancel()
	if err := k.grants.RenewalFailed(ctx, grant.ID, audit, k.now().UnixMilli()); err != nil {
		logx.WithContext(r.Context()).Errorf("Kiosk renewal audit unavailable: grant=%s reason=%s", grant.ID, audit)
	}
	kioskError(w, status, reason)
}

// Only attribute a blocked network to a device when both the origin and
// requested App match. A temporary network restriction is not a revocation.
func (k *nativeKiosk) denyNetworkRenewal(w http.ResponseWriter, r *http.Request, origin, appID string) {
	if c, err := r.Cookie(kioskCookieName(origin, kioskDeviceCookie)); err == nil && len(c.Value) == 43 {
		grant, err := k.grants.ByDevice(r.Context(), kioskDeviceHash(origin, c.Value))
		if err != nil && !errors.Is(err, repo.ErrNotFound) {
			kioskError(w, 503, "unavailable")
			return
		}
		if err == nil && grant.AppID == appID && grant.Origin == origin {
			_, reason := k.check(r.Context(), grant, origin)
			if reason == "" {
				reason = "network_denied"
			}
			k.renewalDenied(w, r, grant, reason)
			return
		}
	}
	kioskError(w, 403, "network_denied")
}

// The destination already passed its own LAN policy. Never renew another
// App's grant or attribute this request to it. An enabled binding survives
// subnet changes until the operator explicitly starts a new pairing.
func (k *nativeKiosk) changeApp(w http.ResponseWriter, r *http.Request, grant repo.KioskGrant, origin, reason string) {
	switch reason {
	case "":
		policy, err := k.grants.HTTPPolicy(r.Context(), grant.AppID, grant.ReleaseID)
		if err != nil {
			kioskError(w, 503, "unavailable")
			return
		}
		if policy.Enabled {
			kioskError(w, 403, "app_mismatch")
			return
		}
	case "revoked", "expired", "release_changed", "view_removed":
		// The previous grant is no longer usable.
	default:
		kioskError(w, 503, "unavailable")
		return
	}
	clearKioskCookies(w, origin)
	kioskError(w, 401, "unpaired")
}

func (g *HTTPGateway) renewKiosk(w http.ResponseWriter, r *http.Request, runtime kioskRuntime, origin string, network kioskNetwork) {
	k := g.kiosk
	device, err := r.Cookie(kioskCookieName(origin, kioskDeviceCookie))
	if err != nil || len(device.Value) != 43 {
		kioskError(w, 401, "unpaired")
		return
	}
	hash := kioskDeviceHash(origin, device.Value)
	if code, expires := k.pendingCode(hash, network); code != "" {
		kioskJSON(w, 202, map[string]any{"pending": true, "code": code, "expiresAt": expires.UnixMilli()})
		return
	}
	grant, err := k.grants.ByDevice(r.Context(), hash)
	if errors.Is(err, repo.ErrNotFound) {
		kioskError(w, 401, "unpaired")
		return
	}
	if err != nil {
		kioskError(w, 503, "unavailable")
		return
	}
	view, reason := k.check(r.Context(), grant, origin)
	if network.peer.IsValid() && network.appID != grant.AppID {
		k.changeApp(w, r, grant, origin, reason)
		return
	}
	if reason != "" {
		k.renewalDenied(w, r, grant, reason)
		return
	}
	g.issueKioskLease(w, r, runtime, device.Value, kioskAccess{grant, view, network})
}

func (g *HTTPGateway) issueKioskLease(w http.ResponseWriter, r *http.Request, runtime kioskRuntime, device string, access kioskAccess) {
	k := g.kiosk
	for attempt := 0; ; attempt++ {
		grant, network, view := access.grant, access.network, access.view
		origin := grant.Origin
		if _, _, err := runtime.ResolveKiosk(grant.AppID, grant.ReleaseID); err != nil {
			k.renewalDenied(w, r, grant, "app_unavailable")
			return
		}
		now := k.now()
		expires := now.Add(kioskLeaseTTL)
		if grant.ExpiresAt != 0 && grant.ExpiresAt < expires.UnixMilli() {
			expires = time.UnixMilli(grant.ExpiresAt)
		}
		// The lease payload has second precision. Never round up past the grant
		// deadline or issue a cookie the first read would immediately reject.
		if expires.Unix() <= now.Unix() {
			k.renewalDenied(w, r, grant, "expired")
			return
		}
		// A distinct purpose and audience keep this lease separate from ordinary
		// platform and App logins. The sealed payload carries no user credential.
		lease, err := g.sealNativeEntry(nativeEntryGrant{Token: grant.ID, AppID: grant.AppID, Audience: origin, Expires: expires.Unix()}, "kiosk/view/"+origin)
		if err != nil {
			k.renewalDenied(w, r, grant, "unavailable")
			return
		}
		if network.peer.IsValid() {
			err = k.grants.TouchWithHTTPPolicy(r.Context(), grant, network.revision, now.UnixMilli())
		} else {
			err = k.grants.Touch(r.Context(), grant.ID, now.UnixMilli())
		}
		if errors.Is(err, repo.ErrConflict) || errors.Is(err, repo.ErrNotFound) {
			current, reason := k.recheck(r.Context(), grant.ID, grant.AppID, origin, network.peer)
			if reason != "" {
				k.renewalDenied(w, r, grant, reason)
				return
			}
			if errors.Is(err, repo.ErrConflict) && network.peer.IsValid() {
				if attempt == 0 {
					access = current
					continue
				}
				kioskError(w, 503, "policy_changed")
				return
			}
		}
		if err != nil {
			k.renewalDenied(w, r, grant, "unavailable")
			return
		}
		setKioskCookie(w, origin, kioskDeviceCookie, device, int(kioskDeviceTTL.Seconds()))
		setKioskCookie(w, origin, kioskLeaseCookie, lease, int(kioskLeaseTTL.Seconds()))
		kioskJSON(w, 200, map[string]any{"grantId": grant.ID, "appId": grant.AppID, "viewKey": grant.ViewKey,
			"entryPath": view.EntryPath, "readPaths": view.ReadPaths, "expiresAt": grant.ExpiresAt, "renewAfterSeconds": 30})
		return
	}
}
