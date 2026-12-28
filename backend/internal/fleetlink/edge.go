package fleetlink

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

// Execute must validate the service token, local permissions and durable
// operation identity before acknowledging acceptance.
type Execute func(ctx context.Context, id string, req Request, accept func()) Result

type Edge struct {
	*codec
	transport  Transport
	ready      atomic.Bool
	eventSeq   atomic.Uint64
	reportMu   sync.Mutex
	reportDial ReportDial
	publisher  Transport
	lastReport atomic.Int64
}

type ReportDial func(context.Context) (Transport, error)

// SessionDial receives credentials only for the channel they authorize.
type SessionDial func(context.Context, string, Channel, *Broker) (Transport, error)

// OpenEdge validates the ticket before any network I/O. Report-only brokers
// reconnect lazily and never receive management traffic.
func (r Registry) OpenEdge(ctx context.Context, t Ticket, dial SessionDial) (*Edge, error) {
	c, err := r.newCodec(t)
	if err != nil || dial == nil {
		return nil, ErrInvalid
	}
	// A lazy report dial may run long after the caller releases its ticket.
	if t.Broker != nil {
		login := *t.Broker
		t.Broker = &login
	}
	login := t.Broker
	var reports ReportDial
	if t.Mode != t.Report {
		login = nil
		reports = func(ctx context.Context) (Transport, error) {
			return dial(ctx, t.Report, ReportChannel, t.Broker)
		}
	}
	transport, err := dial(ctx, t.Mode, ManagementChannel, login)
	if err != nil {
		return nil, err
	}
	if transport == nil {
		return nil, ErrInvalid
	}
	return &Edge{codec: c, transport: transport, reportDial: reports}, nil
}

func NewEdge(t Ticket, transport Transport) (*Edge, error) {
	return NewReportingEdge(t, transport, nil)
}
func NewReportingEdge(t Ticket, transport Transport, dial ReportDial) (*Edge, error) {
	c, err := newCodec(t)
	if err != nil || transport == nil || (t.Mode != t.Report) != (dial != nil) {
		return nil, ErrInvalid
	}
	return &Edge{codec: c, transport: transport, reportDial: dial}, nil
}
func (e *Edge) SessionID() string { return e.id }
func (e *Edge) Ready() bool       { return e != nil && e.ready.Load() }

// LastReport reports local transport progress only. A PUBACK is not proof
// of business processing or a signal of management availability.
func (e *Edge) LastReport() (sentAt int64, failed bool) {
	n := e.lastReport.Load()
	if n < 0 {
		return 0, true
	}
	return n, false
}
func (e *Edge) Report(ctx context.Context, event []byte) error {
	return e.publish(ctx, event, true)
}

// Signal shares event sequencing and encryption but does not count as a
// heartbeat or refresh the health of the telemetry channel.
func (e *Edge) Signal(ctx context.Context, event []byte) error {
	return e.publish(ctx, event, false)
}

func (e *Edge) publish(ctx context.Context, event []byte, heartbeat bool) (err error) {
	if !e.Ready() {
		return ErrOffline
	}
	if len(event) == 0 || len(event) > 64<<10 {
		return ErrInvalid
	}
	e.reportMu.Lock()
	defer e.reportMu.Unlock()
	if !e.Ready() {
		return ErrOffline
	}
	defer func() {
		if !heartbeat {
			return
		}
		if err != nil {
			e.lastReport.Store(-1)
		} else {
			e.lastReport.Store(time.Now().UnixMilli())
		}
	}()
	m := message{Kind: "event", Seq: e.eventSeq.Add(1), Event: event}
	if e.reportDial == nil {
		return e.send(ctx, e.transport, "up", m)
	}
	// Lossy snapshots do not queue or retry. Reconnect on the next fresh
	// report without touching the management or storage connection.
	if e.publisher == nil {
		e.publisher, err = e.reportDial(ctx)
		if err != nil {
			return err
		}
		if e.publisher == nil {
			return ErrOffline
		}
	}
	if err = e.send(ctx, e.publisher, "report", m); err != nil {
		e.closePublisher()
	}
	return err
}
func (e *Edge) closePublisher() {
	if e.publisher != nil {
		e.publisher.Close()
		e.publisher = nil
	}
}

func (e *Edge) Run(parent context.Context, execute Execute) error {
	ctx, cancel := context.WithCancel(parent)
	var wg sync.WaitGroup
	defer func() {
		if e.ready.Swap(false) {
			end, stop := context.WithTimeout(context.Background(), time.Second)
			_ = e.send(end, e.transport, "up", message{Kind: "close"})
			stop()
		}
		cancel()
		e.transport.Close()
		e.reportMu.Lock()
		e.closePublisher()
		e.reportMu.Unlock()
		wg.Wait()
	}()
	if err := e.send(ctx, e.transport, "up", message{Kind: "open"}); err != nil {
		return err
	}
	var lastPong atomic.Int64
	var ping atomic.Uint64
	wg.Go(func() {
		ticker := time.NewTicker(heartbeat)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if !e.Ready() || time.Since(time.UnixMilli(lastPong.Load())) >= stale || e.send(ctx, e.transport, "up", message{Kind: "ping", Seq: ping.Add(1)}) != nil {
					cancel()
					return
				}
			}
		}
	})
	// A QoS 1 retransmission while the original call is active must never
	// race its final result with an "outcome unknown" or busy response.
	var executing sync.Map
	slots := make(chan struct{}, 8)
	var pong uint64
	for {
		p, err := e.transport.receive(ctx)
		if err != nil {
			return err
		}
		m, err := e.decode(p, "down")
		if err != nil {
			// MQTT may deliver QoS duplicates from the previous connection.
			if e.brokered {
				continue
			}
			return err
		}
		switch m.Kind {
		case "ready":
			if !e.ready.Load() {
				lastPong.Store(time.Now().UnixMilli())
				e.ready.Store(true)
			}
		case "pong":
			if m.Seq > pong && m.Seq <= ping.Load() {
				pong = m.Seq
				lastPong.Store(time.Now().UnixMilli())
			}
		case "call":
			if !e.Ready() || m.Request == nil || len(m.Request.Body) > MaxBody || len(m.ID) != sessionLength || uuid.Validate(m.ID) != nil || execute == nil {
				continue
			}
			if _, exists := executing.LoadOrStore(m.ID, struct{}{}); exists {
				continue
			}
			select {
			case slots <- struct{}{}:
				wg.Go(func() {
					defer func() { <-slots; executing.Delete(m.ID) }()
					e.execute(ctx, m, execute)
				})
			default:
				executing.Delete(m.ID)
				// No queuing or late execution under overload.
				_ = e.send(ctx, e.transport, "up", message{Kind: "result", ID: m.ID, Result: &Result{Status: 503}, Expires: m.Expires})
			}
		}
	}
}
func (e *Edge) execute(ctx context.Context, m message, execute Execute) {
	ctx, cancel := context.WithDeadline(ctx, time.UnixMilli(m.Expires))
	defer cancel()
	if ctx.Err() != nil {
		return
	}
	result := execute(ctx, m.ID, *m.Request, func() {
		_ = e.send(ctx, e.transport, "up", message{Kind: "accepted", ID: m.ID, Expires: m.Expires})
	})
	if len(result.Body) > MaxBody {
		result = Result{Status: 502}
	}
	_ = e.send(ctx, e.transport, "up", message{Kind: "result", ID: m.ID, Result: &result, Expires: m.Expires})
}
