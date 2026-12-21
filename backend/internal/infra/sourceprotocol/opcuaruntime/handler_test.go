package opcuaruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"backend/internal/domain/sourcestream"
	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/ua"
	"github.com/stretchr/testify/require"
)

// clientDefinition is a minimal client definition the handler accepts.
func clientDefinition(nodeIDs ...string) sourcestream.SourceDefinition {
	return sourcestream.SourceDefinition{
		Protocol: sourcestream.OPCUA,
		Role:     sourcestream.ClientRole,
		Endpoint: "opc.tcp://127.0.0.1:4840",
		OPCUA: &sourcestream.OPCUAConnection{
			SecurityMode:       "None",
			SecurityPolicy:     "None",
			NodeIDs:            nodeIDs,
			SamplingIntervalMs: 500,
		},
	}
}

// serverDefinition is a Server-role definition; the managed adapter owns its
// validation, so the handler tests keep it minimal. The opcua section stays:
// a /watch request hashes its node ids before the role dispatch.
func serverDefinition() sourcestream.SourceDefinition {
	return sourcestream.SourceDefinition{
		Protocol: sourcestream.OPCUA,
		Role:     sourcestream.ServerRole,
		Endpoint: "opc.tcp://managed",
		OPCUA: &sourcestream.OPCUAConnection{
			SecurityMode:       "None",
			SecurityPolicy:     "None",
			NodeIDs:            []string{"command"},
			SamplingIntervalMs: 500,
		},
	}
}

// handlerSession answers scripted reads and browses for one connection.
type handlerSession struct {
	namespaces []string
	readQ      [][]*ua.DataValue
	readFail   error
	browseQ    []*ua.BrowseResult
	reads      [][]*ua.ReadValueID
}

func newHandlerSession(namespaces []string) *handlerSession {
	return &handlerSession{namespaces: namespaces}
}

func (s *handlerSession) Read(_ context.Context, nodes ...*ua.ReadValueID) ([]*ua.DataValue, error) {
	s.reads = append(s.reads, nodes)
	if s.readFail != nil {
		return nil, s.readFail
	}
	if len(nodes) == 1 && nodes[0].NodeID.Equal(ua.NewNumericNodeID(0, id.Server_ServerCapabilities_OperationLimits_MaxNodesPerRead)) {
		return []*ua.DataValue{handlerStatus(ua.StatusBadNodeIDUnknown)}, nil
	}
	if len(s.readQ) == 0 {
		panic("handlerSession: read answers exhausted")
	}
	answer := s.readQ[0]
	s.readQ = s.readQ[1:]
	return answer, nil
}

func (s *handlerSession) Browse(_ context.Context, _ *ua.BrowseDescription) (*ua.BrowseResult, error) {
	if len(s.browseQ) == 0 {
		panic("handlerSession: browse answers exhausted")
	}
	answer := s.browseQ[0]
	s.browseQ = s.browseQ[1:]
	return answer, nil
}

func (s *handlerSession) BrowseNext(context.Context, []byte, bool) (*ua.BrowseResult, error) {
	return &ua.BrowseResult{}, nil
}

func (s *handlerSession) Write(context.Context, *ua.WriteValue) (ua.StatusCode, error) {
	return ua.StatusOK, nil
}

func (s *handlerSession) Call(context.Context, *ua.CallMethodRequest) (*ua.CallMethodResult, error) {
	return &ua.CallMethodResult{}, nil
}

func (s *handlerSession) NamespaceArray(context.Context) ([]string, error) {
	return s.namespaces, nil
}

func (s *handlerSession) Subscribe(context.Context, *opcua.SubscriptionParameters, chan<- *opcua.PublishNotificationData) (subscription, error) {
	return nil, errors.New("handlerSession: subscribe not scripted")
}

// handlerLink adapts handlerSession to the connection the pool hands out.
type handlerLink struct {
	*handlerSession
	closeOnce sync.Once
	closed    chan struct{}
}

func newHandlerLink(s *handlerSession) *handlerLink {
	return &handlerLink{handlerSession: s, closed: make(chan struct{})}
}

func (l *handlerLink) RevisedTimeout() time.Duration { return sessionTimeout }

func (l *handlerLink) Close(context.Context) error {
	l.closeOnce.Do(func() { close(l.closed) })
	return nil
}

// handlerValue wraps a Go value as a Good DataValue.
func handlerValue(v any) *ua.DataValue {
	variant, err := ua.NewVariant(v)
	if err != nil {
		panic(err)
	}
	return &ua.DataValue{Value: variant, Status: ua.StatusOK}
}

// handlerStatus scripts an attribute that carries only a status.
func handlerStatus(status ua.StatusCode) *ua.DataValue {
	return &ua.DataValue{Status: status}
}

// handlerStamped scripts a process value read with a source timestamp.
func handlerStamped(v any, source time.Time) *ua.DataValue {
	variant, err := ua.NewVariant(v)
	if err != nil {
		panic(err)
	}
	return &ua.DataValue{
		EncodingMask:    ua.DataValueValue | ua.DataValueSourceTimestamp,
		Value:           variant,
		Status:          ua.StatusOK,
		SourceTimestamp: source,
	}
}

// handlerVariableReads scripts the six attribute values describe consumes for
// a readable Double variable with publish access, dimensions included.
func handlerVariableReads() []*ua.DataValue {
	return []*ua.DataValue{
		handlerValue(ua.NewLocalizedText("Tank Level")),
		handlerValue(int32(ua.NodeClassVariable)),
		handlerValue(byte(1)),
		handlerValue(ua.NewNumericNodeID(0, 11)),
		handlerValue(int32(-1)),
		handlerValue([]uint32{}),
	}
}

// scriptVariable pushes the reads and the empty unit browse of one full
// describe.
func scriptVariable(s *handlerSession) {
	s.readQ = append(s.readQ, handlerVariableReads())
	s.browseQ = append(s.browseQ, &ua.BrowseResult{StatusCode: ua.StatusOK})
}

