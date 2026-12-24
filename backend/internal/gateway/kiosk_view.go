package gateway

import (
	"context"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"

	"backend/internal/domain/appinstall"
	"backend/internal/unsref"
)

// Register before checking the grant. A concurrent local revocation either
// cancels this request or is observed in the subsequent database lookup.
func (k *nativeKiosk) watch(parent context.Context, id string, ttl time.Duration) (context.Context, func()) {
	ctx, cancel := context.WithTimeout(parent, ttl)
	k.mu.Lock()
	if k.watches[id] == nil {
		k.watches[id] = make(map[context.Context]context.CancelFunc)
	}
	k.watches[id][ctx] = cancel
	k.mu.Unlock()
	return ctx, func() {
		cancel()
		k.mu.Lock()
		delete(k.watches[id], ctx)
		if len(k.watches[id]) == 0 {
			delete(k.watches, id)
		}
		k.mu.Unlock()
	}
}

func (k *nativeKiosk) disconnect(id string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, cancel := range k.watches[id] {
		cancel()
	}
}

func (k *nativeKiosk) live(ctx context.Context, lease nativeEntryGrant, runtime kioskRuntime, peer netip.Addr) (appinstall.KioskView, int, bool, string) {
	var empty appinstall.KioskView
	access, reason := k.recheck(ctx, lease.Token, lease.AppID, lease.Audience, peer)
	if reason != "" {
		return empty, 0, false, reason
	}
	port, root, err := runtime.ResolveKiosk(access.grant.AppID, access.grant.ReleaseID)
	if err != nil || port < 1 || port > 65535 {
		return empty, 0, false, "app_unavailable"
	}
	return access.view, port, root, ""
}

// Keep already-open streams subject to the release, device and view checks.
// Also covers revocation by a different gateway and transient storage errors.
func (k *nativeKiosk) monitor(ctx context.Context, cancel context.CancelFunc, lease nativeEntryGrant, runtime kioskRuntime, port int, peer netip.Addr) {
	defer cancel()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			check, stop := context.WithTimeout(ctx, 2*time.Second)
			_, current, _, reason := k.live(check, lease, runtime, peer)
			stop()
			if reason != "" || port != current {
				return
			}
		}
	}
}

func (g *HTTPGateway) kioskView(w http.ResponseWriter, r *http.Request, runtime kioskRuntime, transport kioskTransport, rest string) {
	origin := transport.origin
	id, tail, ok := strings.Cut(rest, "/")
	if !ok || !unsref.CanonicalUUID(id) {
		kioskError(w, 404, "not_found")
		return
	}
	cookie, err := r.Cookie(kioskCookieName(origin, kioskLeaseCookie))
	if err != nil {
		kioskError(w, 401, "lease_required")
		return
	}
	k := g.kiosk
	now := k.now()
	lease, err := g.openNativeEntryAt(cookie.Value, "kiosk/view/"+origin, now)
	if err != nil || lease.Audience != origin || lease.Token != id {
		kioskError(w, 401, "lease_required")
		return
	}
	ctx, release := k.watch(r.Context(), id, time.Unix(lease.Expires, 0).Sub(now))
	defer release()
	view, port, root, reason := k.live(ctx, lease, runtime, transport.peer)
	if reason != "" {
		status := http.StatusForbidden
		if reason == "unavailable" || reason == "app_unavailable" {
			status = http.StatusServiceUnavailable
		}
		kioskError(w, status, reason)
		return
	}
	path := "/" + tail
	entry := path == view.EntryPath
	if !entry && !slices.Contains(view.ReadPaths, path) {
		kioskError(w, 403, "outside_view")
		return
	}
	if !root {
		path = "/apps/" + lease.AppID + path
	}
	// Construct a new request, never a clone of a browser request. No cookies,
	// employee identity, app API keys, arbitrary headers or query parameters.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go k.monitor(ctx, cancel, lease, runtime, port, transport.peer)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d%s", port, path), nil)
	if err != nil {
		kioskError(w, 503, "app_unavailable")
		return
	}
	req.Header.Set("X-Tier0-Kiosk-View", view.Key)
	resp, err := nativeAppTransport.RoundTrip(req)
	if err != nil {
		kioskError(w, 503, "app_unavailable")
		return
	}
	defer resp.Body.Close()
	// Do not forward redirects, Set-Cookie, CORS, scripts in data endpoints
	// or platform response headers from the App.
	kind, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if resp.StatusCode != http.StatusOK || (entry && kind != "text/html") ||
		(!entry && kind != "application/json" && kind != "text/event-stream") {
		kioskError(w, 502, "invalid_app_response")
		return
	}
	w.Header().Set("Content-Type", kind+"; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "sandbox allow-scripts; default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data:; frame-ancestors 'self'; base-uri 'none'; form-action 'none'")
	if kind != "text/event-stream" {
		const maxBytes = 4 << 20
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
		if err != nil || len(body) > maxBytes || ctx.Err() != nil {
			kioskError(w, 502, "invalid_app_response")
			return
		}
		_, _ = w.Write(body)
		return
	}
	w.Header().Set("X-Accel-Buffering", "no")
	control := http.NewResponseController(w)
	defer control.SetWriteDeadline(time.Time{})
	buffer := make([]byte, 16<<10)
	for {
		n, err := resp.Body.Read(buffer)
		if ctx.Err() != nil {
			return
		}
		if n > 0 {
			// Bound a blocked write to a disconnected screen, but allow idle SSE.
			_ = control.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if _, writeErr := w.Write(buffer[:n]); writeErr != nil || control.Flush() != nil {
				return
			}
			_ = control.SetWriteDeadline(time.Time{})
		}
		if err != nil {
			return
		}
	}
}
