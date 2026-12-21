package opcuaruntime

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"backend/internal/domain/sourcestream"
	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/ua"
	"github.com/stretchr/testify/require"
)

// fakeConn is a scripted connection that only counts closes.
type fakeConn struct {
	id     int
	mu     sync.Mutex
	closes int
}

func newFakeConn(id int) *fakeConn { return &fakeConn{id: id} }

func (c *fakeConn) closeCount() int { c.mu.Lock(); defer c.mu.Unlock(); return c.closes }

func (c *fakeConn) RevisedTimeout() time.Duration { return sessionTimeout }

func (c *fakeConn) Close(context.Context) error {
	c.mu.Lock()
	c.closes++
	c.mu.Unlock()
	return nil
}

func (c *fakeConn) Read(context.Context, ...*ua.ReadValueID) ([]*ua.DataValue, error) {
	return nil, nil
}

func (c *fakeConn) Browse(context.Context, *ua.BrowseDescription) (*ua.BrowseResult, error) {
	return nil, nil
}

func (c *fakeConn) BrowseNext(context.Context, []byte, bool) (*ua.BrowseResult, error) {
	return nil, nil
}

func (c *fakeConn) Write(context.Context, *ua.WriteValue) (ua.StatusCode, error) {
	return ua.StatusOK, nil
}

func (c *fakeConn) Call(context.Context, *ua.CallMethodRequest) (*ua.CallMethodResult, error) {
	return nil, nil
}

func (c *fakeConn) NamespaceArray(context.Context) ([]string, error) { return nil, nil }

func (c *fakeConn) Subscribe(context.Context, *opcua.SubscriptionParameters, chan<- *opcua.PublishNotificationData) (subscription, error) {
	return nil, nil
}

// fakeConnector records every lease it hands out and scripts outcomes per
// attempt.
type fakeConnector struct {
	mu     sync.Mutex
	leases []Lease
	conns  []*fakeConn
	script func(attempt int) (connection, error)
}

// Connect records the lease, then runs the script without holding the mutex:
// a scripted attempt may block on test coordination.
func (f *fakeConnector) Connect(_ context.Context, _ Request, lease Lease) (connection, error) {
	f.mu.Lock()
	f.leases = append(f.leases, lease)
	attempt := len(f.leases)
	script := f.script
	if script == nil {
		script = func(attempt int) (connection, error) { return newFakeConn(attempt), nil }
	}
	f.mu.Unlock()
	conn, err := script(attempt)
	if fake, ok := conn.(*fakeConn); ok {
		f.mu.Lock()
		f.conns = append(f.conns, fake)
		f.mu.Unlock()
	}
	return conn, err
}

func (f *fakeConnector) attemptCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.leases)
}

func (f *fakeConnector) leaseAt(index int) Lease {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.leases[index]
}

func (f *fakeConnector) connAt(index int) *fakeConn {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.conns[index]
}

func poolBody(sourceID int64, revision int64, mutate ...func(*sourcestream.SourceDefinition)) Request {
	definition := sourcestream.SourceDefinition{
		Name:        "pool fixture",
		Description: "pool fixture description",
		Protocol:    "opcua",
		Endpoint:    "opc.tcp://device:4840",
		OPCUA: &sourcestream.OPCUAConnection{
			SecurityMode:       "None",
			SecurityPolicy:     "None",
			NodeIDs:            []string{"ns=1;s=Value"},
			SamplingIntervalMs: 100,
		},
	}
	for _, change := range mutate {
		change(&definition)
	}
	return Request{
		SourceID:       sourceID,
		ConfigRevision: revision,
		Definition:     definition,
		Credential:     sourcestream.Credential{Kind: "basic", Username: "operator", Secret: "secret"},
	}
}

func runAsync(p *sessionPool, ctx context.Context, body Request, action func(connection, context.Context) error, watch bool) <-chan error {
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx, body, action, watch) }()
	return done
}

func nop(_ connection, _ context.Context) error { return nil }

func requireUnavailable(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	var failure *Error
	require.True(t, errors.As(err, &failure), "expected unavailable, got %v", err)
	require.Equal(t, codeUnavailable, failure.Code)
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("condition not met within timeout")
}

func entryOf(t *testing.T, p *sessionPool, owner string) *poolEntry {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.entries[owner]
}

func entryCountOf(p *sessionPool) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.entries)
}

func entryUsers(p *sessionPool, e *poolEntry) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return e.users
}

