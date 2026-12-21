package sourceprotocol

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/sourcestream"
	"backend/internal/domain/unsmeta"
	"backend/internal/domain/unsv2"
	"backend/internal/infra/localipc"
	"backend/internal/infra/sourceprotocol/opcuaruntime"
	"backend/internal/infra/sourceruntime"
	"backend/internal/testkit"

	"github.com/stretchr/testify/require"
)

func TestRealOPCUASharedConsumersCancelIndependently(t *testing.T) {
	socket := os.Getenv("TEST_SOURCE_OPCUA_SOCKET")
	if socket == "" {
		t.Skip("real OPC UA fixture not configured")
	}
	r := New()
	r.Register(sourcestream.OPCUA, NewOPCUA(socket))
	defer r.Close()
	def := sourcestream.SourceDefinition{Name: "shared", Protocol: sourcestream.OPCUA, Endpoint: "opc.tcp://localhost:14842", OPCUA: &sourcestream.OPCUAOptions{SecurityMode: "None", SecurityPolicy: "None", NodeIDs: []string{"ns=1;s=Sequence"}, SamplingIntervalMs: 500}}
	first, cancelFirst := context.WithCancel(context.Background())
	second, cancelSecond := context.WithCancel(context.Background())
	defer cancelFirst()
	defer cancelSecond()
	var a, b atomic.Int64
	done := make(chan error, 2)
	go func() {
		done <- r.Watch(first, 99118, def, sourcestream.Credential{}, func(Input) error { a.Add(1); return nil })
	}()
	go func() {
		done <- r.Watch(second, 99118, def, sourcestream.Credential{}, func(Input) error { b.Add(1); return nil })
	}()
	require.Eventually(t, func() bool { return a.Load() > 0 && b.Load() > 0 }, 10*time.Second, 25*time.Millisecond)
	r.watchMu.Lock()
	count := len(r.watches)
	r.watchMu.Unlock()
	require.Equal(t, 1, count)
	cancelFirst()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("first consumer did not stop")
	}
	before := b.Load()
	require.Eventually(t, func() bool { return b.Load() > before }, 3*time.Second, 25*time.Millisecond)
	cancelSecond()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("last consumer did not stop")
	}
	require.Eventually(t, func() bool { r.watchMu.Lock(); defer r.watchMu.Unlock(); return len(r.watches) == 0 }, 3*time.Second, 25*time.Millisecond)
}

// mountedOPCUA puts the fixture behind the real source-runtime routing, so the
// driver's prefixed paths and the isolation wrapper are what gets exercised.
func mountedOPCUA(t *testing.T, handler http.Handler) http.Handler {
	t.Helper()
	routed, err := sourceruntime.New(sourceruntime.Protocol{Name: "opcua", Handler: handler})
	require.NoError(t, err)
	return routed
}

func TestOPCUADriverDiscoversLargeFolder(t *testing.T) {
	const count = 10000
	items := make([]sourcestream.NativeResource, count)
	for i := range items {
		id := "opcua:ns=2;s=Plant.Line.PLC.ProcessValues.Temperature[" + strconv.Itoa(i) + "]"
		items[i] = sourcestream.NativeResource{ID: id, Name: id, Models: []sourcestream.AccessModel{sourcestream.Publish}}
	}
	server := httptest.NewServer(mountedOPCUA(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/discover" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": items})
	})))
	defer server.Close()
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
	}}
	defer transport.CloseIdleConnections()
	driver := &OPCUADriver{http: &http.Client{Transport: transport}}
	result, err := driver.Discover(context.Background(), 1, sourcestream.RuntimeSource{}, sourcestream.Credential{}, "opcua:ns=2;s=Plant")
	require.NoError(t, err)
	require.Len(t, result, count)
	require.Equal(t, items[count-1].ID, result[count-1].ID)
}

