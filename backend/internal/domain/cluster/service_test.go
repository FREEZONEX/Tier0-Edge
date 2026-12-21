// service_test.go 覆盖 cluster Service 核心方法：
// 令牌签发（CreateToken）、握手（Handshake）、节点列表（ListNodes/ListScopes/
// ListOutbox）与纯函数（isConnectNodeStale/edgeToken/normalizeCoordinator）。
// 正常路径：合法令牌创建并持久化、握手使节点上线并返回协议信息、
//
//	新鲜在线节点保持在线、空列表返回空。
//
// 异常情况：空/超长名称、超长描述、非法 JSON capabilities、非法令牌、
//
//	心跳超时的在线节点被标记离线。
//
// fleet agent 交互分支（ConfigureCurrentConnection/CurrentNode 等）依赖真实
// fleet agent 进程，仅覆盖未配置与错误分支，见 local_agent_test.go。
package cluster

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"backend/internal/config"
	"backend/internal/fleetprotocol"
	"backend/internal/repo"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEdgeToken(t *testing.T) {
	s := &Service{cfg: config.ClusterConf{
		ExternalHTTPBaseURL:    "https://c.example.com",
		ExternalMqttBrokerHost: "mqtt.example.com",
	}}
	client := repo.ConnectClient{ClientID: "c1", Password: "p1", Username: "u1", Name: "edge-1"}
	node := repo.FleetNode{FleetNodeID: "fn_x", Name: "edge-1"}
	token := s.edgeToken(client, node)
	require.NotEmpty(t, token)
	parsed, err := parseSyncToken(token)
	require.NoError(t, err)
	assert.Equal(t, "c1", parsed.MqttAuthID)
	assert.Equal(t, "p1", parsed.SignedPassword)
	assert.Equal(t, "fn_x", parsed.EdgeNodeID)
	assert.Equal(t, "edge-1", parsed.EdgeNodeName)
	assert.Equal(t, syncModeEdgeEdge, parsed.SyncMode)
	assert.Equal(t, "https://c.example.com", parsed.HTTPBaseURL)
	assert.Equal(t, "ssl://mqtt.example.com:8883", parsed.MqttURL)

	assert.Equal(t, "", s.edgeToken(repo.ConnectClient{ClientID: "  ", Password: "p"}, node))
	assert.Equal(t, "", s.edgeToken(repo.ConnectClient{ClientID: "c", Password: " "}, node))
}

func TestManagedFleetTokenUsesDedicatedHTTPS(t *testing.T) {
	s := &Service{cfg: config.ClusterConf{
		ExternalHTTPBaseURL:    "https://center-ui.example.com",
		NodeAPIBaseURL:         "https://center.vpn.example.com:38443",
		IngressTLSKeyFile:      "/app/fleet-tls/tls.key",
		NetworkBootstrapURL:    "https://legacy-network.example.com",
		ExternalMqttBrokerHost: "mqtt.example.com",
	}}
	client := repo.ConnectClient{ClientID: "c1", Password: "p1", Username: "u1"}
	node := repo.FleetNode{FleetNodeID: "fn_x"}
	token, err := fleetprotocol.ParseConnectionToken(s.edgeToken(client, node))
	require.NoError(t, err)
	require.Equal(t, fleetprotocol.NetworkModeDirect, token.NetworkMode)
	require.Equal(t, s.cfg.NodeAPIBaseURL, token.FleetBootstrapURL)
	require.Equal(t, s.cfg.ExternalHTTPBaseURL, token.HTTPBaseURL)
	require.Empty(t, token.NetworkBootstrapURL)
	require.Empty(t, token.BrokerURLs())
}

