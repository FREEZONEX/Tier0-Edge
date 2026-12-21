package opcuaruntime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"sync/atomic"

	"backend/internal/domain/sourcestream"
	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/server"
	"github.com/gopcua/opcua/ua"
)

// fakeWatchSession scripts a session for watch and discovery tests. Reads are
// answered from an attribute table keyed by node id text.
type fakeWatchSession struct {
	mu           sync.Mutex
	namespaces   []string
	namespaceErr error
	attributes   map[string]map[ua.AttributeID]*ua.DataValue
	properties   map[string][]*ua.ReferenceDescription
	children     map[string][]*ua.ReferenceDescription

	subscribeHook  func(params *opcua.SubscriptionParameters) error
	afterSubscribe func(*fakeWatchSubscription)
	sub            *fakeWatchSubscription
	notify         chan<- *opcua.PublishNotificationData
	subParams      *opcua.SubscriptionParameters
	reads          [][]*ua.ReadValueID
	monitorCalls   [][]*ua.MonitoredItemCreateRequest
}

func newFakeWatchSession() *fakeWatchSession {
	return &fakeWatchSession{
		namespaces: []string{"", "urn:test"},
		attributes: map[string]map[ua.AttributeID]*ua.DataValue{},
		properties: map[string][]*ua.ReferenceDescription{},
		children:   map[string][]*ua.ReferenceDescription{},
	}
}

func (s *fakeWatchSession) Read(ctx context.Context, nodes ...*ua.ReadValueID) ([]*ua.DataValue, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads = append(s.reads, nodes)
	values := make([]*ua.DataValue, len(nodes))
	for i, node := range nodes {
		values[i] = s.attributeOfLocked(node)
	}
	return values, nil
}

func (s *fakeWatchSession) attributeOfLocked(node *ua.ReadValueID) *ua.DataValue {
	if node == nil {
		return &ua.DataValue{EncodingMask: ua.DataValueStatusCode, Status: ua.StatusBadNodeIDUnknown}
	}
	attrs, ok := s.attributes[nodeIDString(node.NodeID)]
	if !ok {
		return &ua.DataValue{EncodingMask: ua.DataValueStatusCode, Status: ua.StatusBadNodeIDUnknown}
	}
	value, ok := attrs[node.AttributeID]
	if !ok {
		return &ua.DataValue{EncodingMask: ua.DataValueStatusCode, Status: ua.StatusBadAttributeIDInvalid}
	}
	return value
}

func (s *fakeWatchSession) Browse(ctx context.Context, description *ua.BrowseDescription) (*ua.BrowseResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var references []*ua.ReferenceDescription
	if description.ReferenceTypeID.IntID() == refHasProperty {
		references = s.properties[nodeIDString(description.NodeID)]
	} else {
		references = s.children[nodeIDString(description.NodeID)]
	}
	cloned := make([]*ua.ReferenceDescription, len(references))
	copy(cloned, references)
	return &ua.BrowseResult{StatusCode: ua.StatusOK, References: cloned}, nil
}

func (s *fakeWatchSession) BrowseNext(ctx context.Context, point []byte, release bool) (*ua.BrowseResult, error) {
	return &ua.BrowseResult{StatusCode: ua.StatusOK}, nil
}

func (s *fakeWatchSession) Write(ctx context.Context, value *ua.WriteValue) (ua.StatusCode, error) {
	return ua.StatusBadServiceUnsupported, nil
}

func (s *fakeWatchSession) Call(ctx context.Context, request *ua.CallMethodRequest) (*ua.CallMethodResult, error) {
	return nil, ua.StatusBadServiceUnsupported
}

func (s *fakeWatchSession) NamespaceArray(ctx context.Context) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.namespaces, s.namespaceErr
}

func (s *fakeWatchSession) Subscribe(ctx context.Context, params *opcua.SubscriptionParameters, notify chan<- *opcua.PublishNotificationData) (subscription, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.subscribeHook != nil {
		if err := s.subscribeHook(params); err != nil {
			return nil, err
		}
	}
	s.subParams = params
	s.notify = notify
	s.sub = &fakeWatchSubscription{monitorStatus: map[string]ua.StatusCode{}}
	if s.afterSubscribe != nil {
		s.afterSubscribe(s.sub)
	}
	return s.sub, nil
}

// pushNotification feeds one publish notification. The subscription channel
// always has a reader while the watch runs, so a stuck push means a bug.
func (s *fakeWatchSession) pushNotification(t *testing.T, data *opcua.PublishNotificationData) {
	t.Helper()
	s.mu.Lock()
	notify := s.notify
	s.mu.Unlock()
	select {
	case notify <- data:
	case <-time.After(5 * time.Second):
		t.Fatal("notification channel has no reader")
	}
}

// fakeWatchSubscription records monitor calls and cancellations.
type fakeWatchSubscription struct {
	mu             sync.Mutex
	monitorCalls   [][]*ua.MonitoredItemCreateRequest
	unmonitorCalls [][]uint32
	nextID         uint32
	monitorStatus  map[string]ua.StatusCode
	monitorErr     error
	modifyErr      error
	modified       *opcua.SubscriptionParameters
	monitorGate    chan struct{}
	monitorGates   map[string]chan struct{}
	canceled       bool
}

func (s *fakeWatchSubscription) modify(ctx context.Context, params opcua.SubscriptionParameters) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.modified = &params
	return s.modifyErr
}

