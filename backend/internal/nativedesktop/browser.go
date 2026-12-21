package nativedesktop

import (
	"net/http"
	"net/netip"
	"strconv"
	"strings"
)

// Only the desktop OS user is trusted. Fetch metadata limits the UX to direct
// browser navigations. It is not proof of the caller's identity.
func LocalBrowser(r *http.Request, port int) bool {
	if !directNavigation(r, port) {
		return false
	}
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	return err == nil && peer.Addr() == netip.MustParseAddr("127.0.0.1") && peer.Port() != 0 &&
		browserPeer(r.Context(), int(peer.Port()), port)
}

func directNavigation(r *http.Request, port int) bool {
	if r.Method != http.MethodGet || r.TLS != nil || r.URL.IsAbs() ||
		r.Host != "127.0.0.1:"+strconv.Itoa(port) && r.Host != "localhost:"+strconv.Itoa(port) ||
		r.Header.Get("Sec-Fetch-Mode") != "navigate" || r.Header.Get("Sec-Fetch-Dest") != "document" {
		return false
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "none" && site != "same-origin" {
		return false
	}
	if origin := r.Header.Get("Origin"); origin != "" && origin != "http://"+r.Host {
		return false
	}
	for key := range r.Header {
		switch key = strings.ToLower(key); {
		case key == "forwarded", key == "via", key == "x-real-ip", strings.HasPrefix(key, "x-forwarded-"),
			key == "authorization", key == "x-api-key", key == "upgrade", key == "purpose", key == "sec-purpose":
			return false
		}
	}
	return true
}
