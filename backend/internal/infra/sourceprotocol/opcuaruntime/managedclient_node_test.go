package opcuaruntime

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"backend/internal/domain/sourcestream"
)

// TestManagedServerNodeClient drives the managed server with an external
// node-opcua client, the way a foreign device SDK would: certificate-backed
// Basic256Sha256 SignAndEncrypt, per-Source accounts, reads, writes, browse
// isolation and method calls. It is the wire-level counterpart of
// TestManagedAuthentication and friends, which stay in-process. The check is
// opt-in because it spawns an external Node process next to the package's
// parallel tests: set TIER0_NODE_OPCUA_MODULES to the node_modules directory
// holding node-opcua to run it.
func TestManagedServerNodeClient(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node not installed: %v", err)
	}
	modules := os.Getenv("TIER0_NODE_OPCUA_MODULES")
	if modules == "" {
		t.Skip("set TIER0_NODE_OPCUA_MODULES to the directory holding node-opcua to run this interop check")
	}
	if _, err := os.Stat(filepath.Join(modules, "node-opcua")); err != nil {
		t.Skipf("node-opcua modules not present at %s: %v", modules, err)
	}

	pkiRoot := t.TempDir()
	// A lease longer than the whole probe: the Node process negotiates
	// certificates and sessions and must not race source expiry mid-check.
	role, err := NewManagedServer(Config{
		PKIRoot: pkiRoot, ManagedPort: freePort(t), ManagedHostname: "127.0.0.1",
		ManagedLease: 5 * time.Minute,
	})
	require.NoError(t, err)
	server := role.(*managedServer)
	t.Cleanup(func() { _ = server.Close() })
	require.NoError(t, server.EnsureStarted(context.Background()))

	// Source 1: one bidirectional variable, one ingress variable, one egress
	// variable and an ingress method, with the device account a remote client
	// would hold. Source 2 exists only so the checks can prove one Source
	// cannot reach another.
	first := managedFixture(1, "cred-1", "device", "device-pass-1")
	first.Definition.OPCUA.ServerNodes = []sourcestream.OPCUAServerNode{
		{ID: "temperature", Name: "Temperature", NodeClass: "Variable", DataType: "Double", Direction: "bidirectional"},
		{ID: "sensor", Name: "Sensor", NodeClass: "Variable", DataType: "Double", Direction: "ingress"},
		{ID: "command", Name: "Command", NodeClass: "Variable", DataType: "Double", Direction: "egress"},
		{ID: "reset", Name: "Reset", NodeClass: "Method", DataType: "String", Direction: "ingress"},
	}
	second := managedFixture(2, "cred-2", "device2", "device-pass-2")
	second.Definition.OPCUA.ServerNodes = []sourcestream.OPCUAServerNode{
		{ID: "secret", Name: "Secret", NodeClass: "Variable", DataType: "Double", Direction: "bidirectional"},
	}
	_, err = server.Sync(context.Background(), []sourcestream.ManagedServerSource{first, second})
	require.NoError(t, err)

	// The accounts are installed exactly as the spec describes; read them back
	// from the server rather than duplicating the format by hand.
	require.Equal(t, "source:1:cred-1:device", server.sources[1].username)
	require.Equal(t, "source:2:cred-2:device2", server.sources[2].username)

	// The client identity: a throwaway self-signed certificate whose SAN URI
	// matches the application URI the Node client will present, PEM-encoded
	// the way node-opcua reads it (X.509 plus PKCS#8 key).
	clientCert, clientKey := selfSignedPair(t, "NodeExternalClient", []*url.URL{mustParseURL("urn:tier0:test:node-client")})
	keyDER, err := x509.MarshalPKCS8PrivateKey(clientKey)
	require.NoError(t, err)
	clientCertPath := filepath.Join(t.TempDir(), "client-certificate.pem")
	clientKeyPath := filepath.Join(t.TempDir(), "client-private-key.pem")
	require.NoError(t, os.WriteFile(clientCertPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: clientCert.Raw}), 0o600))
	require.NoError(t, os.WriteFile(clientKeyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600))

	// The server identity the client must pin and trust.
	serverCertPath := filepath.Join(pkiRoot, "managed-server", "certificate.pem")
	require.FileExists(t, serverCertPath)

	nodeID := func(path string) string {
		return fmt.Sprintf("ns=%d;s=%s", server.namespaceID(), path)
	}

	runCtx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	command := exec.CommandContext(runCtx, nodeBin, filepath.Join("testdata", "managed-client.cjs"),
		server.endpointURL(),
		serverCertPath, clientCertPath, clientKeyPath,
		server.sources[1].username, first.Credential.Secret,
		server.sources[2].username, second.Credential.Secret,
		nodeID("source/1/cred-1/$root"), nodeID("source/1/cred-1/temperature"),
		nodeID("source/1/cred-1/sensor"), nodeID("source/1/cred-1/command"),
		nodeID("source/1/cred-1/reset"),
		nodeID("source/2/cred-2/$root"), nodeID("source/2/cred-2/secret"),
	)
	command.Env = append(os.Environ(), "NODE_PATH="+modules)
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	if runErr := command.Run(); runErr != nil {
		t.Fatalf("node probe failed: %v\nstderr: %s\nstdout: %s", runErr, stderr.String(), stdout.String())
	}

	var report struct {
		Results []struct {
			Name   string `json:"name"`
			OK     bool   `json:"ok"`
			Detail string `json:"detail"`
		} `json:"results"`
	}
	// node-opcua writes its own log lines to stdout before the single JSON
	// document the probe prints, so locate the result line explicitly.
	payload := stdout.Bytes()
	if index := bytes.Index(payload, []byte(`{"results":`)); index >= 0 {
		payload = payload[index:]
		if end := bytes.IndexByte(payload, '\n'); end >= 0 {
			payload = payload[:end]
		}
	}
	require.NoError(t, json.Unmarshal(payload, &report), "stdout: %s stderr: %s", stdout.String(), stderr.String())

	byName := map[string]string{}
	for _, result := range report.Results {
		byName[result.Name] = result.Detail
		if !result.OK {
			t.Errorf("check %s failed: %s", result.Name, result.Detail)
		}
	}
	// Every declared check must have run, even the ones that pass silently.
	for _, name := range []string{
		"secure-channel", "create-session", "wrong-password", "read-before-write", "write",
		"read-back", "ingress-write", "egress-write-denied", "browse", "method-call", "cross-source-denied",
	} {
		require.Contains(t, byName, name, "probe did not report %s; stdout: %s", name, stdout.String())
	}
}
