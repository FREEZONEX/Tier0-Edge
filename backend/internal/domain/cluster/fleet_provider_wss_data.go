package cluster

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"backend/internal/fleetlink"
)

func (s *Service) sendStorageWSS(ctx context.Context, c storageConnection, scope, token string, body []byte, limit int) (json.RawMessage, error) {
	path := dataPath(scope)
	if path == "" && scope != "storage.probe" {
		return nil, ErrInvalid
	}
	if len(body) > dataLimits.Request {
		return nil, ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	peer, err := s.acquireDataPeer(ctx, c, token)
	if err != nil {
		return nil, err
	}
	defer s.data.release(c, peer)
	result, err := peer.client.Call(ctx, scope, token, body)
	if errors.Is(err, fleetlink.ErrDataNotSent) || errors.Is(err, fleetlink.ErrInvalid) {
		return nil, err
	}
	if err != nil {
		return nil, errors.Join(ErrFleetPeerUnavailable, errStorageReplyLost, err)
	}
	if result.Status != http.StatusOK {
		limit = fleetResponseBytes
	}
	if len(result.Body) > limit {
		return nil, ErrInvalid
	}
	// A socket never admits a 202 as success. Sample writes expect the
	// committed receipt in this response.
	return decodeFleetReply(path, result.Status, result.Body, result.Status == http.StatusOK)
}

type fleetData struct {
	mu     sync.Mutex
	peers  map[storageConnection]*dataPeer
	closed bool
}

type dataPeer struct {
	client        *fleetlink.DataClient
	ca            [32]byte
	requirePKI    bool
	created, last time.Time
	active        int
	// Non-nil only while dialing or draining for trust renewal.
	wait chan struct{}
	err  error
}

func (d *fleetData) close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.closed = true
	for _, p := range d.peers {
		if p.client != nil {
			p.client.Close()
		}
	}
}

func (d *fleetData) release(c storageConnection, p *dataPeer) {
	d.mu.Lock()
	defer d.mu.Unlock()
	p.active--
	p.last = time.Now()
	if p.active == 0 && p.wait != nil {
		// A planned rotation must not look like an idle socket failure.
		delete(d.peers, c)
		p.client.Close()
		close(p.wait)
		p.wait = nil
	}
}

func (p *dataPeer) expired(now time.Time) bool {
	return p.client != nil && (now.Sub(p.created) >= storagePagePoolLifetime ||
		p.active == 0 && now.Sub(p.last) >= 30*time.Second || p.disconnected())
}

func (p *dataPeer) disconnected() bool {
	if p.client == nil {
		return false
	}
	select {
	case <-p.client.Done():
		return true
	default:
	}
	return false
}

// Reuse only the exact registered destination, including archived deliveries.
// Concurrent uploads share one dial. Renew the connection between requests,
// allowing in-flight receipts to finish before rotating TLS trust.
func (s *Service) acquireDataPeer(ctx context.Context, c storageConnection, token string) (*dataPeer, error) {
	if c.NodeID == "" || c.CenterID == "" || !supportsDataSocket(c) {
		return nil, ErrUnauthorized
	}
	d := &s.data
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var ca [32]byte
		if s.cfg.TLSCAFile != "" {
			raw, err := os.ReadFile(s.cfg.TLSCAFile)
			if err != nil {
				return nil, err
			}
			ca = sha256.Sum256(raw)
		}
		d.mu.Lock()
		if d.closed {
			d.mu.Unlock()
			return nil, context.Canceled
		}
		now := time.Now()
		if d.peers == nil {
			d.peers = make(map[storageConnection]*dataPeer)
		}
		for key, p := range d.peers {
			if p.active == 0 && p.expired(now) {
				// A socket can fail between pages, with no in-flight call to report it.
				if p.disconnected() && now.Sub(p.last) < 30*time.Second {
					s.observeStorageTransport(ctx, key, fleetlink.ErrOffline)
				}
				p.client.Close()
				delete(d.peers, key)
			}
		}
		if p := d.peers[c]; p != nil {
			if p.wait == nil && (p.expired(now) || p.ca != ca || p.requirePKI != s.cfg.ManagedFleetTLS()) {
				if p.active == 0 {
					p.client.Close()
					delete(d.peers, c)
					d.mu.Unlock()
					continue
				}
				p.wait = make(chan struct{})
			}
			if wait := p.wait; wait != nil {
				d.mu.Unlock()
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-wait:
					if p.err != nil {
						return nil, p.err
					}
					continue
				}
			}
			p.active++
			d.mu.Unlock()
			return p, nil
		}
		if len(d.peers) >= storageWindowCenters {
			d.mu.Unlock()
			return nil, ErrFleetPeerUnavailable
		}
		p := &dataPeer{wait: make(chan struct{}), requirePKI: s.cfg.ManagedFleetTLS()}
		d.peers[c] = p
		d.mu.Unlock()

		client, hash, err := s.dialStorageWSS(ctx, c, token)
		d.mu.Lock()
		if err == nil && d.closed {
			client.Close()
			err = context.Canceled
		}
		if err != nil {
			delete(d.peers, c)
			p.err = err
		} else {
			p.client, p.ca, p.created, p.active = client, hash, time.Now(), 1
		}
		close(p.wait)
		p.wait = nil
		d.mu.Unlock()
		return p, err
	}
}

func (s *Service) dialStorageWSS(ctx context.Context, c storageConnection, token string) (*fleetlink.DataClient, [32]byte, error) {
	origin := strings.TrimRight(c.endpoint(), "/")
	// Both CA-only sites and registrations with a pinned SPKI must use
	// the exact same certificate policy as HTTPS to this destination.
	ctx = context.WithValue(ctx, fleetTLSTargetKey{}, fleetTLSTarget{origin: origin, pin: c.CenterTLSFingerprint})
	tr, ca, err := s.newFleetTransport(ctx, origin+fleetlink.DataPath)
	if err != nil {
		return nil, ca, err
	}
	client, status, err := fleetlink.DialData(ctx, origin, token, tr.TLSClientConfig, tr.DialContext, dataLimits)
	if err != nil {
		var busy *fleetlink.DataRateLimit
		if errors.As(err, &busy) {
			return nil, ca, &fleetPeerError{Status: status, RetryAfter: busy.RetryAfter, responded: true}
		}
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			return nil, ca, &fleetPeerError{Status: status, responded: true}
		}
		return nil, ca, errors.Join(ErrFleetPeerUnavailable, err)
	}
	return client, ca, nil
}
