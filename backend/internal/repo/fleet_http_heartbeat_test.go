package repo_test

// 使用独立 PostgreSQL 库验证 Fleet HTTP 心跳的注册身份、上线、过期和恢复。
// 覆盖错误身份与已删除节点，以及 HTTP 心跳和中心重启对 MQTT 会话的影响。

import (
	"context"
	"testing"

	"backend/internal/repo"
	"backend/internal/testkit"

	"github.com/stretchr/testify/require"
)

func TestFleetHTTPHeartbeat_RequiresRegisteredInstallation(t *testing.T) {
	ctx := context.Background()
	store, _ := testkit.NewTestDB(t)
	fleet := repo.NewFleetRepo(store)
	input := repo.ActivateFleetNodeSessionInput{
		FleetNodeID: "fn_http_identity", ConnectedAt: 1000, AgentVersion: "3.0.0",
		ProtocolVersion: "1.0", OS: "linux", Arch: "amd64",
	}
	const installationID = "installation-a"

	createFleetHTTPHeartbeatNode(t, ctx, fleet, input.FleetNodeID)
	require.Error(t, fleet.RecordFleetHTTPHeartbeat(ctx, input, installationID))
	enrollFleetHTTPHeartbeatNode(t, ctx, fleet, input.FleetNodeID, installationID)
	require.Error(t, fleet.RecordFleetHTTPHeartbeat(ctx, input, "installation-b"))
	node, err := fleet.GetNode(ctx, input.FleetNodeID, false)
	require.NoError(t, err)
	require.Equal(t, repo.FleetNodeStatusUnjoined, node.Status)
	require.Zero(t, node.LastOnlineAt)

	require.NoError(t, fleet.RecordFleetHTTPHeartbeat(ctx, input, installationID))
	node, err = fleet.GetNode(ctx, input.FleetNodeID, false)
	require.NoError(t, err)
	require.Equal(t, repo.FleetNodeStatusOnline, node.Status)
	require.Empty(t, node.ActiveSessionID)
	require.Equal(t, input.ConnectedAt, node.FirstJoinedAt)
	require.Equal(t, input.ConnectedAt, node.LastOnlineAt)
	require.Equal(t, input.AgentVersion, node.AgentVersion)
	require.Equal(t, input.ProtocolVersion, node.ProtocolVersion)
	require.Equal(t, input.OS, node.OS)
	require.Equal(t, input.Arch, node.Arch)

	require.NoError(t, fleet.DeleteNode(ctx, input.FleetNodeID, 1))
	input.ConnectedAt = 2000
	require.Error(t, fleet.RecordFleetHTTPHeartbeat(ctx, input, installationID))
	node, err = fleet.GetNode(ctx, input.FleetNodeID, true)
	require.NoError(t, err)
	require.Equal(t, repo.FleetNodeStatusDeleted, node.Status)
	require.EqualValues(t, 1000, node.LastOnlineAt)
}

