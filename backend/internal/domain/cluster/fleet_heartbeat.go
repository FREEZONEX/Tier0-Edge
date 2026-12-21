package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"time"
	"unicode/utf8"

	"backend/internal/domain/license"
	"backend/internal/domain/unsv2"
	"backend/internal/fleetlink"
	"backend/internal/fleetprotocol"
	"backend/internal/repo"

	"github.com/google/uuid"
	"github.com/zeromicro/go-zero/core/logx"
)

const FleetHeartbeatScope = "infrastructure.heartbeat"

type fleetHeartbeat = fleetlink.Heartbeat

func fleetHeartbeatGrant(nodeID, installationID string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("fleet-heartbeat/"+nodeID+"/"+installationID)).String()
}

func (s *Service) reconcileFleetHeartbeat(ctx context.Context) {
	if license.Default().IsHost() {
		now := time.Now().UTC()
		if err := s.fleetRepo.ExpireFleetHTTPHeartbeats(ctx, now.Add(-fleetprotocol.OfflineThreshold).UnixMilli(), now.UnixMilli()); err != nil {
			logx.WithContext(ctx).Errorf("expire Fleet heartbeat: %v", err)
		}
		return
	}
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

func (s *Service) AcceptFleetHeartbeat(ctx context.Context, claims FleetServiceClaims, payload json.RawMessage) error {
	if claims.Scope != FleetHeartbeatScope || claims.ResourceID != "node" {
		return ErrUnauthorized
	}
	var heartbeat fleetHeartbeat
	if unsv2.Decode(payload, &heartbeat) != nil || heartbeat.AgentVersion == "" || heartbeat.ProtocolVersion == "" ||
		utf8.RuneCountInString(heartbeat.AgentVersion) > 64 || utf8.RuneCountInString(heartbeat.ProtocolVersion) > 32 ||
		utf8.RuneCountInString(heartbeat.OS) > 32 || utf8.RuneCountInString(heartbeat.Arch) > 32 {
		return ErrInvalid
	}
	node, err := s.fleetRepo.CollaborationNode(ctx, claims.Subject)
	if errors.Is(err, repo.ErrNotFound) {
		return ErrUnauthorized
	}
	if err != nil {
		return err
	}
	if node.RegistrationStatus != "registered" || node.ManagementTransport != "" || !s.legacyCallbackAllowed() || node.InstallationID == "" ||
		claims.GrantID != fleetHeartbeatGrant(node.NodeID, node.InstallationID) {
		return ErrUnauthorized
	}
	err = s.fleetRepo.RecordFleetHTTPHeartbeat(ctx, repo.ActivateFleetNodeSessionInput{
		FleetNodeID: node.NodeID, AgentVersion: heartbeat.AgentVersion, ProtocolVersion: heartbeat.ProtocolVersion,
		OS: heartbeat.OS, Arch: heartbeat.Arch, ConnectedAt: time.Now().UTC().UnixMilli(),
	}, node.InstallationID)
	if errors.Is(err, repo.ErrNotFound) {
		return ErrUnauthorized
	}
	return err
}
