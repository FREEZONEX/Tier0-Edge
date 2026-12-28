package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"sync/atomic"
	"time"

	"backend/internal/domain/license"
	"backend/internal/fleetlink"
	"backend/internal/fleetprotocol"

	"github.com/google/uuid"
	"github.com/zeromicro/go-zero/core/logx"
)

type fleetManagement struct {
	retry atomic.Pointer[managementRetry]
	wake  chan *managementRetry
	// Serialized with connection changes by Service.connectionMu.
	manualBinding   storageConnection
	lastManual      time.Time
	missingEndpoint atomic.Pointer[storageConnection]
	edge            atomic.Pointer[fleetlink.Edge]
}
type managementContextKey struct{}

func (s *Service) installationID() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	identity, err := s.fleetIdentity()
	return identity.InstallationID, err
}

func (s *Service) managementReady(c storageConnection) bool {
	e := s.management.edge.Load()
	return e.Ready() && e.Center == c.CenterID && e.Node == c.NodeID && e.Mode == c.ManagementTransport && e.Registered == c.RegisteredAt
}

// The supervisor dials asynchronously. Only carry a 404 to the switch that
// owns that registration, and forget it on the next successful or different result.
func (s *Service) recordManagementDial(c storageConnection, err error) {
	if errors.Is(err, fleetlink.ErrEndpointNotFound) {
		s.management.missingEndpoint.Store(&c)
	} else {
		s.management.missingEndpoint.Store(nil)
	}
}

func (s *Service) managementCheck(c storageConnection) error {
	if s.managementReady(c) {
		return nil
	}
	if missing := s.management.missingEndpoint.Load(); missing != nil && *missing == c {
		return fleetlink.ErrEndpointNotFound
	}
	return errWaitingForManagement
}

// The switch journal, not an Agent MQTT session, owns activation. Verification
// needs a link too, but may only run capabilities.get on that link.
func (s *Service) managementConnection(ctx context.Context) (storageConnection, string, bool) {
	return s.managementSnapshot(ctx, nil)
}
func (s *Service) managementSnapshot(ctx context.Context, report **fleetprotocol.LocalUpgrade) (storageConnection, string, bool) {
	if !s.CollaborationEnabled() || license.Default().IsHost() || s.localAgent == nil || s.fleetExecution.Load() == nil {
		return storageConnection{}, "", false
	}
	job, err := s.loadConnectionSwitch()
	if err != nil || job.State != "verification" && job.State != "ready" || !fleetlink.Outbound(job.ManagementTransport) || !s.acceptsManagement(job.ManagementTransport) {
		return storageConnection{}, "", false
	}
	c, err := s.storageConnection()
	if err != nil || c.Channels != job.Channels || c.ManagementTransport != job.ManagementTransport || c.CenterID != job.CenterID || c.NodeID != job.NodeID || c.RegisteredAt <= 0 {
		return c, "", false
	}
	check, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	a, err := s.localAgent.Status(check)
	if report != nil && err == nil && a != nil {
		*report = a.Upgrade
	}
	return c, job.State, err == nil && a != nil && a.Configured && a.FleetNodeID == c.NodeID && a.ConnectionState != fleetprotocol.ConnectionStandby && (a.DesiredConnected == nil || *a.DesiredConnected)
}

func (s *Service) dialManagement(ctx context.Context, c storageConnection) (*fleetlink.Edge, error) {
	id, err := s.installationID()
	if err != nil {
		return nil, err
	}
	b := fleetlink.Binding{Center: c.CenterID, Node: c.NodeID, Installation: id, Mode: c.ManagementTransport, Registered: c.RegisteredAt}
	proof := FleetExchangeProof{CenterID: b.Center, InstallationID: id, NodeID: b.Node, Scope: fleetlink.SessionScope, ResourceID: b.Mode, Timestamp: time.Now().UnixMilli(), Nonce: uuid.NewString()}
	ctx = context.WithValue(ctx, fleetTLSTargetKey{}, fleetTLSTarget{origin: c.endpoint(), pin: c.CenterTLSFingerprint})
	raw, err := s.exchangeFleetProof(ctx, c.endpoint(), proof)
	if err != nil {
		return nil, err
	}
	var t fleetlink.Ticket
	if json.Unmarshal(raw, &t) != nil || t.Binding != b {
		return nil, ErrUnauthorized
	}
	return enterpriseFleet.openEdge(ctx, s, c, t)
}

