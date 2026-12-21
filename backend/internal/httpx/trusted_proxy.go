package httpx

import (
	"net/http"
	"net/netip"
	"strings"
)

// FilterProxyHeaders admits forwarding metadata only from the configured socket peers.
// Without a peer list, existing deployments retain their own header trust setting.
func FilterProxyHeaders(next http.Handler, proxies []netip.Prefix) http.Handler {
	if len(proxies) == 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer, err := netip.ParseAddrPort(r.RemoteAddr)
		if err == nil {
			addr := peer.Addr().Unmap().WithZone("")
			for _, network := range proxies {
				if network.Contains(addr) {
					next.ServeHTTP(w, r)
					return
				}
			}
		}
		filtered := r.Clone(r.Context())
		for name := range filtered.Header {
			switch key := strings.ToLower(name); {
			case key == "forwarded", key == "x-real-ip", strings.HasPrefix(key, "x-forwarded-"):
				delete(filtered.Header, name)
			}
		}
		next.ServeHTTP(w, filtered)
	})
}
