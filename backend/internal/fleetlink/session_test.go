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
)

func testBinding(mode string) Binding {
	return Binding{Center: "center", Node: "fn_edge", Installation: "install", Mode: mode, Registered: 123}
}
func testTicket(b Binding) Ticket {
	return Ticket{Binding: b, Report: b.Mode, ID: uuid.NewString(), Key: make([]byte, 32), OpenBefore: time.Now().Add(handshake).UnixMilli()}
}

type recorder struct{ p packet }

func (r *recorder) send(_ context.Context, p packet) error { r.p = p; return nil }
func (*recorder) receive(context.Context) (packet, error)  { return packet{}, ErrOffline }
func (*recorder) Close()                                   {}

func TestFleetMQTTIdentityAndProperties(t *testing.T) {
	ctx := t.Context()
	b := testBinding(MQTT)
	ticket := testTicket(b)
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
	ticket := testTicket(testBinding(MQTT))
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
