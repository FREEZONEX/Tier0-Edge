package fleetlink

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/semaphore"
)

func testBinding(mode string) Binding {
	return Binding{Center: "center", Node: "fn_edge", Installation: "install", Mode: mode, Registered: 123}
}
func TestFleetSessionWSS(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	hub := new(Hub)
	b := testBinding(WSS)
	events := make(chan []byte, 2)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hub.Upgrade(r.Context(), w, r, Handler{
			Validate: func(_ context.Context, got Binding) bool { return got == b },
			Event:    func(_ context.Context, _ Binding, _ string, event []byte) { events <- event },
		})
	}))
	defer srv.Close()
	defer hub.Close()
	defer stop()
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	cfg := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	open := func(execute Execute) *Edge {
		ticket, err := hub.Issue(b, "")
		require.NoError(t, err)
		c, err := DialWSS(ctx, srv.URL, ticket.ID, cfg, nil)
		require.NoError(t, err)
		edge, err := NewEdge(ticket, c)
		require.NoError(t, err)
		go edge.Run(ctx, execute)
		require.Eventually(t, edge.Ready, 3*time.Second, 5*time.Millisecond)
		require.False(t, hub.CanUpgrade(ticket.ID))
		return edge
	}
	probe, err := hub.Issue(b, "")
	require.NoError(t, err)
	_, err = DialWSS(ctx, srv.URL, probe.ID, &tls.Config{RootCAs: x509.NewCertPool()}, nil)
	require.Error(t, err, "untrusted CA")
	_, err = DialWSS(ctx, srv.URL, uuid.NewString(), cfg, nil)
	require.Error(t, err, "unknown ticket")
	accepted := make(chan struct{})
	finish := make(chan struct{})
	first := open(func(ctx context.Context, id string, req Request, accept func()) Result {
		accept()
		close(accepted)
		select {
		case <-ctx.Done():
		case <-finish:
		}
		return Result{Status: 409, Body: []byte(`{"conflict":true}`)}
	})
	require.NoError(t, first.Report(ctx, []byte(`{"cpu":3}`)))
	select {
	case raw := <-events:
		require.JSONEq(t, `{"cpu":3}`, string(raw))
	case <-time.After(time.Second):
		t.Fatal("missing event")
	}
	wrong := b
	wrong.Installation = "new"
	_, err = hub.Call(ctx, wrong, uuid.NewString(), Request{})
	require.ErrorIs(t, err, ErrOffline)
	result := make(chan Result, 1)
	go func() { r, _ := hub.Call(ctx, b, uuid.NewString(), Request{Scope: "capabilities.get"}); result <- r }()
	select {
	case <-accepted:
	case <-time.After(time.Second):
		t.Fatal("missing acceptance")
	}
	select {
	case <-result:
		t.Fatal("acceptance completed the operation")
	case <-time.After(35 * time.Millisecond):
	}
	close(finish)
	select {
	case got := <-result:
		require.Equal(t, 409, got.Status)
	case <-time.After(time.Second):
		t.Fatal("result lost")
	}
	hanging := open(func(ctx context.Context, id string, req Request, accept func()) Result {
		accept()
		<-ctx.Done()
		return Result{Status: 200}
	})
	require.Eventually(t, func() bool { return !first.Ready() }, time.Second, 10*time.Millisecond)
	short, cancel := context.WithTimeout(ctx, 120*time.Millisecond)
	defer cancel()
	_, err = hub.Call(short, b, uuid.NewString(), Request{Scope: "controls.invoke"})
	require.ErrorIs(t, err, ErrUnknown)
	hub.Disconnect(b.Center, b.Node)
	require.Eventually(t, func() bool { return !hanging.Ready() }, time.Second, 10*time.Millisecond)
	require.False(t, hub.Online(b))
	_, err = hub.Call(ctx, b, uuid.NewString(), Request{})
	require.ErrorIs(t, err, ErrOffline)
}

type recorder struct{ p packet }

func (r *recorder) send(_ context.Context, p packet) error { r.p = p; return nil }
func (*recorder) receive(context.Context) (packet, error)  { return packet{}, ErrOffline }
func (*recorder) Close()                                   {}

