package fleetlink

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"
)

type pendingCall struct {
	result   chan Result
	accepted bool
}

type session struct {
	login  *Broker
	report string

	*codec
	transport           Transport
	deadline            time.Time
	lastPing, lastEvent uint64
	calls               map[string]*pendingCall
	done                chan struct{}
}

// Hub owns one active session and at most one unopened ticket per node.
// A failed reconnect never displaces a healthy link. A late frame can only
// resolve a waiter in the exact generation that sent the request.
type Hub struct {
	centerLogin *Broker
	reportsOnly bool

	mu       sync.Mutex
	sessions map[string]*session
	active   map[nodeKey]*session
	opening  map[nodeKey]string
	closed   bool
}

func (h *Hub) Issue(b Binding, managedURL string) (Ticket, error) {
	provider, _ := Providers().Lookup(b.Mode, ManagementChannel)
	broker := BrokerConfig{Provider: MQTT, URL: managedURL}
	if provider.Brokered() {
		broker.Provider, broker.External = b.Mode, managedURL == ""
	}
	p, err := Providers().Select(b.Mode, WSS, broker)
	if err != nil {
		return Ticket{}, err
	}
	return h.IssuePlan(b, p)
}

func (h *Hub) IssuePlan(b Binding, p Plan) (Ticket, error) {
	t, err := NewPlanTicket(b, p)
	if err != nil {
		return t, err
	}
	if err := h.Admit(t); err != nil {
		return Ticket{}, err
	}
	return t, nil
}

// A distributed Center can issue on one instance, redeem the single-use
// ticket on another and only then admit it into the socket owner's hub.
func NewPlanTicket(b Binding, p Plan) (Ticket, error) { return Providers().NewPlanTicket(b, p) }

func (r Registry) NewPlanTicket(b Binding, p Plan) (Ticket, error) {
	if !r.Valid(p) || p.Management != b.Mode {
		return Ticket{}, ErrInvalid
	}
	t, err := r.newTicket(b)
	if err != nil {
		return Ticket{}, err
	}
	t.Report = p.Report
	if p.BrokerURL != "" {
		provider, _ := r.Lookup(p.Report, ReportChannel)
		t.Broker = provider.IssueBroker(p.BrokerURL, b.Node, t.ID)
		if !r.Matches(t, p) {
			return Ticket{}, ErrInvalid
		}
	}
	return t, nil
}

func (h *Hub) Admit(t Ticket) error {
	c, err := newCodec(t)
	if err != nil {
		return ErrInvalid
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return ErrOffline
	}
	if h.sessions == nil {
		h.sessions = make(map[string]*session)
		h.active = make(map[nodeKey]*session)
		h.opening = make(map[nodeKey]string)
	}
	if h.sessions[t.ID] != nil {
		return ErrInvalid
	}
	if id := h.opening[t.key()]; id != "" {
		h.drop(h.sessions[id])
	}
	h.sessions[t.ID] = &session{codec: c, report: t.Report, login: t.Broker, deadline: time.UnixMilli(t.OpenBefore), done: make(chan struct{}), calls: make(map[string]*pendingCall)}
	h.opening[t.key()] = t.ID
	return nil
}
func (h *Hub) drop(s *session) {
	if s == nil || h.sessions[s.id] != s {
		return
	}
	delete(h.sessions, s.id)
	if h.opening[s.key()] == s.id {
		delete(h.opening, s.key())
	}
	if h.active[s.key()] == s {
		delete(h.active, s.key())
	}
	close(s.done)
	if !s.brokered && s.transport != nil {
		s.transport.Close()
	}
}
func (h *Hub) Disconnect(center, node string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	key := nodeKey{center, node}
	h.drop(h.active[key])
	h.drop(h.sessions[h.opening[key]])
}
func (h *Hub) Expire() {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	for _, s := range h.sessions {
		if now.After(s.deadline) {
			h.drop(s)
		}
	}
}
func (h *Hub) Reset() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, s := range h.sessions {
		h.drop(s)
	}
	h.centerLogin = nil
}
func (h *Hub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed = true
	for _, s := range h.sessions {
		h.drop(s)
	}
}
func (h *Hub) Online(b Binding) bool { return h.SessionID(b) != "" }
func (h *Hub) SessionID(b Binding) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.active[b.key()]
	if s != nil && s.Binding == b && time.Now().Before(s.deadline) {
		return s.id
	}
	return ""
}
func (h *Hub) CanUpgrade(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.sessions[id]
	return s != nil && s.Mode == WSS && s.transport == nil && time.Now().Before(s.deadline)
}

