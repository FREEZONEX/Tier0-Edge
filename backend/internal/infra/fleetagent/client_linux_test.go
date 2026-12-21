package fleetagent

import (
	"context"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"backend/internal/config"
	"backend/internal/runtimeenv"
)

func TestK3sClientDefaultsToPrivateHTTPS(t *testing.T) {
	previous := runtimeenv.BuildDeployment
	runtimeenv.BuildDeployment = runtimeenv.K3s
	t.Cleanup(func() { runtimeenv.BuildDeployment = previous })
	t.Setenv("FLEET_AGENT_LOCAL_PROTOCOL", "")

	token := strings.Repeat("x", 32)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/status" || r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "unexpected request", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"service":"fleet-test"}`))
	}))
	t.Cleanup(server.Close)
	ca := filepath.Join(t.TempDir(), "agent-ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FLEET_AGENT_TLS_CA_FILE", ca)

	cfg := config.FleetAgentConf{LocalToken: token, LocalURL: server.URL}
	result, err := New(cfg).Status(context.Background())
	if err != nil || result.Service != "fleet-test" {
		t.Fatalf("status failed: %v, %v", result, err)
	}
	cfg.LocalSocket = "/run/fleet-agent/retired.sock"
	if New(cfg).ConfigurationError() == nil {
		t.Fatal("K3s must reject ambiguous URL and socket settings")
	}
	cfg.LocalURL = ""
	if New(cfg).ConfigurationError() == nil {
		t.Fatal("K3s must not fall back to Unix transport")
	}
	cfg.LocalSocket = ""
	cfg.LocalURL = "http://127.0.0.1:19731"
	if New(cfg).ConfigurationError() == nil {
		t.Fatal("K3s must refuse cleartext HTTP")
	}
}

func TestK3sPrivateAgentHTTPRequiresExplicitOptInAndToken(t *testing.T) {
	previous := runtimeenv.BuildDeployment
	runtimeenv.BuildDeployment = runtimeenv.K3s
	t.Cleanup(func() { runtimeenv.BuildDeployment = previous })
	t.Setenv("FLEET_AGENT_TLS_CA_FILE", "")
	t.Setenv("FLEET_AGENT_LOCAL_PROTOCOL", "http")
	const endpoint = "http://fleet-agent:18080"
	cfg := config.FleetAgentConf{LocalURL: endpoint, LocalToken: strings.Repeat("x", 32)}
	client := New(cfg)
	if err := client.ConfigurationError(); err != nil {
		t.Fatal(err)
	}
	if client.http.Transport.(*http.Transport).Proxy != nil || client.http.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Fatal("private requests must not use a proxy or follow redirects")
	}
	for _, url := range []string{"http://other:18080", endpoint + "/extra", "https://fleet-agent:18080", "http://fleet-agent:80"} {
		cfg.LocalURL = url
		if New(cfg).ConfigurationError() == nil {
			t.Fatalf("accepted invalid HTTP endpoint %s", url)
		}
	}
	cfg.LocalURL, cfg.LocalToken = endpoint, ""
	if New(cfg).ConfigurationError() == nil {
		t.Fatal("missing token")
	}
}