// scriptInvokeLevel pushes the reads an invoke read describes with: no type
// resolver runs, so the array dimensions are not read.
func scriptInvokeLevel(s *handlerSession) {
	s.readQ = append(s.readQ, handlerVariableReads()[:5])
	s.browseQ = append(s.browseQ, &ua.BrowseResult{StatusCode: ua.StatusOK})
}

// handlerReference scripts one browse reference.
func handlerReference(id *ua.NodeID, class ua.NodeClass, name string) *ua.ReferenceDescription {
	return &ua.ReferenceDescription{
		NodeID:      &ua.ExpandedNodeID{NodeID: id},
		NodeClass:   class,
		BrowseName:  &ua.QualifiedName{NamespaceIndex: id.Namespace(), Name: name},
		DisplayName: ua.NewLocalizedText(name),
	}
}

// handlerInvokeBody builds an invoke request for a client definition
// covering the node ids the tests target.
func handlerInvokeBody(input map[string]any) Request {
	return Request{
		SourceID:    1,
		ResourceRef: "opcua:ns=1;s=Level",
		Input:       input,
		Definition:  clientDefinition("ns=1;s=Level", "ns=1;s=Reset"),
	}
}

// scriptedConnector hands out scripted sessions and records the requests it
// received. gate, when set, holds every connect until it closes.
type scriptedConnector struct {
	mu      sync.Mutex
	bodies  []Request
	connect func(body Request) (connection, error)
	gate    chan struct{}
}

func (f *scriptedConnector) Connect(ctx context.Context, body Request, _ Lease) (connection, error) {
	f.mu.Lock()
	f.bodies = append(f.bodies, body)
	connect := f.connect
	f.mu.Unlock()
	if f.gate != nil {
		select {
		case <-f.gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return connect(body)
}

func (f *scriptedConnector) requestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.bodies)
}

func (f *scriptedConnector) scriptConnect(connect func(body Request) (connection, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.connect = connect
}

// stubManaged scripts the managed server role and records every call.
type stubManaged struct {
	mu              sync.Mutex
	validates       []Request
	validateErr     error
	starts          int
	syncs           [][]sourcestream.ManagedServerSource
	syncResult      json.RawMessage
	syncErr         error
	resources       []Request
	resourcesResult []sourcestream.NativeResource
	resourcesErr    error
	watches         []Request
	watchErr        error
	invokes         []Request
	invokeResult    json.RawMessage
	invokeErr       error
}

func (m *stubManaged) Sync(_ context.Context, sources []sourcestream.ManagedServerSource) (json.RawMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.syncs = append(m.syncs, sources)
	return m.syncResult, m.syncErr
}

func (m *stubManaged) EnsureStarted(context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.starts++
	return nil
}

func (m *stubManaged) Resources(body Request) ([]sourcestream.NativeResource, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.resources = append(m.resources, body)
	return m.resourcesResult, m.resourcesErr
}

func (m *stubManaged) Watch(_ context.Context, body Request, w http.ResponseWriter) error {
	m.mu.Lock()
	m.watches = append(m.watches, body)
	m.mu.Unlock()
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	return m.watchErr
}

func (m *stubManaged) Invoke(body Request) (json.RawMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.invokes = append(m.invokes, body)
	return m.invokeResult, m.invokeErr
}

func (m *stubManaged) Validate(body Request) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.validates = append(m.validates, body)
	return m.validateErr
}

func (m *stubManaged) startCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.starts
}

func (m *stubManaged) syncCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.syncs)
}

// handlerEnvelope is what Backend parses out of one response.
type handlerEnvelope struct {
	Data       json.RawMessage                 `json:"data"`
	Error      string                          `json:"error"`
	Diagnostic *sourcestream.NativeErrorDetail `json:"diagnostic"`
}

// serveHandler posts one payload straight into ServeHTTP and decodes the
// response envelope. A string payload is sent as raw JSON.
func serveHandler(t *testing.T, adapter *Adapter, method, target string, payload any) (*httptest.ResponseRecorder, handlerEnvelope) {
	t.Helper()
	var reader io.Reader
	switch value := payload.(type) {
	case string:
		reader = strings.NewReader(value)
	case []byte:
		reader = bytes.NewReader(value)
	case nil:
	default:
		raw, err := json.Marshal(payload)
		require.NoError(t, err)
		reader = bytes.NewReader(raw)
	}
	recorder := httptest.NewRecorder()
	adapter.ServeHTTP(recorder, httptest.NewRequest(method, target, reader))
	var envelope handlerEnvelope
	_ = json.Unmarshal(recorder.Body.Bytes(), &envelope)
	return recorder, envelope
}

func TestClientCertificateExportReturnsOnlyExistingPublicCertificate(t *testing.T) {
	adapter, err := New(Config{PKIRoot: t.TempDir()}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = adapter.Close() })
	request := Request{SourceID: 123, Definition: clientDefinition()}
	_, result := serveHandler(t, adapter, http.MethodPost, "/certificates/client", request)
	require.Empty(t, result.Error)
	require.JSONEq(t, `""`, string(result.Data))

	identity, err := (store{root: adapter.pkiRoot}).clientIdentity(context.Background(), request.SourceID, nil, nil)
	require.NoError(t, err)
	_, result = serveHandler(t, adapter, http.MethodPost, "/certificates/client", request)
	require.Empty(t, result.Error)
	var certificate string
	require.NoError(t, json.Unmarshal(result.Data, &certificate))
	require.Equal(t, string(encodeCertificatePEM(identity.Certificate)), certificate)
}

