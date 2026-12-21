package sourceprotocol

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"backend/internal/domain/sourcestream"
	"github.com/stretchr/testify/require"
)

// scriptedFieldbusHandler serves declared points and records Invoke calls so a
// test can make the first offline round fail and a later round recover.
type scriptedFieldbusHandler struct {
	mu        sync.Mutex
	resources []sourcestream.NativeResource
	failRef   string
	failErr   error
	values    map[string]any
	calls     []string
}

func (h *scriptedFieldbusHandler) Protocol() sourcestream.Protocol { return sourcestream.S7 }
func (h *scriptedFieldbusHandler) Probe(context.Context, wireRequest) error {
	return nil
}
func (h *scriptedFieldbusHandler) Discover(context.Context, wireRequest) ([]sourcestream.NativeResource, error) {
	return h.resources, nil
}
func (h *scriptedFieldbusHandler) Invoke(_ context.Context, _ wireRequest, reference string, _ any) (any, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, reference)
	if reference == h.failRef {
		if h.failErr != nil {
			return nil, h.failErr
		}
		return nil, wireFailure(wireUnavailable, errors.New("device offline"))
	}
	return h.values[reference], nil
}
func (h *scriptedFieldbusHandler) Release(int64) {}
func (h *scriptedFieldbusHandler) Close()        {}

func fieldbusWatchRequest(t *testing.T, body wireRequest) *http.Request {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	return httptest.NewRequest(http.MethodPost, "/watch", bytes.NewReader(raw))
}

func TestFieldbusWatchReportsReadyOnlyAfterCompleteInitialRound(t *testing.T) {
	handler := &scriptedFieldbusHandler{
		resources: []sourcestream.NativeResource{{ID: "s7:a"}, {ID: "s7:b"}},
		failRef:   "s7:b",
		values:    map[string]any{"s7:a": float64(7), "s7:b": true},
	}
	runtime := NewFieldbusRuntime(handler)
	defer runtime.Close()
	body := wireRequest{
		SourceID: 1,
		Definition: sourcestream.SourceDefinition{
			Protocol: sourcestream.S7,
			S7:       &sourcestream.S7Options{PollIntervalMs: 1000},
		},
		PollOnce: true,
	}

	failed := httptest.NewRecorder()
	runtime.ServeHTTP(failed, fieldbusWatchRequest(t, body))
	require.Empty(t, failed.Header().Get("X-Tier0-Watch-Ready"), "a failed first round must not report ready")
	var failure wireResponse
	require.NoError(t, json.Unmarshal(failed.Body.Bytes(), &failure))
	require.NotEmpty(t, failure.Error)
	require.NotContains(t, failed.Body.String(), "resourceRef", "no partial first round may be emitted before all points succeed")

	handler.mu.Lock()
	require.Equal(t, []string{"s7:a", "s7:b"}, handler.calls)
	handler.failRef = ""
	handler.mu.Unlock()

	succeeded := httptest.NewRecorder()
	runtime.ServeHTTP(succeeded, fieldbusWatchRequest(t, body))
	require.Equal(t, "1", succeeded.Header().Get("X-Tier0-Watch-Ready"), succeeded.Body.String())
	decoder := json.NewDecoder(succeeded.Body)
	first := map[string]any{}
	for len(first) < 2 {
		var line map[string]any
		require.NoError(t, decoder.Decode(&line))
		require.Empty(t, line["error"])
		first[line["resourceRef"].(string)] = line["data"]
	}
	require.Equal(t, float64(7), first["s7:a"])
	require.Equal(t, true, first["s7:b"])
	var complete map[string]bool
	require.NoError(t, decoder.Decode(&complete))
	require.True(t, complete["roundComplete"])
}

func TestRemoteFieldbusWatchKeepsObserverUnreadyAcrossOfflineAttempts(t *testing.T) {
	handler := &scriptedFieldbusHandler{
		resources: []sourcestream.NativeResource{{ID: "s7:a"}},
		failRef:   "s7:a",
		values:    map[string]any{"s7:a": float64(42)},
	}
	runtime := NewFieldbusRuntime(handler)
	defer runtime.Close()
	server := httptest.NewServer(http.StripPrefix("/s7", runtime))
	t.Cleanup(server.Close)
	client := &RemoteFieldbus{protocol: sourcestream.S7, http: &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
		},
	}}}
	t.Cleanup(client.http.CloseIdleConnections)
	definition := sourcestream.RuntimeSource{
		Protocol:  sourcestream.S7,
		S7:        &sourcestream.S7Options{PollIntervalMs: 1000},
		WatchOnce: true,
	}

	offlineReady := []bool{}
	offlineCtx := sourcestream.WithWatchObserver(context.Background(), func(ready bool) {
		offlineReady = append(offlineReady, ready)
	})
	err := client.Watch(offlineCtx, 1, definition, sourcestream.Credential{}, func(Input) error {
		t.Fatal("offline watch emitted data")
		return nil
	})
	require.Error(t, err)
	for _, ready := range offlineReady {
		require.False(t, ready, "offline watch reported ready before a successful read")
	}

	handler.mu.Lock()
	handler.failRef = ""
	handler.mu.Unlock()
	onlineReady := []bool{}
	var emitted []Input
	onlineCtx := sourcestream.WithWatchObserver(context.Background(), func(ready bool) {
		onlineReady = append(onlineReady, ready)
	})
	err = client.Watch(onlineCtx, 1, definition, sourcestream.Credential{}, func(input Input) error {
		emitted = append(emitted, input)
		return nil
	})
	require.NoError(t, err)
	require.Contains(t, onlineReady, true)
	require.Len(t, emitted, 1)
	require.Equal(t, "s7:a", emitted[0].ResourceRef)
	require.Equal(t, float64(42), emitted[0].Data)
}
