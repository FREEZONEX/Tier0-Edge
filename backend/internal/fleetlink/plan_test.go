package fleetlink

import (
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