// newHandlerAdapter builds an adapter whose client sessions come from the
// scripted connector, standing in for gopcuaConnector.Connect.
func newHandlerAdapter(t *testing.T, managed serverRole, connect func(body Request) (connection, error), gate chan struct{}) (*Adapter, *scriptedConnector) {
	t.Helper()
	adapter, err := New(Config{PKIRoot: t.TempDir(), ClientIdle: time.Hour}, managed)
	require.NoError(t, err)
	connector := &scriptedConnector{connect: connect, gate: gate}
	adapter.sessions = newSessionPool(connector, time.Hour, 128)
	t.Cleanup(func() { _ = adapter.Close() })
	return adapter, connector
}

// handlerProbeBody is a request for one Source.
func handlerProbeBody(sourceID int64, definition sourcestream.SourceDefinition) Request {
	return Request{SourceID: sourceID, Definition: definition}
}

// decodedEnvelopeData decodes the data field of a success envelope.
func decodedEnvelopeData(t *testing.T, envelope handlerEnvelope) any {
	t.Helper()
	require.NotEmpty(t, envelope.Data, "success responses carry data")
	var decoded any
	require.NoError(t, json.Unmarshal(envelope.Data, &decoded))
	return decoded
}

func watchLeaseCount(a *Adapter) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.watching)
}

func TestHandlerRouting(t *testing.T) {
	adapter, _ := newHandlerAdapter(t, &stubManaged{}, nil, nil)

	recorder, _ := serveHandler(t, adapter, http.MethodGet, "/readyz", nil)
	require.Equal(t, http.StatusOK, recorder.Code)

	for _, target := range []string{"/nowhere", "/readyz", "/probe?x=1", "/discover/x"} {
		recorder, _ = serveHandler(t, adapter, http.MethodPost, target, `{}`)
		require.Equal(t, http.StatusNotFound, recorder.Code, target)
	}
	recorder, _ = serveHandler(t, adapter, http.MethodGet, "/probe", nil)
	require.Equal(t, http.StatusNotFound, recorder.Code)
}

func TestHandlerBodyLimits(t *testing.T) {
	adapter, _ := newHandlerAdapter(t, &stubManaged{}, nil, nil)

	cases := map[string]string{
		"oversize":   `{"endpoint":"` + strings.Repeat("a", 1024*1024) + `"}`,
		"not json":   `nope`,
		"not object": `[1,2]`,
		"null":       `null`,
		"empty":      ``,
		"bad types":  `{"sourceId":"7","definition":5}`,
		"trailing":   `{} trailing`,
	}
	for name, payload := range cases {
		recorder, envelope := serveHandler(t, adapter, http.MethodPost, "/endpoints", payload)
		require.Equal(t, http.StatusOK, recorder.Code, name)
		require.Equal(t, codeProtocolFailed, envelope.Error, name)
		require.NotNil(t, envelope.Diagnostic, name)
	}
}

func TestHandlerConcurrencyLimit(t *testing.T) {
	gate := make(chan struct{})
	adapter, connector := newHandlerAdapter(t, &stubManaged{}, func(Request) (connection, error) {
		s := newHandlerSession(nil)
		s.readQ = append(s.readQ, []*ua.DataValue{handlerValue(21.5)})
		return newHandlerLink(s), nil
	}, gate)
	server := httptest.NewServer(adapter)
	t.Cleanup(server.Close)
	client := server.Client()

	payload, err := json.Marshal(handlerProbeBody(0, clientDefinition()))
	require.NoError(t, err)
	codes := make(chan int, maxHandlerConcurrency)
	for i := 0; i < maxHandlerConcurrency; i++ {
		go func() {
			resp, postErr := client.Post(server.URL+"/probe", "application/json", bytes.NewReader(payload))
			if postErr != nil {
				codes <- 0
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			codes <- resp.StatusCode
		}()
	}
	// Connect runs only after a request took its concurrency slot, so 128
	// connects mean every slot is taken.
	require.Eventually(t, func() bool { return connector.requestCount() == maxHandlerConcurrency },
		10*time.Second, 20*time.Millisecond)

	resp, err := client.Post(server.URL+"/probe", "application/json", bytes.NewReader(payload))
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)

	close(gate)
	for i := 0; i < maxHandlerConcurrency; i++ {
		select {
		case code := <-codes:
			require.Equal(t, http.StatusOK, code)
		case <-time.After(5 * time.Second):
			t.Fatal("gated requests did not finish")
		}
	}
}

func TestHandlerEndpoints(t *testing.T) {
	var calls []string
	restore := streamEndpointSecurity
	streamEndpointSecurity = func(_ context.Context, endpoint string) (json.RawMessage, error) {
		calls = append(calls, endpoint)
		if endpoint == "" {
			return nil, fail(codeProtocolFailed)
		}
		return mustJSON(map[string]any{"endpoint": endpoint, "securityMode": "SignAndEncrypt", "securityPolicy": "Basic256Sha256"}), nil
	}
	t.Cleanup(func() { streamEndpointSecurity = restore })

	adapter, _ := newHandlerAdapter(t, &stubManaged{}, nil, nil)

	recorder, envelope := serveHandler(t, adapter, http.MethodPost, "/endpoints",
		`{"endpoint":"`+strings.Repeat("a", maxEndpointLength+1)+`"}`)
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Equal(t, codeProtocolFailed, envelope.Error)
	require.Empty(t, calls, "an overlength endpoint is rejected before discovery")

	recorder, envelope = serveHandler(t, adapter, http.MethodPost, "/endpoints", `{}`)
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Equal(t, codeProtocolFailed, envelope.Error)
	require.Equal(t, []string{""}, calls)

	recorder, envelope = serveHandler(t, adapter, http.MethodPost, "/endpoints",
		`{"endpoint":"opc.tcp://10.0.0.5:4840"}`)
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Empty(t, envelope.Error)
	require.Equal(t, []string{"", "opc.tcp://10.0.0.5:4840"}, calls)
	decoded := decodedEnvelopeData(t, envelope).(map[string]any)
	require.Equal(t, "SignAndEncrypt", decoded["securityMode"])
}