func TestFleetMQTTIdentityAndProperties(t *testing.T) {
	ctx := t.Context()
	b := testBinding(MQTT)
	h := new(Hub)
	defer h.Close()
	const endpoint = "wss://mqtt.example/mqtt"
	center := h.CenterLogin(endpoint)
	ticket, err := h.Issue(b, endpoint)
	require.NoError(t, err)
	edge := ticket.Broker
	require.True(t, h.Authenticate(edge.Username, edge.Password, edge.ClientID))
	require.False(t, h.Authenticate(edge.Username, "invalid", edge.ClientID))
	require.False(t, h.Authenticate(edge.Username, edge.Password, center.ClientID))
	require.True(t, h.Authorize(b.Center, center.Username, center.ClientID, topic(b.Center, "+", "up"), "subscribe"))
	require.True(t, h.Authorize(b.Center, edge.Username, edge.ClientID, b.topic("up"), "publish"))
	require.True(t, h.Authorize(b.Center, edge.Username, edge.ClientID, b.topic("down"), "subscribe"))
	for _, target := range []string{b.topic("up"), topic(b.Center, "+", "down"), topic("other", b.Node, "down"), topic(b.Center, "other", "down"), "$share/group/" + b.topic("down")} {
		require.False(t, h.Authorize(b.Center, edge.Username, edge.ClientID, target, "subscribe"), target)
	}
	c, err := newCodec(ticket)
	require.NoError(t, err)
	rec := new(recorder)
	id := uuid.NewString()
	cmd := message{Kind: "call", ID: id, Request: &Request{Token: "secret-service-token", Body: []byte(`{"action":"test"}`)}}
	require.NoError(t, c.send(ctx, rec, "down", cmd))
	p := rec.p
	require.Equal(t, b.topic("up"), p.response)
	require.Equal(t, id, p.correlation)
	require.NotContains(t, string(p.data), cmd.Request.Token)
	decoded, err := c.decode(p, "down")
	require.NoError(t, err)
	require.True(t, json.Valid(decoded.Request.Body))
	_, err = c.decode(p, "up")
	require.ErrorIs(t, err, ErrInvalid)
	for _, field := range []*string{&p.topic, &p.response, &p.correlation} {
		original := *field
		*field = "arbitrary"
		_, err = c.decode(p, "down")
		require.ErrorIs(t, err, ErrInvalid)
		*field = original
	}
	p.data[len(p.data)-1] ^= 1
	_, err = c.decode(p, "down")
	require.ErrorIs(t, err, ErrInvalid)
	cmd.Expires = time.Now().Add(-time.Second).UnixMilli()
	require.ErrorIs(t, c.send(ctx, rec, "down", cmd), ErrInvalid)
	expired := ticket
	expired.OpenBefore = 1
	_, err = newCodec(expired)
	require.ErrorIs(t, err, ErrInvalid)
	h.Disconnect(b.Center, b.Node)
	require.False(t, h.Authenticate(edge.Username, edge.Password, edge.ClientID))
	for _, raw := range []string{"mqtts://broker:65536", "wss://broker:0", "mqtts://broker:", "tcp://a:1883", "mqtt://a", "ws://a", "wss://user:secret@broker/", "mqtts://broker:8883/other", "wss://broker/mqtt?token=a"} {
		require.False(t, ValidBrokerURL(raw), raw)
	}
}

// A deterministic MQTT transport for packet-level redelivery and ordering.
type testPipe struct{ packets chan packet }

