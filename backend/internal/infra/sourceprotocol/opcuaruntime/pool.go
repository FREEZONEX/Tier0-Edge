package opcuaruntime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sync"
	"time"
)

// maxSafeRevision matches the safe integer bound the Node pool enforced on
// configRevision before hashing it.
const maxSafeRevision = 1<<53 - 1

const (
	defaultIdle  = 60 * time.Second
	defaultLimit = 128
)

// poolWatch is one watch lease of an entry. Invalidating the entry cancels
// each lease so no watch waits forever for a lost session's next event.
type poolWatch struct {
	cancel context.CancelFunc
}

// poolEntry is one Source's cached session. The pool mutex guards the mutable
// coordination fields; conn and connErr are written once before readyDone
// closes and only read after receiving from it.
type poolEntry struct {
	owner      string
	key        string
	sourceID   int64
	generation uint64

	entryCtx    context.Context
	cancelEntry context.CancelFunc

	readyDone chan struct{}
	conn      connection
	connErr   error

	closeOnce sync.Once
	closing   chan struct{}

	watches     map[*poolWatch]struct{}
	users       int
	tail        chan struct{}
	timer       *time.Timer
	closed      bool
	invalidated bool
}

// sessionPool owns each Source's session. Operations borrow bounded leases.
type sessionPool struct {
	mu         sync.Mutex
	connect    Connector
	idle       time.Duration
	limit      int
	entries    map[string]*poolEntry
	closed     bool
	probeID    uint64
	generation uint64
}

func newSessionPool(connect Connector, idle time.Duration, limit int) *sessionPool {
	if idle <= 0 {
		idle = defaultIdle
	}
	if limit <= 0 {
		limit = defaultLimit
	}
	return &sessionPool{connect: connect, idle: idle, limit: limit, entries: make(map[string]*poolEntry)}
}

// ownerOf is the cache identity of the requester: one saved Source owns one
// entry; an unsaved probe (sourceId 0) never shares one.
func (p *sessionPool) ownerOf(sourceID int64) string {
	if sourceID > 0 {
		return fmt.Sprintf("%d:client", sourceID)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.probeID++
	return fmt.Sprintf("0:client:probe-%d", p.probeID)
}

// keyOf is the SHA-256 of the canonical revision, connection-only definition
// and credential. Credentials stay inside the trusted protocol process; the
// key is never logged.
func (p *sessionPool) keyOf(body Request) (string, error) {
	if body.ConfigRevision < 0 || body.ConfigRevision > maxSafeRevision {
		return "", fail(codeUnavailable)
	}
	raw, err := json.Marshal(body.Definition)
	if err != nil {
		return "", fail(codeUnavailable)
	}
	var definition any
	if err := json.Unmarshal(raw, &definition); err != nil {
		return "", fail(codeUnavailable)
	}
	strip(definition, "name", "description")
	// A Stream's monitored Node subset and sampling interval are lease scope,
	// not Source connection identity. Authorization remains on each operation.
	if opcua, ok := definition.(map[string]any)["opcua"]; ok {
		strip(opcua, "nodeIds", "samplingIntervalMs")
	}
	credRaw, err := json.Marshal(body.Credential)
	if err != nil {
		return "", fail(codeUnavailable)
	}
	var credential any
	if err := json.Unmarshal(credRaw, &credential); err != nil {
		return "", fail(codeUnavailable)
	}
	// Marshaling a decoded document emits sorted object keys at every level,
	// which is the canonical form the Node pool hashed.
	payload, err := json.Marshal(map[string]any{
		"credential": credential,
		"definition": definition,
		"revision":   body.ConfigRevision,
	})
	if err != nil {
		return "", fail(codeUnavailable)
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:]), nil
}

// strip removes keys from a decoded JSON object in place.
func strip(value any, keys ...string) {
	object, ok := value.(map[string]any)
	if !ok {
		return
	}
	for _, key := range keys {
		delete(object, key)
	}
}

