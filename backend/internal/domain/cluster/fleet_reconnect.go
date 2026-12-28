package cluster

import (
	"context"
	"time"

	"backend/internal/repo"
)

// FleetReconnectRequest identifies the registration the user saw. No endpoint,
// credentials or access settings are accepted from the browser.
type FleetReconnectRequest struct {
	CenterID     string `json:"centerId"`
	NodeID       string `json:"nodeId"`
	RegisteredAt int64  `json:"registeredAt"`
}

// Immutable snapshots also identify a specific backoff window. A delayed
// manual wake must not apply to a subsequent failure or a different center.
type managementRetry struct {
	binding       storageConnection
	LastAttemptAt int64 `json:"lastAttemptAt"`
	NextAttemptAt int64 `json:"nextAttemptAt,omitempty"`
}

func (s *Service) ReconnectCurrent(ctx context.Context, req FleetReconnectRequest) (map[string]string, error) {
	if req.CenterID == "" || req.NodeID == "" || req.RegisteredAt <= 0 {
		return nil, ErrInvalid
	}
	busy := map[string]string{"state": "inProgress"}
	if !s.connectionMu.TryLock() {
		return busy, nil
	}
	defer s.connectionMu.Unlock()
	c, state, want := s.managementConnection(ctx)
	if !want || req.CenterID != c.CenterID || req.NodeID != c.NodeID || req.RegisteredAt != c.RegisteredAt {
		return nil, repo.ErrConflict
	}
	job, err := s.loadConnectionSwitch()
	if err != nil || job.State != state || state == "verification" && job.Token == "" {
		return nil, repo.ErrConflict
	}
	switch job.CauseCode {
	case "FLEET_AUTH_REVOKED", "FLEET_INVALID_TOKEN", "FLEET_NETWORK_REAUTH_REQUIRED", "FLEET_NETWORK_KEY_EXPIRED":
		return nil, repo.ErrConflict
	}
	m := &s.management
	snapshot := m.retry.Load()
	if snapshot == nil || snapshot.binding != c {
		return nil, repo.ErrConflict
	}
	if m.manualBinding == c && time.Since(m.lastManual) < 3*time.Second {
		return busy, nil
	}
	if !s.managementReady(c) {
		if snapshot.NextAttemptAt == 0 {
			return busy, nil
		}
		select {
		case m.wake <- snapshot:
		default:
			return busy, nil
		}
	} else {
		// Keep the healthy management session. Reuse the registered data path
		// and the same verification logic as the background worker.
		check, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if state == "verification" {
			s.reconcileConnectionSwitchLocked(check, job)
		} else {
			_ = s.probeStorageTransport(check, c)
		}
	}
	m.manualBinding, m.lastManual = c, time.Now()
	return map[string]string{"state": "requested"}, nil
}