func (p *testPipe) send(ctx context.Context, frame packet) error {
	select {
	case p.packets <- frame:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (p *testPipe) receive(ctx context.Context) (packet, error) {
	select {
	case frame := <-p.packets:
		return frame, nil
	case <-ctx.Done():
		return packet{}, ctx.Err()
	}
}
func (*testPipe) Close() {}

type testDuplex struct {
	*testPipe
	down *testPipe
}

func (p *testDuplex) receive(ctx context.Context) (packet, error) { return p.down.receive(ctx) }

func TestFleetManagementRedelivery(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 3*time.Second)
	defer stop()
	ticket, err := NewTicket(testBinding(MQTT))
	require.NoError(t, err)
	tr := &testDuplex{&testPipe{make(chan packet, 16)}, &testPipe{make(chan packet, 16)}}
	edge, err := NewEdge(ticket, tr)
	require.NoError(t, err)
	done, finish := make(chan struct{}), make(chan struct{})
	var executions atomic.Int32
	go func() {
		defer close(done)
		_ = edge.Run(ctx, func(ctx context.Context, _ string, _ Request, accept func()) Result {
			executions.Add(1)
			accept()
			select {
			case <-finish:
			case <-ctx.Done():
			}
			return Result{Status: 200}
		})
	}()
	next := func() message {
		p, err := tr.testPipe.receive(ctx)
		require.NoError(t, err)
		m, err := edge.decode(p, "up")
		require.NoError(t, err)
		return m
	}
	require.Equal(t, "open", next().Kind)
	require.NoError(t, edge.send(ctx, tr.down, "down", message{Kind: "ready"}))
	require.Eventually(t, edge.Ready, time.Second, time.Millisecond)
	dup := &recorder{}
	require.NoError(t, edge.send(ctx, dup, "down", message{Kind: "call", ID: uuid.NewString(), Request: &Request{}}))
	require.NoError(t, tr.down.send(ctx, dup.p))
	require.Equal(t, "accepted", next().Kind)
	for range 10 {
		require.NoError(t, tr.down.send(ctx, dup.p))
	}
	require.Eventually(t, func() bool { return len(tr.down.packets) == 0 }, time.Second, time.Millisecond)
	select {
	case <-tr.packets:
		t.Fatal("duplicate returned an early result")
	case <-time.After(25 * time.Millisecond):
	}
	close(finish)
	require.Equal(t, "result", next().Kind)
	stop()
	<-done
	require.Equal(t, int32(1), executions.Load())
}

func TestFleetManagementEventOrdering(t *testing.T) {
	ctx := t.Context()
	h := new(Hub)
	defer h.Close()
	ticket, err := h.Issue(testBinding(MQTT), "")
	require.NoError(t, err)
	c, err := newCodec(ticket)
	require.NoError(t, err)
	tr := &recorder{}
	var seen []string
	handler := Handler{Validate: func(context.Context, Binding) bool { return true }, Event: func(_ context.Context, _ Binding, _ string, event []byte) { seen = append(seen, string(event)) }}
	send := func(m message) error {
		require.NoError(t, c.send(ctx, tr, "up", m))
		return h.receive(ctx, tr, "", tr.p, handler)
	}
	require.NoError(t, send(message{Kind: "open"}))
	for _, seq := range []uint64{2, 2, 1, 3} {
		raw, _ := json.Marshal(seq)
		require.NoError(t, send(message{Kind: "event", Event: raw, Seq: seq}))
	}
	require.Equal(t, []string{"2", "3"}, seen)
	h.Disconnect(ticket.Center, ticket.Node)
	require.ErrorIs(t, send(message{Kind: "event", Event: []byte("4"), Seq: 4}), ErrInvalid)
}

func TestFleetDataMultiplexAndClose(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	limits := DataLimits{Request: 8 << 20, Response: 1024, Window: 2}
	server := new(DataServer)
	waiting := make(chan struct{})
	release := make(chan struct{})
	stalled := make(chan struct{})
	payload := bytes.Repeat([]byte{0, 0xff, '\n', 4}, limits.Request/4)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer storage" {
			http.Error(w, "denied", http.StatusForbidden)
			return
		}
		server.Upgrade(w, r, "edge", limits, func(ctx context.Context, scope, token string, body []byte) Result {
			if scope != "storage.target" || token != "batch" {
				return Result{403, []byte("denied")}
			}
			switch {
			case bytes.Equal(body, payload):
				close(waiting)
				select {
				case <-ctx.Done():
				case <-release:
				}
				return Result{200, []byte("large")}
			case bytes.Equal(body, []byte("stall")):
				close(stalled)
				<-ctx.Done()
			}
			return Result{200, body}
		})
	}))
	defer srv.Close()
	defer server.Close()
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	conf := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	_, code, err := DialData(ctx, srv.URL, "invalid", conf, nil, limits)
	require.Error(t, err)
	require.Equal(t, http.StatusForbidden, code)
	_, _, err = DialData(ctx, srv.URL+"/other", "storage", conf, nil, limits)
	require.ErrorIs(t, err, ErrInvalid)
	client, _, err := DialData(ctx, srv.URL, "storage", conf, nil, limits)
	require.NoError(t, err)
	defer client.Close()
	call := func(b []byte) (Result, error) { return client.Call(ctx, "storage.target", "batch", b) }
	_, err = call(make([]byte, limits.Request+1))
	require.ErrorIs(t, err, ErrInvalid)
	result := make(chan Result, 1)
	go func() { r, _ := call(payload); result <- r }()
	select {
	case <-waiting:
	case <-ctx.Done():
		t.Fatal("binary request missing")
	}
	r, err := call([]byte("short"))
	require.NoError(t, err)
	require.Equal(t, Result{200, []byte("short")}, r)
	close(release)
	select {
	case got := <-result:
		require.Equal(t, Result{200, []byte("large")}, got)
	case <-ctx.Done():
		t.Fatal("out-of-order reply lost")
	}
	done := make(chan error, 1)
	go func() { _, err := call([]byte("stall")); done <- err }()
	select {
	case <-stalled:
	case <-ctx.Done():
		t.Fatal("request missing")
	}
	server.Close()
	select {
	case err := <-done:
		require.ErrorIs(t, err, ErrOffline)
	case <-ctx.Done():
		t.Fatal("blocked on disconnected session")
	}
}

