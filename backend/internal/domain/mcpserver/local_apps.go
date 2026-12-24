package mcpserver

import (
	"backend/internal/httpx"
	"encoding/binary"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// Docker NAT changes the peer seen by net/http. Only a port published on
// host loopback may be used. Never infer this from Host or forwarded headers.
type dockerHost struct {
	gateway   netip.Addr
	published netip.AddrPort
	port      int
}

// Use the effective authority resolved by the gateway. Raw forwarded headers
// cannot authorize an external deployment or change the configured protocol.
func (s *Service) appRequest(r *http.Request) bool {
	scheme, host, ok := httpx.AuthorityFrom(r.Context())
	if !ok {
		scheme, host = httpx.Authority(r, false)
	}
	endpoint := s.configuration.PublicURL
	if endpoint == "" {
		if scheme == "http" {
			return s.localAppRequest(r)
		}
		endpoint = scheme + "://" + host + EndpointPath
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.User != nil || u.Hostname() == "" || u.Scheme != scheme || !strings.EqualFold(u.Host, host) {
		return false
	}
	if strings.EqualFold(u.Hostname(), "localhost") || net.ParseIP(u.Hostname()).IsLoopback() {
		return s.localAppRequest(r)
	}
	return true
}

func (s *Service) localAppRequest(r *http.Request) bool {
	for name := range r.Header {
		key := strings.ToLower(name)
		if key == "forwarded" || key == "x-real-ip" || strings.HasPrefix(key, "x-forwarded-") {
			return false
		}
	}
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	if peer.Addr().Unmap().IsLoopback() {
		return true
	}
	host := s.dockerHost
	if host.port <= 0 || !host.gateway.Is4() || host.gateway.IsUnspecified() || peer.Addr().Unmap() != host.gateway ||
		!host.published.Addr().IsLoopback() || host.published.Port() == 0 || r.Host != host.published.String() {
		return false
	}
	local, ok := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr)
	return ok && local != nil && local.Port == host.port
}

// The Edge image never mounts the Docker API. Compose passes the same bind
// address and port used in ports; a LAN or wildcard bind opts out completely.
func (s *Service) ConfigureDockerHost(port int) {
	published, err := netip.ParseAddrPort(os.Getenv("MCP_DOCKER_LOOPBACK"))
	if err != nil || !published.Addr().IsLoopback() || published.Port() == 0 {
		return
	}
	if _, err := os.Stat("/.dockerenv"); err != nil {
		return
	}
	routes, err := os.ReadFile("/proc/net/route")
	if err != nil {
		return
	}
	s.dockerHost = dockerHost{gateway: defaultBridgeGateway(string(routes)), published: published, port: port}
}

// Linux exposes the IPv4 route in native byte order. If the container has
// multiple default gateways there is no unambiguous host peer to trust.
func defaultBridgeGateway(routes string) netip.Addr {
	var gateway netip.Addr
	for line := range strings.SplitSeq(routes, "\n") {
		cols := strings.Fields(line)
		if len(cols) < 8 || cols[1] != "00000000" || cols[7] != "00000000" {
			continue
		}
		flags, err := strconv.ParseUint(cols[3], 16, 32)
		if err != nil || flags&3 != 3 {
			continue
		}
		ip, err := strconv.ParseUint(cols[2], 16, 32)
		if err != nil || ip == 0 || gateway.IsValid() {
			return netip.Addr{}
		}
		var b [4]byte
		binary.NativeEndian.PutUint32(b[:], uint32(ip))
		gateway = netip.AddrFrom4(b)
	}
	return gateway
}
