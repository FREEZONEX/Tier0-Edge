package cluster

import (
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"backend/internal/config"
	"backend/internal/fleetlink"
	"backend/internal/fleetprotocol"
	"backend/internal/repo"
	"github.com/stretchr/testify/require"
)

func TestFleetManualReconnect(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "identity")
	agent := &fakeFleetAgent{status: &fleetprotocol.AgentStatus{Configured: true, FleetNodeID: "edge"}}
	s := &Service{cfg: config.ClusterConf{CollaborationEnabled: true, IdentityDir: dir}, localAgent: agent}
	s.BindFleetExecution(http.NotFoundHandler())
	_, err := s.installationID()
	require.NoError(t, err)
	plan, err := fleetlink.SelectPlan(fleetlink.WSS, fleetlink.WSS, "", false)
	require.NoError(t, err)
	c := storageConnection{NodeID: "edge", CenterID: "center", CenterURL: "https://center.example", RegisteredAt: 42, Channels: plan, ManagementTransport: fleetlink.WSS}
	req := FleetReconnectRequest{NodeID: c.NodeID, CenterID: c.CenterID, RegisteredAt: c.RegisteredAt}
	job := fleetConnectionSwitch{State: "ready", NodeID: c.NodeID, CenterID: c.CenterID, CenterURL: c.CenterURL, Channels: plan, ManagementTransport: c.ManagementTransport}
	save := func() { require.NoError(t, writeFleetState(dir, "connection-switch.json", job)) }
	wake := make(chan *managementRetry, 1)
	s.management.wake = wake
	snap := &managementRetry{binding: c, LastAttemptAt: 1, NextAttemptAt: time.Now().Add(time.Minute).UnixMilli()}
	s.management.retry.Store(snap)
	reject := func(r FleetReconnectRequest) {
		t.Helper()
		_, err := s.ReconnectCurrent(t.Context(), r)
		require.ErrorIs(t, err, repo.ErrConflict)
		require.Empty(t, wake)
	}
	_, err = s.ReconnectCurrent(t.Context(), FleetReconnectRequest{})
	require.ErrorIs(t, err, ErrInvalid)
	reject(req)
	require.NoError(t, writeFleetState(dir, "connection.json", c))
	save()
	stale := req
	stale.RegisteredAt--
	reject(stale)
	agent.status.Configured = false
	reject(req)
	agent.status.Configured = true
	off := false
	agent.status.DesiredConnected = &off
	reject(req)
	agent.status.DesiredConnected = nil
	for _, state := range []string{"cancelled", "network", "registration", "verification"} {
		job.State = state
		save()
		reject(req)
	}
	job.Token = "fixture"
	job.CauseCode = "FLEET_AUTH_REVOKED"
	save()
	reject(req)
	job.CauseCode = "FLEET_MANAGEMENT_OFFLINE"
	save()
	s.management.retry.Store(&managementRetry{binding: c, LastAttemptAt: 1})
	result, err := s.ReconnectCurrent(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, "inProgress", result["state"])
	require.Empty(t, wake)
	s.management.retry.Store(snap)
	result, err = s.ReconnectCurrent(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, "requested", result["state"])
	require.Len(t, wake, 1)
	require.Same(t, snap, <-wake)
	result, err = s.ReconnectCurrent(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, "inProgress", result["state"])
	require.Empty(t, wake)
	require.Empty(t, agent.lastToken)
	after, err := s.loadConnectionSwitch()
	require.NoError(t, err)
	require.Equal(t, job, after)
}