func TestHandlerRelease(t *testing.T) {
	var link *handlerLink
	adapter, _ := newHandlerAdapter(t, &stubManaged{}, func(Request) (connection, error) {
		s := newHandlerSession(nil)
		s.readQ = append(s.readQ, []*ua.DataValue{handlerValue(21.5)})
		link = newHandlerLink(s)
		return link, nil
	}, nil)

	recorder, envelope := serveHandler(t, adapter, http.MethodPost, "/release", `{}`)
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Equal(t, codeProtocolFailed, envelope.Error)
	recorder, envelope = serveHandler(t, adapter, http.MethodPost, "/release", `{"sourceId":-3}`)
	require.Equal(t, codeProtocolFailed, envelope.Error)
	recorder, envelope = serveHandler(t, adapter, http.MethodPost, "/release", `{"sourceId":1.5}`)
	require.Equal(t, codeProtocolFailed, envelope.Error)
	require.Nil(t, link, "no session may connect for a rejected release")

	recorder, envelope = serveHandler(t, adapter, http.MethodPost, "/probe", handlerProbeBody(7, clientDefinition()))
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Empty(t, envelope.Error)
	require.NotNil(t, link)

	recorder, envelope = serveHandler(t, adapter, http.MethodPost, "/release", `{"sourceId":7}`)
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Empty(t, envelope.Error)
	require.Equal(t, `{"released":true}`, string(envelope.Data))
	select {
	case <-link.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("release did not close the Source session")
	}
}

func TestHandlerManagedSync(t *testing.T) {
	managed := &stubManaged{syncResult: mustJSON(map[string]any{"installed": 1})}
	adapter, _ := newHandlerAdapter(t, managed, nil, nil)

	payload := `{"sources":[{"sourceId":5,"definition":{"protocol":"opcua","role":"server",` +
		`"endpoint":"opc.tcp://managed","credentialRef":"credential-private","runtimeLocation":"local"},` +
		`"credential":{"kind":"basic","username":"device","secret":"s"}}]}`
	recorder, envelope := serveHandler(t, adapter, http.MethodPost, "/managed/sync", payload)
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Empty(t, envelope.Error)
	require.JSONEq(t, `{"installed":1}`, string(envelope.Data))
	require.Equal(t, 1, managed.syncCount())
	require.Equal(t, int64(5), managed.syncs[0][0].SourceID)

	recorder, envelope = serveHandler(t, adapter, http.MethodPost, "/managed/sync", `{}`)
	require.Equal(t, codeProtocolFailed, envelope.Error)
	recorder, envelope = serveHandler(t, adapter, http.MethodPost, "/managed/sync", `{"sources":null}`)
	require.Equal(t, codeProtocolFailed, envelope.Error)
	recorder, envelope = serveHandler(t, adapter, http.MethodPost, "/managed/sync", `{"sources":5}`)
	require.Equal(t, codeProtocolFailed, envelope.Error)
}

func TestHandlerSourceIDFloor(t *testing.T) {
	adapter, connector := newHandlerAdapter(t, &stubManaged{}, func(Request) (connection, error) {
		s := newHandlerSession(nil)
		s.readQ = append(s.readQ, []*ua.DataValue{handlerValue(21.5)})
		return newHandlerLink(s), nil
	}, nil)

	recorder, envelope := serveHandler(t, adapter, http.MethodPost, "/probe", handlerProbeBody(0, clientDefinition()))
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Empty(t, envelope.Error)
	require.Equal(t, 1, connector.requestCount())

	for _, target := range []string{"/discover", "/invoke", "/watch"} {
		body := handlerProbeBody(0, clientDefinition())
		if target == "/invoke" {
			body.ResourceRef, body.Input = "opcua:ns=1;s=Level", map[string]any{"operation": "read"}
		}
		recorder, envelope := serveHandler(t, adapter, http.MethodPost, target, body)
		require.Equal(t, http.StatusOK, recorder.Code, target)
		require.Equal(t, codeProtocolFailed, envelope.Error, target)
	}
	require.Equal(t, 1, connector.requestCount(), "rejected paths must not connect")
}

func TestHandlerClientProbe(t *testing.T) {
	adapter, _ := newHandlerAdapter(t, &stubManaged{}, func(Request) (connection, error) {
		s := newHandlerSession(nil)
		s.readQ = append(s.readQ, []*ua.DataValue{handlerValue(21.5)})
		return newHandlerLink(s), nil
	}, nil)

	recorder, envelope := serveHandler(t, adapter, http.MethodPost, "/probe", handlerProbeBody(1, clientDefinition()))
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Empty(t, envelope.Error)
	require.Equal(t, "application/json", recorder.Header().Get("Content-Type"))
	require.Equal(t, "no-store", recorder.Header().Get("Cache-Control"))
	decoded := decodedEnvelopeData(t, envelope).(map[string]any)
	require.Equal(t, "healthy", decoded["health"])

	adapter, _ = newHandlerAdapter(t, &stubManaged{}, func(Request) (connection, error) {
		s := newHandlerSession(nil)
		s.readQ = append(s.readQ, []*ua.DataValue{handlerStatus(ua.StatusBadInternalError)})
		return newHandlerLink(s), nil
	}, nil)
	recorder, envelope = serveHandler(t, adapter, http.MethodPost, "/probe", handlerProbeBody(1, clientDefinition()))
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Equal(t, codeProtocolFailed, envelope.Error)
	require.NotNil(t, envelope.Diagnostic)
	require.Equal(t, "BadInternalError", envelope.Diagnostic.Code)
	require.NotEmpty(t, envelope.Diagnostic.Message)
}