// sequentialLog records action phases under a mutex so ordering assertions do
// not race.
type sequentialLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *sequentialLog) add(line string) {
	l.mu.Lock()
	l.lines = append(l.lines, line)
	l.mu.Unlock()
}

func (l *sequentialLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.lines...)
}

// Port of "session pool bounds, cancelled generation cleanup and serialization
// contract".
func TestPoolBoundsGenerationCleanupAndSerialization(t *testing.T) {
	connector := &fakeConnector{}
	p := newSessionPool(connector, 100*time.Millisecond, 1)
	defer p.Close(context.Background())

	body := poolBody(1, 0)
	log := &sequentialLog{}
	ids := make(chan int, 4)
	gate := make(chan struct{})
	started := make(chan int, 1)

	first := runAsync(p, context.Background(), body, func(c connection, _ context.Context) error {
		log.add("first:start")
		started <- c.(*fakeConn).id
		<-gate
		log.add("first:end")
		return nil
	}, false)
	require.Equal(t, 1, <-started)

	second := runAsync(p, context.Background(), body, func(c connection, _ context.Context) error {
		log.add("second:start")
		ids <- c.(*fakeConn).id
		log.add("second:end")
		return nil
	}, false)

	e := entryOf(t, p, "1:client")
	require.NotNil(t, e)
	waitFor(t, func() bool { return entryUsers(p, e) == 2 })

	require.Equal(t, []string{"first:start"}, log.snapshot())
	close(gate)
	require.NoError(t, <-first)
	require.NoError(t, <-second)
	require.Equal(t, []string{"first:start", "first:end", "second:start", "second:end"}, log.snapshot())
	require.Equal(t, 1, <-ids)
	require.Equal(t, 1, connector.attemptCount())

	// The connection bound covers every requester, including unsaved probes.
	requireUnavailable(t, p.Run(context.Background(), poolBody(2, 0), nop, false))
	requireUnavailable(t, p.Run(context.Background(), poolBody(0, 0), nop, false))
	require.Equal(t, 1, connector.attemptCount(), "the bound must reject before connecting")

	// A connection revision change retires the old generation.
	old := entryOf(t, p, "1:client")
	require.NotNil(t, old)
	var revisionID int
	require.NoError(t, p.Run(context.Background(), poolBody(1, 2), func(c connection, _ context.Context) error {
		revisionID = c.(*fakeConn).id
		return nil
	}, false))
	require.Equal(t, 2, revisionID)
	require.Equal(t, 1, connector.connAt(0).closeCount())

	// Old generation cleanup leaves the current generation intact.
	p.retire(old)
	var againID int
	require.NoError(t, p.Run(context.Background(), poolBody(1, 2), func(c connection, _ context.Context) error {
		againID = c.(*fakeConn).id
		return nil
	}, false))
	require.Equal(t, 2, againID)
	require.Equal(t, 2, connector.attemptCount())
	require.Equal(t, 0, connector.connAt(1).closeCount(), "old generation cleanup must not close the replacement")

	// The retained session closes at the idle deadline.
	waitFor(t, func() bool { return connector.connAt(1).closeCount() == 1 })
	waitFor(t, func() bool { return entryCountOf(p) == 0 })
	require.Equal(t, 2, connector.attemptCount())

	require.NoError(t, p.Close(context.Background()))
	requireUnavailable(t, p.Run(context.Background(), body, nop, false))
}

// Port of "invalidated generation never closes an active lease or a
// replacement generation".
func TestPoolInvalidatedGenerationKeepsActiveLeaseAndReplacement(t *testing.T) {
	connector := &fakeConnector{}
	p := newSessionPool(connector, time.Minute, 0)
	defer p.Close(context.Background())

	body := poolBody(1, 0)
	finish := make(chan struct{})
	started := make(chan int, 1)
	running := runAsync(p, context.Background(), body, func(c connection, _ context.Context) error {
		started <- c.(*fakeConn).id
		<-finish
		return nil
	}, false)
	require.Equal(t, 1, <-started)

	lease := connector.leaseAt(0)
	lease.Invalidate()
	require.Equal(t, 0, connector.connAt(0).closeCount(), "invalidate must not close a borrowed operation in progress")

	var replacementID int
	require.NoError(t, p.Run(context.Background(), body, func(c connection, _ context.Context) error {
		replacementID = c.(*fakeConn).id
		return nil
	}, false))
	require.Equal(t, 2, replacementID)

	lease.Invalidate() // an old invalidator is idempotent

	close(finish)
	require.NoError(t, <-running)
	waitFor(t, func() bool { return connector.connAt(0).closeCount() == 1 })
	require.Equal(t, 0, connector.connAt(1).closeCount(), "old generation cleanup must not close the replacement")

	var reusedID int
	require.NoError(t, p.Run(context.Background(), body, func(c connection, _ context.Context) error {
		reusedID = c.(*fakeConn).id
		return nil
	}, false))
	require.Equal(t, 2, reusedID)
	require.Equal(t, 1, connector.connAt(0).closeCount())
}