func TestCloudOPCUAColdReadAndProbeReadiness(t *testing.T) {
	for _, operation := range []string{"probe", "read", "write", "cancel", "unavailable"} {
		t.Run(operation, func(t *testing.T) {
			var ready, dispatched atomic.Int32
			server := httptest.NewServer(mountedOPCUA(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/readyz" {
					if ready.Add(1) < 3 || operation == "unavailable" {
						w.WriteHeader(http.StatusServiceUnavailable)
					}
					return
				}
				dispatched.Add(1)
				_, _ = w.Write([]byte(`{"data":{"value":42}}`))
			})))
			defer server.Close()
			transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
			}}
			defer transport.CloseIdleConnections()
			driver := &OPCUADriver{http: &http.Client{Transport: transport}}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if operation == "cancel" {
				cancel()
			}
			if operation == "unavailable" {
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(ctx, 200*time.Millisecond)
				defer stop()
			}
			var err error
			if operation == "probe" || operation == "cancel" || operation == "unavailable" {
				err = driver.Probe(ctx, 1, sourcestream.SourceDefinition{}, sourcestream.Credential{})
			} else {
				_, err = driver.Invoke(ctx, 1, sourcestream.RuntimeSource{}, sourcestream.Credential{}, "opcua:node", map[string]any{"operation": operation})
			}
			if operation == "cancel" {
				require.ErrorIs(t, err, context.Canceled)
				require.Zero(t, ready.Load())
				require.Zero(t, dispatched.Load())
				return
			}
			if operation == "unavailable" {
				require.ErrorIs(t, err, sourcestream.ErrUnavailable)
				require.NotErrorIs(t, err, context.DeadlineExceeded)
				require.Greater(t, ready.Load(), int32(1))
				require.Zero(t, dispatched.Load())
				return
			}
			require.NoError(t, err)
			require.EqualValues(t, 1, dispatched.Load(), "protocol operation must be dispatched exactly once")
			if operation == "write" {
				require.Zero(t, ready.Load(), "write admission must not acquire read retry semantics")
			} else {
				require.EqualValues(t, 3, ready.Load())
			}
		})
	}
}