// acquire returns the entry for owner with one lease taken, retiring stale
// generations first. The lease is taken under the same lock that resolves the
// entry, so an idle timer cannot fire in between.
func (p *sessionPool) acquire(owner, key string, body Request) (*poolEntry, error) {
	for {
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return nil, fail(codeUnavailable)
		}
		e := p.entries[owner]
		if e == nil {
			if len(p.entries) >= p.limit {
				p.mu.Unlock()
				return nil, fail(codeUnavailable)
			}
			e = p.newEntryLocked(owner, key, body)
			e.users++
			p.mu.Unlock()
			p.startConnect(e, body)
			return e, nil
		}
		if e.key == key && !e.closed && (e.timer == nil || e.timer.Stop()) {
			e.users++
			e.timer = nil
			p.mu.Unlock()
			return e, nil
		}
		p.mu.Unlock()
		p.retire(e)
	}
}

// newEntryLocked installs a fresh generation. A single-flight connection
// attempt is installed before any asynchronous work through startConnect.
func (p *sessionPool) newEntryLocked(owner, key string, body Request) *poolEntry {
	p.generation++
	entryCtx, cancelEntry := context.WithCancel(context.Background())
	resolved := make(chan struct{})
	close(resolved)
	e := &poolEntry{
		owner:       owner,
		key:         key,
		sourceID:    body.SourceID,
		generation:  p.generation,
		entryCtx:    entryCtx,
		cancelEntry: cancelEntry,
		readyDone:   make(chan struct{}),
		closing:     make(chan struct{}),
		watches:     make(map[*poolWatch]struct{}),
		tail:        resolved,
	}
	p.entries[owner] = e
	return e
}

// startConnect begins the entry's only connection attempt. Every waiter
// observes the same outcome through readyDone.
func (p *sessionPool) startConnect(e *poolEntry, body Request) {
	lease := Lease{Generation: e.generation, Invalidate: func() { p.invalidate(e) }}
	go func() {
		conn, err := p.connect.Connect(e.entryCtx, body, lease)
		e.conn = conn
		e.connErr = err
		close(e.readyDone)
	}()
}

// Run borrows the Source's session for one operation. A watch holds its lease
// for the life of the stream and does not block serialized short operations.
func (p *sessionPool) Run(ctx context.Context, body Request, action func(connection, context.Context) error, watch bool) error {
	if ctx.Err() != nil || p.isClosed() {
		return fail(codeUnavailable)
	}
	// A preflight must verify the current credentials on a new Session. Keep
	// the original SourceID for its PKI identity, but never borrow its live entry.
	cacheSourceID := body.SourceID
	if body.FreshSession {
		cacheSourceID = 0
	}
	owner := p.ownerOf(cacheSourceID)
	key, err := p.keyOf(body)
	if err != nil {
		return err
	}
	e, err := p.acquire(owner, key, body)
	if err != nil {
		return err
	}
	// bail mirrors the Node catch clause: every failure marks the connection
	// unusable except a watch ended by its own request cancellation.
	bail := func(err error) error {
		if !watch || ctx.Err() == nil {
			p.invalidate(e)
		}
		return err
	}

	var lease *poolWatch
	var watchCtx context.Context
	if watch {
		var cancel context.CancelFunc
		watchCtx, cancel = context.WithCancel(context.Background())
		lease = &poolWatch{cancel: cancel}
		p.mu.Lock()
		e.watches[lease] = struct{}{}
		p.mu.Unlock()
	}

	combined, cancelCombined := context.WithCancel(ctx)
	entryStop := context.AfterFunc(e.entryCtx, cancelCombined)
	var watchStop func() bool
	if watch {
		watchStop = context.AfterFunc(watchCtx, cancelCombined)
	}
	// A cancelled request discards a short operation's entry at once: the
	// state behind an interrupted operation is not reusable.
	var abortStop func() bool
	if !watch {
		abortStop = context.AfterFunc(ctx, func() { p.retire(e) })
	}

	var mine chan struct{}
	defer func() {
		if abortStop != nil {
			abortStop()
		}
		if lease != nil {
			p.mu.Lock()
			delete(e.watches, lease)
			p.mu.Unlock()
			lease.cancel()
		}
		if mine != nil {
			close(mine)
		}
		aborted := combined.Err() != nil
		retireNow := p.leave(e, watch, aborted, cacheSourceID)
		entryStop()
		if watchStop != nil {
			watchStop()
		}
		cancelCombined()
		// The abort listener above can be stopped by this defer before its
		// AfterFunc ever runs: context cancellation and this return race, and
		// Node fires its abort listeners synchronously. Retire here as well so
		// a cancelled request always discards the entry it raced with.
		if retireNow || (!watch && ctx.Err() != nil) {
			p.retire(e)
		}
	}()

	select {
	case <-e.readyDone:
	case <-combined.Done():
		return bail(fail(codeUnavailable))
	}
	if e.connErr != nil {
		return bail(e.connErr)
	}
	conn := e.conn
	if !watch {
		// The queue slot is taken before waiting on the predecessor, so a
		// cancelled waiter still keeps later requests behind the active
		// operation.
		p.mu.Lock()
		prev := e.tail
		mine = make(chan struct{})
		next := make(chan struct{})
		e.tail = next
		p.mu.Unlock()
		go func() {
			<-prev
			<-mine
			close(next)
		}()
		select {
		case <-prev:
		case <-combined.Done():
		}
	}
	p.mu.Lock()
	stale := combined.Err() != nil || e.closed || e.invalidated
	p.mu.Unlock()
	if stale {
		return bail(fail(codeUnavailable))
	}
	if err := action(conn, combined); err != nil {
		return bail(err)
	}
	return nil
}