// Port of "invalidating a lost session wakes all watches without cancelling an
// in-flight operation or its replacement".
func TestPoolInvalidateWakesWatchesWithoutCancellingOperation(t *testing.T) {
	connector := &fakeConnector{}
	p := newSessionPool(connector, time.Minute, 0)
	defer p.Close(context.Background())

	body := poolBody(19, 0)
	watchCtxA, cancelA := context.WithCancel(context.Background())
	defer cancelA()
	watchCtxB, cancelB := context.WithCancel(context.Background())
	defer cancelB()

	watchStarted := make(chan int, 4)
	runWatch := func(ctx context.Context) <-chan error {
		return runAsync(p, ctx, body, func(c connection, wctx context.Context) error {
			watchStarted <- c.(*fakeConn).id
			<-wctx.Done()
			return nil
		}, true)
	}
	watchA := runWatch(watchCtxA)
	watchB := runWatch(watchCtxB)
	require.Equal(t, 1, <-watchStarted)
	require.Equal(t, 1, <-watchStarted)

	finish := make(chan struct{})
	started := make(chan int, 1)
	running := runAsync(p, context.Background(), body, func(c connection, rctx context.Context) error {
		started <- c.(*fakeConn).id
		<-finish
		if rctx.Err() != nil {
			return errors.New("ordinary operation context was cancelled")
		}
		return nil
	}, false)
	require.Equal(t, 1, <-started)

	connector.leaseAt(0).Invalidate()
	require.NoError(t, <-watchA)
	require.NoError(t, <-watchB)
	select {
	case err := <-running:
		t.Fatalf("ordinary operation ended early: %v", err)
	default:
	}
	require.Equal(t, 0, connector.connAt(0).closeCount(), "ordinary operation is still borrowed; never cancel or re-dispatch its side effect")

	var replacementID int
	require.NoError(t, p.Run(context.Background(), body, func(c connection, _ context.Context) error {
		replacementID = c.(*fakeConn).id
		return nil
	}, false))
	require.Equal(t, 2, replacementID)

	connector.leaseAt(0).Invalidate() // the old invalidator is idempotent
	close(finish)
	require.NoError(t, <-running)
	waitFor(t, func() bool { return connector.connAt(0).closeCount() == 1 })

	var reusedID int
	require.NoError(t, p.Run(context.Background(), body, func(c connection, _ context.Context) error {
		reusedID = c.(*fakeConn).id
		return nil
	}, false))
	require.Equal(t, 2, reusedID)
	require.Equal(t, 1, connector.connAt(0).closeCount())
}

func TestPoolReusesConnectionUntilConfigChanges(t *testing.T) {
	connector := &fakeConnector{}
	p := newSessionPool(connector, time.Minute, 0)
	defer p.Close(context.Background())

	seen := make(chan int, 8)
	record := func(c connection, _ context.Context) error {
		seen <- c.(*fakeConn).id
		return nil
	}
	base := poolBody(11, 1)

	require.NoError(t, p.Run(context.Background(), base, record, false))
	require.Equal(t, 1, <-seen)
	require.NoError(t, p.Run(context.Background(), base, record, false))
	require.Equal(t, 1, <-seen)
	require.Equal(t, 1, connector.attemptCount())
	require.Equal(t, 0, connector.connAt(0).closeCount())

	// Display-only changes and Stream lease scope do not split the entry.
	renamed := poolBody(11, 1, func(d *sourcestream.SourceDefinition) {
		d.Name = "renamed"
		d.Description = "redescribed"
		d.OPCUA.NodeIDs = []string{"ns=1;s=Other", "ns=1;s=Value"}
		d.OPCUA.SamplingIntervalMs = 250
	})
	require.NoError(t, p.Run(context.Background(), renamed, record, false))
	require.Equal(t, 1, <-seen)
	require.Equal(t, 1, connector.attemptCount())

	// A connection revision change retires the cached entry.
	require.NoError(t, p.Run(context.Background(), poolBody(11, 2), record, false))
	require.Equal(t, 2, <-seen)
	require.Equal(t, 1, connector.connAt(0).closeCount())

	// A security change is connection identity too.
	secured := poolBody(11, 2, func(d *sourcestream.SourceDefinition) {
		d.OPCUA.SecurityPolicy = "Basic256Sha256"
	})
	require.NoError(t, p.Run(context.Background(), secured, record, false))
	require.Equal(t, 3, <-seen)
	require.Equal(t, 1, connector.connAt(1).closeCount())

	// Credentials participate in the key but never reach a log.
	recredentialed := secured
	recredentialed.Credential = sourcestream.Credential{Kind: "basic", Username: "operator", Secret: "rotated"}
	require.NoError(t, p.Run(context.Background(), recredentialed, record, false))
	require.Equal(t, 4, <-seen)
	require.Equal(t, 1, connector.connAt(2).closeCount())
	require.Equal(t, 4, connector.attemptCount())
}

