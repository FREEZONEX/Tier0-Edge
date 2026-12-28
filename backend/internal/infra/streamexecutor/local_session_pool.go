package streamexecutor

import (
	"context"
	"sync"
	"time"

	"backend/internal/streamexec"
)

const (
	maxLocalProgramIdleSessions = 8
	localProgramSessionIdleTime = time.Second
)

type localProgramSession struct {
	process  *localProcess
	reader   *streamexec.ExchangeReader
	scope    string
	requests int
	idle     *time.Timer
}

type localProgramSessionPool struct {
	mu        sync.Mutex
	processMu sync.Mutex
	idle      []*localProgramSession // least-recently-used first
	maxIdle   int
}

func newLocalProgramSessionPool(slots int) *localProgramSessionPool {
	if slots < 1 {
		slots = 1
	}
	if slots > maxLocalProgramIdleSessions {
		slots = maxLocalProgramIdleSessions
	}
	return &localProgramSessionPool{maxIdle: slots}
}

func (p *localProgramSessionPool) take(scope string) *localProgramSession {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, session := range p.idle {
		if session.scope != scope || session.idle == nil || !session.idle.Stop() {
			continue
		}
		session.idle = nil
		p.idle = append(p.idle[:i], p.idle[i+1:]...)
		return session
	}
	return nil
}

func (p *localProgramSessionPool) acquire(ctx context.Context, executor *Local, scope string) (*localProgramSession, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if session := p.take(scope); session != nil {
		if err := ctx.Err(); err != nil {
			session.process.abort()
			return nil, err
		}
		return session, nil
	}

	// Serialize eviction/reaping with process startup so evicted PIDs are gone
	// before a replacement process can increase the bounded process total.
	p.processMu.Lock()
	defer p.processMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if session := p.take(scope); session != nil {
		if err := ctx.Err(); err != nil {
			session.process.abort()
			return nil, err
		}
		return session, nil
	}
	p.evictOldestIfFullLocked()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	process, err := executor.startSession(context.Background(), "-controlled-session")
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		process.abort()
		return nil, err
	}
	return &localProgramSession{process: process, reader: streamexec.NewExchangeReader(process.stdout), scope: scope}, nil
}

// processMu is held. Remove the LRU entry under mu, then reap without holding
// mu so timer callbacks and borrowers never block on a process wait while
// owning the pool state lock.
func (p *localProgramSessionPool) evictOldestIfFullLocked() {
	p.mu.Lock()
	if len(p.idle) < p.maxIdle {
		p.mu.Unlock()
		return
	}
	oldest := p.idle[0]
	p.idle = p.idle[1:]
	if oldest.idle != nil {
		oldest.idle.Stop()
		oldest.idle = nil
	}
	p.mu.Unlock()
	oldest.process.abort()
}

func (p *localProgramSessionPool) release(ctx context.Context, session *localProgramSession) bool {
	p.processMu.Lock()
	defer p.processMu.Unlock()

	p.mu.Lock()
	session.idle = time.AfterFunc(localProgramSessionIdleTime, func() {
		p.expire(session)
	})
	p.idle = append(p.idle, session)
	excess := len(p.idle) - p.maxIdle
	var overflow []*localProgramSession
	if excess > 0 {
		overflow = append(overflow, p.idle[:excess]...)
		p.idle = p.idle[excess:]
		for _, old := range overflow {
			if old.idle != nil {
				old.idle.Stop()
				old.idle = nil
			}
		}
	}
	if ctx.Err() != nil {
		for i, idle := range p.idle {
			if idle == session {
				p.idle = append(p.idle[:i], p.idle[i+1:]...)
				break
			}
		}
		session.idle.Stop()
		session.idle = nil
		p.mu.Unlock()
		for _, old := range overflow {
			old.process.abort()
		}
		session.process.abort()
		return false
	}
	p.mu.Unlock()
	for _, old := range overflow {
		old.process.abort()
	}
	return true
}

func (p *localProgramSessionPool) expire(session *localProgramSession) {
	p.processMu.Lock()
	defer p.processMu.Unlock()
	p.mu.Lock()
	for i, idle := range p.idle {
		if idle == session {
			p.idle = append(p.idle[:i], p.idle[i+1:]...)
			session.idle = nil
			p.mu.Unlock()
			session.process.abort()
			return
		}
	}
	p.mu.Unlock()
}

func (p *localProgramSessionPool) idleCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.idle)
}

func (p *localProgramSessionPool) maxRequestsReached(session *localProgramSession) bool {
	return session.requests >= streamexec.MaxProgramSessionRequests
}
