package cluster

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"backend/internal/config"
	"backend/internal/domain/unsv2"
	"backend/internal/fleetlink"
	"backend/internal/fleetprotocol"
	"backend/internal/repo"
	"backend/internal/runtimeenv"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// 心跳需在序列化后仍能区分无容器清单、采集不完整和最后一个容器已移除。
func TestFleetHeartbeatRuntimeInventory(t *testing.T) {
	t.Setenv("TIER0_RUNTIME_MODE", runtimeenv.Docker)
	now := time.Now()
	report := func(snapshot fleetprotocol.ContainerSnapshot) *fleetlink.RuntimeSummary {
		t.Helper()
		raw, err := json.Marshal(fleetlink.Status{
			Heartbeat:  fleetlink.Heartbeat{AgentVersion: "1", ProtocolVersion: "1"},
			ObservedAt: now.UnixMilli(), Runtime: heartbeatRuntime(snapshot),
		})
		require.NoError(t, err)
		got, err := fleetlink.DecodeStatus(raw, now)
		require.NoError(t, err)
		return got.Runtime
	}
	full := fleetprotocol.ContainerSnapshot{Containers: []fleetprotocol.Summary{{State: "running"}, {State: "exited"}}}
	require.Equal(t, &fleetlink.RuntimeSummary{Total: 2, Running: 1, Unhealthy: 1}, report(full))
	require.Equal(t, &fleetlink.RuntimeSummary{}, report(fleetprotocol.ContainerSnapshot{}))
	full.Partial = true
	require.Nil(t, report(full))
	t.Setenv("TIER0_RUNTIME_MODE", runtimeenv.Native)
	require.Nil(t, report(fleetprotocol.ContainerSnapshot{}))
}

func TestFleetManagementPolicy(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	p := FleetEnrollmentProof{NodeID: "edge", InstallationID: "installation", PublicKey: "client", ManagementTransport: "auto"}
	s := &Service{}
	var node repo.FleetCollaborationNode
	r := fleetCenterRegistration{CenterID: "center"}
	require.NoError(t, s.negotiateManagement("prepare", p, node, &r, priv))
	require.Equal(t, fleetlink.WSS, r.ManagementTransport)
	require.Equal(t, fleetlink.WSS, r.Channels.Report)
	require.Equal(t, fleetlink.WSS, r.Channels.Data)
	require.NotEmpty(t, r.Challenge)
	old := p
	old.ManagementTransport = ""
	require.ErrorIs(t, s.negotiateManagement("register", old, node, &r, priv), ErrUnauthorized)
	p.Challenge, p.CenterID, p.ManagementTransport, p.Channels = r.Challenge, r.CenterID, r.ManagementTransport, r.Channels
	require.NoError(t, s.negotiateManagement("register", p, node, &r, priv))
	tampered := p
	tampered.DataTransport = fleetlink.HTTPS
	tampered.Channels.Data = fleetlink.HTTPS
	require.ErrorIs(t, s.negotiateManagement("register", tampered, node, &r, priv), ErrUnauthorized)
	s.cfg.ManagementMQTTURL = "wss://broker.example/mqtt"
	require.ErrorIs(t, s.negotiateManagement("register", p, node, &r, priv), ErrUnauthorized)
	s.cfg.ManagementMQTTURL = ""
	wrong := p
	wrong.InstallationID = "other"
	require.ErrorIs(t, s.negotiateManagement("register", wrong, node, &r, priv), ErrUnauthorized)
	wrong = p
	wrong.CenterID = "other"
	require.ErrorIs(t, s.negotiateManagement("register", wrong, node, &r, priv), ErrUnauthorized)
	wrong = p
	wrong.Challenge = "0.bad"
	require.ErrorIs(t, s.negotiateManagement("register", wrong, node, &r, priv), ErrUnauthorized)
	node.RegistrationStatus = "registered"
	node.ManagementTransport = fleetlink.WSS
	s.cfg.ManagementTransport = "https"
	require.ErrorIs(t, s.negotiateManagement("register", old, node, &r, priv), ErrUnauthorized)
	require.ErrorIs(t, s.negotiateManagement("verify", old, node, &r, priv), ErrUnauthorized)
	s.cfg.ManagementTransport = fleetlink.MQTT
	s.cfg.ManagementMQTTURL = "mqtts://broker.example:8883"
	require.ErrorIs(t, s.negotiateManagement("prepare", p, node, &r, priv), ErrUnauthorized)
	node.ManagementTransport = ""
	p.ManagementTransport = "auto"
	require.NoError(t, s.negotiateManagement("prepare", p, node, &r, priv))
	require.Equal(t, "mqtt5", r.ManagementTransport)
	require.False(t, s.legacyCallbackAllowed())
	require.False(t, s.legacyEnrollmentAllowed())
	s.cfg.ManagementTransport = "https"
	require.NoError(t, s.negotiateManagement("prepare", old, node, &r, priv))
	require.True(t, s.legacyEnrollmentAllowed())
}

