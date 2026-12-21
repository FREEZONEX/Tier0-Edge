package mcpserver

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
)

func TestDockerHostAppRequests(t *testing.T) {
	const loopback = "127.0.0.1:28080"
	s := Service{dockerHost: dockerHost{
		gateway:   netip.MustParseAddr("172.21.0.1"),
		published: netip.MustParseAddrPort(loopback),
		port:      18081,
	}}
	for _, tc := range []struct {
		name, peer, host, proxy string
		port                    int
		want                    bool
	}{
		{"host", "172.21.0.1:4321", loopback, "", 18081, true},
		{"wrong listener", "172.21.0.1:4321", loopback, "", 8080, false},
		{"missing listener", "172.21.0.1:4321", loopback, "", 0, false},
		{"container", "172.21.0.4:4321", loopback, "", 18081, false},
		{"LAN", "192.168.1.11:4321", loopback, "", 18081, false},
		{"different authority", "172.21.0.1:4321", "example.org:28080", "", 18081, false},
		{"wrong published port", "172.21.0.1:4321", "127.0.0.1:80", "", 18081, false},
		{"proxy", "172.21.0.1:4321", loopback, "X-Forwarded-For", 18081, false},
		{"forwarded host", "172.21.0.1:4321", loopback, "X-Forwarded-Host", 18081, false},
		{"native direct", "[::1]:4321", loopback, "", 8080, true},
		{"native proxy", "127.0.0.1:4321", loopback, "Forwarded", 8080, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("POST", "http://"+tc.host+EndpointPath, nil)
			r.RemoteAddr = tc.peer
			if tc.port != 0 {
				r = r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, &net.TCPAddr{Port: tc.port}))
			}
			if tc.proxy != "" {
				r.Header[tc.proxy] = []string{"", "127.0.0.1"}
			}
			if s.localAppRequest(r) != tc.want {
				t.Fatal("unexpected local app tool visibility")
			}
			if tc.peer == "172.21.0.1:4321" && new(Service).localAppRequest(r) {
				t.Fatal("unconfigured server trusted bridge")
			}
		})
	}
}

func TestDockerBridgeRoute(t *testing.T) {
	const route = "eth0 00000000 010015AC 0003 0 0 0 00000000 0 0 0\n"
	if got := defaultBridgeGateway("Iface Destination Gateway\n" + route); got.String() != "172.21.0.1" {
		t.Fatal(got)
	}
	for _, input := range []string{"", route + route, "eth0 00000000 broken 0003 0 0 0 00000000", "eth0 00000000 010015AC 0001 0 0 0 00000000"} {
		if defaultBridgeGateway(input).IsValid() {
			t.Fatal("trusted unknown or ambiguous route")
		}
	}
}
