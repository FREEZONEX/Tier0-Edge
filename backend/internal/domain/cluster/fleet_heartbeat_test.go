package cluster

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"backend/internal/config"
	"backend/internal/fleetprotocol"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEdgeSourcePushDestinationUsesCurrentCloudIdentity(t *testing.T) {
	directory := t.TempDir()
	service := &Service{cfg: config.ClusterConf{IdentityDir: directory}}
	connection := storageConnection{CenterType: "cloud", CenterID: "center", NodeID: "node",
		CenterURL: "https://api.fixture.invalid", BusinessEndpoint: "https://untrusted.fixture.invalid"}
	write := func() { require.NoError(t, writeFleetState(directory, "connection.json", connection)) }
	_, err := service.EdgeSourcePushDestination(context.Background(), "center:center")
	require.Error(t, err, "unbound installation has no destination")
	write()
	endpoint, err := service.EdgeSourcePushDestination(context.Background(), "center:center")
	require.NoError(t, err)
	require.Equal(t, "https://api.fixture.invalid/api/node/v1/fleet/edge-source/events", endpoint)
	_, err = service.EdgeSourcePushDestination(context.Background(), "center:other")
	require.Error(t, err)
	job := fleetConnectionSwitch{CenterID: "center", NodeID: "node", State: "cancelled"}
	require.NoError(t, writeFleetState(directory, "connection-switch.json", job))
	_, err = service.EdgeSourcePushDestination(context.Background(), "center:center")
	require.Error(t, err, "cancelled identity must stop delivery")
	job.State = "ready"
	require.NoError(t, writeFleetState(directory, "connection-switch.json", job))
	_, err = service.EdgeSourcePushDestination(context.Background(), "center:center")
	require.NoError(t, err)
	for _, origin := range []string{"http://fixture.invalid", "https://user@fixture.invalid", "https://fixture.invalid/path", "https://fixture.invalid?secret=value"} {
		connection.CenterURL = origin
		write()
		_, err = service.EdgeSourcePushDestination(context.Background(), "center:center")
		require.Error(t, err, origin)
	}
	connection.CenterURL, connection.CenterType = "https://api.fixture.invalid", "enterprise"
	write()
	_, err = service.EdgeSourcePushDestination(context.Background(), "center:center")
	require.Error(t, err, "Enterprise peer continues to use existing polling")
}

func TestReportFleetHeartbeatUsesRegisteredHTTPSConnection(t *testing.T) {
	const nodeID = "fn_heartbeat"
	agent := &fakeFleetAgent{status: &fleetprotocol.AgentStatus{
		Version: "3.0.0", ProtocolVersion: "1.0", Configured: true, FleetNodeID: nodeID,
		Host: fleetprotocol.HostSnapshot{OS: "linux", Arch: "amd64"},
	}}
	dir := filepath.Join(t.TempDir(), "fleet")
	s := &Service{cfg: config.ClusterConf{CollaborationEnabled: true, IdentityDir: dir}, localAgent: agent}
	identity, err := s.fleetIdentity()
	require.NoError(t, err)
	privateKey, err := base64.RawURLEncoding.DecodeString(identity.PrivateKey)
	require.NoError(t, err)
	installationKey := ed25519.PrivateKey(privateKey).Public().(ed25519.PublicKey)
	var exchanges, heartbeats atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		switch r.URL.Path {
		case "/api/node/v1/fleet/execution/tokens/exchange":
			exchanges.Add(1)
			var req FleetExchangeRequest
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			assert.Equal(t, nodeID, req.Proof.NodeID)
			assert.Equal(t, FleetHeartbeatScope, req.Proof.Scope)
			assert.Equal(t, "node", req.Proof.ResourceID)
			body, err := json.Marshal(req.Proof)
			assert.NoError(t, err)
			signature, err := base64.RawURLEncoding.DecodeString(req.Signature)
			assert.NoError(t, err)
			assert.True(t, ed25519.Verify(installationKey, append([]byte("POST "+r.URL.Path+"\n"), body...), signature))
			_, _ = w.Write([]byte(`{"code":200,"data":{"token":"heartbeat-token","expiresAt":4102444800000}}`))
		case "/api/node/v1/fleet/execution/infrastructure/heartbeat":
			heartbeats.Add(1)
			assert.Equal(t, "Bearer heartbeat-token", r.Header.Get("Authorization"))
			var req struct {
				ResourceID string         `json:"resourceId"`
				Payload    fleetHeartbeat `json:"payload"`
			}
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			assert.Equal(t, "node", req.ResourceID)
			assert.Equal(t, fleetHeartbeat{AgentVersion: "3.0.0", ProtocolVersion: "1.0", OS: "linux", Arch: "amd64"}, req.Payload)
			_, _ = w.Write([]byte(`{"code":200,"data":{"accepted":true}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	s.cfg.TLSCAFile = filepath.Join(dir, "center.pem")
	require.NoError(t, os.WriteFile(s.cfg.TLSCAFile, pem.EncodeToMemory(&pem.Block{
		Type: "CERTIFICATE", Bytes: server.Certificate().Raw,
	}), 0600))
	require.NoError(t, writeFleetState(dir, "connection.json", storageConnection{
		CenterType: "enterprise", CenterID: "center", CenterURL: server.URL, NodeID: nodeID,
		CenterTLSFingerprint: digest(server.Certificate().RawSubjectPublicKeyInfo),
	}))
	job := fleetConnectionSwitch{CenterID: "center", NodeID: nodeID, State: "ready"}
	require.NoError(t, writeFleetState(dir, "connection-switch.json", job))

	require.NoError(t, s.reportFleetHeartbeat(t.Context()))
	require.NoError(t, s.reportFleetHeartbeat(t.Context()))
	require.EqualValues(t, 1, exchanges.Load())
	require.EqualValues(t, 2, heartbeats.Load())

	desired := false
	agent.status.DesiredConnected = &desired
	require.NoError(t, s.reportFleetHeartbeat(t.Context()))
	desired = true
	agent.status.ConnectionState = fleetprotocol.ConnectionStandby
	require.NoError(t, s.reportFleetHeartbeat(t.Context()))
	agent.status.ConnectionState = fleetprotocol.ConnectionDisconnected
	job.State = "cancelled"
	require.NoError(t, writeFleetState(dir, "connection-switch.json", job))
	require.NoError(t, s.reportFleetHeartbeat(t.Context()))
	require.EqualValues(t, 2, heartbeats.Load())
}
