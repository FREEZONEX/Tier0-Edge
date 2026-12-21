package opcdaruntime

import (
	"context"
	"errors"
	"sync"
	"time"
)

var ErrManagerClosed = errors.New("opcda: connection manager closed")

// session is the subset of a DCOM client owned by a source lease.
type session interface {
	Read(context.Context, []string) ([]Reading, error)
	Close(context.Context)
}

type connector func(context.Context, Config) (session, error)

type sourceSession struct {
	mu       sync.Mutex
	config   Config
	client   session
	released bool
}

// Manager owns isolated, reusable connections indexed by Source ID. It retries
// a failed read once after discarding the failed connection. Reads have no
// device side effects; a failed or canceled read is never reported as success.
type Manager struct {
	mu      sync.Mutex
	sources map[int64]*sourceSession
	closed  bool
	connect connector
}

func NewManager() *Manager {
	return newManager(func(ctx context.Context, cfg Config) (session, error) { return Connect(ctx, cfg) })
}

func newManager(connect connector) *Manager {
	return &Manager{sources: make(map[int64]*sourceSession), connect: connect}
}

// Read uses the source's connection and reconnects after a transport failure.
// A configuration or credential change replaces the old connection before use.
func (m *Manager) Read(ctx context.Context, sourceID int64, cfg Config, itemIDs []string) ([]Reading, error) {
	if sourceID <= 0 {
		return nil, errors.New("opcda: invalid source ID")
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, ErrManagerClosed
	}
	entry := m.sources[sourceID]
	if entry == nil {
		entry = &sourceSession{}
		m.sources[sourceID] = entry
	}
	m.mu.Unlock()

	entry.mu.Lock()
	defer entry.mu.Unlock()
	if entry.released {
		return nil, ErrManagerClosed
	}
	if entry.client != nil && entry.config != cfg {
		closeSession(entry.client)
		entry.client = nil
	}
	entry.config = cfg
	for attempt := 0; attempt < 2; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if entry.client == nil {
			client, err := m.connect(ctx, cfg)
			if err != nil {
				return nil, err
			}
			entry.client = client
		}
		readings, err := entry.client.Read(ctx, itemIDs)
		if err == nil {
			return readings, nil
		}
		closeSession(entry.client)
		entry.client = nil
		if attempt == 1 || ctx.Err() != nil {
			return nil, err
		}
	}
	panic("unreachable")
}

// Browse uses the source's connection and reconnects after a transport failure.
func (m *Manager) Browse(ctx context.Context, sourceID int64, cfg Config, branch, filter string) ([]BrowseNode, error) {
	if sourceID <= 0 {
		return nil, errors.New("opcda: invalid source ID")
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, ErrManagerClosed
	}
	entry := m.sources[sourceID]
	if entry == nil {
		entry = &sourceSession{}
		m.sources[sourceID] = entry
	}
	m.mu.Unlock()

	entry.mu.Lock()
	defer entry.mu.Unlock()
	if entry.released {
		return nil, ErrManagerClosed
	}
	if entry.client != nil && entry.config != cfg {
		closeSession(entry.client)
		entry.client = nil
	}
	entry.config = cfg
	for attempt := 0; attempt < 2; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if entry.client == nil {
			client, err := m.connect(ctx, cfg)
			if err != nil {
				return nil, err
			}
			entry.client = client
		}
		browser, ok := entry.client.(interface {
			Browse(context.Context, string, string) ([]BrowseNode, error)
		})
		if !ok {
			return nil, errors.New("opcda: browse is unavailable")
		}
		nodes, err := browser.Browse(ctx, branch, filter)
		if err == nil {
			return nodes, nil
		}
		closeSession(entry.client)
		entry.client = nil
		if attempt == 1 || ctx.Err() != nil {
			return nil, err
		}
	}
	panic("unreachable")
}

// Write uses the source's connection without replaying a failed write. A
// transport failure discards the session so the next operation reconnects.
func (m *Manager) Write(ctx context.Context, sourceID int64, cfg Config, itemIDs []string, values []any) ([]WriteResult, error) {
	if sourceID <= 0 {
		return nil, errors.New("opcda: invalid source ID")
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, ErrManagerClosed
	}
	entry := m.sources[sourceID]
	if entry == nil {
		entry = &sourceSession{}
		m.sources[sourceID] = entry
	}
	m.mu.Unlock()

	entry.mu.Lock()
	defer entry.mu.Unlock()
	if entry.released {
		return nil, ErrManagerClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if entry.client != nil && entry.config != cfg {
		closeSession(entry.client)
		entry.client = nil
	}
	entry.config = cfg
	if entry.client == nil {
		client, err := m.connect(ctx, cfg)
		if err != nil {
			return nil, err
		}
		entry.client = client
	}
	writer, ok := entry.client.(interface {
		Write(context.Context, []string, []any) ([]WriteResult, error)
	})
	if !ok {
		return nil, errors.New("opcda: write is unavailable")
	}
	results, err := writer.Write(ctx, itemIDs, values)
	if err != nil {
		closeSession(entry.client)
		entry.client = nil
		return nil, err
	}
	return results, nil
}

// Release removes and closes a source's connection. A later read starts a new
// lease; an already waiting read on the old lease is rejected.
func (m *Manager) Release(sourceID int64) {
	m.mu.Lock()
	entry := m.sources[sourceID]
	delete(m.sources, sourceID)
	m.mu.Unlock()
	if entry != nil {
		entry.release()
	}
}

// Close prevents new reads and releases all existing source connections.
func (m *Manager) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	entries := m.sources
	m.sources = nil
	m.mu.Unlock()
	for _, entry := range entries {
		entry.release()
	}
}

func (s *sourceSession) release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.released = true
	if s.client != nil {
		closeSession(s.client)
		s.client = nil
	}
	// Do not retain credentials after a lease is released.
	s.config = Config{}
}

func closeSession(client session) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	client.Close(ctx)
}
