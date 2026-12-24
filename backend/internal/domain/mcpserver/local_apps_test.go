package mcpserver

import (
	"backend/internal/httpx"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"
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

func TestAppDeploymentAuthority(t *testing.T) {
	for _, tc := range []struct {
		name, endpoint, target, trustedScheme string
		want                                  bool
	}{
		{"direct TLS", "https://example.org/mcp", "https://example.org", "", true},
		{"trusted TLS termination", "https://example.org/site/mcp", "http://internal", "https", true},
		{"spoofed TLS header", "https://example.org/mcp", "http://example.org", "", false},
		{"wrong host", "https://example.org/mcp", "https://other.org", "", false},
		{"wrong port", "https://example.org/mcp", "https://example.org:444", "", false},
		{"configured HTTP", "http://example.org/mcp", "http://example.org", "", true},
		{"inferred TLS", "", "https://example.org", "", true},
		{"unconfigured HTTP", "", "http://example.org", "", false},
		{"pretend loopback", "http://localhost/mcp", "http://localhost", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var s Service
			s.configuration.PublicURL = tc.endpoint
			r := httptest.NewRequest("POST", tc.target+AppUploadPath, nil)
			r.Header.Set("X-Forwarded-Proto", "https")
			if tc.trustedScheme != "" {
				r = r.WithContext(httpx.WithAuthority(r.Context(), tc.trustedScheme, "example.org"))
			}
			if s.appRequest(r) != tc.want {
				t.Fatal("unexpected deployment access")
			}
			s.apps = &appTools{}
			w := httptest.NewRecorder()
			s.ServeAppUpload(w, r)
			if (w.Code == http.StatusNotFound) == tc.want {
				t.Fatalf("upload status %d", w.Code)
			}
		})
	}
}

func TestUploadTicketBoundToAuthority(t *testing.T) {
	const ticket = "test"
	entry := &appUpload{scheme: "https", host: "tier0.example:8443", size: 1, expires: time.Now().Add(time.Minute)}
	a := appTools{uploads: map[string]*appUpload{uploadID(ticket): entry}}
	for _, tc := range []struct{ scheme, host string }{
		{"http", "tier0.example:8443"}, {"https", "other.example:8443"}, {"https", "tier0.example"},
	} {
		ctx := httpx.WithAuthority(t.Context(), tc.scheme, tc.host)
		if a.receive(ctx, ticket, 1, nil) != http.StatusUnauthorized || entry.claimed {
			t.Fatal("ticket accepted or consumed on another origin")
		}
	}
}

func TestAppDeploymentAfterProxyFilter(t *testing.T) {
	const host = "127.0.0.1:28080"
	s := Service{apps: &appTools{}, dockerHost: dockerHost{
		gateway:   netip.MustParseAddr("172.21.0.1"),
		published: netip.MustParseAddrPort(host),
		port:      18081,
	}}
	for _, tc := range []struct {
		name, peer, header string
		want               bool
	}{
		{"direct", "127.0.0.1:4321", "", true},
		{"filtered loopback", "127.0.0.1:4321", "X-Forwarded-For", false},
		{"via", "127.0.0.1:4321", "Via", false},
		{"direct Docker", "172.21.0.1:4321", "", true},
		{"filtered Docker", "172.21.0.1:4321", "Forwarded", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "http://"+host+AppUploadPath, nil)
			r.RemoteAddr = tc.peer
			r = r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, &net.TCPAddr{Port: 18081}))
			if tc.header != "" {
				r.Header.Set(tc.header, "192.0.2.10")
			}
			w := httptest.NewRecorder()
			httpx.FilterProxyHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.header != "" && tc.header != "Via" && r.Header.Get(tc.header) != "" {
					t.Fatal("proxy filter did not strip the forwarding header")
				}
				if s.appRequest(r) != tc.want {
					t.Error("unexpected deployment tool visibility after header filtering")
				}
				s.ServeAppUpload(w, r)
			}), []netip.Prefix{netip.MustParsePrefix("10.0.0.1/32")}).ServeHTTP(w, r)
			if (w.Code == http.StatusNotFound) == tc.want {
				t.Fatalf("upload status %d", w.Code)
			}
		})
	}
}