func TestFreshPointProbeChecksScopeValueAndReceipt(t *testing.T) {
	body := handlerProbeBody(81, clientDefinition("ns=1;s=Level", "ns=0;i=42"))
	var opened []*handlerLink
	answer := handlerValue(21.5)
	adapter, connector := newHandlerAdapter(t, nil, func(input Request) (connection, error) {
		s := newHandlerSession(nil)
		s.readQ = append(s.readQ, []*ua.DataValue{answer}, []*ua.DataValue{answer})
		link := newHandlerLink(s)
		opened = append(opened, link)
		return link, nil
	}, nil)
	probe := func() handlerEnvelope {
		_, env := serveHandler(t, adapter, http.MethodPost, "/probe", body)
		return env
	}
	require.Empty(t, probe().Error)
	require.Equal(t, uint32(probeNodeID), opened[0].reads[0][0].NodeID.IntID())
	body.FreshSession = true
	for _, ref := range []string{"opcua:i=42", "opcua:ns=1;s=OutsideScope"} {
		body.ResourceRef = ref
		require.Equal(t, codePointReadFailed, probe().Error)
	}
	require.Equal(t, 1, connector.requestCount())
	body.ResourceRef = "opcua:ns=1;s=Level"
	answer = handlerValue(false)
	answer.Status = ua.StatusGoodClamped
	env := probe()
	require.Empty(t, env.Error)
	require.JSONEq(t, `{"health":"healthy","checkedResourceRef":"opcua:ns=1;s=Level"}`, string(env.Data))
	require.Equal(t, "ns=1;s=Level", nodeIDString(opened[1].reads[0][0].NodeID))
	require.Equal(t, ua.AttributeIDValue, opened[1].reads[0][0].AttributeID)
	require.Equal(t, body.SourceID, connector.bodies[1].SourceID)
	answer = handlerStatus(ua.StatusBadSensorFailure)
	env = probe()
	require.Equal(t, codePointReadFailed, env.Error)
	require.Equal(t, "BadSensorFailure", env.Diagnostic.Code)
	answer = handlerStatus(ua.StatusOK)
	require.Equal(t, codePointReadFailed, probe().Error)
	for _, session := range opened[1:] {
		select {
		case <-session.closed:
		default:
			t.Fatal("temporary probe session remained open")
		}
	}
	body.FreshSession = false
	body.ResourceRef = ""
	require.Empty(t, probe().Error)
	require.Equal(t, 4, connector.requestCount(), "ordinary probe must still use the live session")
}

func TestFreshPointProbeReadsRealFixture(t *testing.T) {
	endpoint, _, variable := startGOPCUAFixture(t, false)
	adapter, err := New(Config{PKIRoot: t.TempDir()}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = adapter.Close() })
	def := clientDefinition(nodeIDString(variable), "ns=1;s=Missing")
	def.Endpoint = endpoint
	body := handlerProbeBody(81, def)
	body.FreshSession = true
	body.ResourceRef = "opcua:" + nodeIDString(variable)
	_, env := serveHandler(t, adapter, http.MethodPost, "/probe", body)
	require.Empty(t, env.Error, "%+v", env.Diagnostic)
	require.Equal(t, body.ResourceRef, decodedEnvelopeData(t, env).(map[string]any)["checkedResourceRef"])
	body.ResourceRef = "opcua:ns=1;s=Missing"
	_, env = serveHandler(t, adapter, http.MethodPost, "/probe", body)
	require.Equal(t, codePointReadFailed, env.Error)
	require.Equal(t, "BadNodeIdUnknown", env.Diagnostic.Code)
}

// connectScripted installs a connect that builds one scripted session.
func connectScripted(t *testing.T, connector *scriptedConnector, script func(s *handlerSession)) {
	t.Helper()
	connector.scriptConnect(func(Request) (connection, error) {
		s := newHandlerSession([]string{"urn:test:demo"})
		script(s)
		return newHandlerLink(s), nil
	})
}

func TestHandlerDiscoverResourceRefs(t *testing.T) {
	adapter, connector := newHandlerAdapter(t, &stubManaged{}, nil, nil)

	t.Run("resource prefix does not count towards the wire NodeId budget", func(t *testing.T) {
		node := "ns=1;s=" + strings.Repeat("测", 338) + "ab"
		require.Len(t, node, sourcestream.MaxOPCUANodeIDBytes)
		connectScripted(t, connector, scriptVariable)
		body := handlerProbeBody(55, clientDefinition(node))
		body.ResourceRefs = []string{"opcua:" + node}
		_, envelope := serveHandler(t, adapter, http.MethodPost, "/discover", body)
		require.Empty(t, envelope.Error)
		items := decodedEnvelopeData(t, envelope).([]any)
		require.Len(t, items, 1)
		require.Equal(t, body.ResourceRefs[0], items[0].(map[string]any)["id"])
	})

	t.Run("refs within declared scope", func(t *testing.T) {
		connectScripted(t, connector, scriptVariable)
		body := handlerProbeBody(11, clientDefinition("ns=1;s=Level"))
		body.ResourceRefs = []string{"opcua:ns=1;s=Level"}
		recorder, envelope := serveHandler(t, adapter, http.MethodPost, "/discover", body)
		require.Equal(t, http.StatusOK, recorder.Code)
		require.Empty(t, envelope.Error)
		items := decodedEnvelopeData(t, envelope).([]any)
		require.Len(t, items, 1)
		require.Equal(t, "opcua:ns=1;s=Level", items[0].(map[string]any)["id"])
	})

	t.Run("ref outside declared scope", func(t *testing.T) {
		s := newHandlerSession([]string{"urn:test:demo"})
		link := newHandlerLink(s)
		connector.scriptConnect(func(Request) (connection, error) { return link, nil })
		body := handlerProbeBody(12, clientDefinition("ns=1;s=Level"))
		body.ResourceRefs = []string{"opcua:ns=1;s=Other"}
		_, envelope := serveHandler(t, adapter, http.MethodPost, "/discover", body)
		require.Equal(t, codeResourceScope, envelope.Error)
		require.Empty(t, link.reads, "scope is checked before any device read")
	})

	t.Run("skippable describe statuses", func(t *testing.T) {
		connectScripted(t, connector, func(s *handlerSession) {
			missing := handlerStatus(ua.StatusBadNodeIDUnknown)
			s.readQ = append(s.readQ, []*ua.DataValue{missing, missing, missing, missing, missing, missing})
			scriptVariable(s)
		})
		body := handlerProbeBody(13, clientDefinition("ns=1;s=Gone", "ns=1;s=Level"))
		body.ResourceRefs = []string{"opcua:ns=1;s=Gone", "opcua:ns=1;s=Level"}
		_, envelope := serveHandler(t, adapter, http.MethodPost, "/discover", body)
		require.Empty(t, envelope.Error)
		items := decodedEnvelopeData(t, envelope).([]any)
		require.Len(t, items, 1)
		require.Equal(t, "opcua:ns=1;s=Level", items[0].(map[string]any)["id"])
	})

	t.Run("other describe statuses fail", func(t *testing.T) {
		connectScripted(t, connector, func(s *handlerSession) {
			broken := handlerStatus(ua.StatusBadInternalError)
			s.readQ = append(s.readQ, []*ua.DataValue{broken, broken, broken, broken, broken, broken})
		})
		body := handlerProbeBody(14, clientDefinition("ns=1;s=Broken"))
		body.ResourceRefs = []string{"opcua:ns=1;s=Broken"}
		_, envelope := serveHandler(t, adapter, http.MethodPost, "/discover", body)
		require.Equal(t, codeProtocolFailed, envelope.Error)
		require.Equal(t, "BadInternalError", envelope.Diagnostic.Code)
	})
}