func TestFleetManagementAgentProjection(t *testing.T) {
	s := &Service{cfg: config.ClusterConf{ExternalHTTPBaseURL: "https://site.example", ExternalMqttBrokerHost: "broker.example", NetworkBootstrapURL: "https://legacy.example"}}
	for _, broker := range []string{"broker.example", ""} {
		s.cfg.ExternalMqttBrokerHost = broker
		original, err := fleetprotocol.ParseConnectionToken(s.edgeToken(repo.ConnectClient{ClientID: "edgeNode&1", Username: "credential", Password: "fixture"}, repo.FleetNode{FleetNodeID: "fn_a"}))
		require.NoError(t, err)
		raw, err := original.BackendManagedToken()
		require.NoError(t, err)
		agent, err := fleetprotocol.ParseConnectionToken(raw)
		require.NoError(t, err)
		require.Empty(t, agent.BrokerURLs())
		require.Empty(t, agent.NetworkBootstrapURL)
		require.Equal(t, original.HTTPBaseURL, agent.FleetBootstrapURL)
		require.Equal(t, original.NodeID, agent.NodeID)
		require.Equal(t, original.Username, agent.Username)
		require.Equal(t, original.ClientID, agent.ClientID)
	}
}

func TestCloudSessionUsesNegotiatedStorage(t *testing.T) {
	s := &Service{}
	c := storageConnection{CenterType: "cloud"}
	require.True(t, validStorageChannels(c))
	require.Equal(t, fleetlink.HTTPS, s.storageTransport(c).name)
	s.cfg.DataTransport = fleetlink.WSS
	require.Equal(t, fleetlink.HTTPS, s.storageTransport(c).name, "legacy cloud has no authenticated v2 endpoint")
	c.ManagementTransport = fleetlink.WSS
	require.False(t, validStorageChannels(c))
	_, err := s.callStorageConnection(t.Context(), c, "storage.definition", "node", struct{}{})
	require.ErrorIs(t, err, ErrUnauthorized)
	p, err := fleetlink.SelectPlan(fleetlink.WSS, "auto", "wss://reports.example/mqtt", false)
	require.NoError(t, err)
	c.Channels = p
	require.True(t, validStorageChannels(c))
	s.cfg.DataTransport = "auto"
	require.Equal(t, fleetlink.WSS, s.storageTransport(c).name)
	s.cfg.DataTransport = fleetlink.HTTPS
	require.Equal(t, fleetlink.HTTPS, s.storageTransport(c).name)
	s.cfg.DataTransport = "auto"
	c.Channels.Data = fleetlink.HTTPS
	require.Equal(t, fleetlink.HTTPS, s.storageTransport(c).name)
	require.Equal(t, fleetlink.MQTT, c.Channels.Report)
	c.ManagementTransport = ""
	require.False(t, validStorageChannels(c))
	c.ManagementTransport = fleetlink.WSS
	c.Channels.External = true
	c.Channels.BrokerURL = ""
	require.False(t, validStorageChannels(c))
}

