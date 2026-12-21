package sourceprotocol

import (
	"backend/internal/domain/sourcestream"
	"backend/internal/industrialread"
	"backend/internal/industrialread/ads"
	"encoding/json"
	"github.com/stretchr/testify/require"
	"net"
	"testing"
)

func TestADSConcurrentStreamScopes(t *testing.T) {
	rt := New()
	defer rt.Close()
	ctx := t.Context()
	conn := sourcestream.SourceDefinition{Protocol: sourcestream.ADS, Endpoint: "tcp://127.0.0.1:48898", Industrial: json.RawMessage(`{"sourceNetId":"1.2.3.4.1.1","targetNetId":"5.6.7.8.1.1","sourcePort":32905,"targetPort":851}`)}
	h := &adsHandler{industrialHandler: industrialHandler{sourcestream.ADS}}
	for _, op := range []string{"read", "write"} {
		_, err := h.Invoke(ctx, wireRequest{Definition: conn}, "ads:p", map[string]any{"operation": op})
		require.Error(t, err)
	}
	for _, interval := range []int{1000, 2000} {
		for _, addr := range []string{"symbol:MAIN.p", "0x4020:0"} {
			d := conn
			d.WatchIndustrial = &industrialread.Acquisition{PollIntervalMs: interval, Points: []ads.Point{{ID: "p", Address: addr, Count: 2, DataType: "INT"}}}
			life, stop, e := rt.watchContext(ctx, 5, d, sourcestream.Credential{})
			require.NoError(t, e)
			defer stop()
			_, _, e = rt.watchContext(ctx, 5, d, sourcestream.Credential{})
			require.Error(t, e)
			require.NoError(t, life.Err())
		}
	}
	require.Len(t, rt.watches, 4)
}

func TestADSSharedSessionLifecycle(t *testing.T) {
	h := &adsHandler{industrialHandler: industrialHandler{sourcestream.ADS}}
	r := wireRequest{SourceID: 5, Definition: sourcestream.SourceDefinition{Protocol: sourcestream.ADS, Endpoint: "tcp://127.0.0.1:48898", Industrial: json.RawMessage(`{"sourceNetId":"1.2.3.4.1.1","targetNetId":"5.6.7.8.1.1","sourcePort":32905,"targetPort":851}`)}}
	first, stop, err := h.acquire(t.Context(), r)
	require.NoError(t, err)
	r.Definition.WatchIndustrial = &industrialread.Acquisition{PollIntervalMs: 2000, Points: []ads.Point{{ID: "speed", Address: "symbol:MAIN.speed", Count: 4, DataType: "DINT"}}}
	other, release, err := h.acquire(t.Context(), r)
	require.NoError(t, err)
	require.Same(t, first, other)
	stop()
	require.Len(t, h.sessions, 1)
	h.Release(5)
	require.Empty(t, h.sessions)
	_, err = other.Poll(t.Context(), r.Definition.WatchIndustrial.Points)
	require.ErrorIs(t, err, net.ErrClosed)
	replacement, done, err := h.acquire(t.Context(), r)
	require.NoError(t, err)
	require.NotSame(t, first, replacement)
	release()
	require.Len(t, h.sessions, 1)
	done()
	require.Empty(t, h.sessions)
	h.Close()
	_, _, err = h.acquire(t.Context(), r)
	require.Error(t, err)
}