func TestHandlerDiscoverWithoutRefs(t *testing.T) {
	adapter, connector := newHandlerAdapter(t, &stubManaged{}, nil, nil)

	t.Run("declared node ids", func(t *testing.T) {
		connectScripted(t, connector, scriptVariable)
		recorder, envelope := serveHandler(t, adapter, http.MethodPost, "/discover",
			handlerProbeBody(21, clientDefinition("ns=1;s=Level")))
		require.Equal(t, http.StatusOK, recorder.Code)
		require.Empty(t, envelope.Error)
		items := decodedEnvelopeData(t, envelope).([]any)
		require.Len(t, items, 1)
		require.Equal(t, "Tank Level", items[0].(map[string]any)["name"])
	})

	t.Run("browses the parent", func(t *testing.T) {
		connectScripted(t, connector, func(s *handlerSession) {
			s.browseQ = append(s.browseQ, &ua.BrowseResult{StatusCode: ua.StatusOK, References: []*ua.ReferenceDescription{
				handlerReference(ua.NewStringNodeID(1, "Level"), ua.NodeClassVariable, "Level"),
			}})
			scriptVariable(s)
		})
		body := handlerProbeBody(22, clientDefinition())
		body.Parent = "opcua:ns=1;s=Plant"
		recorder, envelope := serveHandler(t, adapter, http.MethodPost, "/discover", body)
		require.Equal(t, http.StatusOK, recorder.Code)
		require.Empty(t, envelope.Error)
		items := decodedEnvelopeData(t, envelope).([]any)
		require.Len(t, items, 1)
		require.Equal(t, "opcua:ns=1;s=Level", items[0].(map[string]any)["id"])
	})
}

func TestHandlerDiscoverRefValidation(t *testing.T) {
	adapter, connector := newHandlerAdapter(t, &stubManaged{}, nil, nil)

	cases := map[string]func(*Request){
		"server role":  func(b *Request) { b.Definition = serverDefinition() },
		"with parent":  func(b *Request) { b.Parent = "opcua:ns=1;s=Plant" },
		"too many":     func(b *Request) { b.ResourceRefs = make([]string, maxResourceRefs+1) },
		"short prefix": func(b *Request) { b.ResourceRefs = []string{"opcua:"} },
		"wrong scheme": func(b *Request) { b.ResourceRefs = []string{"modbus:1"} },
		"over bytes":   func(b *Request) { b.ResourceRefs = []string{"opcua:ns=1;s=" + strings.Repeat("测", 339)} },
	}
	for name, mutate := range cases {
		body := handlerProbeBody(1, clientDefinition("ns=1;s=Level"))
		body.ResourceRefs = []string{"opcua:ns=1;s=Level"}
		mutate(&body)
		recorder, envelope := serveHandler(t, adapter, http.MethodPost, "/discover", body)
		require.Equal(t, http.StatusOK, recorder.Code, name)
		require.Equal(t, codeProtocolFailed, envelope.Error, name)
	}
	require.Zero(t, connector.requestCount(), "rejected imports must not connect")
}

func TestHandlerInvoke(t *testing.T) {
	source := time.Date(2026, 10, 1, 1, 2, 3, 0, time.UTC)
	invokeConnect := func(script func(s *handlerSession)) func(Request) (connection, error) {
		return func(Request) (connection, error) {
			s := newHandlerSession([]string{"http://opcfoundation.org/UA/", "urn:test:demo"})
			script(s)
			return newHandlerLink(s), nil
		}
	}

	adapter, _ := newHandlerAdapter(t, &stubManaged{}, invokeConnect(func(s *handlerSession) {
		s.readQ = append(s.readQ, []*ua.DataValue{handlerStamped(21.5, source)})
		scriptInvokeLevel(s)
	}), nil)
	recorder, envelope := serveHandler(t, adapter, http.MethodPost, "/invoke",
		handlerInvokeBody(map[string]any{"operation": "read"}))
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Empty(t, envelope.Error)
	decoded := decodedEnvelopeData(t, envelope).(map[string]any)
	require.Equal(t, 21.5, decoded["value"])

	adapter, _ = newHandlerAdapter(t, &stubManaged{}, invokeConnect(func(s *handlerSession) {
		s.readFail = errors.New("boom")
	}), nil)
	recorder, envelope = serveHandler(t, adapter, http.MethodPost, "/invoke",
		handlerInvokeBody(map[string]any{"operation": "read"}))
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Equal(t, codeUnknownResult, envelope.Error, "a plain session failure has an unknown outcome")

	adapter, _ = newHandlerAdapter(t, &stubManaged{}, invokeConnect(func(*handlerSession) {}), nil)
	recorder, envelope = serveHandler(t, adapter, http.MethodPost, "/invoke",
		handlerInvokeBody(map[string]any{"operation": "nope"}))
	require.Equal(t, codeProtocolFailed, envelope.Error, "a rejected operation is a protocol failure")
}

