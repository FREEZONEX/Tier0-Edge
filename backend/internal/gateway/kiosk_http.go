package gateway

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"strings"

	"backend/internal/httpx"
	"backend/internal/repo"
	"backend/internal/unsref"
)

// peer is set only for the opt-in LAN transport. Never obtain it from a
// forwarding header. A TLS terminator is a separate, explicitly trusted peer.
type kioskTransport struct {
	origin string
	peer   netip.Addr
}

func (g *HTTPGateway) kioskTransport(r *http.Request) (kioskTransport, bool) {
	socket, _ := netip.ParseAddrPort(r.RemoteAddr)
	peer := socket.Addr().Unmap()
	proxy := httpx.TrustedProxyPeer(peer, g.config.TrustedProxyNetworks())
	scheme, host := httpx.Authority(r, proxy && g.config.TrustProxyHeaders)
	origin, err := canonicalNativeOrigin(scheme + "://" + host)
	if err != nil {
		return kioskTransport{}, false
	}
	t := kioskTransport{origin: origin}
	if scheme == "https" {
		return t, true
	}
	public, err := url.Parse(origin)
	if err != nil || proxy || peer.Zone() != "" || httpx.HasForwardingMetadata(r) {
		return kioskTransport{}, false
	}
	if nativeLoopbackHost(public.Hostname()) {
		return t, peer.IsLoopback()
	}
	server, err := netip.ParseAddr(public.Hostname())
	if err != nil || server.Zone() != "" || server.Is4In6() || !server.IsPrivate() || !peer.IsPrivate() {
		return kioskTransport{}, false
	}
	t.peer = peer
	return t, true
}

var kioskPrivateRanges = [...]netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("fc00::/7"),
}

// A private base address alone is insufficient (for example, 10.0.0.0/7).
func kioskPrivatePrefix(p netip.Prefix) bool {
	for _, network := range kioskPrivateRanges {
		if p.Bits() >= network.Bits() && network.Contains(p.Addr()) {
			return true
		}
	}
	return false
}

// Accept only whole, disjoint subnets within RFC 1918 or IPv6 ULA space.
func kioskNetworks(cidrs []string) ([]netip.Prefix, bool) {
	if len(cidrs) == 0 || len(cidrs) > 16 {
		return nil, false
	}
	networks := make([]netip.Prefix, 0, len(cidrs))
	for _, value := range cidrs {
		p, err := netip.ParsePrefix(strings.TrimSpace(value))
		if err != nil || p != p.Masked() || !kioskPrivatePrefix(p) {
			return nil, false
		}
		for _, other := range networks {
			if p.Overlaps(other) {
				return nil, false
			}
		}
		networks = append(networks, p)
	}
	return networks, true
}

func (k *nativeKiosk) setHTTPPolicy(w http.ResponseWriter, r *http.Request, actor int64) {
	var input struct {
		AppID     string    `json:"appId"`
		ReleaseID string    `json:"releaseId"`
		Enabled   *bool     `json:"enabled"`
		CIDRs     *[]string `json:"cidrs"`
		Revision  *int64    `json:"revision"`
	}
	if !kioskDecode(w, r, &input) {
		return
	}
	if !unsref.CanonicalUUID(input.AppID) || input.ReleaseID == "" || input.Enabled == nil ||
		input.CIDRs == nil || input.Revision == nil || *input.Revision < 0 {
		kioskError(w, 400, "invalid_request")
		return
	}
	policy := repo.KioskHTTPPolicy{Enabled: *input.Enabled, Revision: *input.Revision, CIDRs: []string{}}
	if policy.Enabled {
		networks, ok := kioskNetworks(*input.CIDRs)
		if !ok {
			kioskError(w, 400, "invalid_networks")
			return
		}
		for _, network := range networks {
			policy.CIDRs = append(policy.CIDRs, network.String())
		}
	} else if len(*input.CIDRs) != 0 {
		kioskError(w, 400, "invalid_networks")
		return
	}
	ctx := r.Context()
	row, err := k.apps.Get(ctx, input.AppID)
	switch {
	case err != nil && !errors.Is(err, repo.ErrNotFound):
		kioskError(w, 503, "unavailable")
		return
	case row.ReleaseID != input.ReleaseID || row.Stage == "uninstalled":
		kioskError(w, 409, "release_changed")
		return
	case policy.Enabled && len(kioskScopes(row)) == 0:
		kioskError(w, 409, "view_removed")
		return
	}
	err = k.grants.SetHTTPPolicy(ctx, input.AppID, input.ReleaseID, policy, actor, k.now().UnixMilli())
	switch {
	case errors.Is(err, repo.ErrConflict):
		kioskError(w, 409, "policy_changed")
	case err != nil:
		kioskError(w, 503, "unavailable")
	default:
		kioskJSON(w, 200, map[string]bool{"ok": true})
	}
}

// Bind a pending code to the screen's actual peer, App and policy revision.
// Approval can be performed by a different administrator on the same origin.
type kioskNetwork struct {
	peer             netip.Addr
	appID, releaseID string
	revision         int64
}

func (k *nativeKiosk) networkFor(ctx context.Context, appID, releaseID string, peer netip.Addr) (kioskNetwork, string) {
	var empty kioskNetwork
	if !peer.IsValid() {
		return empty, ""
	}
	if !unsref.CanonicalUUID(appID) {
		return empty, "network_denied"
	}
	if releaseID == "" {
		row, err := k.apps.Get(ctx, appID)
		if err != nil && !errors.Is(err, repo.ErrNotFound) {
			return empty, "unavailable"
		}
		if row.ReleaseID == "" || row.Stage == "uninstalled" || len(kioskScopes(row)) == 0 {
			return empty, "network_denied"
		}
		releaseID = row.ReleaseID
	}
	policy, err := k.grants.HTTPPolicy(ctx, appID, releaseID)
	if err != nil {
		return empty, "unavailable"
	}
	if policy.Enabled && policy.Revision > 0 {
		networks, ok := kioskNetworks(policy.CIDRs)
		if ok {
			for _, p := range networks {
				if p.Contains(peer) {
					return kioskNetwork{peer: peer, appID: appID, releaseID: releaseID, revision: policy.Revision}, ""
				}
			}
		}
	}
	return empty, "network_denied"
}

func kioskNetworkError(w http.ResponseWriter, reason string) {
	if reason == "unavailable" {
		kioskError(w, 503, reason)
	} else {
		kioskError(w, 403, reason)
	}
}