func (s *fakeWatchSubscription) Monitor(ctx context.Context, items ...*ua.MonitoredItemCreateRequest) (*ua.CreateMonitoredItemsResponse, error) {
	s.mu.Lock()
	s.monitorCalls = append(s.monitorCalls, items)
	firstID := s.nextID + 1
	s.nextID += uint32(len(items))
	gate, monitorErr, statuses := s.monitorGate, s.monitorErr, s.monitorStatus
	var itemGate chan struct{}
	for _, item := range items {
		if item.ItemToMonitor != nil && item.ItemToMonitor.NodeID != nil {
			if itemGate = s.monitorGates[nodeIDString(item.ItemToMonitor.NodeID)]; itemGate != nil {
				break
			}
		}
	}
	s.mu.Unlock()
	for _, wait := range []*chan struct{}{&gate, &itemGate} {
		if wait == nil || *wait == nil {
			continue
		}
		select {
		case <-*wait:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if monitorErr != nil {
		return nil, monitorErr
	}
	results := make([]*ua.MonitoredItemCreateResult, len(items))
	for i, item := range items {
		status := ua.StatusOK
		if item.ItemToMonitor != nil && item.ItemToMonitor.NodeID != nil {
			if scripted, ok := statuses[nodeIDString(item.ItemToMonitor.NodeID)]; ok {
				status = scripted
			}
		}
		results[i] = &ua.MonitoredItemCreateResult{StatusCode: status, MonitoredItemID: firstID + uint32(i)}
	}
	return &ua.CreateMonitoredItemsResponse{Results: results}, nil
}

func (s *fakeWatchSubscription) Unmonitor(ctx context.Context, ids ...uint32) (*ua.DeleteMonitoredItemsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unmonitorCalls = append(s.unmonitorCalls, append([]uint32(nil), ids...))
	return &ua.DeleteMonitoredItemsResponse{Results: make([]ua.StatusCode, len(ids))}, nil
}

func (s *fakeWatchSubscription) Cancel(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.canceled = true
	return nil
}

// recordingWriter wraps a recorder and reports when the head moved.
type recordingWriter struct {
	rec        *httptest.ResponseRecorder
	mu         sync.Mutex
	headerCode int
	headerAt   time.Time
	writes     int
	// writeDelay holds every response write, so tests can fill the pending
	// queue before the sender drains it.
	writeDelay   time.Duration
	writeStarted chan struct{}
	writeRelease <-chan struct{}
	writeOnce    sync.Once
}

func newRecordingWriter() *recordingWriter {
	return &recordingWriter{rec: httptest.NewRecorder()}
}

func (w *recordingWriter) Header() http.Header { return w.rec.Header() }

func (w *recordingWriter) WriteHeader(code int) {
	w.mu.Lock()
	if w.headerCode == 0 {
		w.headerCode = code
		w.headerAt = time.Now()
	}
	w.mu.Unlock()
	w.rec.WriteHeader(code)
}

func (w *recordingWriter) Write(p []byte) (int, error) {
	if w.writeStarted != nil {
		w.writeOnce.Do(func() { close(w.writeStarted) })
	}
	if w.writeRelease != nil {
		<-w.writeRelease
	}
	w.mu.Lock()
	delay := w.writeDelay
	w.mu.Unlock()
	if delay > 0 {
		time.Sleep(delay)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.writes++
	return w.rec.Write(p)
}

// body reads the recorded stream under the writer lock; the watch goroutine
// writes concurrently.
func (w *recordingWriter) body() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.rec.Body.String()
}

// header snapshots the response headers under the writer lock.
func (w *recordingWriter) header() http.Header {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := http.Header{}
	for key, values := range w.rec.Header() {
		out[key] = append([]string(nil), values...)
	}
	return out
}

// headCode reports the status the head moved with, or zero.
func (w *recordingWriter) headCodeValue() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.headerCode
}

func (w *recordingWriter) Flush() { w.rec.Flush() }

func (w *recordingWriter) headWritten() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.headerCode != 0
}

// nodeAttributes builds the attribute table describe() reads for a readable
// Double variable.
func nodeAttributes(name string) map[ua.AttributeID]*ua.DataValue {
	return map[ua.AttributeID]*ua.DataValue{
		ua.AttributeIDDisplayName:     variantDataValue(&ua.LocalizedText{Text: name}),
		ua.AttributeIDNodeClass:       variantDataValue(uint32(ua.NodeClassVariable)),
		ua.AttributeIDUserAccessLevel: variantDataValue(uint8(3)),
		ua.AttributeIDDataType:        variantDataValue(ua.NewNumericNodeID(0, 11)),
		ua.AttributeIDValueRank:       variantDataValue(int32(-1)),
	}
}

func variantDataValue(value any) *ua.DataValue {
	return &ua.DataValue{EncodingMask: ua.DataValueValue, Status: ua.StatusOK, Value: ua.MustVariant(value)}
}

func addVariable(session *fakeWatchSession, id string, name string, attrs map[ua.AttributeID]*ua.DataValue) {
	session.mu.Lock()
	defer session.mu.Unlock()
	session.attributes[id] = attrs
}

func watchDefinition(nodeIDs ...string) *sourcestream.SourceDefinition {
	return &sourcestream.SourceDefinition{
		Protocol: sourcestream.OPCUA,
		Endpoint: "opc.tcp://127.0.0.1:4840",
		OPCUA: &sourcestream.OPCUAConnection{
			SecurityMode:       "None",
			SecurityPolicy:     "None",
			NodeIDs:            nodeIDs,
			SamplingIntervalMs: 100,
		},
	}
}

func sampleValue(v float64, source time.Time) *ua.DataValue {
	return &ua.DataValue{
		EncodingMask:    ua.DataValueValue | ua.DataValueStatusCode | ua.DataValueSourceTimestamp | ua.DataValueServerTimestamp,
		Value:           ua.MustVariant(v),
		Status:          ua.StatusOK,
		SourceTimestamp: source,
		ServerTimestamp: source.Add(time.Second),
	}
}

func dataChange(handle uint32, value *ua.DataValue) *opcua.PublishNotificationData {
	return &opcua.PublishNotificationData{
		SubscriptionID: 1,
		Value: &ua.DataChangeNotification{MonitoredItems: []*ua.MonitoredItemNotification{
			{ClientHandle: handle, Value: value},
		}},
	}
}

type parsedEvent struct {
	ResourceRef string          `json:"resourceRef"`
	Data        json.RawMessage `json:"data"`
	ReceivedAt  int64           `json:"receivedAt"`
}

func waitForHead(t *testing.T, w *recordingWriter) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if w.headWritten() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("response head never moved")
}

func waitForCondition(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("timeout waiting for " + what)
}

func TestWatchReadyOnlyAfterAllItemsInitialized(t *testing.T) {
	session := newFakeWatchSession()
	addVariable(session, "ns=1;s=First", "First", nodeAttributes("First"))
	addVariable(session, "ns=1;s=Second", "Second", nodeAttributes("Second"))
	writer := newRecordingWriter()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	release := make(chan struct{})
	session.afterSubscribe = func(sub *fakeWatchSubscription) {
		sub.monitorGate = release
	}
	done := make(chan error, 1)
	go func() {
		done <- watch(ctx, session, watchDefinition("ns=1;s=First", "ns=1;s=Second"), Request{SourceID: 91}, writer)
	}()

	// The head must stay unwritten until both monitored items exist.
	waitForCondition(t, "monitor request", func() bool {
		return subMonitorCalls(session) == 1
	})
	if writer.headWritten() {
		t.Fatal("response head moved before every monitored item was created")
	}
	if got := writer.header().Get("X-Tier0-Watch-Ready"); got != "" {
		t.Fatalf("ready header leaked before initialization: %q", got)
	}
	close(release)
	waitForHead(t, writer)
	if got := writer.header().Get("X-Tier0-Watch-Ready"); got != "1" {
		t.Fatalf("ready header: got %q", got)
	}
	if got := writer.header().Get("Content-Type"); got != "application/x-ndjson" {
		t.Fatalf("content type: got %q", got)
	}
	if got := writer.header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("cache control: got %q", got)
	}
	if code := writer.headCodeValue(); code != http.StatusOK {
		t.Fatalf("head status: got %d", code)
	}

	session.mu.Lock()
	params := session.subParams
	session.mu.Unlock()
	if params.Interval != 100*time.Millisecond || params.LifetimeCount != 100 ||
		params.MaxKeepAliveCount != 10 || params.MaxNotificationsPerPublish != 100 || params.Priority != 1 {
		t.Fatalf("subscription parameters: %+v", params)
	}

	// Initial values arrive as ordinary data changes, ordered per item.
	session.pushNotification(t, dataChange(1, sampleValue(11, time.UnixMilli(1_000))))
	session.pushNotification(t, dataChange(2, sampleValue(22, time.UnixMilli(2_000))))
	var events []parsedEvent
	waitForCondition(t, "two events", func() bool {
		events = readEvents(t, writer.body())
		return len(events) >= 2
	})
	if got, want := events[0].ResourceRef, "opcua:ns=1;s=First"; got != want {
		t.Fatalf("resourceRef: got %q want %q", got, want)
	}
	if !strings.Contains(string(events[0].Data), `"value":11`) {
		t.Fatalf("first event data: %s", events[0].Data)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("watch returned %v", err)
	}
	session.sub.mu.Lock()
	canceled := session.sub.canceled
	session.sub.mu.Unlock()
	if !canceled {
		t.Fatal("subscription was not terminated")
	}
	if strings.Contains(writer.body(), `"error"`) {
		t.Fatalf("cancellation wrote an error line: %s", writer.body())
	}
}