func TestHandlerWatchDedup(t *testing.T) {
	var (
		mu     sync.Mutex
		starts int
	)
	started := make(chan struct{}, 8)
	hold := make(chan struct{})
	restore := streamWatch
	streamWatch = func(ctx context.Context, _ session, _ *sourcestream.SourceDefinition, _ Request, w http.ResponseWriter) error {
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.WriteHeader(http.StatusOK)
		mu.Lock()
		starts++
		mu.Unlock()
		started <- struct{}{}
		select {
		case <-ctx.Done():
		case <-hold:
		}
		return nil
	}
	t.Cleanup(func() { streamWatch = restore })

	adapter, connector := newHandlerAdapter(t, &stubManaged{}, func(Request) (connection, error) {
		return newHandlerLink(newHandlerSession(nil)), nil
	}, nil)
	server := httptest.NewServer(adapter)
	t.Cleanup(server.Close)

	watchBody := handlerProbeBody(9, clientDefinition("ns=1;s=Level"))
	watchBody.ConfigRevision = 4
	watchBody.Credential = sourcestream.Credential{Kind: "basic", Username: "device", Secret: "one"}
	payload, err := json.Marshal(watchBody)
	require.NoError(t, err)

	firstCtx, cancelFirst := context.WithCancel(context.Background())
	defer cancelFirst()
	firstDone := make(chan error, 1)
	go func() {
		req, reqErr := http.NewRequestWithContext(firstCtx, http.MethodPost, server.URL+"/watch", bytes.NewReader(payload))
		if reqErr != nil {
			firstDone <- reqErr
			return
		}
		resp, doErr := server.Client().Do(req)
		if doErr != nil {
			firstDone <- doErr
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		firstDone <- nil
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("first subscription did not start")
	}
	require.Equal(t, 1, connector.requestCount())

	// A second concurrent attempt of the same key dedupes; credentials do not
	// take part in the key.
	duplicate := watchBody
	duplicate.Credential.Secret = "two"
	recorder, envelope := serveHandler(t, adapter, http.MethodPost, "/watch", duplicate)
	require.Equal(t, codeAlreadyWatching, envelope.Error)
	mu.Lock()
	observed := starts
	mu.Unlock()
	require.Equal(t, 1, observed, "a duplicate key must not start a second subscription")

	// Canceling the first attempt releases the key, so a replacement subscribes.
	cancelFirst()
	require.Eventually(t, func() bool { return watchLeaseCount(adapter) == 0 }, 5*time.Second, 10*time.Millisecond)
	select {
	case <-firstDone:
	case <-time.After(5 * time.Second):
		t.Fatal("first watch did not end")
	}

	close(hold)
	recorder, envelope = serveHandler(t, adapter, http.MethodPost, "/watch", string(payload))
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Empty(t, envelope.Error, "a released key subscribes again: %s", recorder.Body.String())
	require.Equal(t, "application/x-ndjson", recorder.Header().Get("Content-Type"))
	select {
	case <-started:
	default:
		t.Fatal("the replacement subscription did not run")
	}
}

func TestHandlerServerRole(t *testing.T) {
	t.Run("validate failure is forwarded", func(t *testing.T) {
		managed := &stubManaged{validateErr: fail(codeCredentialInvalid)}
		adapter, _ := newHandlerAdapter(t, managed, nil, nil)
		_, envelope := serveHandler(t, adapter, http.MethodPost, "/probe",
			handlerProbeBody(3, serverDefinition()))
		require.Equal(t, codeCredentialInvalid, envelope.Error)
		require.Zero(t, managed.startCount(), "a failed validation must not start the listener")
	})

	t.Run("probe starts the listener", func(t *testing.T) {
		managed := &stubManaged{}
		adapter, _ := newHandlerAdapter(t, managed, nil, nil)
		recorder, envelope := serveHandler(t, adapter, http.MethodPost, "/probe",
			handlerProbeBody(3, serverDefinition()))
		require.Equal(t, http.StatusOK, recorder.Code)
		require.Empty(t, envelope.Error)
		require.Equal(t, 1, managed.startCount())
		decoded := decodedEnvelopeData(t, envelope).(map[string]any)
		require.Equal(t, "healthy", decoded["health"])
		require.Equal(t, true, decoded["listenerReady"])
		require.Nil(t, decoded["deviceOnline"])
	})

	t.Run("discover with parent is out of scope", func(t *testing.T) {
		managed := &stubManaged{}
		adapter, _ := newHandlerAdapter(t, managed, nil, nil)
		body := handlerProbeBody(3, serverDefinition())
		body.Parent = "opcua:ns=1;s=Other"
		_, envelope := serveHandler(t, adapter, http.MethodPost, "/discover", body)
		require.Equal(t, codeResourceScope, envelope.Error)
		require.Equal(t, 1, managed.startCount())
	})

	t.Run("discover returns declared resources", func(t *testing.T) {
		managed := &stubManaged{resourcesResult: []sourcestream.NativeResource{{
			ID: "opcua:command", Name: "Command", Models: []sourcestream.AccessModel{sourcestream.RequestReply},
			Metadata: map[string]any{"registered": false},
		}}}
		adapter, _ := newHandlerAdapter(t, managed, nil, nil)
		_, envelope := serveHandler(t, adapter, http.MethodPost, "/discover",
			handlerProbeBody(3, serverDefinition()))
		require.Empty(t, envelope.Error)
		items := decodedEnvelopeData(t, envelope).([]any)
		require.Len(t, items, 1)
		require.Equal(t, "opcua:command", items[0].(map[string]any)["id"])
	})

	t.Run("invoke has an unknown outcome on failure", func(t *testing.T) {
		managed := &stubManaged{invokeErr: errors.New("boom")}
		adapter, _ := newHandlerAdapter(t, managed, nil, nil)
		body := handlerProbeBody(3, serverDefinition())
		body.ResourceRef, body.Input = "opcua:command", map[string]any{"operation": "write", "value": "reset"}
		_, envelope := serveHandler(t, adapter, http.MethodPost, "/invoke", body)
		require.Equal(t, codeUnknownResult, envelope.Error)
	})

	t.Run("watch streams through the managed adapter", func(t *testing.T) {
		managed := &stubManaged{}
		adapter, _ := newHandlerAdapter(t, managed, nil, nil)
		recorder, envelope := serveHandler(t, adapter, http.MethodPost, "/watch",
			handlerProbeBody(3, serverDefinition()))
		require.Equal(t, http.StatusOK, recorder.Code)
		require.Empty(t, envelope.Error, "the subscription owns the response")
		require.Equal(t, "application/x-ndjson", recorder.Header().Get("Content-Type"))
		require.Len(t, managed.watches, 1)
		require.Equal(t, "application/x-ndjson", recorder.Header().Get("Content-Type"))
		require.Len(t, managed.watches, 1)
	})
}

func TestHandlerClose(t *testing.T) {
	var link *handlerLink
	managed := &stubManaged{}
	adapter, _ := newHandlerAdapter(t, managed, func(Request) (connection, error) {
		s := newHandlerSession(nil)
		s.readQ = append(s.readQ, []*ua.DataValue{handlerValue(21.5)})
		link = newHandlerLink(s)
		return link, nil
	}, nil)

	recorder, envelope := serveHandler(t, adapter, http.MethodPost, "/probe", handlerProbeBody(7, clientDefinition()))
	require.Empty(t, envelope.Error)
	require.NotNil(t, link)

	adapter.Close()
	select {
	case <-link.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not close the pooled session")
	}

	recorder, envelope = serveHandler(t, adapter, http.MethodPost, "/probe", handlerProbeBody(7, clientDefinition()))
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Equal(t, codeUnavailable, envelope.Error)

	recorder, _ = serveHandler(t, adapter, http.MethodGet, "/readyz", nil)
	require.Equal(t, http.StatusServiceUnavailable, recorder.Code)

	recorder, envelope = serveHandler(t, adapter, http.MethodPost, "/managed/sync", `{"sources":[]}`)
	require.Equal(t, codeUnavailable, envelope.Error)
	require.Zero(t, managed.syncCount())
}

// TestHandlerWatchKeyScopes pins the parts of the dedup key the contract
// names: definition display fields, node id order, discovery flags and the
// revision prefix.
func TestHandlerWatchKeyScopes(t *testing.T) {
	base := handlerProbeBody(9, clientDefinition("ns=1;s=Alpha", "ns=1;s=Beta"))
	base.ConfigRevision = 3

	keyOf := func(t *testing.T, body Request) string {
		t.Helper()
		key, err := watchKeyOf(body)
		require.NoError(t, err)
		return key
	}

	key := keyOf(t, base)
	require.Equal(t, key, keyOf(t, base), "the same request hashes identically")

	reordered := base
	reordered.Definition.OPCUA.NodeIDs = []string{"ns=1;s=Beta", "ns=1;s=Alpha"}
	require.Equal(t, key, keyOf(t, reordered), "node id order does not change the key")

	renamed := base
	renamed.Definition.Name = "other"
	renamed.Definition.Description = "other"
	require.Equal(t, key, keyOf(t, renamed), "display fields do not change the key")

	recycled := base
	recycled.ConfigRevision = 4
	require.NotEqual(t, key, keyOf(t, recycled), "the revision is part of the prefix")
	require.True(t, strings.HasPrefix(keyOf(t, recycled), "9:4:"), "the key carries source and revision")

	retyped := base
	retyped.PointSchema = true
	require.NotEqual(t, key, keyOf(t, retyped), "pointSchema takes part in the key")

	discovering := base
	discovering.Discovery = &sourcestream.OPCUADiscoveryRule{Root: "ns=1;s=Plant", ValueType: "number", IntervalMs: 1000}
	require.NotEqual(t, key, keyOf(t, discovering), "a discovery rule takes part in the key")

	polling := discovering
	polling.Method = "poll"
	subscribing := discovering
	subscribing.Method = "subscribe"
	require.NotEqual(t, keyOf(t, polling), keyOf(t, subscribing), "polling and subscriptions can coexist on one rule")

	withIdentity := base
	withIdentity.PointIdentity = true
	require.NotEqual(t, key, keyOf(t, withIdentity), "pointIdentity takes part in the key")

	missingConfig := base
	missingConfig.Definition.OPCUA = nil
	_, err := watchKeyOf(missingConfig)
	require.Error(t, err)
}

func TestLargeClientPointEnvelope(t *testing.T) {
	data := strings.Repeat("a", maxRequestBody)
	for _, tc := range []struct {
		path, payload string
		allowed       bool
	}{
		{"/watch", `{"definition":{"opcua":{"nodeIds":["` + data + `"]}}}`, true},
		{"/discover", `{"definition":{"opcua":{"nodeIds":["` + data + `"]}}}`, true},
		{"/probe", `{"definition":{"opcua":{"nodeIds":["` + data + `"]}}}`, true},
		{"/invoke", `{"definition":{},"input":"` + data + `"}`, false},
		{"/managed/sync", `{"sources":["` + data + `"]}`, false},
	} {
		req := httptest.NewRequest("POST", tc.path, strings.NewReader(tc.payload))
		_, err := readHandlerBody(req)
		if tc.allowed {
			require.NoError(t, err)
		} else {
			require.Error(t, err)
		}
	}
}