// Exercises the signed UNS entry through the Go OPC UA driver and verifies
// the result across different device/sidecar responses.
func TestFleetOPCUAPointProbe(t *testing.T) {
	testkit.NewTestDB(t)
	t.Setenv("TIER0_RUNTIME_MODE", "native")
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{
		AuthType: "session", UserID: 24,
		ResourceKeys: map[string]struct{}{"uns.source": {}, "uns.source.manage": {}, "uns.read": {}},
	})
	const point = "opcua:ns=1;s=Protected"
	var sidecarReply atomic.Value
	calls := make(chan opcuaRequest, 10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The unified runtime routes protocols under a prefix; the handler
		// below answers the bare contract paths.
		if strings.TrimPrefix(r.URL.Path, "/opcua") != "/probe" {
			_, _ = w.Write([]byte(`{"data":{}}`))
			return
		}
		var request opcuaRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		calls <- request
		_, _ = w.Write([]byte(sidecarReply.Load().(string)))
	}))
	defer server.Close()
	protocol := New()
	protocol.Register(sourcestream.OPCUA, &OPCUADriver{http: &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
		},
	}}})
	defer protocol.Close()
	service := sourcestream.New(protocol, nil, "")
	defer service.Close()
	api := unsv2.New(unsmeta.New(), nil)
	api.SetSourceRuntime(service)
	newSource := func(name string, nodes []string) int64 {
		t.Helper()
		created, err := service.CreateSource(ctx, sourcestream.SourceDefinition{
			Name: name, Protocol: sourcestream.OPCUA, Endpoint: "opc.tcp://fixture:4840", RuntimeLocation: "local",
			OPCUA: &sourcestream.OPCUAOptions{SecurityMode: "SignAndEncrypt", SecurityPolicy: "Basic256Sha256", NodeIDs: nodes},
		}, 0)
		require.NoError(t, err)
		return created["id"].(int64)
	}
	openScope := newSource("Stream declared point", nil)
	fixedScope := newSource("Source declared point", []string{"ns=1;s=Other"})
	declaredScope := newSource("Source point among other IDs", []string{"invalid(", "ns=1;s=Protected"})
	initial, err := service.Source(ctx, openScope)
	require.NoError(t, err)
	require.Equal(t, "unverified", initial["health"])
	probe := func(id int64, ref string) map[string]any {
		t.Helper()
		raw, err := json.Marshal(map[string]any{
			"id": strconv.FormatInt(id, 10), "mode": "data", "timeoutMs": 1000, "dryRun": false, "resourceRef": ref,
		})
		require.NoError(t, err)
		packet, err := unsv2.PrepareFleetRuntime(unsv2.WithFleetRolloutSourceProbe(ctx), unsv2.FleetRuntimeRequest{Operation: "sourceProbe", Data: raw})
		require.NoError(t, err)
		result, err := api.ExecuteFleetRuntime(ctx, "fixture-center", unsv2.FleetRuntimeTarget(packet), packet)
		require.NoError(t, err)
		return result.(map[string]any)
	}
	for _, tc := range []struct {
		name, reply, stage, code string
	}{
		{"allowed", `{"data":{"health":"healthy","checkedResourceRef":"` + point + `"}}`, "pointRead", ""},
		{"point ACL", `{"error":"SourceStream.pointReadFailed","diagnostic":{"code":"BadUserAccessDenied","message":"private-device-data"}}`, "pointRead", "SOURCE_POINT_READ_DENIED"},
		{"non-readable point", `{"error":"SourceStream.pointReadFailed","diagnostic":{"code":"BadNotReadable","message":"private-device-data"}}`, "pointRead", "SOURCE_POINT_READ_DENIED"},
		{"session ACL", `{"error":"SourceStream.deviceSessionFailed","diagnostic":{"code":"BadUserAccessDenied","message":"private-device-data"}}`, "authentication", "SOURCE_AUTH_FAILED"},
		{"invalid credentials", `{"error":"SourceStream.credentialInvalid"}`, "authentication", "SOURCE_AUTH_FAILED"},
		{"old sidecar", `{"data":{"health":"healthy"}}`, "pointRead", "SOURCE_POINT_READ_FAILED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sidecarReply.Store(tc.reply)
			result := probe(openScope, point)
			require.Equal(t, tc.stage, result["stage"])
			require.Equal(t, tc.code, result["errorCode"])
			require.Equal(t, point, result["resourceRef"])
			require.NotContains(t, result["message"], "private-device-data")
			wantHealth := "unhealthy"
			if tc.code == "" {
				wantHealth = "healthy"
			}
			require.Equal(t, wantHealth, result["health"])
			select {
			case request := <-calls:
				require.True(t, request.FreshSession)
				require.Equal(t, point, request.ResourceRef)
				require.Equal(t, []string{"ns=1;s=Protected"}, request.Definition.OPCUA.NodeIDs)
			default:
				t.Fatal("no point read was dispatched")
			}
		})
	}
	sidecarReply.Store(`{"data":{"health":"healthy","checkedResourceRef":"` + point + `"}}`)
	require.Equal(t, "healthy", probe(declaredScope, point)["health"])
	select {
	case request := <-calls:
		require.Equal(t, []string{"ns=1;s=Protected"}, request.Definition.OPCUA.NodeIDs)
	default:
		t.Fatal("declared target point was not checked")
	}
	before, err := service.Source(ctx, openScope)
	require.NoError(t, err)
	require.Equal(t, "healthy", before["health"], "a successful point read must admit Stream deployment")
	require.Contains(t, before, "connectionCheck")
	require.NotContains(t, before, "dataCheck", "a selected point must not become Source-wide data health")
	for _, result := range []map[string]any{probe(fixedScope, point), probe(openScope, "mqtt:invalid")} {
		require.Equal(t, "SOURCE_POINT_READ_FAILED", result["errorCode"])
	}
	require.Empty(t, calls, "invalid references must not be dispatched")
	after, err := service.Source(ctx, openScope)
	require.NoError(t, err)
	require.Equal(t, before, after)

	ordinary, err := json.Marshal(map[string]any{
		"id": strconv.FormatInt(openScope, 10), "mode": "data", "timeoutMs": 1000, "dryRun": false, "resourceRef": point,
	})
	require.NoError(t, err)
	_, err = api.Execute(ctx, "sourceProbe", ordinary)
	var fault *unsv2.Fault
	require.ErrorAs(t, err, &fault)
	require.Equal(t, "INVALID_REQUEST", fault.Code)
	_, err = unsv2.PrepareFleetRuntime(ctx, unsv2.FleetRuntimeRequest{Operation: "sourceProbe", Data: ordinary})
	require.ErrorAs(t, err, &fault)
	require.Equal(t, "INVALID_REQUEST", fault.Code)
}

