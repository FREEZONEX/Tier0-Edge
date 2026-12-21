package sourceruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"backend/internal/infra/localipc"
	"github.com/stretchr/testify/require"
)

// echoHandler answers each request with the path it received after routing.
func echoHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"path": req.URL.Path, "method": req.Method})
	})
}

type responseRecorder struct {
	header http.Header
	code   int
	body   bytes.Buffer
}

func (r *responseRecorder) Header() http.Header { return r.header }

func (r *responseRecorder) WriteHeader(status int) { r.code = status }

func (r *responseRecorder) Write(data []byte) (int, error) { return r.body.Write(data) }

// serve dispatches "METHOD /path?query" without a network. A target without a
// method is a POST with no body.
func serve(runtime *Runtime, target string) *responseRecorder {
	method, path, found := strings.Cut(target, " ")
	if !found {
		method, path = http.MethodPost, target
	}
	recorder := &responseRecorder{header: http.Header{}, code: http.StatusOK}
	runtime.ServeHTTP(recorder, httptest.NewRequest(method, path, nil))
	return recorder
}

func decode(t *testing.T, recorder *responseRecorder) map[string]string {
	t.Helper()
	var body map[string]string
	require.NoError(t, json.Unmarshal(recorder.body.Bytes(), &body))
	return body
}

func TestRoutesEachProtocolUnderItsPrefix(t *testing.T) {
	runtime, err := New(Protocol{Name: "modbus", Handler: echoHandler()}, Protocol{Name: "opcua", Handler: echoHandler()})
	require.NoError(t, err)

	routed := map[string]string{
		"POST /modbus/probe":         "/probe",
		"GET /modbus/readyz":         "/readyz",
		"POST /opcua/managed/sync":   "/managed/sync",
		"POST /opcua/watch?x=1":      "/watch",
		"POST /opcua/probe/sub/deep": "/probe/sub/deep",
	}
	for target, want := range routed {
		recorder := serve(runtime, target)
		require.Equal(t, http.StatusOK, recorder.code, target)
		require.Equal(t, want, decode(t, recorder)["path"], target)
	}

	for _, target := range []string{"POST /probe", "POST /other/probe", "POST /modbusx/probe"} {
		require.Equal(t, http.StatusNotFound, serve(runtime, target).code, target)
	}
	// The router offers a redirect to the subtree root rather than matching it.
	// The status code differs between Go releases; the target does not.
	for _, target := range []string{"GET /modbus", "POST /modbus", "POST /opcua"} {
		recorder := serve(runtime, target)
		require.Contains(t, []int{http.StatusMovedPermanently, http.StatusTemporaryRedirect}, recorder.code, target)
		require.True(t, strings.HasSuffix(recorder.header.Get("Location"), "/"), "%s redirects to %q", target, recorder.header.Get("Location"))
	}
}

func TestAggregateReadinessAndStatus(t *testing.T) {
	var ready atomic.Bool
	failing := errors.New("listener not started")
	runtime, err := New(
		Protocol{Name: "modbus", Handler: echoHandler()},
		Protocol{Name: "opcua", Handler: echoHandler(), Ready: func(context.Context) error {
			if ready.Load() {
				return nil
			}
			return failing
		}},
	)
	require.NoError(t, err)

	recorder := serve(runtime, "GET /readyz")
	require.Equal(t, http.StatusServiceUnavailable, recorder.code)
	require.Contains(t, recorder.body.String(), "protocol opcua")

	var status struct {
		Protocols []struct {
			Name  string `json:"name"`
			Ready bool   `json:"ready"`
			Error string `json:"error"`
		} `json:"protocols"`
	}
	recorder = serve(runtime, "GET /status")
	require.Equal(t, http.StatusOK, recorder.code)
	require.NoError(t, json.Unmarshal(recorder.body.Bytes(), &status))
	require.Len(t, status.Protocols, 2)
	require.Equal(t, "modbus", status.Protocols[0].Name)
	require.True(t, status.Protocols[0].Ready)
	require.Equal(t, "opcua", status.Protocols[1].Name)
	require.False(t, status.Protocols[1].Ready)
	require.Equal(t, failing.Error(), status.Protocols[1].Error)

	ready.Store(true)
	require.Equal(t, http.StatusOK, serve(runtime, "GET /readyz").code)
	require.Equal(t, http.StatusMethodNotAllowed, serve(runtime, "POST /readyz").code)
}