type receivedFrame []byte

func (data receivedFrame) ReadFrame(context.Context) ([]byte, error) { return data, nil }
func (receivedFrame) WriteFrame(context.Context, []byte) error       { return ErrInvalid }
func (receivedFrame) Close()                                         {}

func TestFramedDataBoundsAndOwnership(t *testing.T) {
	read := func(frame receivedFrame) (incomingData, error) {
		return (&dataSocket{stream: frame, parent: t.Context()}).readRequest(4)
	}
	for _, raw := range []string{
		`{"id":1,"size":3}abc`,
		`{"id":0,"size":3}` + "\nabc",
		`{"id":1,"size":0}` + "\n",
		`{"id":1,"size":3}` + "\nab",
		`{"id":1,"size":2}` + "\nabc",
		`{"id":1,"size":5}` + "\nabcde",
		string(bytes.Repeat([]byte(" "), dataHeaderLimit)) + `{"id":1,"size":1}` + "\na",
	} {
		_, err := read([]byte(raw))
		require.ErrorIs(t, err, ErrInvalid)
	}
	raw := []byte(`{"id":1,"size":4}` + "\n\x00\xff\nx")
	in, err := read(raw)
	require.NoError(t, err)
	budget := semaphore.NewWeighted(4)
	body, err := in.acquire(t.Context(), budget)
	require.NoError(t, err)
	require.Same(t, &raw[len(raw)-4], &body[0])
	require.Equal(t, []byte{0, 255, 10, 'x'}, body)
	_, err = in.acquire(t.Context(), budget)
	require.ErrorIs(t, err, errDataBusy)
	budget.Release(4)
	require.True(t, budget.TryAcquire(4))
}

type testDataStream struct {
	in, out chan []byte
}

