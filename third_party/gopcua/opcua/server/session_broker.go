package server

import (
	cryptorand "crypto/rand"
	"encoding/binary"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/gopcua/opcua/ua"
)

type session struct {
	cfg sessionConfig

	ID                *ua.NodeID
	AuthTokenID       *ua.NodeID
	serverNonce       []byte
	remoteCertificate []byte

	PublishRequests chan PubReq

	// lastSeen is the last request seen for this session. The broker expires a
	// session whose client stayed silent past its negotiated sessionTimeout.
	// Guarded by sessionBroker.mu.
	lastSeen time.Time
}

type sessionConfig struct {
	sessionTimeout time.Duration
}

type sessionBroker struct {
	// mu protects concurrent modification of s
	mu sync.Mutex

	// s contains all sessions watched by the session broker
	s      map[string]*session
	logger Logger
	// limit caps concurrently open sessions; zero means no limit.
	limit int
	// now is the clock, replaceable by tests.
	now func() time.Time
}

func newSessionBroker(logger Logger) *sessionBroker {
	return &sessionBroker{
		s:      make(map[string]*session),
		logger: logger,
		now:    time.Now,
	}
}

func (sb *sessionBroker) NewSession() *session {
	s := &session{
		ID:              ua.NewGUIDNodeID(1, uuid.New().String()),
		AuthTokenID:     ua.NewNumericNodeID(0, newAuthTokenID()),
		PublishRequests: make(chan PubReq, 100),
	}

	sb.mu.Lock()
	if sb.limit > 0 && len(sb.s) >= sb.limit {
		sb.mu.Unlock()
		return nil
	}
	s.lastSeen = sb.clock()
	sb.s[s.AuthTokenID.String()] = s
	sb.mu.Unlock()

	return s
}

// newAuthTokenID draws the session's authentication token from the system
// random source. A predictable token lets a peer guess an identifier that the
// server treats as proof of the session, so math/rand is not acceptable here.
func newAuthTokenID() uint32 {
	var token [4]byte
	if _, err := cryptorand.Read(token[:]); err != nil {
		panic("opcua: cannot read the session token entropy source: " + err.Error())
	}
	id := binary.LittleEndian.Uint32(token[:])
	if id == 0 {
		// Zero is not a usable token; redraw rather than fall back to a
		// predictable value.
		return newAuthTokenID()
	}
	return id
}

func (sb *sessionBroker) Close(authToken *ua.NodeID) error {
	if authToken == nil {
		return nil
	}
	sb.mu.Lock()
	defer sb.mu.Unlock()

	if sb.s[authToken.String()] == nil {
		if sb.logger != nil {
			sb.logger.Warn("sessionBroker.Close: error looking up session %v", authToken)
		}
	}
	delete(sb.s, authToken.String())

	return nil
}

func (sb *sessionBroker) Session(authToken *ua.NodeID) *session {
	if authToken == nil {
		return nil
	}
	sb.mu.Lock()
	defer sb.mu.Unlock()

	s := sb.s[authToken.String()]
	if s == nil {
		if sb.logger != nil {
			sb.logger.Warn("sessionBroker.Session: error looking up session %v", authToken)
		}
		return nil
	}
	// A client that stayed silent past the negotiated timeout has lost its
	// session; the server enforces the timeout instead of leaving it open.
	if timeout := s.cfg.sessionTimeout; timeout > 0 && sb.clock().Sub(s.lastSeen) > timeout {
		delete(sb.s, authToken.String())
		if sb.logger != nil {
			sb.logger.Info("sessionBroker.Session: session %v expired", authToken)
		}
		return nil
	}
	s.lastSeen = sb.clock()
	return s
}

// Expire drops every session whose client stayed silent past its negotiated
// timeout and returns how many were removed.
func (sb *sessionBroker) Expire() int {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	now := sb.clock()
	expired := 0
	for key, s := range sb.s {
		if timeout := s.cfg.sessionTimeout; timeout > 0 && now.Sub(s.lastSeen) > timeout {
			delete(sb.s, key)
			expired++
		}
	}
	if expired > 0 && sb.logger != nil {
		sb.logger.Info("sessionBroker: expired %d idle sessions", expired)
	}
	return expired
}

// clock returns the broker's time source.
func (sb *sessionBroker) clock() time.Time {
	if sb.now != nil {
		return sb.now()
	}
	return time.Now()
}