func TestPoolShortOperationCancellationKeepsQueueOrder(t *testing.T) {
	connector := &fakeConnector{}
	p := newSessionPool(connector, time.Minute, 0)
	defer p.Close(context.Background())

	body := poolBody(1, 0)
	log := &sequentialLog{}
	started := make(chan struct{}, 1)

	op1Ctx, cancelOp1 := context.WithCancel(context.Background())
	op1 := runAsync(p, op1Ctx, body, func(_ connection, ctx context.Context) error {
		log.add("op1:start")
		started <- struct{}{}
		select {
		case <-ctx.Done():
			log.add("op1:cancelled")
			return ctx.Err()
		}
	}, false)
	<-started

	op2 := runAsync(p, context.Background(), body, func(connection, context.Context) error {
		log.add("op2:start")
		return nil
	}, false)
	op3 := runAsync(p, context.Background(), body, func(connection, context.Context) error {
		log.add("op3:start")
		return nil
	}, false)

	e := entryOf(t, p, "1:client")
	require.NotNil(t, e)
	waitFor(t, func() bool { return entryUsers(p, e) == 3 })

	// A cancelled short operation retires the entry at once: the queued
	// requests fail in place and never overlap the active operation.
	cancelOp1()
	require.ErrorIs(t, <-op1, context.Canceled)
	requireUnavailable(t, <-op2)
	requireUnavailable(t, <-op3)
	require.Equal(t, []string{"op1:start", "op1:cancelled"}, log.snapshot())

	// The next request reconnects on a fresh generation.
	var nextID int
	require.NoError(t, p.Run(context.Background(), body, func(c connection, _ context.Context) error {
		nextID = c.(*fakeConn).id
		return nil
	}, false))
	require.Equal(t, 2, nextID)
	require.Equal(t, 2, connector.attemptCount())
}

// A cancelled waiter must not release the queue ahead of the operation it
// waited behind: later requests still resolve only through the active one.
func TestPoolCancelledWaiterKeepsQueueOrder(t *testing.T) {
	connector := &fakeConnector{}
	p := newSessionPool(connector, time.Minute, 0)
	defer p.Close(context.Background())

	body := poolBody(1, 0)
	log := &sequentialLog{}
	gate := make(chan struct{})
	started := make(chan struct{}, 1)

	op1 := runAsync(p, context.Background(), body, func(_ connection, _ context.Context) error {
		log.add("op1:start")
		started <- struct{}{}
		<-gate
		log.add("op1:end")
		return nil
	}, false)
	<-started

	waiterCtx, cancelWaiter := context.WithCancel(context.Background())
	op2 := runAsync(p, waiterCtx, body, func(connection, context.Context) error {
		log.add("op2:start")
		return nil
	}, false)
	op3 := runAsync(p, context.Background(), body, func(connection, context.Context) error {
		log.add("op3:start")
		return nil
	}, false)

	e := entryOf(t, p, "1:client")
	require.NotNil(t, e)
	waitFor(t, func() bool { return entryUsers(p, e) == 3 })

	// Cancelling the waiting op2 fails it and op3 in place, behind the still
	// running op1: neither action starts while op1 has not returned.
	cancelWaiter()
	requireUnavailable(t, <-op2)
	requireUnavailable(t, <-op3)
	select {
	case err := <-op1:
		t.Fatalf("active operation ended because a waiter was cancelled: %v", err)
	default:
	}
	close(gate)
	require.NoError(t, <-op1)
	require.Equal(t, []string{"op1:start", "op1:end"}, log.snapshot())
	require.Equal(t, 1, connector.attemptCount(), "queue teardown must not reconnect")
}