func (s testDataStream) ReadFrame(ctx context.Context) ([]byte, error) {
	select {
	case b := <-s.in:
		return b, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
func (s testDataStream) WriteFrame(ctx context.Context, b []byte) error {
	select {
	case s.out <- b:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (testDataStream) Close() {}

func TestFramedDataPressureDoesNotLoseOtherReceipts(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 3*time.Second)
	defer stop()
	stream := testDataStream{make(chan []byte, 2), make(chan []byte, 2)}
	server := &DataServer{nodes: make(map[string]*dataSocket), budget: semaphore.NewWeighted(3)}
	done := make(chan struct{})
	unblock := make(chan struct{})
	var calls atomic.Int32
	go func() {
		defer close(done)
		server.ServeStream(ctx, stream, "site", DataLimits{Request: 3, Response: 512, Window: 2},
			func(ctx context.Context, scope, token string, body []byte) Result {
				calls.Add(1)
				select {
				case <-unblock:
				case <-ctx.Done():
				}
				return Result{Status: 200, Body: []byte("committed")}
			})
	}()
	stream.in <- []byte(`{"id":1,"scope":"storage.target","token":"jwt","size":3}` + "\nabc")
	stream.in <- []byte(`{"id":2,"scope":"storage.target","token":"jwt","size":3}` + "\nabc")
	check := func(id uint64, status int, value string) {
		t.Helper()
		select {
		case frame := <-stream.out:
			header, body, ok := bytes.Cut(frame, []byte("\n"))
			require.True(t, ok)
			var h dataHeader
			require.NoError(t, json.Unmarshal(header, &h))
			require.Equal(t, id, h.ID)
			require.Equal(t, status, h.Status)
			require.Contains(t, string(body), value)
		case <-ctx.Done():
			t.Fatal("missing reply")
		}
	}
	check(2, 429, "FLEET_BUSY")
	close(unblock)
	check(1, 200, "committed")
	stop()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("server did not exit")
	}
	require.EqualValues(t, 1, calls.Load())
	require.True(t, server.budget.TryAcquire(3))
}

func TestFleetDataRejectsMalformedMessages(t *testing.T) {
	for _, tc := range []struct {
		kind int
		wire string
	}{
		{websocket.TextMessage, "{\"id\":1,\"size\":1}\na"},
		{websocket.BinaryMessage, "{\"id\":1,\"size\":4}\nabc"},
		{websocket.BinaryMessage, "{\"id\":1,\"size\":1}\nab"},
		{websocket.BinaryMessage, "{\"id\":1,\"size\":999999999}\na"},
		{websocket.BinaryMessage, "{\"id\":0,\"size\":1}\na"},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var up websocket.Upgrader
			ws, err := up.Upgrade(w, r, nil)
			if err == nil {
				defer ws.Close()
				_ = ws.WriteMessage(tc.kind, []byte(tc.wire))
			}
		}))
		ws, _, err := websocket.DefaultDialer.Dial("ws"+srv.URL[4:], nil)
		require.NoError(t, err)
		d := dataSocket{ws: ws}
		h, reader, err := d.readHeader(4)
		if err == nil {
			_, err = readDataBody(reader, h.Size)
		}
		_ = ws.Close()
		srv.Close()
		require.Error(t, err, tc.wire)
	}
}

func TestFleetDataBinaryWireAndExpiredRequest(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	first := make(chan struct{})
	payload := []byte{0, '\n', 0xfe, 0xff}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var up websocket.Upgrader
		ws, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		for i := uint64(1); i <= 2; i++ {
			kind, raw, err := ws.ReadMessage()
			header, b, ok := bytes.Cut(raw, []byte{'\n'})
			var h dataHeader
			if err != nil || !ok || kind != websocket.BinaryMessage || json.Unmarshal(header, &h) != nil ||
				h.ID != i || h.Size != len(payload) || !bytes.Equal(b, payload) {
				t.Error("expected one binary message containing the original bytes")
				return
			}
			if i == 1 {
				close(first)
			}
		}
		// Reply to the cancelled request first, then to the live one.
		_ = ws.WriteMessage(websocket.BinaryMessage, []byte("{\"id\":1,\"status\":200,\"size\":3}\nold"))
		_ = ws.WriteMessage(websocket.BinaryMessage, []byte("{\"id\":2,\"status\":200,\"size\":3}\nnew"))
		_, _, _ = ws.ReadMessage()
	}))
	defer srv.Close()
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	c, _, err := DialData(ctx, srv.URL, "fixture", &tls.Config{RootCAs: roots}, nil, DataLimits{Request: 32, Response: 32, Window: 1})
	require.NoError(t, err)
	defer c.Close()
	short, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := c.Call(short, "storage.target", "fixture", payload); done <- err }()
	select {
	case <-ctx.Done():
		t.Fatal("first message missing")
	case <-first:
	}
	require.Eventually(t, func() bool { return len(c.writer) == 0 }, time.Second, time.Millisecond)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	reply, err := c.Call(ctx, "storage.target", "fixture", payload)
	require.NoError(t, err)
	require.Equal(t, "new", string(reply.Body))
}