// Call never retries writes. Publish/PUBACK and business acceptance alone
// cannot complete the call. On loss, the caller must reconcile its operation.
func (h *Hub) Call(ctx context.Context, b Binding, id string, req Request) (Result, error) {
	if !b.valid() || len(id) != sessionLength || uuid.Validate(id) != nil || len(req.Body) > MaxBody || len(req.Token) > 8192 {
		return Result{}, ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	h.mu.Lock()
	s := h.active[b.key()]
	if s == nil || s.Binding != b || time.Now().After(s.deadline) || len(s.calls) >= 64 || s.calls[id] != nil {
		h.mu.Unlock()
		return Result{}, ErrOffline
	}
	pending := &pendingCall{result: make(chan Result, 1)}
	s.calls[id] = pending
	h.mu.Unlock()
	defer func() { h.mu.Lock(); delete(s.calls, id); h.mu.Unlock() }()
	ctx, cancel := context.WithTimeout(ctx, maxLifetime)
	defer cancel()
	end, _ := ctx.Deadline()
	if err := s.send(ctx, s.transport, "down", message{Kind: "call", ID: id, Expires: end.UnixMilli(), Request: &req}); err != nil {
		return Result{}, errors.Join(ErrUnknown, err)
	}
	select {
	case r := <-pending.result:
		return r, nil
	case <-s.done:
		return Result{}, ErrUnknown
	case <-ctx.Done():
		return Result{}, errors.Join(ErrUnknown, ctx.Err())
	}
}

type Handler struct {
	// Validate checks current role, registration, and policy on open and ping.
	Validate func(context.Context, Binding) bool
	Event    func(context.Context, Binding, string, []byte)
}

// Serve multiplexes all node topics on the Center's one MQTT subscription.
// With WSS, id pins the connection to the session from the Upgrade header.
func (h *Hub) Serve(ctx context.Context, t Transport, id string, handler Handler) error {
	defer func() {
		t.Close()
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, s := range h.sessions {
			if s.transport == t {
				h.drop(s)
			}
		}
	}()
	for {
		p, err := t.receive(ctx)
		if err != nil {
			return err
		}
		if id != "" && p.id() != id {
			return ErrInvalid
		}
		if err = h.receive(ctx, t, id, p, handler); err != nil && id != "" {
			return err
		}
	}
}
func (h *Hub) receive(ctx context.Context, t Transport, id string, p packet, handler Handler) error {
	h.mu.Lock()
	s := h.sessions[p.id()]
	report := s != nil && id == "" && s.Mode != s.report
	valid := s != nil && (id == "") == s.brokered && (s.transport == nil || s.transport == t) && time.Now().Before(s.deadline)
	h.mu.Unlock()
	if report {
		return h.receiveReport(ctx, s, p, handler)
	}
	if !valid {
		return ErrInvalid
	}
	m, err := s.decode(p, "up")
	if err != nil {
		return ErrInvalid
	}
	if (m.Kind == "open" || m.Kind == "ping") && (handler.Validate == nil || !handler.Validate(ctx, s.Binding)) {
		h.mu.Lock()
		h.drop(s)
		h.mu.Unlock()
		return ErrOffline
	}
	h.mu.Lock()
	if h.sessions[s.id] != s || time.Now().After(s.deadline) || (s.transport != nil && s.transport != t) {
		h.mu.Unlock()
		return ErrOffline
	}
	if m.Kind == "open" {
		if s.transport == nil {
			h.drop(h.active[s.key()])
			delete(h.opening, s.key())
			s.transport = t
			s.deadline = time.Now().Add(stale)
			h.active[s.key()] = s
		}
		h.mu.Unlock()
		return s.send(ctx, t, "down", message{Kind: "ready"})
	}
	if h.active[s.key()] != s {
		h.mu.Unlock()
		return ErrInvalid
	}
	switch m.Kind {
	case "ping":
		if m.Seq <= s.lastPing {
			h.mu.Unlock()
			return nil
		}
		s.lastPing = m.Seq
		s.deadline = time.Now().Add(stale)
		h.mu.Unlock()
		return s.send(ctx, t, "down", message{Kind: "pong", Seq: m.Seq})
	case "event":
		h.mu.Unlock()
		if s.report != s.Mode {
			return ErrInvalid
		}
		return h.event(ctx, s, m, handler)
	case "accepted", "result":
		if call := s.calls[m.ID]; call != nil {
			if m.Kind == "accepted" {
				call.accepted = true
			} else if m.Result != nil && m.Result.Status >= 100 && m.Result.Status <= 599 && len(m.Result.Body) <= MaxBody {
				select {
				case call.result <- *m.Result:
				default:
				}
			}
		}
		h.mu.Unlock()
	case "close":
		h.drop(s)
		h.mu.Unlock()
	default:
		h.mu.Unlock()
		return ErrInvalid
	}
	return nil
}

// Event traffic has no authority to open, renew or close management sessions
// or resolve a pending call. It uses a separate topic and AEAD direction.
func (h *Hub) receiveReport(ctx context.Context, s *session, p packet, handler Handler) error {
	m, err := s.decode(p, "report")
	if err != nil || m.Kind != "event" {
		return ErrInvalid
	}
	return h.event(ctx, s, m, handler)
}

func (h *Hub) event(ctx context.Context, s *session, m message, handler Handler) error {
	h.mu.Lock()
	if h.active[s.key()] != s || time.Now().After(s.deadline) {
		h.mu.Unlock()
		return ErrOffline
	}
	if m.Seq <= s.lastEvent || len(m.Event) == 0 || len(m.Event) > 64<<10 {
		h.mu.Unlock()
		return nil
	}
	s.lastEvent = m.Seq
	h.mu.Unlock()
	if handler.Event != nil {
		handler.Event(ctx, s.Binding, s.id, m.Event)
	}
	return nil
}