// leave drops one lease and reports whether the entry must retire now:
// invalidated entries retire once empty; watch, probe and aborted leases
// retire immediately; anything else arms the idle timer.
func (p *sessionPool) leave(e *poolEntry, watch, aborted bool, sourceID int64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	e.users--
	switch {
	case e.invalidated:
		return e.users == 0
	case (watch || sourceID == 0 || aborted) && e.users == 0:
		return true
	case !e.closed && e.users == 0:
		// Leave headroom for service latency and for servers that negotiate a
		// shorter session than requested. Never park a zero-duration session.
		idle := min(p.idle, e.conn.RevisedTimeout()/2)
		e.timer = time.AfterFunc(idle, func() { p.retire(e) })
	}
	return false
}

// invalidate drops a connection that reported itself unusable. Only watch
// leases are cancelled: an ordinary operation may already have a side effect
// and must finish once. Existing leases finish before cleanup, so cleanup
// never closes a replacement generation.
func (p *sessionPool) invalidate(e *poolEntry) {
	p.mu.Lock()
	if e.closed || e.invalidated {
		p.mu.Unlock()
		return
	}
	e.invalidated = true
	if e.timer != nil {
		e.timer.Stop()
		e.timer = nil
	}
	if p.entries[e.owner] == e {
		delete(p.entries, e.owner)
	}
	leases := make([]context.CancelFunc, 0, len(e.watches))
	for watch := range e.watches {
		leases = append(leases, watch.cancel)
	}
	users := e.users
	p.mu.Unlock()
	for _, cancel := range leases {
		cancel()
	}
	if users == 0 {
		go p.retire(e)
	}
}

// retire retires an entry idempotently: it stops accepting work, cancels the
// entry context, and closes the single-flight connection once connecting
// settles — even when it failed. Entry cleanup is awaited by callers that
// must observe the closed connection before returning.
func (p *sessionPool) retire(e *poolEntry) {
	p.mu.Lock()
	if !e.closed {
		e.closed = true
		e.cancelEntry()
		if e.timer != nil {
			e.timer.Stop()
			e.timer = nil
		}
		if p.entries[e.owner] == e {
			delete(p.entries, e.owner)
		}
	}
	p.mu.Unlock()
	<-e.readyDone
	e.closeOnce.Do(func() {
		if e.conn != nil {
			_ = e.conn.Close(context.WithoutCancel(context.Background()))
		}
		close(e.closing)
	})
	<-e.closing
}

func (p *sessionPool) isClosed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closed
}

// ReleaseSource retires every entry of one Source.
func (p *sessionPool) ReleaseSource(ctx context.Context, sourceID int64) error {
	p.mu.Lock()
	var targets []*poolEntry
	for _, e := range p.entries {
		if e.sourceID == sourceID {
			targets = append(targets, e)
		}
	}
	p.mu.Unlock()
	for _, e := range targets {
		p.retire(e)
	}
	return nil
}

// Close rejects all new requests and retires every entry.
func (p *sessionPool) Close(ctx context.Context) error {
	p.mu.Lock()
	p.closed = true
	all := make([]*poolEntry, 0, len(p.entries))
	for _, e := range p.entries {
		all = append(all, e)
	}
	p.mu.Unlock()
	for _, e := range all {
		p.retire(e)
	}
	return nil
}