func TestFleetManagementWhitelistedRoutes(t *testing.T) {
	for _, req := range []fleetlink.Request{
		{Scope: "runtime.execute", Resource: "node", Headers: map[string]string{"Cookie": "session"}},
		{Scope: "controls.invoke", Resource: "pump", Headers: map[string]string{"Authorization": "Bearer invalid"}},
		{Scope: "controls.invoke", Resource: "pump", Headers: map[string]string{"Idempotency-Key": "ok\r\nX-API-Key: invalid"}},
		{Scope: "controls.invoke", Resource: "../other"},
		{Scope: "storage.target", Resource: "node"},
		{Scope: "alarms.ingest", Resource: "node"},
		{Scope: "terminal", Resource: "node"},
		{Scope: "https://edge.example", Resource: "node"},
	} {
		req.Body = []byte("{}")
		_, err := managementPath(req)
		require.Error(t, err, req.Scope)
	}
	path, err := managementPath(fleetlink.Request{Scope: "controls.invoke", Resource: "pump", Body: []byte("{}"), Headers: map[string]string{"Idempotency-Key": "a"}})
	require.NoError(t, err)
	require.Equal(t, "/openapi/v1/controls/pump/invoke", path)
	_, err = decodeFleetReply(path, 409, []byte(`{"code":409,"error":{"code":"VERSION_CONFLICT"},"data":{"currentRevision":42}}`), false)
	var conflict *FleetRevisionConflict
	require.ErrorAs(t, err, &conflict)
	require.Equal(t, int64(42), conflict.CurrentRevision)
}

