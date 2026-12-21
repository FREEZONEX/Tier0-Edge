package center

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/proxy"

	"backend/fleet-agent/internal/config"
	"backend/internal/fleetprotocol"
	"backend/internal/nativedesktop"
)

func TestComposeSOCKSRequiresCredentialsAndOverlayTarget(t *testing.T) {
	tokenHash := sha256.Sum256([]byte("instance-token"))
	cfg := config.Config{
		UserspaceSOCKSAddress: "127.0.0.1:0",
		UserspaceSOCKSAuth:    true,
		LocalTokenHash:        tokenHash[:],
	}
	status, err := readNetworkStatus(context.Background(), cfg)
	if err != nil || status.Mode != fleetprotocol.NetworkModeDirect {
		t.Fatalf("expected a default direct connection: status=%+v err=%v", status, err)
	}
	if err := ensureNativeSOCKS(cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stopNativeNetwork)
	nativeNetwork.RLock()
	listenAddr := nativeNetwork.proxy.Addr().String()
	nativeNetwork.RUnlock()

	target, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	for _, tc := range []struct {
		name string
		auth *proxy.Auth
		addr string
	}{
		{"anonymous", nil, "100.64.0.1:443"},
		{"wrong password", &proxy.Auth{User: fleetprotocol.OverlaySOCKSUsername, Password: "wrong"}, "100.64.0.1:443"},
		{"loopback destination", &proxy.Auth{User: fleetprotocol.OverlaySOCKSUsername, Password: fleetprotocol.OverlaySOCKSPassword(tokenHash[:])}, target.Addr().String()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dialer, err := proxy.SOCKS5("tcp", listenAddr, tc.auth, &net.Dialer{Timeout: time.Second})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			conn, err := dialer.(proxy.ContextDialer).DialContext(ctx, "tcp", tc.addr)
			if err == nil {
				conn.Close()
				t.Fatal("unexpected SOCKS connection")
			}
		})
	}
	stopNativeNetwork()
	conn, err := net.DialTimeout("tcp", listenAddr, time.Second)
	if err == nil {
		conn.Close()
		t.Fatal("SOCKS listener remains open after disconnect")
	}
}

func TestNativeProductionSiteIsolation(t *testing.T) {
	ali, _ := nativedesktop.LookupSiteProfile("ali-prod")
	aws, _ := nativedesktop.LookupSiteProfile(nativedesktop.DefaultSiteProfile)
	if !ali.MatchesCenter("https://api.tier0.cn/") || ali.MatchesCenter(aws.CloudOrigin) || aws.CloudOrigin != "https://studio.tier0.app" || aws.MatchesCenter(ali.CloudOrigin) {
		t.Fatal("site origin isolation changed")
	}
	metadata := map[string]string{"centerType": "cloud", "nodeID": "node-1", "clientID": "client-1", "password": "fixture", "httpBaseURL": "https://studio.tier0.cn", "networkBootstrapURL": "https://api.tier0.cn", "mqttURL": "ssl://mqtt.tier0.cn:8883"}
	parse := func() fleetprotocol.ConnectionToken {
		raw, _ := json.Marshal(metadata)
		token := "client-1&fixture#" + base64.RawURLEncoding.EncodeToString(raw)
		parsed, err := fleetprotocol.ParseConnectionToken(token)
		if err != nil || parsed.Raw != token {
			t.Fatalf("credential changed or parse failed: %v", err)
		}
		return parsed
	}
	if got := parse(); got.HTTPBaseURL != ali.CloudOrigin || got.NetworkBootstrapURL != ali.CenterOrigin || got.NodeID != "node-1" {
		t.Fatal("cloud token endpoints changed")
	}
}

func TestNativeNetworkRetainedState(t *testing.T) {
	cfg := config.Config{FleetNodeID: "retained-node", UserspaceNetworkDir: t.TempDir()}
	const control = "https://control.example.org"
	oldDir := filepath.Join(cfg.UserspaceNetworkDir, fmt.Sprintf("%x", sha256.Sum256([]byte(control+"\x00"+cfg.FleetNodeID))))
	if err := os.MkdirAll(oldDir, 0700); err != nil {
		t.Fatal(err)
	}
	privateDir := func(path string) {
		if runtime.GOOS == "windows" {
			current, err := user.Current()
			if err != nil {
				t.Fatal(err)
			}
			if output, err := exec.Command("icacls.exe", path, "/inheritance:r", "/grant:r", current.Username+":(OI)(CI)F").CombinedOutput(); err != nil {
				t.Fatalf("private test directory: %v %s", err, output)
			}
		}
	}
	privateDir(oldDir)
	state := filepath.Join(oldDir, "tailscaled.state")
	if err := os.WriteFile(state, []byte("retained-fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := nativeNetworkStateDir(cfg, control); err != nil || got != oldDir {
		t.Fatalf("retained identity not reused: %q %v", got, err)
	}
	if got, err := nativeNetworkStateDir(cfg, "https://other.example.org"); err != nil || got == oldDir {
		t.Fatal("cross-site state reused")
	}
	cfg.FleetNodeID = "different-node"
	if got, err := nativeNetworkStateDir(cfg, control); err != nil || got == oldDir {
		t.Fatal("cross-node state reused")
	}
	if raw, err := os.ReadFile(state); err != nil || string(raw) != "retained-fixture" {
		t.Fatal("retained keys changed")
	}
}

func TestPrepareConnectionForDedicatedFleetHTTPS(t *testing.T) {
	var bootstrapCalls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		bootstrapCalls.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	candidate := config.Config{
		NetworkMode:       fleetprotocol.NetworkModeDirect,
		CenterURL:         server.URL,
		FleetBootstrapURL: server.URL,
	}
	client := &Client{}
	applied := 0
	if err := client.PrepareConnection(context.Background(), candidate, func() error {
		applied++
		return nil
	}); err != nil {
		t.Fatalf("persist prepared Fleet connection: %v", err)
	}
	if applied != 1 || bootstrapCalls.Load() != 0 {
		t.Fatalf("applied %d times, contacted network bootstrap %d times", applied, bootstrapCalls.Load())
	}

	storeError := errors.New("config store unavailable")
	if err := client.PrepareConnection(context.Background(), candidate, func() error {
		return storeError
	}); !errors.Is(err, storeError) {
		t.Fatalf("expected the persistence error, got %v", err)
	}

	candidate.NetworkMode = fleetprotocol.NetworkModeTailscale
	if err := client.PrepareConnection(context.Background(), candidate, func() error {
		t.Error("incompatible network mode was persisted")
		return nil
	}); err == nil {
		t.Fatal("expected the incompatible network mode to be rejected")
	}
}
