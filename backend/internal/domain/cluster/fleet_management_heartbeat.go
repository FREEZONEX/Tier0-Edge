package cluster

import (
	"context"
	"encoding/json"
	"time"

	"backend/internal/fleetlink"
	"backend/internal/fleetprotocol"
	"backend/internal/repo"
	"backend/internal/runtimeenv"
)

type managementSnapshot struct {
	binding    fleetlink.Binding
	payload    fleetlink.Status
	receivedAt time.Time
}

// 原生安装由 Agent 统计服务。只有完整的容器清单才能用零值清除中心上次收到的数量。
func heartbeatRuntime(snapshot fleetprotocol.ContainerSnapshot) *fleetlink.RuntimeSummary {
	if runtimeenv.IsNative() || snapshot.Partial {
		return nil
	}
	summary := fleetlink.RuntimeSummary(fleetprotocol.SummarizeContainers(snapshot.Containers))
	return &summary
}

func (s *Service) reportManagementHeartbeat(ctx context.Context, c storageConnection, h fleetHeartbeat, status *fleetprotocol.AgentStatus) error {
	edge := s.management.edge.Load()
	if edge == nil || !s.managementReady(c) {
		return fleetlink.ErrOffline
	}
	event := fleetlink.Status{Heartbeat: h, ObservedAt: time.Now().UnixMilli(), Data: s.storageTransport(c).name}
	host := status.Host
	probe, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if snapshot, err := s.currentFleetInfrastructureSnapshot(probe); err == nil && snapshot != nil {
		host = snapshot.Snapshot.Host
		event.Runtime = heartbeatRuntime(snapshot.Snapshot.Containers)
	}
	if host.CPU.Available {
		event.CPU = &host.CPU.UsagePercent
	}
	if host.Memory.Available {
		event.TotalBytes, event.UsedBytes = host.Memory.TotalBytes, host.Memory.UsedBytes
	}
	for _, disk := range host.Disks {
		if disk.Available && disk.TotalBytes > 0 && disk.UsedBytes <= disk.TotalBytes {
			pct := 100 * float64(disk.UsedBytes) / float64(disk.TotalBytes)
			if event.DiskPeak == nil || pct > *event.DiskPeak {
				event.DiskPeak = &pct
			}
		}
	}
	raw, err := json.Marshal(event)
	if err != nil {
		return err
	}
	return edge.Report(ctx, raw)
}
func (s *Service) receiveManagementHeartbeat(ctx context.Context, b fleetlink.Binding, session string, raw []byte) {
	now := time.Now()
	event, err := fleetlink.DecodeStatus(raw, now)
	if err != nil || !s.validManagement(ctx, b) || s.management.hub.SessionID(b) != session {
		return
	}
	err = s.fleetRepo.RecordFleetHTTPHeartbeat(ctx, repo.ActivateFleetNodeSessionInput{
		FleetNodeID: b.Node, AgentVersion: event.AgentVersion, ProtocolVersion: event.ProtocolVersion, OS: event.OS, Arch: event.Arch, ConnectedAt: now.UnixMilli(),
	}, b.Installation)
	if err == nil {
		s.management.snapshots.Store(b.Node, managementSnapshot{b, event, now})
	}
}

func (s *Service) managementStatus(n *repo.FleetCollaborationNodeView) {
	if n.ManagementTransport == "" {
		return
	}
	n.ManagementStatus = "offline"
	n.ReportStatus = "pending"
	if plan, err := s.channelPlan(n.ManagementTransport, ""); err == nil {
		n.ReportTransport = plan.Report
		n.ReportCarrier = s.reportCarrier(plan)
	}
	b, err := s.currentManagementBinding(n.FleetCollaborationNode)
	if err != nil {
		return
	}
	if s.management.hub.Online(b) {
		n.ManagementStatus = "online"
	}
	if raw, ok := s.management.snapshots.Load(n.NodeID); ok {
		status := raw.(managementSnapshot)
		if status.binding == b {
			stale := time.Since(status.receivedAt) > fleetlink.ReportFreshness
			n.ReportStatus = "received"
			if stale {
				n.ReportStatus = "stale"
			}
			n.DataTransport = status.payload.Data
			n.ManagementSummary = map[string]any{"snapshot": status.payload, "receivedAt": status.receivedAt.UnixMilli(), "stale": stale}
		}
	}
}
