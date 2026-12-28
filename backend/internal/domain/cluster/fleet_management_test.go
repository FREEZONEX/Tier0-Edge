package cluster

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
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
	"golang.org/x/net/proxy"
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

func TestFleetManagementAgentProjection(t *testing.T) {
	for _, broker := range []string{"broker.example", ""} {
		original, err := fleetprotocol.ParseConnectionToken(appendTokenMetadata("edgeNode&1&fixture", tokenMetadata{
			Version: 1, CenterType: "enterprise", SyncMode: syncModeEdgeEdge, ClientID: "edgeNode&1", Password: "fixture", Username: "credential", NodeID: "fn_a",
			HTTPBaseURL: "https://site.example", NetworkBootstrapURL: "https://legacy.example", MqttURL: broker, TopicRoot: defaultTopicRoot,
		}))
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

// 用本地 TLS 服务接收真实签名请求，测试组网拨号只连接该服务。
type bootstrapTestAgent struct {
	fleetRelayAgent
	network fleetprotocol.NetworkStatus
	server  string
}

func (a *bootstrapTestAgent) NetworkStatus(context.Context) (*fleetprotocol.NetworkStatus, error) {
	return &a.network, nil
}

func (a *bootstrapTestAgent) OverlaySOCKSDialer(string, proxy.Dialer) (proxy.ContextDialer, error) {
	return a, nil
}

func (a *bootstrapTestAgent) DialContext(ctx context.Context, network, _ string) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, network, a.server)
}

func TestFleetBootstrapSignedEndpoint(t *testing.T) {
	const origin = "https://100.64.0.1"
	requests := make(chan []byte, 2)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requests <- body
		// 拒绝后不得改用旧回访协议重试。
		http.Error(w, `{"error":{"code":"FLEET_UNAUTHORIZED"}}`, http.StatusForbidden)
	}))
	defer server.Close()
	leaf := filepath.Join(t.TempDir(), "ingress.pem")
	require.NoError(t, os.WriteFile(leaf, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600))
	pin := digest(server.Certificate().RawSubjectPublicKeyInfo)
	ctx := context.WithValue(t.Context(), fleetTLSTargetKey{}, fleetTLSTarget{origin: origin, pin: pin})
	agent := &bootstrapTestAgent{server: server.Listener.Addr().String(), network: fleetprotocol.NetworkStatus{
		Mode: fleetprotocol.NetworkModeTailscale, State: "online", NodeID: "network-node", Addresses: []string{"100.64.0.2"},
	}}
	s := &Service{localAgent: agent, cfg: config.ClusterConf{
		CollaborationEnabled: true, IdentityDir: filepath.Join(t.TempDir(), "identity"),
		NodeAPIBaseURL: "https://edge.example:9443", IngressPort: 9443, IngressTLSCertFile: leaf,
		NetworkSOCKSAuth: true, NetworkSOCKSAddress: "local-test",
	}}
	cloud := fleetprotocol.ConnectionToken{CenterType: "cloud", NetworkMode: fleetprotocol.NetworkModeTailscale, NodeID: "edge", HTTPBaseURL: origin, NetworkBootstrapURL: origin}
	legacy := cloud
	legacy.NetworkBootstrapURL = ""
	enterprise := fleetprotocol.ConnectionToken{CenterType: "enterprise", NetworkMode: fleetprotocol.NetworkModeDirect, NodeID: "edge", HTTPBaseURL: origin}
	plan, err := fleetlink.SelectPlan(fleetlink.WSS, fleetlink.HTTPS, "", false)
	require.NoError(t, err)
	wss := &fleetConnectionSwitch{ManagementTransport: fleetlink.WSS, Channels: plan, CenterID: "center", Challenge: "challenge"}
	for _, tc := range []struct {
		name                        string
		token                       fleetprotocol.ConnectionToken
		job                         *fleetConnectionSwitch
		networkID, endpoint, tlsPin string
	}{
		{"cloud WSS", cloud, wss, agent.network.NodeID, "", pin},
		{"legacy cloud", legacy, &fleetConnectionSwitch{}, agent.network.NodeID, "https://100.64.0.2:9443", pin},
		{"enterprise WSS", enterprise, wss, "", "", ""},
		{"enterprise HTTPS", enterprise, &fleetConnectionSwitch{}, "", s.cfg.NodeAPIBaseURL, pin},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, action := range []string{"register", "verify"} {
				_, err := s.bootstrapConnection(ctx, tc.token, action, tc.networkID, tc.job)
				var peer *fleetPeerError
				require.ErrorAs(t, err, &peer)
				require.Equal(t, http.StatusForbidden, peer.Status)
				require.Len(t, requests, 1)
				body := <-requests
				require.Contains(t, string(body), `"endpoint":"`+tc.endpoint+`"`)
				var req FleetConnectionBootstrapRequest
				require.NoError(t, json.Unmarshal(body, &req))
				require.Equal(t, action, req.Action)
				require.Equal(t, tc.job.ManagementTransport, req.Proof.ManagementTransport)
				require.Equal(t, tc.networkID, req.Proof.NetworkNodeID)
				require.Equal(t, tc.tlsPin, req.Proof.TLSFingerprint)
				key, err := base64.RawURLEncoding.DecodeString(req.Proof.PublicKey)
				require.NoError(t, err)
				signature, err := base64.RawURLEncoding.DecodeString(req.Signature)
				require.NoError(t, err)
				require.True(t, ed25519.Verify(key, req.Proof.SigningBytes(action), signature))
			}
		})
	}

	_, err = s.bootstrapConnection(ctx, cloud, "register", "", wss)
	require.ErrorIs(t, err, ErrInvalid)
	agent.network.Addresses = []string{"fd7a:115c:a1e0::2"}
	_, err = s.bootstrapConnection(ctx, cloud, "verify", agent.network.NodeID, wss)
	var peer *fleetPeerError
	require.ErrorAs(t, err, &peer)
	require.Len(t, requests, 1)
	require.Contains(t, string(<-requests), `"endpoint":""`)
	s.cfg.IngressTLSCertFile = ""
	_, err = s.bootstrapConnection(ctx, cloud, "register", agent.network.NodeID, wss)
	require.ErrorIs(t, err, ErrInvalid)
	require.Empty(t, requests)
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
		header := storageJSON(map[string]string{"alg": "EdDSA", "typ": "JWT", "kid": digest(ed25519.PrivateKey(key).Public().(ed25519.PublicKey))})
		encode := base64.RawURLEncoding.EncodeToString
		signed := encode(header) + "." + encode(storageJSON(claims))
		req.Token = signed + "." + encode(ed25519.Sign(key, []byte(signed)))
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

func TestEdgeRejectsCenterOnlyScopes(t *testing.T) {
	s := &Service{cfg: config.ClusterConf{CollaborationEnabled: true, IdentityDir: t.TempDir()}}
	for _, scope := range []string{"storage.definition", "storage.target", "alarms.ingest", FleetHeartbeatScope} {
		_, err := s.VerifyFleetServiceToken(t.Context(), "", scope, "node")
		require.ErrorIs(t, err, ErrUnauthorized, scope)
	}
	entries, err := os.ReadDir(s.cfg.IdentityDir)
	require.NoError(t, err)
	require.Empty(t, entries, "center requests must be refused before loading or creating a node identity")
}
