package cluster

import (
	"context"
	"encoding/json"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"backend/internal/domain/license"
	"backend/internal/fleetlink"
	"backend/internal/fleetprotocol"
	"backend/internal/repo"

	"github.com/google/uuid"
	"github.com/zeromicro/go-zero/core/logx"
)

type fleetManagement struct {
	hub       fleetlink.Hub
	edge      atomic.Pointer[fleetlink.Edge]
	snapshots sync.Map
}
type managementContextKey struct{}

func managementBinding(center string, n repo.FleetCollaborationNode) fleetlink.Binding {
	return fleetlink.Binding{Center: center, Node: n.NodeID, Installation: n.InstallationID, Registered: n.RegisteredAt, Mode: n.ManagementTransport}
}

func (s *Service) installationID() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	identity, err := s.fleetIdentity()
	return identity.InstallationID, err
}

func (s *Service) currentManagementBinding(n repo.FleetCollaborationNode) (fleetlink.Binding, error) {
	id, err := s.installationID()
	return managementBinding(id, n), err
}

func (s *Service) disconnectManagement(node string) {
	if center, err := s.installationID(); err == nil {
		s.management.hub.Disconnect(center, node)
	} else {
		// An unreadable local identity cannot safely retain any session.
		s.management.hub.Reset()
	}
	s.management.snapshots.Delete(node)
}

func (s *Service) validManagement(ctx context.Context, b fleetlink.Binding) bool {
	if !s.CollaborationEnabled() || !license.Default().CenterManagementEnabled() || !license.Default().IsHost() || !fleetlink.Outbound(b.Mode) || !s.acceptsManagement(b.Mode) {
		return false
	}
	id, err := s.installationID()
	if err != nil || id != b.Center {
		return false
	}
	active, err := s.fleetRepo.ManagementActive(ctx, b.Node, b.Installation, b.Mode, b.Registered)
	return err == nil && active
}

func (s *Service) managementHandler() fleetlink.Handler {
	return fleetlink.Handler{Validate: s.validManagement, Event: s.receiveManagementHeartbeat}
}

func (s *Service) managementReady(c storageConnection) bool {
	e := s.management.edge.Load()
	return e.Ready() && e.Center == c.CenterID && e.Node == c.NodeID && e.Mode == c.ManagementTransport && e.Registered == c.RegisteredAt
}

// The switch journal, not an Agent MQTT session, owns activation. Verification
// needs a link too, but may only run capabilities.get on that link.
func (s *Service) managementConnection(ctx context.Context) (storageConnection, string, bool) {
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

// One supervisor for the current role. A role change, cancellation or center
// switch cancels the old reader and commands before starting another session.
func (s *Service) runManagement(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var running chan error
	var stop context.CancelFunc
	var current storageConnection
	var host bool
	var retry time.Time
	backoff := time.Second
	var nextCleanup time.Time
	for {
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
			}
		case now := <-ticker.C:
			s.management.hub.Expire()
			if now.After(nextCleanup) {
				check, cancel := context.WithTimeout(ctx, 3*time.Second)
				_ = s.fleetRepo.ExpireManagementOperations(check, now.UnixMilli())
				cancel()
				nextCleanup = now.Add(time.Minute)
			}
			isHost := license.Default().IsHost()
			var c storageConnection
			var want bool
			if isHost {
				broker, err := enterpriseFleet.broker(s.cfg)
				want = err == nil && broker.Provider != "" && !s.legacyEnrollmentAllowed() && license.Default().CenterManagementEnabled()
			} else {
				c, _, want = s.managementConnection(ctx)
			}
			if current != c || host != isHost || !want {
				if running != nil {
					stop()
					<-running
					running = nil
				}
				if host && !isHost {
					s.management.hub.Reset()
				}
				current, host = c, isHost
				retry = time.Time{}
				backoff = time.Second
			}
			if !want || now.Before(retry) {
				continue
			}
			if running != nil {
				if s.managementReady(c) {
					backoff = time.Second
				}
				continue
			}
			child, cancel := context.WithCancel(ctx)
			stop = cancel
			running = make(chan error, 1)
			go func(done chan error) {
				err := s.serveManagement(child, c, isHost)
				cancel()
				done <- err
			}(running)
		}
	}
}
func (s *Service) serveManagement(ctx context.Context, c storageConnection, host bool) error {
	if host {
		id, err := s.installationID()
		if err != nil {
			return err
		}
		transport, err := enterpriseFleet.subscribe(ctx, s, id)
		if err != nil {
			return err
		}
		return s.management.hub.Serve(ctx, transport, "", s.managementHandler())
	}
	e, err := s.dialManagement(ctx, c)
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