func TestRejectsInvalidProtocols(t *testing.T) {
	for _, protocol := range []Protocol{
		{Name: "", Handler: echoHandler()},
		{Name: "Modbus", Handler: echoHandler()},
		{Name: "opc ua", Handler: echoHandler()},
		{Name: "opcua", Handler: nil},
	} {
		_, err := New(protocol)
		require.Error(t, err)
	}
}

func TestPanicStaysInsideItsRequest(t *testing.T) {
	boom := errors.New("boom")
	runtime, err := New(
		Protocol{Name: "broken", Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(boom) })},
		Protocol{Name: "modbus", Handler: echoHandler()},
	)
	require.NoError(t, err)

	recorder := serve(runtime, "POST /broken/probe")
	require.Equal(t, http.StatusInternalServerError, recorder.code)
	require.JSONEq(t, `{"error":"SourceStream.protocolFailed"}`, recorder.body.String())
	require.Equal(t, http.StatusOK, serve(runtime, "POST /modbus/probe").code)
	require.Equal(t, http.StatusOK, serve(runtime, "GET /readyz").code)
}

// A stream that fails after it flushed data is cut off for that client only.
// The listener keeps serving other requests.
func TestPanicDuringStreamKeepsServing(t *testing.T) {
	streaming := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{\"ready\":true}\n"))
		// Watch adapters flush every event; flushed bytes must pass through
		// the isolation wrapper.
		require.NoError(t, http.NewResponseController(w).Flush())
		panic("device session lost")
	})
	runtime, err := New(
		Protocol{Name: "stream", Handler: streaming},
		Protocol{Name: "modbus", Handler: echoHandler()},
	)
	require.NoError(t, err)
	socket, client := listen(t, runtime)

	resp, err := client.Post("http://source-runtime/stream/watch", "application/json", nil)
	require.NoError(t, err)
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "{\"ready\":true}\n", string(raw), "only bytes flushed before the failure are delivered")
	require.ErrorIs(t, err, io.ErrUnexpectedEOF, "the unterminated stream is cut off, not completed")

	resp, err = client.Post("http://source-runtime/modbus/probe", "application/json", nil)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NoError(t, Ready(context.Background(), socket))
}

// listen serves runtime on a private socket and returns the socket with a
// client that dials it.
func listen(t *testing.T, runtime *Runtime) (string, *http.Client) {
	t.Helper()
	socket := filepath.Join(t.TempDir(), "r.sock")
	listener, err := localipc.Listen(socket)
	require.NoError(t, err)
	server := &http.Server{Handler: runtime}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}}
	require.Eventually(t, func() bool { return Ready(context.Background(), socket) == nil }, 5*time.Second, 10*time.Millisecond)
	return socket, client
}

type countingCloser struct {
	atomic.Int32
}

func (c *countingCloser) ServeHTTP(http.ResponseWriter, *http.Request) {}

func (c *countingCloser) Close() error { c.Add(1); return nil }

func TestCloseRunsOncePerAdapter(t *testing.T) {
	first, second := &countingCloser{}, &countingCloser{}
	runtime, err := New(
		Protocol{Name: "modbus", Handler: first},
		Protocol{Name: "opcua", Handler: second},
	)
	require.NoError(t, err)
	runtime.Close()
	runtime.Close()
	require.Equal(t, int32(1), first.Load())
	require.Equal(t, int32(1), second.Load())
}

func TestReadyFailsWithoutRuntime(t *testing.T) {
	require.Error(t, Ready(context.Background(), filepath.Join(t.TempDir(), "missing.sock")))
}
