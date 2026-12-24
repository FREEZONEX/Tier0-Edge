package httpx

import (
	"context"
	"net/http"
	"net/netip"
	"strings"
)

type strippedProxyHeaders struct{}

func forwardingHeader(name string) bool {
	key := strings.ToLower(name)
	return key == "forwarded" || key == "x-real-ip" || strings.HasPrefix(key, "x-forwarded-")
}

// HasForwardingMetadata lets direct-only routes reject known intermediaries
// even after filtering. Never retain the values of discarded headers.
func HasForwardingMetadata(r *http.Request) bool {
	if r.Context().Value(strippedProxyHeaders{}) != nil {
		return true
	}
	for key := range r.Header {
		if forwardingHeader(key) || strings.EqualFold(key, "Via") {
			return true
		}
	}
	return false
}

// TrustedProxyPeer matches the socket peer against the configured IP prefixes.
// Interface zones are local routing information and are not part of a CIDR.
func TrustedProxyPeer(peer netip.Addr, proxies []netip.Prefix) bool {
	addr := peer.Unmap().WithZone("")
	for _, network := range proxies {
		if network.Contains(addr) {
			return true
		}
	}
	return false
}

// FilterProxyHeaders admits forwarding metadata only from the configured socket peers.
// Without a peer list, existing deployments retain their own header trust setting.
func FilterProxyHeaders(next http.Handler, proxies []netip.Prefix) http.Handler {
	if len(proxies) == 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer, err := netip.ParseAddrPort(r.RemoteAddr)
		if err == nil && TrustedProxyPeer(peer.Addr(), proxies) {
			next.ServeHTTP(w, r)
			return
		}
		filtered := r.Clone(r.Context())
		stripped := false
		for name := range filtered.Header {
			if forwardingHeader(name) {
				delete(filtered.Header, name)
				stripped = true
			}
		}
		if stripped {
			filtered = filtered.WithContext(context.WithValue(filtered.Context(), strippedProxyHeaders{}, true))
		}
		next.ServeHTTP(w, filtered)
	})
}