// startUnifiedRuntime serves the production adapters on a private Unix socket
// in-process, so a test exercises the same wire paths and handler wiring the
// deployed source-runtime process uses without building the binary.
func startUnifiedRuntime(t *testing.T) string { return startUnifiedRuntimeAt(t, t.TempDir()) }

// startUnifiedRuntimeAt places the socket and the runtime PKI store inside the
// caller-provided directory, so a test can share one tree between several
// cooperating processes.
func startUnifiedRuntimeAt(t *testing.T, dir string) string {
	t.Helper()
	socket := filepath.Join(dir, "runtime.sock")
	reserved, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := reserved.Addr().(*net.TCPAddr).Port
	require.NoError(t, reserved.Close())
	cfg := opcuaruntime.Config{PKIRoot: filepath.Join(dir, "runtime-pki"), ManagedPort: port, ManagedHostname: "127.0.0.1"}
	managed, err := opcuaruntime.NewManagedServer(cfg)
	require.NoError(t, err)
	adapter, err := opcuaruntime.New(cfg, managed)
	require.NoError(t, err)
	runtime, err := sourceruntime.New(sourceruntime.Protocol{Name: "opcua", Handler: adapter})
	require.NoError(t, err)
	listener, err := localipc.Listen(socket)
	require.NoError(t, err)
	server := &http.Server{Handler: runtime, ReadHeaderTimeout: 2 * time.Second}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		_ = server.Close()
		runtime.Close()
		_ = listener.Close()
	})
	return socket
}