func TestPoolWatchDoesNotBlockShortOperations(t *testing.T) {
	connector := &fakeConnector{}
	p := newSessionPool(connector, time.Minute, 0)
	defer p.Close(context.Background())

	body := poolBody(5, 0)
	watchStarted := make(chan int, 4)
	watchAction := func(c connection, wctx context.Context) error {
		watchStarted <- c.(*fakeConn).id
		<-wctx.Done()
		return nil
	}

	watchCtxA, cancelA := context.WithCancel(context.Background())
	defer cancelA()
	watchA := runAsync(p, watchCtxA, body, watchAction, true)
	require.Equal(t, 1, <-watchStarted)

	// A short operation proceeds while the watch holds its lease.
	var shortID int
	require.NoError(t, p.Run(context.Background(), body, func(c connection, _ context.Context) error {
		shortID = c.(*fakeConn).id
		return nil
	}, false))
	require.Equal(t, 1, shortID)
	require.Equal(t, 1, connector.attemptCount())

	watchCtxB, cancelB := context.WithCancel(context.Background())
	defer cancelB()
	watchB := runAsync(p, watchCtxB, body, watchAction, true)
	require.Equal(t, 1, <-watchStarted)

	// Cancelling one watch is not a connection failure: the other watch and
	// the cached entry survive.
	cancelA()
	require.NoError(t, <-watchA)
	require.NotNil(t, entryOf(t, p, "5:client"))
	require.Equal(t, 0, connector.connAt(0).closeCount())
	select {
	case err := <-watchB:
		t.Fatalf("second watch ended when the first was cancelled: %v", err)
	default:
	}

	// The last watch leaving retires the entry immediately.
	cancelB()
	require.NoError(t, <-watchB)
	waitFor(t, func() bool { return connector.connAt(0).closeCount() == 1 })
	waitFor(t, func() bool { return entryCountOf(p) == 0 })
}

func TestPoolIdleAndImmediateRetirement(t *testing.T) {
	connector := &fakeConnector{}
	p := newSessionPool(connector, 30*time.Millisecond, 0)
	defer p.Close(context.Background())

	// The retained session closes at the idle deadline.
	require.NoError(t, p.Run(context.Background(), poolBody(7, 0), nop, false))
	require.Equal(t, 0, connector.connAt(0).closeCount())
	waitFor(t, func() bool { return connector.connAt(0).closeCount() == 1 })
	waitFor(t, func() bool { return entryCountOf(p) == 0 })

	// An unsaved probe never retains a session: cleanup finishes before the
	// response.
	require.NoError(t, p.Run(context.Background(), poolBody(0, 0), nop, false))
	require.Equal(t, 1, connector.connAt(1).closeCount())
	require.Equal(t, 0, entryCountOf(p))

	// A cancelled request retires its entry before returning.
	opCtx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{}, 1)
	done := runAsync(p, opCtx, poolBody(7, 0), func(_ connection, ctx context.Context) error {
		started <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	}, false)
	<-started
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	require.Equal(t, 1, connector.connAt(2).closeCount())
	require.Equal(t, 0, entryCountOf(p))
}

func TestPoolCloseAndReleaseSource(t *testing.T) {
	connector := &fakeConnector{}
	p := newSessionPool(connector, time.Minute, 0)

	require.NoError(t, p.Run(context.Background(), poolBody(1, 0), nop, false))
	require.NoError(t, p.Run(context.Background(), poolBody(2, 0), nop, false))
	require.Equal(t, 2, entryCountOf(p))

	require.NoError(t, p.ReleaseSource(context.Background(), 1))
	require.Equal(t, 1, connector.connAt(0).closeCount())
	require.Equal(t, 0, connector.connAt(1).closeCount(), "ReleaseSource must only retire the requested Source")
	require.Equal(t, 1, entryCountOf(p))

	var reusedID int
	require.NoError(t, p.Run(context.Background(), poolBody(2, 0), func(c connection, _ context.Context) error {
		reusedID = c.(*fakeConn).id
		return nil
	}, false))
	require.Equal(t, 2, reusedID)
	require.Equal(t, 2, connector.attemptCount())

	require.NoError(t, p.Close(context.Background()))
	require.Equal(t, 1, connector.connAt(1).closeCount())
	require.Equal(t, 0, entryCountOf(p))
	requireUnavailable(t, p.Run(context.Background(), poolBody(2, 0), nop, false))
	requireUnavailable(t, p.Run(context.Background(), poolBody(0, 0), nop, false))
}

