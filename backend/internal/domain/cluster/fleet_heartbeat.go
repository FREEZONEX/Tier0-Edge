package cluster

import (
	"context"
	"errors"
	"os"

	"backend/internal/fleetlink"
	"backend/internal/fleetprotocol"

	"github.com/zeromicro/go-zero/core/logx"
)

const FleetHeartbeatScope = "infrastructure.heartbeat"

type fleetHeartbeat = fleetlink.Heartbeat

func (s *Service) reconcileFleetHeartbeat(ctx context.Context) {
	if err := s.reportFleetHeartbeat(ctx); err != nil {
		logx.WithContext(ctx).Debugf("send Fleet heartbeat: %v", err)
	}
}

func (s *Service) reportFleetHeartbeat(ctx context.Context) error {
	if s.localAgent == nil {
		return nil
	}
	connection, err := s.storageConnection()
	if err != nil || connection.CenterType != "enterprise" && !(connection.CenterType == "cloud" && connection.ManagementTransport != "") {
		return nil
	}
	switchJob, err := s.loadConnectionSwitch()
	if err == nil {
		if switchJob.State != "ready" || switchJob.CenterID != connection.CenterID || switchJob.NodeID != connection.NodeID {
			return nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	status, err := s.localAgent.Status(ctx)
	if err != nil {
		return err
	}
	if status == nil || !status.Configured || status.FleetNodeID != connection.NodeID ||
		status.ConnectionState == fleetprotocol.ConnectionStandby ||
		(status.DesiredConnected != nil && !*status.DesiredConnected) {
		return nil
	}
	payload := fleetHeartbeat{
		AgentVersion: status.Version, ProtocolVersion: status.ProtocolVersion, OS: status.Host.OS, Arch: status.Host.Arch,
	}
	if connection.ManagementTransport != "" {
		return s.reportManagementHeartbeat(ctx, connection, payload, status)
	}
	if !s.legacyCallbackAllowed() {
		return ErrUnauthorized
	}
	_, err = s.callStorageConnection(ctx, connection, FleetHeartbeatScope, "node", payload)
	return err
}