func TestManagedFleetGatewayRetainsSignedEndpointAndPin(t *testing.T) {
	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()
	leaf := filepath.Join(t.TempDir(), "gateway.crt")
	require.NoError(t, os.WriteFile(leaf, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600))
	s := &Service{cfg: config.ClusterConf{
		ExternalHTTPBaseURL: "https://ui.example.com", NodeAPIBaseURL: "https://peer.example.com:38443",
		IngressProtocol: "http", IngressTLSCertFile: leaf, IngressPort: 9080,
	}}
	token, err := fleetprotocol.ParseConnectionToken(s.edgeToken(repo.ConnectClient{ClientID: "c1", Password: "p1", Username: "u1"}, repo.FleetNode{FleetNodeID: "fn_x"}))
	require.NoError(t, err)
	require.Equal(t, "https://peer.example.com:38443", token.FleetBootstrapURL)
	endpoint, pin, err := s.connectionEndpointForMode(context.Background(), fleetprotocol.NetworkModeDirect)
	require.NoError(t, err)
	require.Equal(t, "https://peer.example.com:38443", endpoint)
	require.Equal(t, digest(server.Certificate().RawSubjectPublicKeyInfo), pin)
	ctx := context.WithValue(context.Background(), fleetTLSTargetKey{}, fleetTLSTarget{origin: endpoint, pin: pin})
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	require.NoError(t, s.pinFleetEndpointTLS(ctx, endpoint, cfg))
	require.False(t, cfg.InsecureSkipVerify)
	require.NotNil(t, cfg.VerifyConnection)
}

