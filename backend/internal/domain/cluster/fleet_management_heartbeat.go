package cluster

import (
	"context"
	"encoding/json"
	"time"

	"backend/internal/fleetlink"
	"backend/internal/fleetprotocol"
	"backend/internal/runtimeenv"
)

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
