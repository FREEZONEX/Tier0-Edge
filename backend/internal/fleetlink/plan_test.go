package fleetlink

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPlanChallengeAndCompatibility(t *testing.T) {
	var proof EnrollmentProof
	require.JSONEq(t, `{"installationId":"","nodeId":"","enrollmentCode":"","publicKey":"","endpoint":"","networkNodeId":"","timestamp":0,"nonce":""}`, string(mustJSON(t, proof)))
	proof = EnrollmentProof{NodeID: "edge", InstallationID: "install", PublicKey: "key"}
	pub, priv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	plan, err := SelectPlan(WSS, "auto", "wss://center/mqtt", false)
	require.NoError(t, err)
	require.Equal(t, WSS, plan.Management)
	require.Equal(t, MQTT, plan.Report)
	require.Equal(t, WSS, plan.Data)
	sig := SignChallenge(proof, "center", plan, priv)
	require.True(t, CheckChallenge(proof, "center", plan, sig, pub))
	for _, change := range []func(*Plan){
		func(p *Plan) { p.Version = 1 }, func(p *Plan) { p.Data = HTTPS },
		func(p *Plan) { p.Management = MQTT }, func(p *Plan) { p.Report = WSS; p.BrokerURL = "" },
		func(p *Plan) { p.BrokerURL = "wss://other/mqtt" },
	} {
		changed := plan
		change(&changed)
		require.False(t, CheckChallenge(proof, "center", changed, sig, pub))
	}
	without, err := SelectPlan(WSS, "", "", false)
	require.NoError(t, err)
	require.Equal(t, WSS, without.Report)
	for _, mode := range []string{MQTT, "http", "ws"} {
		_, err := SelectPlan(WSS, mode, "", false)
		require.ErrorIs(t, err, ErrInvalid)
	}
	ext, err := SelectPlan(WSS, HTTPS, "wss://private.example/mqtt", true)
	require.NoError(t, err)
	require.Empty(t, ext.BrokerURL)
	require.True(t, ext.External)
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	return raw
}

func TestReportOnlyMQTT(t *testing.T) {
	h := new(Hub)
	defer h.Close()
	ctx := t.Context()
	b := testBinding(WSS)
	const url = "wss://mqtt.example/mqtt"
	center := h.ReportLogin(url)
	ticket, err := h.Issue(b, url)
	require.NoError(t, err)
	edge := ticket.Broker
	require.True(t, h.Authorize(b.Center, center.Username, center.ClientID, topic(b.Center, "+", "report"), "subscribe"))
	require.False(t, h.Authorize(b.Center, center.Username, center.ClientID, b.topic("down"), "publish"))
	require.True(t, h.Authorize(b.Center, edge.Username, edge.ClientID, b.topic("report"), "publish"))
	for _, target := range []string{b.topic("down"), b.topic("up"), topic("other", b.Node, "report"), topic(b.Center, "+", "report")} {
		require.False(t, h.Authorize(b.Center, edge.Username, edge.ClientID, target, "publish"))
		require.False(t, h.Authorize(b.Center, edge.Username, edge.ClientID, target, "subscribe"))
	}
	conn, mqtt := new(recorder), new(recorder)
	_, err = NewEdge(ticket, conn)
	require.ErrorIs(t, err, ErrInvalid)
	dials := 0
	client, err := NewReportingEdge(ticket, conn, func(context.Context) (Transport, error) {
		dials++
		if dials == 1 {
			return nil, ErrOffline
		}
		return mqtt, nil
	})
	require.NoError(t, err)
	var events int
	handler := Handler{Validate: func(context.Context, Binding) bool { return true }, Event: func(context.Context, Binding, string, []byte) { events++ }}
	require.NoError(t, client.send(ctx, conn, "up", message{Kind: "open"}))
	require.NoError(t, h.receive(ctx, conn, ticket.ID, conn.p, handler))
	client.ready.Store(true)
	ready := conn.p
	raw := []byte(`{"observedAt":1}`)
	require.ErrorIs(t, client.Report(ctx, raw), ErrOffline)
	require.Equal(t, ready, conn.p, "no silent management fallback")
	_, failed := client.LastReport()
	require.True(t, failed)
	require.True(t, h.Online(b))
	require.NoError(t, client.Report(ctx, raw))
	require.Equal(t, 2, dials)
	_, failed = client.LastReport()
	require.False(t, failed)
	require.Equal(t, b.topic("report"), mqtt.p.topic)
	good := mqtt.p
	for i := 0; i < 2; i++ {
		require.NoError(t, h.receive(ctx, mqtt, "", good, handler))
	}
	require.Equal(t, 1, events, "QoS retransmission")
	bad := good
	bad.topic = b.topic("up")
	require.ErrorIs(t, h.receive(ctx, mqtt, "", bad, handler), ErrInvalid)
	for _, kind := range []string{"ping", "result", "accepted", "close", "open"} {
		require.NoError(t, client.send(ctx, mqtt, "report", message{Kind: kind, Seq: 10}))
		require.ErrorIs(t, h.receive(ctx, mqtt, "", mqtt.p, handler), ErrInvalid)
	}
	require.NoError(t, client.send(ctx, conn, "up", message{Kind: "event", Event: raw, Seq: 12}))
	require.ErrorIs(t, h.receive(ctx, conn, ticket.ID, conn.p, handler), ErrInvalid)
	require.Equal(t, 1, events)
	require.True(t, h.Online(b))
	h.Disconnect(b.Center, b.Node)
	require.ErrorIs(t, h.receive(ctx, mqtt, "", good, handler), ErrInvalid)
	require.False(t, h.Authenticate(edge.Username, edge.Password, edge.ClientID))
}