// A connection switch cancels the previous reader and commands before reconnecting.
func (s *Service) runManagement(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var running chan error
	var stop context.CancelFunc
	var current storageConnection
	var retry time.Time
	backoff := time.Second
	var nextCleanup time.Time
	var lastAttempt int64
	var sent upgradePublication
	var connected string
	for {
		var manual *managementRetry
		var now time.Time
		select {
		case <-ctx.Done():
			if running != nil {
				stop()
				<-running
			}
			return
		case err := <-running:
			running = nil
			if err != nil {
				logx.WithContext(ctx).Debugf("Fleet management disconnected mode=%s", current.ManagementTransport)
				retry = time.Now().Add(backoff + rand.N(backoff/2))
				backoff = min(30*time.Second, 2*backoff)
				if current.NodeID != "" {
					s.management.retry.Store(&managementRetry{binding: current, LastAttemptAt: lastAttempt, NextAttemptAt: retry.UnixMilli()})
				}
			}
			continue
		case manual = <-s.management.wake:
			now = time.Now()
		case now = <-ticker.C:
		}
		if now.After(nextCleanup) {
			check, cancel := context.WithTimeout(ctx, 3*time.Second)
			_ = s.fleetRepo.ExpireManagementOperations(check, now.UnixMilli())
			cancel()
			nextCleanup = now.Add(time.Minute)
		}
		var report *fleetprotocol.LocalUpgrade
		c, _, want := s.managementSnapshot(ctx, &report)
		if current != c || !want {
			if running != nil {
				stop()
				<-running
				running = nil
			}
			s.management.missingEndpoint.Store(nil)
			s.management.retry.Store(nil)
			current = c
			retry = time.Time{}
			backoff = time.Second
		}
		if manual != nil && manual == s.management.retry.Load() && manual.binding == c {
			retry = time.Time{}
		}
		if !want || now.Before(retry) {
			continue
		}
		if running != nil {
			if s.managementReady(c) {
				if edge := s.management.edge.Load(); edge.Ready() && edge.Center == c.CenterID && edge.Node == c.NodeID && edge.SessionID() != connected {
					select {
					case s.storageSignals().reconnect <- c.CenterID:
						connected = edge.SessionID()
					default:
					}
				}
				if c.CenterType == "cloud" && report != nil {
					sent.send(ctx, s.management.edge.Load(), report)
				}
				backoff = time.Second
			}
			continue
		}
		if c.NodeID != "" {
			lastAttempt = time.Now().UnixMilli()
			s.management.retry.Store(&managementRetry{binding: c, LastAttemptAt: lastAttempt})
		}
		child, cancel := context.WithCancel(ctx)
		stop = cancel
		running = make(chan error, 1)
		go func(done chan error) {
			err := s.serveManagement(child, c)
			cancel()
			done <- err
		}(running)
	}
}

// A new management session sends its own first snapshot. Reconnect and
// due-only status recovery cover an unconfirmed send, including MQTT loss.
type upgradePublication struct {
	session, body string
	retry         time.Time
}

func (p *upgradePublication) send(ctx context.Context, edge *fleetlink.Edge, report *fleetprotocol.LocalUpgrade) {
	if !edge.Ready() || report.NodeID != edge.Node || report.CenterID != edge.Center ||
		report.RegisteredAt != edge.Registered || report.InstallationID != edge.Installation {
		return
	}
	raw, err := json.Marshal(struct {
		Upgrade fleetprotocol.UpgradeOperation `json:"upgrade"`
	}{report.Operation})
	if err != nil || len(raw) > 8192 {
		return
	}
	session := edge.SessionID()
	if p.session == session && (p.body == string(raw) || time.Now().Before(p.retry)) {
		return
	}
	send, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	p.session = session
	if edge.Signal(send, raw) != nil {
		p.body = ""
		p.retry = time.Now().Add(5 * time.Second)
		return
	}
	p.retry = time.Time{}
	p.body = string(raw)
}

func (s *Service) serveManagement(ctx context.Context, c storageConnection) error {
	e, err := s.dialManagement(ctx, c)
	s.recordManagementDial(c, err)
	if err != nil {
		return err
	}
	s.management.edge.Store(e)
	defer s.management.edge.CompareAndSwap(e, nil)
	return e.Run(ctx, func(ctx context.Context, id string, req fleetlink.Request, accept func()) fleetlink.Result {
		if s.management.edge.Load() != e {
			return managementError(403, "FLEET_UNAUTHORIZED")
		}
		return s.executeManagement(ctx, e.Binding, e.SessionID(), id, req, accept)
	})
}