func TestWatchHonorsMonitorBatchLimit(t *testing.T) {
	session := newFakeWatchSession()
	limitNode := nodeIDString(ua.NewNumericNodeID(0, id.Server_ServerCapabilities_OperationLimits_MaxMonitoredItemsPerCall))
	session.attributes[limitNode] = map[ua.AttributeID]*ua.DataValue{ua.AttributeIDValue: variantDataValue(uint32(2))}
	var nodes []string
	for i := 0; i < 5; i++ {
		node := "ns=1;s=Point" + strconv.Itoa(i)
		addVariable(session, node, node, nodeAttributes(node))
		nodes = append(nodes, node)
	}
	writer := newRecordingWriter()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- watch(ctx, session, watchDefinition(nodes...), Request{}, writer) }()
	waitForHead(t, writer)
	session.sub.mu.Lock()
	calls := session.sub.monitorCalls
	if len(calls) != 3 || len(calls[0]) != 2 || len(calls[1]) != 2 || len(calls[2]) != 1 {
		t.Errorf("monitor batch sizes: %+v", calls)
	}
	session.sub.mu.Unlock()
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// subMonitorCalls counts the monitor requests the fake subscription saw.
func subMonitorCalls(session *fakeWatchSession) int {
	session.mu.Lock()
	sub := session.sub
	session.mu.Unlock()
	if sub == nil {
		return 0
	}
	sub.mu.Lock()
	defer sub.mu.Unlock()
	return len(sub.monitorCalls)
}

// readEvents splits the recorded ndjson body and accepts both the legacy
// one-object-per-line form and the batched array form.
func readEvents(t *testing.T, body string) []parsedEvent {
	t.Helper()
	var events []parsedEvent
	for _, line := range strings.Split(strings.TrimSuffix(body, "\n"), "\n") {
		if line == "" {
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(line), "[") {
			var batch []parsedEvent
			if err := json.Unmarshal([]byte(line), &batch); err != nil {
				t.Fatalf("event batch %q: %v", line, err)
			}
			events = append(events, batch...)
			continue
		}
		var event parsedEvent
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatalf("event line %q: %v", line, err)
		}
		events = append(events, event)
	}
	return events
}

func TestWatchEventShapeWithoutIdentity(t *testing.T) {
	session := newFakeWatchSession()
	addVariable(session, "ns=1;s=Temp", "Temp", nodeAttributes("Temp"))
	writer := newRecordingWriter()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- watch(ctx, session, watchDefinition("ns=1;s=Temp"), Request{SourceID: 7}, writer)
	}()
	waitForHead(t, writer)

	source := time.Date(2026, 10, 1, 1, 2, 3, 0, time.UTC)
	session.pushNotification(t, dataChange(1, sampleValue(21.5, source)))
	waitForCondition(t, "one event", func() bool {
		return len(readEvents(t, writer.body())) == 1
	})
	event := readEvents(t, writer.body())[0]
	if event.ReceivedAt <= 0 {
		t.Fatalf("receivedAt missing: %s", writer.body())
	}
	// The data keys follow the Node adapter's object literal, values and
	// encodings included.
	want := `{"value":21.5,` +
		`"sourceTimestamp":"2026-10-01T01:02:03.000Z",` +
		`"serverTimestamp":"2026-10-01T01:02:04.000Z",` +
		`"statusCode":"Good",` +
		`"statusMessage":"The operation succeeded.",` +
		`"good":true,` +
		`"namespaceUri":"urn:test",` +
		`"engineeringUnit":null}`
	if got := string(event.Data); got != want {
		t.Fatalf("data shape:\n got %s\nwant %s", got, want)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("watch returned %v", err)
	}
}

func TestWatchEventShapeWithIdentity(t *testing.T) {
	session := newFakeWatchSession()
	addVariable(session, "ns=1;s=Temp", "Temp", nodeAttributes("Temp"))
	writer := newRecordingWriter()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- watch(ctx, session, watchDefinition("ns=1;s=Temp"), Request{SourceID: 7, PointIdentity: true}, writer)
	}()
	waitForHead(t, writer)

	source := time.Date(2026, 10, 1, 1, 2, 3, 0, time.UTC)
	session.pushNotification(t, dataChange(1, sampleValue(21.5, source)))
	waitForCondition(t, "one event", func() bool {
		return len(readEvents(t, writer.body())) == 1
	})
	event := readEvents(t, writer.body())[0]

	key := string(mustJSON([]string{"urn:test", "s=Temp"}))
	digest := sha256.Sum256([]byte(string(mustJSON([]any{int64(7), key}))))
	recordID := hex.EncodeToString(digest[:])
	want := `{"recordId":"` + recordID + `",` +
		`"sampleTime":` + formatMillis(source) + `,` +
		`"nodeId":"ns=1;s=Temp",` +
		`"value":21.5,` +
		`"sourceTimestamp":"2026-10-01T01:02:03.000Z",` +
		`"serverTimestamp":"2026-10-01T01:02:04.000Z",` +
		`"statusCode":"Good",` +
		`"statusMessage":"The operation succeeded.",` +
		`"good":true,` +
		`"namespaceUri":"urn:test",` +
		`"engineeringUnit":null}`
	if got := string(event.Data); got != want {
		t.Fatalf("data shape:\n got %s\nwant %s", got, want)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("watch returned %v", err)
	}
}

func formatMillis(t time.Time) string {
	return strconv.FormatInt(t.UnixMilli(), 10)
}

func TestWatchSkipsUnreadableNodes(t *testing.T) {
	session := newFakeWatchSession()
	// An object node carries no publish model and a variable without the
	// read bit is skipped the same way.
	addVariable(session, "ns=1;s=Folder", "Folder", map[ua.AttributeID]*ua.DataValue{
		ua.AttributeIDDisplayName: variantDataValue(&ua.LocalizedText{Text: "Folder"}),
		ua.AttributeIDNodeClass:   variantDataValue(uint32(ua.NodeClassObject)),
	})
	addVariable(session, "ns=1;s=Temp", "Temp", nodeAttributes("Temp"))
	writer := newRecordingWriter()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- watch(ctx, session, watchDefinition("ns=1;s=Folder", "ns=1;s=Temp"), Request{}, writer)
	}()
	waitForHead(t, writer)
	if calls := subMonitorCalls(session); calls != 1 {
		t.Fatalf("monitor requests: got %d want 1", calls)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("watch returned %v", err)
	}
}