func TestClosedHubReturnsNoCredentials(t *testing.T) {
	h := new(Hub)
	h.Close()
	ticket, err := h.Issue(testBinding(WSS), "wss://broker.example/mqtt")
	require.ErrorIs(t, err, ErrOffline)
	require.Equal(t, Ticket{}, ticket)
}

func TestScopedSessions(t *testing.T) {
	h := new(Hub)
	defer h.Close()
	ctx := t.Context()
	a, b := testBinding(WSS), testBinding(WSS)
	a.Center = "cloud:region-a:1"
	b.Center = "cloud:region-a:2"
	require.NotEqual(t, a.Key(), b.Key())
	for _, binding := range []Binding{a, b} {
		ticket, err := NewTicket(binding)
		require.NoError(t, err)
		require.NoError(t, h.Admit(ticket))
		require.ErrorIs(t, h.Admit(ticket), ErrInvalid)
		c, err := newCodec(ticket)
		require.NoError(t, err)
		tr := new(recorder)
		require.NoError(t, c.send(ctx, tr, "up", message{Kind: "open"}))
		require.NoError(t, h.receive(ctx, tr, ticket.ID, tr.p, Handler{Validate: func(_ context.Context, got Binding) bool { return got == binding }}))
	}
	require.True(t, h.Online(a))
	require.True(t, h.Online(b))
	h.Disconnect(a.Center, a.Node)
	require.False(t, h.Online(a))
	require.True(t, h.Online(b))
	for _, id := range []string{"cloud:a:#", "cloud:a:", "cloud:a:1/x", "cloud:/:2", "cloud:a:+", "cloud:a:1:2"} {
		a.Center = id
		_, err := NewTicket(a)
		require.ErrorIs(t, err, ErrInvalid)
	}
}
func TestDecodeReplaceableStatus(t *testing.T) {
	now := time.Now()
	v := Status{Heartbeat: Heartbeat{AgentVersion: "3", ProtocolVersion: "1"}, ObservedAt: now.UnixMilli(), Data: WSS}
	_, err := DecodeStatus(mustJSON(t, v), now)
	require.NoError(t, err)
	for _, change := range []func(*Status){
		func(p *Status) { p.Data = MQTT }, func(p *Status) { p.ObservedAt = now.Add(-2 * time.Minute).UnixMilli() },
		func(p *Status) { p.UsedBytes = 1 }, func(p *Status) { p.Runtime = &RuntimeSummary{Total: 1, Running: 2} },
		func(p *Status) { n := 101.0; p.DiskPeak = &n },
	} {
		changed := v
		change(&changed)
		_, err := DecodeStatus(mustJSON(t, changed), now)
		require.ErrorIs(t, err, ErrInvalid)
	}
}
