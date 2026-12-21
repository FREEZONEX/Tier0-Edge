package gateway

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"backend/internal/config"
	"backend/internal/fleetlink"
	"backend/internal/httpx"
)

func TestFleetUpgradeInternalPaths(t *testing.T) {
	// Site-defined proxy routes must not receive either session credential.
	for _, path := range []string{fleetlink.Path, fleetlink.DataPath} {
		if !isInternalPath(path) || isInternalPath(path+"/extra") {
			t.Fatalf("expected exact Fleet upgrade route %q", path)
		}
	}
}

func TestGatewayEntranceHSTS(t *testing.T) {
	webDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(webDir, "index.html"), []byte("<!doctype html><title>Enterprise</title>"), 0600); err != nil {
		t.Fatal(err)
	}
	gateway := &HTTPGateway{config: config.GatewayConf{WebDir: webDir}}
	for _, entry := range []struct {
		name string
		wrap func(*HTTPGateway) func(*http.Server)
	}{
		{"main", WithHTTPGateway},
		{"launchpad", WithLaunchpadHTTPGateway},
	} {
		for _, transport := range []struct {
			name       string
			makeServer func(http.Handler) *httptest.Server
			wantHSTS   []string
		}{
			{"https", httptest.NewTLSServer, []string{"max-age=31536000"}},
			{"http", httptest.NewServer, nil},
		} {
			t.Run(entry.name+"/"+transport.name, func(t *testing.T) {
				fallback := http.NewServeMux()
				fallback.HandleFunc("GET /{$}", gateway.serveStatic)
				srv := &http.Server{Handler: fallback}
				entry.wrap(gateway)(srv)
				server := transport.makeServer(srv.Handler)
				t.Cleanup(server.Close)
				client := server.Client()
				client.Timeout = 5 * time.Second
				for _, request := range []struct {
					path       string
					wantStatus int
				}{
					{"/", http.StatusOK},
					{"/nodered/", http.StatusGone},
					{"/api/core/missing", http.StatusNotFound},
				} {
					resp, err := client.Get(server.URL + request.path)
					if err != nil {
						t.Fatal(err)
					}
					_ = resp.Body.Close()
					hsts := resp.Header.Values("Strict-Transport-Security")
					t.Logf("%s -> %d, HSTS=%v", request.path, resp.StatusCode, hsts)
					if resp.StatusCode != request.wantStatus || !slices.Equal(hsts, transport.wantHSTS) {
						t.Errorf("%s: got status=%d HSTS=%v, want %d %v", request.path, resp.StatusCode, hsts, request.wantStatus, transport.wantHSTS)
					}
					if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
						t.Errorf("%s: missing existing gateway security header", request.path)
					}
				}
			})
		}
	}
}

func TestMatchesLaunchpadDomain(t *testing.T) {
	tests := []struct {
		name      string
		host      string
		launchpad string
		want      bool
	}{
		{"exact match", "launchpad.example.com", "launchpad.example.com", true},
		{"case insensitive", "LAUNCHPAD.Example.COM", "launchpad.example.com", true},
		{"with port", "launchpad.example.com:8080", "launchpad.example.com", true},
		{"empty launchpad config", "launchpad.example.com", "", false},
		{"different host", "www.example.com", "launchpad.example.com", false},
		{"subdomain of launchpad", "app.launchpad.example.com", "launchpad.example.com", false},
		{"launchpad as suffix", "notlaunchpad.example.com", "launchpad.example.com", false},
		{"empty host", "", "launchpad.example.com", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := matchesLaunchpadDomain(tt.host, tt.launchpad); got != tt.want {
				t.Errorf("matchesLaunchpadDomain(%q, %q) = %v, want %v", tt.host, tt.launchpad, got, tt.want)
			}
		})
	}
}

func TestForwardedProtoTrustBoundary(t *testing.T) {
	request := &http.Request{Header: make(http.Header)}
	request.Header.Set("X-Forwarded-Proto", "https, http")

	if got := httpx.ForwardedProto(request, false); got != "http" {
		t.Fatalf("untrusted forwarded proto = %q, want http", got)
	}
	if got := httpx.ForwardedProto(request, true); got != "https" {
		t.Fatalf("trusted forwarded proto = %q, want https", got)
	}

	request.TLS = &tls.ConnectionState{}
	request.Header.Set("X-Forwarded-Proto", "http")
	if got := httpx.ForwardedProto(request, true); got != "https" {
		t.Fatalf("native TLS proto = %q, want https", got)
	}
}

func TestForwardedHostTrustBoundary(t *testing.T) {
	request := &http.Request{Host: "backend:8080", Header: make(http.Header)}
	request.Header.Set("X-Forwarded-Host", "tier0.example.com, proxy.internal")

	if got := httpx.ForwardedHost(request, false); got != "backend:8080" {
		t.Fatalf("untrusted forwarded host = %q, want backend:8080", got)
	}
	if got := httpx.ForwardedHost(request, true); got != "tier0.example.com" {
		t.Fatalf("trusted forwarded host = %q, want tier0.example.com", got)
	}
}

func TestGatewayScopesForwardedHeadersToProxyPeer(t *testing.T) {
	settings := config.GatewayConf{TrustedProxyCIDRs: "192.0.2.10/32,2001:db8::/64"}
	if err := settings.PrepareTrustedProxies(true); err != nil {
		t.Fatal(err)
	}
	gateway := &HTTPGateway{config: settings}
	for _, tt := range []struct {
		peer    string
		trusted bool
	}{
		{"192.0.2.10:12345", true},
		{"[::ffff:192.0.2.10]:12345", true},
		{"[2001:db8::1]:12345", true},
		{"192.0.2.11:12345", false},
		{"malformed", false},
	} {
		t.Run(tt.peer, func(t *testing.T) {
			fallback := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, host := httpx.Authority(r, gateway.config.TrustProxyHeaders)
				w.Header().Set("Test-Host", host)
				w.Header().Set("Test-Client-IP", r.Header.Get("X-Real-IP"))
				w.Header().Set("Test-Forwarded", r.Header.Get("Forwarded"))
				w.WriteHeader(http.StatusNoContent)
			})
			srv := &http.Server{Handler: fallback}
			WithHTTPGateway(gateway)(srv)
			request := httptest.NewRequest(http.MethodGet, "http://backend:8080/api/core/test", nil)
			request.RemoteAddr = tt.peer
			request.Header.Set("X-Forwarded-Proto", "https")
			request.Header.Set("X-Forwarded-Host", "pmi.example.invalid:18443")
			request.Header.Set("X-Real-IP", "198.51.100.1")
			request.Header.Set("Forwarded", "proto=https")
			response := httptest.NewRecorder()
			srv.Handler.ServeHTTP(response, request)
			headers := response.Result().Header
			if tt.trusted {
				if headers.Get("Strict-Transport-Security") == "" || headers.Get("Test-Host") != "pmi.example.invalid:18443" ||
					headers.Get("Test-Client-IP") != "198.51.100.1" || headers.Get("Test-Forwarded") != "proto=https" {
					t.Fatalf("trusted gateway response headers: %v", headers)
				}
			} else if headers.Get("Strict-Transport-Security") != "" || headers.Get("Test-Host") != "backend:8080" ||
				headers.Get("Test-Client-IP") != "" || headers.Get("Test-Forwarded") != "" {
				t.Fatalf("untrusted peer affected response headers: %v", headers)
			}
		})
	}
}