func TestFleetManagementExecutionFenceAndDurableReceipt(t *testing.T) {
	store, s := newTestCluster(t)
	ctx := t.Context()
	dir := t.TempDir()
	s.cfg = config.ClusterConf{CollaborationEnabled: true, IdentityDir: filepath.Join(dir, "edge")}
	center := &Service{cfg: config.ClusterConf{CollaborationEnabled: true, IdentityDir: filepath.Join(dir, "center")}}
	edgeID, err := s.installationID()
	require.NoError(t, err)
	signer, err := center.fleetIdentity()
	require.NoError(t, err)
	key, err := base64.RawURLEncoding.DecodeString(signer.PrivateKey)
	require.NoError(t, err)
	b := fleetlink.Binding{Center: signer.InstallationID, Installation: edgeID, Node: "fn_fixture", Mode: "wss", Registered: 1}
	pub := base64.RawURLEncoding.EncodeToString(ed25519.PrivateKey(key).Public().(ed25519.PublicKey))
	binding := fleetCenterRegistration{CenterType: "enterprise", CenterPublicKey: pub, CenterID: b.Center, NodeID: b.Node, ManagementTransport: b.Mode, RegisteredAt: b.Registered}
	require.NoError(t, writeFleetState(s.cfg.IdentityDir, "connection.json", binding))
	job := fleetConnectionSwitch{CenterID: b.Center, CenterPublicKey: pub, NodeID: b.Node, ManagementTransport: b.Mode, State: "verification"}
	save := func(state string) {
		job.State = state
		require.NoError(t, writeFleetState(s.cfg.IdentityDir, "connection-switch.json", job))
	}
	save("verification")
	s.localAgent = &fakeFleetAgent{status: &fleetprotocol.AgentStatus{Configured: true, FleetNodeID: b.Node}}
	var actions, accepts atomic.Int32
	s.BindFleetExecution(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		actions.Add(1)
		if r.URL.Path != "/api/node/v1/fleet/execution/infrastructure/restart" {
			http.Error(w, "wrong route", 404)
			return
		}
		_, _ = io.WriteString(w, `{"code":200,"data":{"operationId":"redacted-receipt"}}`)
	}))
	id := uuid.NewString()
	req := fleetlink.Request{Scope: "infrastructure.restart", Resource: "container", Body: []byte(`{"resourceId":"container","payload":{"operation":"container.restart","operationID":"restart-1","containerID":"container"}}`)}
	now := time.Now().Unix()
	claims := FleetServiceClaims{SessionID: "active", Issuer: b.Center, Audience: b.Installation, Subject: "center:" + b.Center, Scope: req.Scope, ResourceID: req.Resource, IssuedAt: now, ExpiresAt: now + 60, TokenID: id}
	sign := func() {
		claims.RequestHash = operationDigest(req, claims)
		req.Token, err = center.signFleetToken(claims)
		require.NoError(t, err)
	}
	sign()
	_, err = s.VerifyFleetServiceToken(ctx, req.Token, req.Scope, req.Resource)
	require.ErrorIs(t, err, ErrUnauthorized, "the HTTPS callback cannot bypass the link")
	call := func() fleetlink.Result {
		return s.executeManagement(ctx, b, "active", id, req, func() { accepts.Add(1) })
	}
	require.Equal(t, 403, call().Status, "verification permits capability discovery only")
	save("ready")
	no := false
	_, err = s.SaveFleetAccess(ctx, FleetAccessRequest{AllowControl: &no})
	require.NoError(t, err)
	require.Equal(t, 403, call().Status)
	yes := true
	_, err = s.SaveFleetAccess(ctx, FleetAccessRequest{AllowControl: &yes, ExpectedRevision: 1})
	require.NoError(t, err)
	claims.ExpiresAt = now - 1
	sign()
	require.Equal(t, 403, call().Status)
	claims.ExpiresAt = now + 60
	sign()
	exp, cancel := context.WithCancel(ctx)
	cancel()
	require.Equal(t, 403, s.executeManagement(exp, b, "active", id, req, func() {}).Status)
	require.Zero(t, actions.Load())
	require.Equal(t, 403, s.executeManagement(ctx, b, "old-session", id, req, func() {}).Status)
	req.ReceiptOnly = true
	sign()
	require.Equal(t, 503, call().Status)
	require.Zero(t, actions.Load())
	req.ReceiptOnly = false
	sign()
	first := call()
	require.Equal(t, 200, first.Status)
	// Load a fresh service over the same installation and DB. The previous
	// accepted write is never repeated, even after all in-memory state is lost.
	previous := s
	s = &Service{cfg: previous.cfg, localAgent: previous.localAgent, fleetRepo: repo.NewFleetRepo(ctx)}
	s.BindFleetExecution(*previous.fleetExecution.Load())
	require.Equal(t, first, call())
	id = uuid.NewString()
	claims.TokenID = id
	req.ReceiptOnly = true
	sign()
	require.Equal(t, first, call())
	req.ReceiptOnly = false
	sign()
	require.Equal(t, first, call())
	receiptID := func(key string) string { return uuid.NewSHA1(uuid.NameSpaceURL, []byte("fleet/restart/"+key)).String() }
	var stored []byte
	require.NoError(t, store.CommonDB().Raw("SELECT response FROM fleet_management_receipt WHERE operation_id=?", receiptID("restart-1")).Row().Scan(&stored))
	require.NotContains(t, string(stored), "redacted-receipt")
	require.NotContains(t, string(stored), req.Token)
	req.Body = []byte(`{"resourceId":"container","payload":{"operationID":"restart-1","changed":true}}`)
	require.Equal(t, 403, call().Status)
	sign()
	require.Equal(t, 409, call().Status)
	req.Body = []byte(`{"resourceId":"container","payload":{"operation":"container.restart","operationID":"restart-2","containerID":"container"}}`)
	id = uuid.NewString()
	claims.TokenID = id
	sign()
	ok, _, err := s.fleetRepo.ClaimManagementOperation(ctx, b.Center, b.Installation, receiptID("restart-2"), operationDigest(req, claims), time.Now().Add(time.Minute).UnixMilli())
	require.NoError(t, err)
	require.True(t, ok)
	unknown := call()
	require.Equal(t, 503, unknown.Status)
	require.Contains(t, string(unknown.Body), unsv2.RuntimeResultUnavailable)
	require.Equal(t, int32(1), actions.Load())
	require.Equal(t, int32(1), accepts.Load())
	save("cancelled")
	require.Equal(t, 403, call().Status)
	require.NoError(t, os.Remove(filepath.Join(s.cfg.IdentityDir, "connection-switch.json")))
	require.Equal(t, 403, call().Status)
}