// Runs the managed Server role through the real driver over its private Unix
// socket, not an HTTP fixture.
func TestOPCUAServerPrivateRuntime(t *testing.T) {
	socket := startUnifiedRuntime(t)
	driver := NewOPCUA(socket)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	require.Eventually(t, func() bool { return driver.Ready(ctx) == nil }, 10*time.Second, 50*time.Millisecond)
	def := sourcestream.SourceDefinition{Name: "Managed OPC UA", Protocol: sourcestream.OPCUA, Role: sourcestream.ServerRole,
		Endpoint: "opc.tcp://managed", RuntimeLocation: "local", CredentialRef: "credential-private",
		OPCUA: &sourcestream.OPCUAOptions{SecurityMode: "None", SecurityPolicy: "None", SamplingIntervalMs: 100,
			NodeIDs: []string{"command"}, ServerNodes: []sourcestream.OPCUAServerNode{{ID: "command", Name: "Command", NodeClass: "Variable", DataType: "String", Direction: "egress"}}}}
	credential := sourcestream.Credential{Kind: "basic", Username: "device", Secret: "private-test-credential"}
	require.NoError(t, def.Validate())
	require.NoError(t, driver.Probe(ctx, 501, def, credential))
	resources, err := driver.Discover(ctx, 501, def, credential, "")
	require.NoError(t, err)
	require.False(t, resources[0].Metadata["registered"].(bool), "probe/discovery must not activate a draft Source")
	_, err = driver.Invoke(ctx, 501, def, credential, "opcua:command", map[string]any{"operation": "write", "value": "reset"})
	require.Error(t, err)
	require.NoError(t, driver.SyncServerSources(ctx, []sourcestream.ManagedServerSource{{SourceID: 501, Definition: def, Credential: credential}}))
	resources, err = driver.Discover(ctx, 501, def, credential, "")
	require.NoError(t, err)
	require.True(t, resources[0].Metadata["registered"].(bool))
	raw, err := json.Marshal(resources)
	require.NoError(t, err)
	require.NotContains(t, string(raw), credential.Secret)
	result, err := driver.Invoke(ctx, 501, def, credential, "opcua:command", map[string]any{"operation": "write", "value": "reset"})
	require.NoError(t, err)
	require.Equal(t, false, result.(map[string]any)["deviceExecuted"])
	result, err = driver.Invoke(ctx, 501, def, credential, "opcua:command", map[string]any{"operation": "read"})
	require.NoError(t, err)
	require.Equal(t, "reset", result.(map[string]any)["value"])
	wrong := credential
	wrong.Secret = "wrong-password"
	_, err = driver.Invoke(ctx, 501, def, wrong, "opcua:command", map[string]any{"operation": "read"})
	require.ErrorIs(t, err, sourcestream.ErrCredential)
	_, err = driver.Discover(ctx, 501, def, credential, "another-source")
	require.Error(t, err)
	// A quiet Server input can be subscription-ready without a fabricated
	// sample. Consume the managed runtime's actual acknowledgement header.
	inputDef := def
	inputOptions := *def.OPCUA
	inputOptions.NodeIDs = []string{"sensor"}
	inputOptions.ServerNodes = []sourcestream.OPCUAServerNode{{ID: "sensor", Name: "Sensor", NodeClass: "Variable", DataType: "Double", Direction: "ingress"}}
	inputDef.OPCUA = &inputOptions
	require.NoError(t, driver.SyncServerSources(ctx, []sourcestream.ManagedServerSource{{SourceID: 501, Definition: def, Credential: credential}, {SourceID: 502, Definition: inputDef, Credential: credential}}))
	watchCtx, stop := context.WithCancel(ctx)
	defer stop()
	confirmed, samples := false, 0
	watchCtx = sourcestream.WithWatchObserver(watchCtx, func(ready bool) {
		if ready {
			confirmed = true
			stop()
		}
	})
	err = driver.Watch(watchCtx, 502, inputDef, credential, func(Input) error { samples++; return nil })
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, confirmed)
	require.Zero(t, samples, "readiness must not invent Source data")
	require.NoError(t, driver.SyncServerSources(ctx, nil))
	_, err = driver.Invoke(ctx, 501, def, credential, "opcua:command", map[string]any{"operation": "read"})
	require.ErrorIs(t, err, sourcestream.ErrCredential)
}

func TestOPCUADriverPreservesWatchQueueDiagnostic(t *testing.T) {
	server := httptest.NewServer(mountedOPCUA(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.Header().Set("X-Tier0-Watch-Ready", "1")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error":      "SourceStream.protocolFailed",
			"diagnostic": map[string]string{"code": sourcestream.OPCUAWatchQueueFull, "message": sourcestream.OPCUAWatchQueueFull},
		})
	})))
	defer server.Close()
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
	}}
	defer transport.CloseIdleConnections()
	driver := &OPCUADriver{http: &http.Client{Transport: transport}}
	err := driver.Watch(context.Background(), 1, sourcestream.SourceDefinition{}, sourcestream.Credential{}, func(Input) error { return nil })
	require.Error(t, err)
	detail := sourcestream.NativeErrorInfo(err)
	require.NotNil(t, detail)
	require.Equal(t, sourcestream.OPCUAWatchQueueFull, detail.Code)
}