func TestFleetHTTPHeartbeat_ExpiryRecoveryAndMQTTCleanup(t *testing.T) {
	ctx := context.Background()
	store, _ := testkit.NewTestDB(t)
	fleet := repo.NewFleetRepo(store)
	old := repo.ActivateFleetNodeSessionInput{FleetNodeID: "fn_http_expired", ConnectedAt: 1000}
	fresh := repo.ActivateFleetNodeSessionInput{FleetNodeID: "fn_http_fresh", ConnectedAt: 3000}
	mqtt := repo.ActivateFleetNodeSessionInput{
		FleetNodeID: "fn_mqtt_online", ConnectedAt: 1000, SessionID: "mqtt-session", AgentVersion: "legacy",
	}
	for _, input := range []repo.ActivateFleetNodeSessionInput{old, fresh, mqtt} {
		createFleetHTTPHeartbeatNode(t, ctx, fleet, input.FleetNodeID)
		enrollFleetHTTPHeartbeatNode(t, ctx, fleet, input.FleetNodeID, input.FleetNodeID+"-installation")
	}
	require.NoError(t, fleet.RecordFleetHTTPHeartbeat(ctx, old, old.FleetNodeID+"-installation"))
	require.NoError(t, fleet.RecordFleetHTTPHeartbeat(ctx, fresh, fresh.FleetNodeID+"-installation"))
	require.NoError(t, fleet.ActivateNodeSession(ctx, mqtt))

	httpForMQTT := repo.ActivateFleetNodeSessionInput{FleetNodeID: mqtt.FleetNodeID, ConnectedAt: 4000, AgentVersion: "http"}
	require.NoError(t, fleet.RecordFleetHTTPHeartbeat(ctx, httpForMQTT, mqtt.FleetNodeID+"-installation"))
	require.NoError(t, fleet.ExpireFleetHTTPHeartbeats(ctx, old.ConnectedAt, 5000))
	late := old
	late.ConnectedAt = 4999
	require.NoError(t, fleet.RecordFleetHTTPHeartbeat(ctx, late, old.FleetNodeID+"-installation"))

	expired, err := fleet.GetNode(ctx, old.FleetNodeID, false)
	require.NoError(t, err)
	require.Equal(t, repo.FleetNodeStatusOffline, expired.Status)
	require.EqualValues(t, 5000, expired.LastOfflineAt)
	require.Equal(t, old.ConnectedAt, expired.LastOnlineAt)
	freshNode, err := fleet.GetNode(ctx, fresh.FleetNodeID, false)
	require.NoError(t, err)
	require.Equal(t, repo.FleetNodeStatusOnline, freshNode.Status)
	mqttNode, err := fleet.GetNode(ctx, mqtt.FleetNodeID, false)
	require.NoError(t, err)
	require.Equal(t, repo.FleetNodeStatusOnline, mqttNode.Status)
	require.Equal(t, mqtt.SessionID, mqttNode.ActiveSessionID)
	require.Equal(t, mqtt.ConnectedAt, mqttNode.LastOnlineAt)
	require.Equal(t, mqtt.AgentVersion, mqttNode.AgentVersion)

	recovered := old
	recovered.ConnectedAt = 6000
	require.NoError(t, fleet.RecordFleetHTTPHeartbeat(ctx, recovered, old.FleetNodeID+"-installation"))
	late.ConnectedAt = 5500
	late.AgentVersion = "stale"
	require.NoError(t, fleet.RecordFleetHTTPHeartbeat(ctx, late, old.FleetNodeID+"-installation"))
	require.NoError(t, fleet.MarkOnlineMQTTNodesOffline(ctx, 7000))

	recoveredNode, err := fleet.GetNode(ctx, old.FleetNodeID, false)
	require.NoError(t, err)
	require.Equal(t, repo.FleetNodeStatusOnline, recoveredNode.Status)
	require.Empty(t, recoveredNode.ActiveSessionID)
	require.Equal(t, old.ConnectedAt, recoveredNode.FirstJoinedAt)
	require.Equal(t, recovered.ConnectedAt, recoveredNode.LastOnlineAt)
	require.Equal(t, expired.LastOfflineAt, recoveredNode.LastOfflineAt)
	require.Equal(t, recovered.AgentVersion, recoveredNode.AgentVersion)
	freshNode, err = fleet.GetNode(ctx, fresh.FleetNodeID, false)
	require.NoError(t, err)
	require.Equal(t, repo.FleetNodeStatusOnline, freshNode.Status)
	mqttNode, err = fleet.GetNode(ctx, mqtt.FleetNodeID, false)
	require.NoError(t, err)
	require.Equal(t, repo.FleetNodeStatusOffline, mqttNode.Status)
	require.Empty(t, mqttNode.ActiveSessionID)
	require.EqualValues(t, 7000, mqttNode.LastOfflineAt)
}

func createFleetHTTPHeartbeatNode(t *testing.T, ctx context.Context, fleet *repo.FleetRepo, nodeID string) {
	t.Helper()
	_, err := fleet.CreateCollaborationNode(ctx, repo.CreateFleetNodeInput{
		FleetNodeID: nodeID, Name: nodeID, BranchLimit: repo.FleetNodeQuotaUnlimited,
	})
	require.NoError(t, err)
}

func enrollFleetHTTPHeartbeatNode(t *testing.T, ctx context.Context, fleet *repo.FleetRepo, nodeID, installationID string) {
	t.Helper()
	code := nodeID + "-code"
	require.NoError(t, fleet.CreateCollaborationEnrollment(ctx, repo.FleetCollaborationEnrollment{
		CodeHash: code, NodeID: nodeID, ExpiresAt: 10000,
	}))
	_, err := fleet.EnrollCollaborationNode(ctx, code, nodeID+"-proof", repo.FleetCollaborationNode{
		NodeID: nodeID, InstallationID: installationID, PublicKey: nodeID + "-public-key",
		KeyID: nodeID + "-key", Endpoint: "https://edge.example.com",
	}, 100)
	require.NoError(t, err)
}