func TestPoolConnectFailureSingleFlightAndRetry(t *testing.T) {
	boom := errors.New("opcua: connection refused")
	// Hold the first attempt open until the second waiter joined the entry,
	// so both observe the one failed single-flight connect instead of the
	// second arriving after the failed entry was dropped.
	release := make(chan struct{})
	connector := &fakeConnector{script: func(attempt int) (connection, error) {
		if attempt == 1 {
			<-release
			return nil, boom
		}
		return newFakeConn(attempt), nil
	}}
	p := newSessionPool(connector, time.Minute, 0)
	defer p.Close(context.Background())

	body := poolBody(3, 0)
	first := runAsync(p, context.Background(), body, nop, false)
	waitFor(t, func() bool { return connector.attemptCount() == 1 })
	second := runAsync(p, context.Background(), body, nop, false)
	e := entryOf(t, p, "3:client")
	require.NotNil(t, e)
	waitFor(t, func() bool { return entryUsers(p, e) == 2 })
	close(release)
	err1 := <-first
	err2 := <-second
	require.ErrorIs(t, err1, boom)
	require.Same(t, err1, err2, "every waiter of a failed connection sees the same error")
	require.Equal(t, 0, entryCountOf(p))

	var retryID int
	require.NoError(t, p.Run(context.Background(), body, func(c connection, _ context.Context) error {
		retryID = c.(*fakeConn).id
		return nil
	}, false))
	require.Equal(t, 2, retryID)
	require.Equal(t, 2, connector.attemptCount())
}

// Cleanup must wait for a still-running connection attempt and close the late
// arriving session explicitly, without touching the replacement generation.
func TestPoolLateSessionClosedExplicitly(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	connector := &fakeConnector{script: func(attempt int) (connection, error) {
		if attempt == 1 {
			started <- struct{}{}
			<-release
			return newFakeConn(1), nil
		}
		return newFakeConn(attempt), nil
	}}
	p := newSessionPool(connector, time.Minute, 0)
	defer p.Close(context.Background())

	body := poolBody(1, 0)
	op := runAsync(p, context.Background(), body, nop, false)
	<-started
	e := entryOf(t, p, "1:client")
	require.NotNil(t, e)

	// Retire while the connect is still in flight; ReleaseSource returns only
	// once the attempt settled and the late session was closed.
	releaseDone := make(chan error, 1)
	go func() { releaseDone <- p.ReleaseSource(context.Background(), 1) }()
	waitFor(t, func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return e.closed
	})
	close(release)
	require.NoError(t, <-releaseDone)
	require.Equal(t, 1, connector.connAt(0).closeCount(), "late session must be closed explicitly")

	// The borrower of the retired generation fails in place.
	requireUnavailable(t, <-op)

	// The replacement generation is untouched by the late cleanup.
	var nextID int
	require.NoError(t, p.Run(context.Background(), body, func(c connection, _ context.Context) error {
		nextID = c.(*fakeConn).id
		return nil
	}, false))
	require.Equal(t, 2, nextID)
	require.Equal(t, 2, connector.attemptCount())
	require.Equal(t, 0, connector.connAt(1).closeCount())
}

// Invalidating an entry nobody borrows reclaims it at once.
func TestPoolInvalidateWithoutUsersRetiresAtOnce(t *testing.T) {
	connector := &fakeConnector{}
	p := newSessionPool(connector, time.Minute, 0)
	defer p.Close(context.Background())

	body := poolBody(9, 0)
	require.NoError(t, p.Run(context.Background(), body, nop, false))
	require.NotNil(t, entryOf(t, p, "9:client"))
	require.Equal(t, 1, connector.attemptCount())

	connector.leaseAt(0).Invalidate()
	waitFor(t, func() bool { return connector.connAt(0).closeCount() == 1 })
	require.Equal(t, 0, entryCountOf(p))
}

func TestPoolKeyValidation(t *testing.T) {
	connector := &fakeConnector{}
	p := newSessionPool(connector, time.Minute, 0)
	defer p.Close(context.Background())

	requireUnavailable(t, p.Run(context.Background(), poolBody(1, -1), nop, false))
	requireUnavailable(t, p.Run(context.Background(), poolBody(1, maxSafeRevision+1), nop, false))
	require.Equal(t, 0, connector.attemptCount())
	require.Equal(t, 0, entryCountOf(p))
}