func TestWatchFailsWhenNothingIsReadable(t *testing.T) {
	session := newFakeWatchSession()
	addVariable(session, "ns=1;s=Folder", "Folder", map[ua.AttributeID]*ua.DataValue{
		ua.AttributeIDDisplayName: variantDataValue(&ua.LocalizedText{Text: "Folder"}),
		ua.AttributeIDNodeClass:   variantDataValue(uint32(ua.NodeClassObject)),
	})
	writer := newRecordingWriter()
	done := make(chan error, 1)
	go func() {
		done <- watch(context.Background(), session, watchDefinition("ns=1;s=Folder"), Request{}, writer)
	}()
	err := <-done
	if !isProtocolFailure(err) {
		t.Fatalf("watch returned %v", err)
	}
	if writer.headWritten() {
		t.Fatal("response head moved for an unreadable node list")
	}
	session.sub.mu.Lock()
	canceled := session.sub.canceled
	session.sub.mu.Unlock()
	if !canceled {
		t.Fatal("subscription was not terminated")
	}
}

func TestWatchFailsWithoutNodeIDs(t *testing.T) {
	session := newFakeWatchSession()
	err := watch(context.Background(), session, watchDefinition(), Request{}, newRecordingWriter())
	if !isProtocolFailure(err) {
		t.Fatalf("watch returned %v", err)
	}
}

// isProtocolFailure reports the bare SourceStream.protocolFailed the Node
// adapter used for local validation and initialization failures.
func isProtocolFailure(err error) bool {
	failure, ok := err.(*Error)
	return ok && failure.Code == codeProtocolFailed
}

func TestWatchSubscribeError(t *testing.T) {
	session := newFakeWatchSession()
	session.subscribeHook = func(params *opcua.SubscriptionParameters) error {
		return ua.StatusBadTooManyPublishRequests
	}
	writer := newRecordingWriter()
	err := watch(context.Background(), session, watchDefinition("ns=1;s=Temp"), Request{}, writer)
	var failure *Error
	if !asOpcuaFailure(err, &failure) || failure.Code != codeProtocolFailed {
		t.Fatalf("watch returned %v", err)
	}
	if failure.Diagnostic == nil || failure.Diagnostic.Code != statusName(ua.StatusBadTooManyPublishRequests) {
		t.Fatalf("diagnostic: %+v", failure.Diagnostic)
	}
	if writer.headWritten() {
		t.Fatal("response head moved after a failed subscription")
	}
}

func asOpcuaFailure(err error, target **Error) bool {
	failure, ok := err.(*Error)
	if ok {
		*target = failure
	}
	return ok
}

func TestWatchMonitorItemRejected(t *testing.T) {
	session := newFakeWatchSession()
	addVariable(session, "ns=1;s=Temp", "Temp", nodeAttributes("Temp"))
	addVariable(session, "ns=1;s=Pressure", "Pressure", nodeAttributes("Pressure"))
	session.afterSubscribe = func(sub *fakeWatchSubscription) {
		sub.monitorStatus["ns=1;s=Pressure"] = ua.StatusBadNodeIDUnknown
	}
	writer := newRecordingWriter()
	done := make(chan error, 1)
	go func() {
		done <- watch(context.Background(), session, watchDefinition("ns=1;s=Temp", "ns=1;s=Pressure"), Request{}, writer)
	}()
	err := <-done
	var failure *Error
	if !asOpcuaFailure(err, &failure) || failure.Code != codeProtocolFailed {
		t.Fatalf("watch returned %v", err)
	}
	if failure.Diagnostic == nil || failure.Diagnostic.Code != "BadNodeIdUnknown" {
		t.Fatalf("diagnostic: %+v", failure.Diagnostic)
	}
	if writer.headWritten() {
		t.Fatal("response head moved for a rejected monitored item")
	}
	session.sub.mu.Lock()
	canceled := session.sub.canceled
	session.sub.mu.Unlock()
	if !canceled {
		t.Fatal("subscription was not terminated")
	}
}

func TestWatchSubscriptionTerminatedAfterHead(t *testing.T) {
	session := newFakeWatchSession()
	addVariable(session, "ns=1;s=Temp", "Temp", nodeAttributes("Temp"))
	writer := newRecordingWriter()
	done := make(chan error, 1)
	go func() {
		done <- watch(context.Background(), session, watchDefinition("ns=1;s=Temp"), Request{}, writer)
	}()
	waitForHead(t, writer)
	session.pushNotification(t, &opcua.PublishNotificationData{
		SubscriptionID: 1,
		Value:          &ua.StatusChangeNotification{Status: ua.StatusBadTimeout},
	})
	err := <-done
	if err != nil {
		t.Fatalf("watch returned %v, want a stream that ends with an error line", err)
	}
	body := writer.body()
	if !strings.Contains(body, `"code":"BadTimeout"`) {
		t.Fatalf("final body: %s", body)
	}
	session.sub.mu.Lock()
	canceled := session.sub.canceled
	session.sub.mu.Unlock()
	if !canceled {
		t.Fatal("subscription was not terminated")
	}
}

func TestWatchSubscriptionErrorAfterHead(t *testing.T) {
	session := newFakeWatchSession()
	addVariable(session, "ns=1;s=Temp", "Temp", nodeAttributes("Temp"))
	writer := newRecordingWriter()
	done := make(chan error, 1)
	go func() {
		done <- watch(context.Background(), session, watchDefinition("ns=1;s=Temp"), Request{}, writer)
	}()
	waitForHead(t, writer)
	session.pushNotification(t, &opcua.PublishNotificationData{
		SubscriptionID: 1,
		Error:          ua.StatusBadCommunicationError,
	})
	if err := <-done; err != nil {
		t.Fatalf("watch returned %v", err)
	}
	body := writer.body()
	if !strings.Contains(body, `"error":"SourceStream.protocolFailed"`) ||
		!strings.Contains(body, statusName(ua.StatusBadCommunicationError)) {
		t.Fatalf("final body: %s", body)
	}
}

type unsupportedWatchPublishing struct{}

func (unsupportedWatchPublishing) setPublishingMode(context.Context, uint32, bool) error {
	return ua.StatusBadServiceUnsupported
}

func TestWatchFallsBackWhenPublishingControlUnsupported(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	state := &watchState{
		wake: make(chan struct{}, 1), failed: make(chan struct{}), pendingLimit: 4,
		pending:  []json.RawMessage{json.RawMessage(`{}`), json.RawMessage(`{}`), json.RawMessage(`{}`)},
		byHandle: map[uint32]*watchItem{1: {resource: &sourcestream.NativeResource{ID: "opcua:point"}}},
	}
	notify := make(chan *opcua.PublishNotificationData)
	stop, done := make(chan struct{}), make(chan struct{})
	go pumpNotifications(ctx, unsupportedWatchPublishing{}, notify, state, stop, done)
	defer func() { close(stop); <-done; close(notify) }()
	notify <- dataChange(1, sampleValue(7, time.Now()))
	waitForCondition(t, "queued event", func() bool { return state.pendingCount() == 4 })
	if err := state.err(); err != nil {
		t.Fatalf("unsupported optional control failed the watch: %v", err)
	}
}