func TestManagedFleetTLSRequiresPKIAndRegisteredKey(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	pin := digest(server.Certificate().RawSubjectPublicKeyInfo)
	trusted := server.Client().Transport.(*http.Transport).TLSClientConfig
	for _, tc := range []struct {
		name       string
		config     *tls.Config
		pin        string
		shouldPass bool
	}{
		{"trusted CA and pin", trusted.Clone(), pin, true},
		{"trusted CA but wrong pin", trusted.Clone(), strings.Repeat("0", 64), false},
		{"valid pin but untrusted cert", &tls.Config{MinVersion: tls.VersionTLS12}, pin, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setFleetTLSPin(tc.config, tc.pin, true)
			client := &http.Client{Transport: &http.Transport{TLSClientConfig: tc.config}, Timeout: 5 * time.Second}
			defer client.CloseIdleConnections()
			response, err := client.Get(server.URL)
			if tc.shouldPass {
				require.NoError(t, err)
				require.NoError(t, response.Body.Close())
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestProgramCloudDeliveryErrorClassification(t *testing.T) {
	for _, tc := range []struct {
		status     int
		code, want string
	}{
		{403, "FORBIDDEN", "STREAM_OUTPUT_NODE_DENIED"},
		{403, "STREAM_OUTPUT_NODE_DENIED", "STREAM_OUTPUT_NODE_DENIED"},
		{403, "STREAM_OUTPUT_TARGET_DENIED", "STREAM_OUTPUT_TARGET_DENIED"},
		{503, "private driver failure", "CLOUD_OUTPUT_UNAVAILABLE"},
	} {
		require.Equal(t, tc.want, programCloudDeliveryError(&fleetPeerError{Status: tc.status, Code: tc.code}))
	}
}

func TestReconcileLicenseRuntime_NilService(t *testing.T) {
	var s *Service
	s.ReconcileLicenseRuntime()
}

func TestReconcileLicenseRuntime_NoFleet(t *testing.T) {
	s := &Service{}
	s.ReconcileLicenseRuntime()
}

func TestClusterErrors(t *testing.T) {
	assert.EqualError(t, ErrInvalid, "invalid cluster request")
	assert.Equal(t, "FLEET_UNS_SCOPE_REVISION_CONFLICT", ErrScopeRevisionConflict.Error())
	assert.Equal(t, "FLEET_ACCOUNT_ASSIGNMENT_REVISION_CONFLICT", ErrAccountRevisionConflict.Error())
	assert.Equal(t, "FLEET_ACCOUNT_NOT_ASSIGNABLE", ErrAccountNotAssignable.Error())
	assert.Equal(t, "FLEET_NODE_QUOTA_EXCEEDED", ErrFleetNodeQuotaExceeded.Error())
	assert.Equal(t, "FLEET_NODE_ONLINE", ErrFleetNodeOnline.Error())
	assert.Equal(t, "cluster host cannot connect as child", ErrHostCannotConnect.Error())
}

// 验证新授权默认关闭、旧请求保留值与版本冲突不覆盖已生效配置。
func TestFleetControlAccessRevisionAndLegacyRequests(t *testing.T) {
	require.ErrorIs(t, &fleetPeerError{Status: 403, Code: "EDGE_CONTROL_DISABLED"}, ErrFleetControlNotAllowed)
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0700))
	s := &Service{cfg: config.ClusterConf{IdentityDir: dir}}
	access, err := s.FleetAccess()
	require.NoError(t, err)
	require.False(t, access.AllowControl)
	require.ErrorIs(t, s.CheckFleetControlAccess(), ErrFleetControlNotAllowed)
	path := filepath.Join(dir, "remote-access.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"allowSSH":true,"allowMetadataWrite":false,"revision":7}`), 0600))
	access, err = s.FleetAccess()
	require.NoError(t, err)
	require.False(t, access.AllowControl)
	enabled := true
	access, err = s.SaveFleetAccess(context.Background(), FleetAccessRequest{AllowSSH: true, AllowMetadataWrite: false, AllowControl: &enabled, ExpectedRevision: 7})
	require.NoError(t, err)
	require.EqualValues(t, 8, access.Revision)
	require.NoError(t, s.CheckFleetControlAccess())
	var legacy FleetAccessRequest
	require.NoError(t, json.Unmarshal([]byte(`{"allowSSH":false,"allowMetadataWrite":true,"expectedRevision":8}`), &legacy))
	access, err = s.SaveFleetAccess(context.Background(), legacy)
	require.NoError(t, err)
	require.True(t, access.AllowControl, "旧客户端省略字段不能撤销新授权")
	require.False(t, access.AllowSSH)
	require.True(t, access.AllowMetadataWrite)
	disabled := false
	_, err = s.SaveFleetAccess(context.Background(), FleetAccessRequest{AllowControl: &disabled, ExpectedRevision: 8})
	var conflict *FleetRevisionConflict
	require.ErrorAs(t, err, &conflict)
	require.EqualValues(t, 9, conflict.CurrentRevision)
	require.NoError(t, s.CheckFleetControlAccess())
	access, err = s.SaveFleetAccess(context.Background(), FleetAccessRequest{AllowControl: &disabled, ExpectedRevision: 9})
	require.NoError(t, err)
	require.False(t, access.AllowControl)
	require.ErrorIs(t, s.CheckFleetControlAccess(), ErrFleetControlNotAllowed)
	st, err := os.Stat(path)
	require.NoError(t, err)
	require.Zero(t, st.Mode().Perm()&0077)
	require.NoError(t, os.WriteFile(path, []byte(`broken`), 0600))
	require.Error(t, s.CheckFleetControlAccess(), "配置损坏时失败关闭")
}

func TestEdgeFleetSSHDefaultsIgnoreRetainedSwitch(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0700))
	s := &Service{cfg: config.ClusterConf{IdentityDir: dir}}
	access, err := s.FleetAccess()
	require.NoError(t, err)
	require.True(t, access.AllowSSH)
	path := filepath.Join(dir, "remote-access.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"allowSSH":false,"allowControl":false,"allowMetadataWrite":false,"revision":4}`), 0600))
	access, err = s.FleetAccess()
	require.NoError(t, err)
	require.True(t, access.AllowSSH, "the hidden Edge SSH switch must not retain a false gate")
	require.False(t, access.AllowControl)
	require.False(t, access.AllowMetadataWrite)
	require.ErrorIs(t, s.CheckFleetControlAccess(), ErrFleetControlNotAllowed)
	access, err = s.SaveFleetAccess(context.Background(), FleetAccessRequest{AllowSSH: false, AllowMetadataWrite: false, ExpectedRevision: 4})
	require.NoError(t, err)
	require.True(t, access.AllowSSH)
	require.EqualValues(t, 5, access.Revision)
	require.False(t, access.AllowControl)
	require.False(t, access.AllowMetadataWrite)
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var saved FleetAccess
	require.NoError(t, json.Unmarshal(raw, &saved))
	require.True(t, saved.AllowSSH)
	require.NoError(t, os.WriteFile(path, []byte(`broken`), 0600))
	require.Error(t, s.CheckFleetControlAccess(), "other Edge permissions must still fail closed")
}

// 按已保存中心隔离同步状态，旧中心队列、目标及错误必须原样保留。
func TestFleetStorageDeliveryDestinationIsolation(t *testing.T) {
	_, s := newTestCluster(t)
	ctx := context.Background()
	s.cfg.IdentityDir = t.TempDir()
	path := filepath.Join(s.cfg.IdentityDir, "connection.json")
	writeConnection := func(center string) {
		raw, err := json.Marshal(storageConnection{NodeID: "edge-fixture", CenterID: center, CenterURL: "https://fixture.invalid"})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, raw, 0600))
	}
	writeConnection("center-current")
	// A policy and candidate registration for the old center must not select counters.
	require.NoError(t, repo.SaveGlobalStorage(ctx, repo.GlobalStoragePolicy{ID: "edge", Mode: "both", Revision: 1, CenterID: "center-old", UpdatedAt: 1}))
	require.NoError(t, os.WriteFile(filepath.Join(s.cfg.IdentityDir, "pending-registration.json"), []byte(`{"centerId":"center-candidate"}`), 0600))
	rows := []struct{ id, center, status, failure string }{
		{"current-done", "center-current", "done", ""},
		{"current-pending", "center-current", "pending", ""},
		{"old-failed", "center-old", "pending", "CENTER_COMMIT_NOT_CONFIRMED"},
		{"old-done", "center-old", "done", ""},
		{"legacy-unknown", "", "pending", ""},
	}
	for _, row := range rows {
		payload := `{"policy":{"centerId":"` + row.center + `","targetCollectionId":"original-` + row.id + `"}}`
		require.NoError(t, repo.GetUnsConn(ctx).Exec("INSERT INTO uns_collection_storage_outbox(event_id,event_type,payload,status,last_error) VALUES (?, 'collection.storage.deliver', ?::jsonb, ?, ?)", row.id, payload, row.status, row.failure).Error)
	}
	require.NoError(t, repo.GetUnsConn(ctx).Exec("INSERT INTO uns_collection_storage_outbox(event_id,event_type,payload,status,last_error) VALUES ('direct-cloud', ?, ?::jsonb, 'pending', 'STREAM_OUTPUT_SCHEMA_MISMATCH')", repo.ProgramCloudOutputEvent, `{"target":{"centerId":"center-current","collectionId":"direct-table"}}`).Error)
	check := func(center string, received, pending, committed, failed, historyPending, historyFailed, centers int64) {
		result, err := s.FleetStorage(ctx, "get", FleetStorageRequest{})
		require.NoError(t, err)
		view := result.(map[string]any)
		require.Equal(t, center, view["deliveryCenterId"])
		counts := view["delivery"].(storageDeliveryCounts)
		require.Equal(t, received, counts.Received)
		require.Equal(t, pending, counts.Pending)
		require.Equal(t, committed, counts.Committed)
		require.Equal(t, failed, counts.Failed)
		require.Equal(t, pending > 0, counts.OldestPendingAt > 0)
		require.Equal(t, committed > 0, counts.LastConfirmedAt > 0)
		require.Equal(t, failed > 0, counts.LastFailure != "")
		require.Equal(t, storageHistoricalDelivery{Pending: historyPending, Failed: historyFailed, Centers: centers}, view["historicalDelivery"])
	}
	check("center-current", 3, 2, 1, 1, 2, 1, 2)
	directResult, err := s.FleetStorage(ctx, "get", FleetStorageRequest{TargetCollectionID: "direct-table"})
	require.NoError(t, err)
	directCounts := directResult.(map[string]any)["delivery"].(storageDeliveryCounts)
	require.EqualValues(t, 1, directCounts.Received)
	require.EqualValues(t, 1, directCounts.Pending)
	require.EqualValues(t, 1, directCounts.Failed)
	require.Equal(t, "STREAM_OUTPUT_SCHEMA_MISMATCH", directCounts.LastFailure)
	writeConnection("center-old")
	check("center-old", 2, 1, 1, 1, 3, 1, 2)
	result, err := s.FleetStorage(ctx, "get", FleetStorageRequest{TargetCollectionID: "original-old-failed"})
	require.NoError(t, err)
	view := result.(map[string]any)
	require.Equal(t, "original-old-failed", view["deliveryTargetCollectionId"])
	filtered := view["delivery"].(storageDeliveryCounts)
	require.EqualValues(t, 1, filtered.Pending)
	require.Zero(t, filtered.Committed)
	require.Equal(t, "CENTER_COMMIT_NOT_CONFIRMED", filtered.LastFailure)
	require.Equal(t, storageHistoricalDelivery{Pending: 3, Failed: 1, Centers: 2}, view["historicalDelivery"])
	require.NoError(t, os.Remove(path))
	check("", 0, 0, 0, 0, 4, 2, 3)
	var retained struct{ Status, LastError, Target string }
	require.NoError(t, repo.GetUnsConn(ctx).Table("uns_collection_storage_outbox").Where("event_id=?", "old-failed").Select("status,last_error,payload->'policy'->>'targetCollectionId' AS target").Take(&retained).Error)
	require.Equal(t, "pending", retained.Status)
	require.Equal(t, "CENTER_COMMIT_NOT_CONFIRMED", retained.LastError)
	require.Equal(t, "original-old-failed", retained.Target)

	// Recovery keys remain visible even if no outbox row could be created.
	writeConnection("center-current")
	db := repo.GetUnsConn(ctx)
	require.NoError(t, db.Exec(`WITH binding AS (
		INSERT INTO uns_collection_storage_sample_binding(id,policy)
		VALUES (gen_random_uuid(),'{"centerId":"center-current","targetCollectionId":"large-samples"}') RETURNING id
	) INSERT INTO uns_collection_storage_sample_backfill(binding_id,collection_id,record_id,sample_time,generation,status,last_error)
	SELECT id,'source','record',now(),pg_current_xact_id(),'oversized','SOURCE_SAMPLE_EXCEEDS_REPLAY_LIMIT' FROM binding`).Error)
	result, err = s.FleetStorage(ctx, "get", FleetStorageRequest{TargetCollectionID: "large-samples"})
	require.NoError(t, err)
	overflow := result.(map[string]any)["delivery"].(storageDeliveryCounts)
	require.EqualValues(t, 1, overflow.BackfillOversized)
	require.EqualValues(t, 1, overflow.Failed)
	require.Zero(t, overflow.Pending)
	require.Equal(t, "SOURCE_SAMPLE_EXCEEDS_REPLAY_LIMIT", overflow.LastFailure)
	writeConnection("center-old")
	check("center-old", 2, 1, 1, 1, 3, 2, 2)

	require.NoError(t, db.Exec(`WITH binding AS (
		INSERT INTO uns_collection_storage_sample_binding(id,policy)
		VALUES (gen_random_uuid(),'{"centerId":"center-current","targetCollectionId":"batch-samples"}') RETURNING id
	) INSERT INTO uns_collection_storage_sample_backfill_batch(binding_id,collection_id,generation,identities,status,last_error)
	SELECT binding.id,'source',pg_current_xact_id(),row.identities::jsonb,row.status,row.failure FROM binding CROSS JOIN (VALUES
	 ('[{"recordId":"a","time":1},{"recordId":"b","time":2},{"recordId":"c","time":3}]','pending',''),
	 ('[{"recordId":"d","time":4},{"recordId":"e","time":5}]','missing','SOURCE_SAMPLE_MISSING'),
	 ('[{"recordId":"f","time":6}]','oversized','SOURCE_SAMPLE_EXCEEDS_REPLAY_LIMIT')
	) AS row(identities,status,failure)`).Error)
	writeConnection("center-current")
	result, err = s.FleetStorage(ctx, "get", FleetStorageRequest{TargetCollectionID: "batch-samples"})
	require.NoError(t, err)
	batchCounts := result.(map[string]any)["delivery"].(storageDeliveryCounts)
	require.EqualValues(t, 6, batchCounts.Received)
	require.EqualValues(t, 3, batchCounts.Pending)
	require.EqualValues(t, 3, batchCounts.BackfillPending)
	require.EqualValues(t, 2, batchCounts.BackfillMissing)
	require.EqualValues(t, 1, batchCounts.BackfillOversized)
	require.EqualValues(t, 3, batchCounts.Failed)
	writeConnection("center-old")
	check("center-old", 2, 1, 1, 1, 6, 5, 2)
}

// 已提交请求先回读；远端撤权/失联不能把丢失 ACK 的重试变成新执行。