func TestWatchPausesAndResumesBusySubscription(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	state := &watchState{
		wake: make(chan struct{}, 1), failed: make(chan struct{}), pendingLimit: 4,
		pending:  []json.RawMessage{json.RawMessage(`{}`), json.RawMessage(`{}`), json.RawMessage(`{}`)},
		byHandle: map[uint32]*watchItem{1: {resource: &sourcestream.NativeResource{ID: "opcua:point"}}},
	}
	publishing := make(recordedDiscoveryPublishing, 2)
	notify := make(chan *opcua.PublishNotificationData)
	stop, done := make(chan struct{}), make(chan struct{})
	go pumpNotifications(ctx, publishing, notify, state, stop, done)
	defer func() { close(stop); <-done; close(notify) }()
	event := dataChange(1, sampleValue(7, time.Now()))
	event.SubscriptionID = 42
	notify <- event
	select {
	case got := <-publishing:
		if got != (publishingModeChange{42, false}) {
			t.Fatalf("pause: %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("busy subscription was not paused")
	}
	waitForCondition(t, "queued event", func() bool { return state.pendingCount() == 4 })
	for range 3 {
		_, ok := state.next()
		if !ok {
			t.Fatal("queued data disappeared")
		}
	}
	select {
	case got := <-publishing:
		if got != (publishingModeChange{42, true}) {
			t.Fatalf("resume: %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("drained subscription was not resumed")
	}
	line, ok := state.next()
	if !ok || !strings.Contains(string(line), `"value":7`) {
		t.Fatalf("event lost after pause: %s", line)
	}
	if err := state.err(); err != nil {
		t.Fatalf("watch failed: %v", err)
	}
}

func TestWatchInitializationQueueFullDiagnostic(t *testing.T) {
	state := &watchState{wake: make(chan struct{}, 1), failed: make(chan struct{}), pending: []json.RawMessage{json.RawMessage(`{}`)}, pendingLimit: 1}
	state.changed(&watchItem{}, sampleValue(1, time.UnixMilli(1)))
	failure, ok := state.err().(*Error)
	if !ok || failure.Diagnostic == nil || failure.Diagnostic.Code != sourcestream.OPCUAWatchInitQueueFull {
		t.Fatalf("initialization failure: %+v", state.err())
	}
	if err := state.beginSending(); err == nil {
		t.Fatal("a failed initialization cannot become ready")
	}
}

func TestWatchInitializationOverflowBeforeReady(t *testing.T) {
	session := newFakeWatchSession()
	addVariable(session, "ns=1;s=Temp", "Temp", nodeAttributes("Temp"))
	gate := make(chan struct{})
	session.afterSubscribe = func(sub *fakeWatchSubscription) { sub.monitorGate = gate }
	writer := newRecordingWriter()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- watch(ctx, session, watchDefinition("ns=1;s=Temp"), Request{}, writer) }()
	waitForCondition(t, "monitor request", func() bool { return subMonitorCalls(session) == 1 })
	for i := 0; i <= maxPendingEvents; i++ {
		session.pushNotification(t, dataChange(1, sampleValue(float64(i), time.UnixMilli(int64(i+1)))))
	}
	select {
	case err := <-done:
		failure, ok := err.(*Error)
		if !ok || failure.Diagnostic == nil || failure.Diagnostic.Code != sourcestream.OPCUAWatchInitQueueFull {
			t.Fatalf("initialization failure: %+v", err)
		}
	case <-time.After(5 * time.Second):
		close(gate)
		t.Fatal("initialization did not stop after queue overflow")
	}
	if writer.headWritten() {
		t.Fatal("watch must not report ready after initialization overflow")
	}
}

func TestWatchPendingQueueLimit(t *testing.T) {
	session := newFakeWatchSession()
	addVariable(session, "ns=1;s=Temp", "Temp", nodeAttributes("Temp"))
	writer := newRecordingWriter()
	writer.writeStarted = make(chan struct{})
	release := make(chan struct{})
	writer.writeRelease = release
	done := make(chan error, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		done <- watch(ctx, session, watchDefinition("ns=1;s=Temp"), Request{}, writer)
	}()
	waitForHead(t, writer)
	session.pushNotification(t, dataChange(1, sampleValue(0, time.UnixMilli(0))))
	select {
	case <-writer.writeStarted:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("response write did not start")
	}
	for i := 1; i <= maxPendingEvents+2; i++ {
		session.pushNotification(t, dataChange(1, sampleValue(float64(i), time.UnixMilli(int64(i)))))
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("watch returned %v", err)
	}
	if !strings.Contains(writer.body(), `"error":"SourceStream.protocolFailed"`) || !strings.Contains(writer.body(), `"code":"`+sourcestream.OPCUAWatchQueueFull+`"`) {
		t.Fatalf("final body: %s", writer.body())
	}
	session.sub.mu.Lock()
	canceled := session.sub.canceled
	session.sub.mu.Unlock()
	if !canceled {
		t.Fatal("subscription was not terminated")
	}
}

func TestWatchBatchesWritesWithoutChangingEventOrder(t *testing.T) {
	session := newFakeWatchSession()
	addVariable(session, "ns=1;s=Temp", "Temp", nodeAttributes("Temp"))
	writer := newRecordingWriter()
	writer.writeStarted = make(chan struct{})
	release := make(chan struct{})
	writer.writeRelease = release
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- watch(ctx, session, watchDefinition("ns=1;s=Temp"), Request{}, writer) }()
	waitForHead(t, writer)
	session.pushNotification(t, dataChange(1, sampleValue(0, time.UnixMilli(1))))
	select {
	case <-writer.writeStarted:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("first event was not flushed while idle")
	}
	const count = 200
	for i := 1; i <= count; i++ {
		session.pushNotification(t, dataChange(1, sampleValue(float64(i), time.UnixMilli(int64(i+1)))))
	}
	close(release)
	var events []parsedEvent
	waitForCondition(t, "batched events", func() bool {
		events = readEvents(t, writer.body())
		return len(events) == count+1
	})
	for i, event := range events {
		var data struct {
			Value float64 `json:"value"`
		}
		if err := json.Unmarshal(event.Data, &data); err != nil || data.Value != float64(i) {
			t.Fatalf("event %d: data=%s err=%v", i, event.Data, err)
		}
	}
	writer.mu.Lock()
	writes := writer.writes
	writer.mu.Unlock()
	if writes >= count/2 {
		t.Fatalf("expected grouped writes, got %d writes for %d events", writes, count+1)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("watch returned %v", err)
	}
}

func TestLargeFixedSubscriptionBuffersInitialValuesAcrossPools(t *testing.T) {
	const count, perSub = 1200, 500
	s := newFakeWatchSession()
	capID := ua.NewNumericNodeID(0, id.Server_ServerCapabilities_MaxMonitoredItemsPerSubscription)
	s.attributes[nodeIDString(capID)] = map[ua.AttributeID]*ua.DataValue{ua.AttributeIDValue: variantDataValue(uint32(perSub))}
	nodes := make([]string, count)
	for i := range nodes {
		nodes[i] = "ns=1;s=Temp" + strconv.Itoa(i)
		addVariable(s, nodes[i], nodes[i], nodeAttributes(nodes[i]))
	}
	last := make(chan struct{})
	var pools []*fakeWatchSubscription
	s.afterSubscribe = func(sub *fakeWatchSubscription) {
		sub.monitorGates = map[string]chan struct{}{nodes[count-1]: last}
		pools = append(pools, sub)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := newRecordingWriter()
	done := make(chan error, 1)
	go func() { done <- watch(ctx, s, watchDefinition(nodes...), Request{}, w) }()
	waitForCondition(t, "last monitored item", func() bool {
		s.mu.Lock()
		n := len(pools)
		s.mu.Unlock()
		if n != 3 {
			return false
		}
		s.mu.Lock()
		sub := s.sub
		s.mu.Unlock()
		sub.mu.Lock()
		defer sub.mu.Unlock()
		items := 0
		for _, batch := range sub.monitorCalls {
			items += len(batch)
		}
		return items == count-2*perSub
	})
	for i := range count {
		s.pushNotification(t, dataChange(uint32(i+1), sampleValue(float64(i), time.Now())))
	}
	close(last)
	waitForCondition(t, "all initial values", func() bool { return len(readEvents(t, w.body())) == count })
	pools[0].mu.Lock()
	modified := pools[0].modified
	pools[0].mu.Unlock()
	if modified == nil || modified.MaxNotificationsPerPublish != perSub {
		t.Fatalf("first subscription modification: %+v", modified)
	}
	s.mu.Lock()
	params := s.subParams
	s.mu.Unlock()
	if params.MaxNotificationsPerPublish != perSub {
		t.Fatalf("later subscription parameters: %+v", params)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, pool := range pools {
		if !pool.canceled || len(pool.monitorCalls) > perSub {
			t.Fatalf("monitored %d, canceled %v", len(pool.monitorCalls), pool.canceled)
		}
	}
}

func TestWatchSplitSubscriptionPublishingFallback(t *testing.T) {
	const count, perSub = 1200, 500
	s := newFakeWatchSession()
	capID := ua.NewNumericNodeID(0, id.Server_ServerCapabilities_MaxMonitoredItemsPerSubscription)
	s.attributes[nodeIDString(capID)] = map[ua.AttributeID]*ua.DataValue{ua.AttributeIDValue: variantDataValue(uint32(perSub))}
	nodes := make([]string, count)
	for i := range nodes {
		nodes[i] = "ns=1;s=SplitFallback" + strconv.Itoa(i)
		addVariable(s, nodes[i], nodes[i], nodeAttributes(nodes[i]))
	}
	var attempts []opcua.SubscriptionParameters
	s.subscribeHook = func(params *opcua.SubscriptionParameters) error {
		attempts = append(attempts, *params)
		if len(attempts) == 2 {
			return ua.StatusBadOutOfRange
		}
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := newRecordingWriter()
	def := watchDefinition(nodes...)
	def.OPCUA.SamplingIntervalMs = 1000
	done := make(chan error, 1)
	go func() { done <- watch(ctx, s, def, Request{}, w) }()
	waitForHead(t, w)
	s.mu.Lock()
	got := append([]opcua.SubscriptionParameters(nil), attempts...)
	s.mu.Unlock()
	if len(got) != 4 {
		t.Fatalf("subscription attempts: %+v", got)
	}
	if got[0].Interval != 250*time.Millisecond || got[1].Interval != 250*time.Millisecond || got[2].Interval != time.Second || got[3].Interval != time.Second {
		t.Fatalf("publishing intervals: %+v", got)
	}
	for _, params := range got[1:] {
		if params.MaxNotificationsPerPublish != perSub {
			t.Fatalf("notification limit lost during fallback: %+v", params)
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestWatchNumericNotificationLimitFallback(t *testing.T) {
	const count, perSub = 1000, 500
	s := newFakeWatchSession()
	capID := ua.NewNumericNodeID(0, id.Server_ServerCapabilities_MaxMonitoredItemsPerSubscription)
	s.attributes[nodeIDString(capID)] = map[ua.AttributeID]*ua.DataValue{ua.AttributeIDValue: variantDataValue(uint32(perSub))}
	nodes := make([]string, count)
	for i := range nodes {
		nodes[i] = "ns=1;s=Fallback" + strconv.Itoa(i)
		addVariable(s, nodes[i], nodes[i], nodeAttributes(nodes[i]))
	}
	var first *fakeWatchSubscription
	s.afterSubscribe = func(sub *fakeWatchSubscription) {
		if first == nil {
			first = sub
			sub.modifyErr = ua.StatusBadServiceUnsupported
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := newRecordingWriter()
	done := make(chan error, 1)
	go func() { done <- watch(ctx, s, watchDefinition(nodes...), Request{}, w) }()
	waitForHead(t, w)
	first.mu.Lock()
	modified := first.modified
	first.mu.Unlock()
	if modified == nil || modified.MaxNotificationsPerPublish != perSub {
		t.Fatalf("modification request: %+v", modified)
	}
	s.mu.Lock()
	params := s.subParams
	s.mu.Unlock()
	if params.MaxNotificationsPerPublish != 100 {
		t.Fatalf("unsupported modification must retain the original limit: %+v", params)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestWatchNumericNotificationLimitSkipsMixedTypes(t *testing.T) {
	const count = 1000
	s := newFakeWatchSession()
	nodes := make([]string, count)
	for i := range nodes {
		nodes[i] = "ns=1;s=Mixed" + strconv.Itoa(i)
		attrs := nodeAttributes(nodes[i])
		if i == count-1 {
			attrs[ua.AttributeIDDataType] = variantDataValue(ua.NewNumericNodeID(0, 12))
		}
		addVariable(s, nodes[i], nodes[i], attrs)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := newRecordingWriter()
	done := make(chan error, 1)
	go func() { done <- watch(ctx, s, watchDefinition(nodes...), Request{}, w) }()
	waitForHead(t, w)
	s.mu.Lock()
	sub, params := s.sub, s.subParams
	s.mu.Unlock()
	sub.mu.Lock()
	modified := sub.modified
	sub.mu.Unlock()
	if modified != nil || params.MaxNotificationsPerPublish != 100 {
		t.Fatalf("mixed subscription must retain its original limit: modified=%+v params=%+v", modified, params)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestWatchNumericNotificationLimitPropagatesFailure(t *testing.T) {
	const count = 1000
	s := newFakeWatchSession()
	nodes := make([]string, count)
	for i := range nodes {
		nodes[i] = "ns=1;s=Failure" + strconv.Itoa(i)
		addVariable(s, nodes[i], nodes[i], nodeAttributes(nodes[i]))
	}
	s.afterSubscribe = func(sub *fakeWatchSubscription) { sub.modifyErr = ua.StatusBadTimeout }
	w := newRecordingWriter()
	err := watch(context.Background(), s, watchDefinition(nodes...), Request{}, w)
	if !isProtocolFailure(err) || w.headWritten() {
		t.Fatalf("watch returned %v, head written %v", err, w.headWritten())
	}
	s.sub.mu.Lock()
	canceled := s.sub.canceled
	s.sub.mu.Unlock()
	if !canceled {
		t.Fatal("subscription was not terminated after modification failure")
	}
}

func TestFixedSizeNumericPoint(t *testing.T) {
	for _, tc := range []struct {
		name     string
		metadata map[string]any
		want     bool
	}{
		{"double", map[string]any{"dataType": "i=11", "valueRank": int32(-1)}, true},
		{"integer", map[string]any{"dataType": "ns=0;i=8", "valueRank": int32(-1)}, true},
		{"string", map[string]any{"dataType": "i=12", "valueRank": int32(-1)}, false},
		{"array", map[string]any{"dataType": "i=11", "valueRank": int32(1)}, false},
		{"unknown rank", map[string]any{"dataType": "i=11"}, false},
		{"custom", map[string]any{"dataType": "ns=2;i=11", "valueRank": int32(-1)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := fixedSizeNumericPoint(&sourcestream.NativeResource{Metadata: tc.metadata}); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestWatchInitTimeout(t *testing.T) {
	if testing.Short() {
		t.Skip("init timeout takes the full 10s window")
	}
	session := newFakeWatchSession()
	addVariable(session, "ns=1;s=Temp", "Temp", nodeAttributes("Temp"))
	session.subscribeHook = func(params *opcua.SubscriptionParameters) error { return nil }
	// The subscription stalls the monitor request forever, like the Node test
	// server that never answers CreateMonitoredItems.
	gate := make(chan struct{})
	staller := func(sub *fakeWatchSubscription) { sub.monitorGate = gate }
	session.afterSubscribe = staller
	writer := newRecordingWriter()
	started := time.Now()
	err := watch(context.Background(), session, watchDefinition("ns=1;s=Temp"), Request{}, writer)
	if elapsed := time.Since(started); elapsed > 15*time.Second {
		t.Fatalf("initialization was not bounded: %s", elapsed)
	}
	if !isProtocolFailure(err) {
		t.Fatalf("watch returned %v", err)
	}
	if writer.headWritten() {
		t.Fatal("response head moved after an initialization timeout")
	}
	session.sub.mu.Lock()
	canceled := session.sub.canceled
	session.sub.mu.Unlock()
	if !canceled {
		t.Fatal("subscription was not terminated")
	}
}

func TestWatchCancelDuringInitialization(t *testing.T) {
	session := newFakeWatchSession()
	addVariable(session, "ns=1;s=Temp", "Temp", nodeAttributes("Temp"))
	gate := make(chan struct{})
	session.subscribeHook = func(params *opcua.SubscriptionParameters) error { return nil }
	session.afterSubscribe = func(sub *fakeWatchSubscription) { sub.monitorGate = gate }
	writer := newRecordingWriter()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- watch(ctx, session, watchDefinition("ns=1;s=Temp"), Request{}, writer)
	}()
	waitForCondition(t, "monitor request", func() bool {
		return subMonitorCalls(session) == 1
	})
	cancel()
	err := <-done
	if !isProtocolFailure(err) {
		t.Fatalf("watch returned %v", err)
	}
	if writer.headWritten() {
		t.Fatal("response head moved during a canceled initialization")
	}
	session.sub.mu.Lock()
	canceled := session.sub.canceled
	session.sub.mu.Unlock()
	if !canceled {
		t.Fatal("subscription was not terminated")
	}
	// The sender of the notification channel must never be stranded: the
	// watch keeps a reader until the subscription termination settled.
	session.pushNotification(t, dataChange(1, sampleValue(1, time.Now())))
}

func TestWatchNoReaderAfterReturn(t *testing.T) {
	session := newFakeWatchSession()
	addVariable(session, "ns=1;s=Temp", "Temp", nodeAttributes("Temp"))
	writer := newRecordingWriter()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- watch(ctx, session, watchDefinition("ns=1;s=Temp"), Request{}, writer)
	}()
	waitForHead(t, writer)
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("watch returned %v", err)
	}
	// After the return the subscription channel must not trap a library
	// sender: the drain helper absorbs sends that race the cancellation.
	session.mu.Lock()
	notify := session.notify
	session.mu.Unlock()
	select {
	case notify <- dataChange(1, sampleValue(1, time.Now())):
	case <-time.After(3 * time.Second):
		t.Fatal("notification channel blocked a sender after the watch returned")
	}
}

// realWatchSession adapts a connected gopcua client to the session interface
// the watch entry points use. It mirrors the forwarding of connect.go, which
// is outside the acceptance file list of this module.
type realWatchSession struct {
	client *opcua.Client
}

func (s *realWatchSession) Read(ctx context.Context, nodes ...*ua.ReadValueID) ([]*ua.DataValue, error) {
	res, err := s.client.Read(ctx, &ua.ReadRequest{NodesToRead: nodes})
	if err != nil {
		return nil, err
	}
	return res.Results, nil
}

func (s *realWatchSession) Browse(ctx context.Context, description *ua.BrowseDescription) (*ua.BrowseResult, error) {
	res, err := s.client.Browse(ctx, &ua.BrowseRequest{NodesToBrowse: []*ua.BrowseDescription{description}})
	if err != nil {
		return nil, err
	}
	if len(res.Results) != 1 {
		return nil, errRealBrowseShape
	}
	return res.Results[0], nil
}

func (s *realWatchSession) BrowseNext(ctx context.Context, point []byte, release bool) (*ua.BrowseResult, error) {
	res, err := s.client.BrowseNext(ctx, &ua.BrowseNextRequest{ContinuationPoints: [][]byte{point}, ReleaseContinuationPoints: release})
	if err != nil {
		return nil, err
	}
	if len(res.Results) != 1 {
		return nil, errRealBrowseShape
	}
	return res.Results[0], nil
}

func (s *realWatchSession) Write(ctx context.Context, value *ua.WriteValue) (ua.StatusCode, error) {
	return ua.StatusBadServiceUnsupported, nil
}

func (s *realWatchSession) Call(ctx context.Context, request *ua.CallMethodRequest) (*ua.CallMethodResult, error) {
	return nil, ua.StatusBadServiceUnsupported
}

func (s *realWatchSession) NamespaceArray(ctx context.Context) ([]string, error) {
	return s.client.NamespaceArray(ctx)
}

func (s *realWatchSession) Subscribe(ctx context.Context, params *opcua.SubscriptionParameters, notify chan<- *opcua.PublishNotificationData) (subscription, error) {
	sub, err := s.client.Subscribe(ctx, params, notify)
	if err != nil {
		return nil, err
	}
	return &gopcuaSubscription{sub: sub}, nil
}

// errRealBrowseShape reports an unexpected browse reply count.
var errRealBrowseShape = errRealShape{}

type errRealShape struct{}

func (errRealShape) Error() string { return "opcua: expected one browse result" }

// TestWatchRealSubscriptionNone runs the subscription against the gopcua test
// server: it proves the Client.Subscribe / Subscription.Monitor usage, the
// initial value push and the change notification path end to end.
func TestWatchRealSubscriptionNone(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatalf("release port: %v", err)
	}
	srv := server.New(server.EndPoint("127.0.0.1", port), server.EnableSecurity("None", ua.MessageSecurityModeNone))
	// The variable lives in namespace 0: only that namespace carries the
	// server back-reference the browse service needs.
	nodeID := ua.NewStringNodeID(0, "RealTemp")

	var current atomic.Uint64
	current.Store(math.Float64bits(21.5))
	valueFunc := func() *ua.DataValue {
		reading := math.Float64frombits(current.Load())
		if math.IsNaN(reading) {
			return &ua.DataValue{
				EncodingMask:    ua.DataValueStatusCode | ua.DataValueSourceTimestamp,
				Status:          ua.StatusBadNoData,
				SourceTimestamp: time.Now(),
			}
		}
		status := ua.StatusOK
		if reading == 99 {
			status |= dataValueOverflow
		}
		return &ua.DataValue{
			EncodingMask:    ua.DataValueValue | ua.DataValueStatusCode | ua.DataValueSourceTimestamp,
			Value:           ua.MustVariant(reading),
			Status:          status,
			SourceTimestamp: time.Now(),
		}
	}
	attrs := map[ua.AttributeID]*ua.DataValue{
		ua.AttributeIDNodeClass:       variantDataValue(uint32(ua.NodeClassVariable)),
		ua.AttributeIDBrowseName:      variantDataValue(&ua.QualifiedName{NamespaceIndex: 0, Name: "RealTemp"}),
		ua.AttributeIDDisplayName:     variantDataValue(&ua.LocalizedText{EncodingMask: ua.LocalizedTextText, Text: "RealTemp"}),
		ua.AttributeIDDataType:        variantDataValue(ua.NewNumericNodeID(0, 11)),
		ua.AttributeIDUserAccessLevel: variantDataValue(uint8(3)),
		ua.AttributeIDValueRank:       variantDataValue(int32(-1)),
	}
	root, err := srv.Namespace(0)
	if err != nil {
		t.Fatalf("namespace 0: %v", err)
	}
	root.(*server.NodeNameSpace).AddNode(server.NewNode(nodeID, attrs, []*ua.ReferenceDescription{}, valueFunc))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("start server: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	clientCtx, cancelClient := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancelClient()
	endpoint := "opc.tcp://127.0.0.1:" + strconv.Itoa(port)
	client, err := opcua.NewClient(endpoint, opcua.SecurityMode(ua.MessageSecurityModeNone), opcua.SecurityPolicy(ua.SecurityPolicyURINone))
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	if err := client.Connect(clientCtx); err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = client.Close(context.Background()) }()
	connection := &realWatchSession{client: client}

	writer := newRecordingWriter()
	watchCtx, cancelWatch := context.WithCancel(clientCtx)
	done := make(chan error, 1)
	go func() {
		done <- watch(watchCtx, connection, watchDefinition("ns=0;s=RealTemp"), Request{SourceID: 1, PointIdentity: true, PointSchema: true}, writer)
	}()
	waitForHead(t, writer)
	// The server pushes the initial value as an ordinary data change.
	waitForCondition(t, "initial value event", func() bool {
		return len(readEvents(t, writer.body())) >= 1
	})

	// Send a flagged value, a status-only Bad DataValue, and a recovery over
	// the same TCP subscription used by a fixed-point Record collector.
	var recordID string
	var sampleSchema json.RawMessage
	for _, change := range []struct {
		reading float64
		status  string
		value   string
		sample  string
		good    bool
	}{
		{99, "Good#InfoTypeDataValue|Overflow", "99", `{"value":99}`, true},
		{math.NaN(), "BadNoData", "null", `{}`, false},
		{100, "Good", "100", `{"value":100}`, true},
	} {
		current.Store(math.Float64bits(change.reading))
		srv.ChangeNotification(nodeID)
		waitForCondition(t, "change event", func() bool {
			for _, event := range readEvents(t, writer.body()) {
				var data struct {
					RecordID     string
					SampleTime   int64
					Value        json.RawMessage
					Sample       json.RawMessage
					SampleSchema json.RawMessage
					StatusCode   string
					Good         bool
				}
				if err := json.Unmarshal(event.Data, &data); err != nil {
					t.Fatalf("data: %v", err)
				}
				if string(data.Value) != change.value || data.StatusCode != change.status {
					continue
				}
				if data.Good != change.good || string(data.Sample) != change.sample ||
					data.RecordID == "" || data.SampleTime <= 0 || len(data.SampleSchema) == 0 {
					t.Fatalf("invalid typed change: %s", event.Data)
				}
				if recordID == "" {
					recordID, sampleSchema = data.RecordID, data.SampleSchema
				} else if data.RecordID != recordID || string(data.SampleSchema) != string(sampleSchema) {
					t.Fatalf("change must retain point identity and declared schema: %s", event.Data)
				}
				return true
			}
			return false
		})
	}

	cancelWatch()
	if err := <-done; err != nil {
		t.Fatalf("watch returned %v", err)
	}
}

func TestBulkWatchPublishingKeepsSamplingAndLifetime(t *testing.T) {
	for _, tc := range []struct {
		points               int
		sampling, publishing time.Duration
		lifetime, keepalive  uint32
	}{
		{999, time.Second, time.Second, 100, 10},
		{1000, 100 * time.Millisecond, 100 * time.Millisecond, 100, 10},
		{1000, time.Second, 250 * time.Millisecond, 400, 40},
		{10000, 4 * time.Second, time.Second, 400, 40},
	} {
		params := bulkWatchSubscriptionParameters(tc.sampling, tc.points)
		if params.Interval != tc.publishing || params.LifetimeCount != tc.lifetime || params.MaxKeepAliveCount != tc.keepalive {
			t.Fatalf("points=%d sampling=%v parameters=%+v", tc.points, tc.sampling, params)
		}
		item := monitorRequest(ua.NewStringNodeID(1, "point"), 1, tc.sampling)
		if item.RequestedParameters.SamplingInterval != float64(tc.sampling/time.Millisecond) {
			t.Fatalf("point sampling changed: %+v", item.RequestedParameters)
		}
	}
}

func TestBulkWatchPublishingFallbackOnlyOnExplicitRejection(t *testing.T) {
	for _, tc := range []struct {
		name      string
		failure   error
		wantCalls int
		wantErr   bool
	}{
		{"unsupported", ua.StatusBadServiceUnsupported, 2, false},
		{"out of range", ua.StatusBadOutOfRange, 2, false},
		{"timeout", context.DeadlineExceeded, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := newFakeWatchSession()
			var intervals []time.Duration
			session.subscribeHook = func(params *opcua.SubscriptionParameters) error {
				intervals = append(intervals, params.Interval)
				if len(intervals) == 1 {
					return tc.failure
				}
				return nil
			}
			params := bulkWatchSubscriptionParameters(time.Second, 10000)
			sub, actual, err := subscribeWatch(context.Background(), session, params, time.Second, make(chan *opcua.PublishNotificationData))
			if (err != nil) != tc.wantErr || len(intervals) != tc.wantCalls {
				t.Fatalf("intervals=%v err=%v", intervals, err)
			}
			if intervals[0] != 250*time.Millisecond {
				t.Fatalf("initial interval=%v", intervals[0])
			}
			if !tc.wantErr && (sub == nil || actual.Interval != time.Second || actual.LifetimeCount != 100 || actual.MaxKeepAliveCount != 10) {
				t.Fatalf("fallback parameters=%+v", actual)
			}
		})
	}
}
