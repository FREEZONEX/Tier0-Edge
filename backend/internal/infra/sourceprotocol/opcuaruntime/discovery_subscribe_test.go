package opcuaruntime

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/ua"
	"github.com/stretchr/testify/require"
)

func startDiscoverySubscription(t *testing.T, s session) (*recordingWriter, context.CancelFunc, <-chan error) {
	t.Helper()
	rule := discoveryRule()
	rule.Recursive = true
	body := discoveryBody(rule, true)
	body.Method = "subscribe"
	writer := newRecordingWriter()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- discoveryWatch(ctx, s, body, writer) }()
	return writer, cancel, done
}

type slowDiscoverySession struct {
	*fakeWatchSession
	calls      int
	rescanning chan struct{}
	cancelled  chan struct{}
	release    chan struct{}
}

func (s *slowDiscoverySession) NamespaceArray(ctx context.Context) ([]string, error) {
	s.calls++
	if s.calls == 2 {
		close(s.rescanning)
		<-ctx.Done()
		close(s.cancelled)
		<-s.release
		return nil, ctx.Err()
	}
	return s.fakeWatchSession.NamespaceArray(ctx)
}

func TestSubscribedDiscoveryDeliversDuringRescan(t *testing.T) {
	s := &slowDiscoverySession{
		fakeWatchSession: newFakeWatchSession(),
		rescanning:       make(chan struct{}),
		cancelled:        make(chan struct{}),
		release:          make(chan struct{}),
	}
	addDiscoveryRoot(s.fakeWatchSession, "ns=1;s=Line")
	addChild(s.fakeWatchSession, "ns=1;s=Line", "ns=1;s=Temp", "Temp", nodeAttributes("Temp"))
	w, cancel, done := startDiscoverySubscription(t, s)
	release := sync.OnceFunc(func() { close(s.release) })
	t.Cleanup(release)
	waitForHead(t, w)
	select {
	case <-s.rescanning:
	case <-time.After(5 * time.Second):
		t.Fatal("rescan did not start")
	}
	s.pushNotification(t, dataChange(1, sampleValue(31, time.Now())))
	waitForCondition(t, "changed value before rescan returns", func() bool {
		return strings.Contains(w.body(), `"sample":{"value":31}`)
	})
	cancel()
	select {
	case <-s.cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("rescan did not receive cancellation")
	}
	select {
	case <-done:
		t.Fatal("watch released session before the rescan completed")
	default:
	}
	release()
	require.NoError(t, <-done)
	require.NotContains(t, w.body(), `"error"`)
}

func TestSubscribedDiscoveryReconcilesChanges(t *testing.T) {
	s := newFakeWatchSession()
	const root = "ns=1;s=Line"
	addDiscoveryRoot(s, root)
	w, cancel, done := startDiscoverySubscription(t, s)
	waitForHead(t, w) // An empty scan stays ready for future points.
	for _, name := range []string{"TempA", "TempB"} {
		addChild(s, root, "ns=1;s="+name, name, nodeAttributes(name))
	}
	waitForCondition(t, "first pair of monitored items", func() bool { return subMonitorCalls(s) == 1 })
	s.pushNotification(t, dataChange(1, sampleValue(12, time.UnixMilli(500))))
	waitForCondition(t, "changed sample", func() bool { return len(readEvents(t, w.body())) == 1 })
	s.mu.Lock()
	sub := s.sub
	// A moves under Station, B disappears. A keeps its monitor and gets the new path.
	s.children[root] = []*ua.ReferenceDescription{replayReference(ua.NewStringNodeID(1, "Station"), ua.NodeClassObject, "Station")}
	s.mu.Unlock()
	addChild(s, "ns=1;s=Station", "ns=1;s=TempA", "TempA", nodeAttributes("TempA"))
	addChild(s, "ns=1;s=Station", "ns=1;s=TempC", "TempC", nodeAttributes("TempC"))
	waitForCondition(t, "one incremental monitor request", func() bool { return subMonitorCalls(s) == 2 })
	sub.mu.Lock()
	require.Len(t, sub.monitorCalls[1], 1)
	require.Equal(t, "ns=1;s=TempC", nodeIDString(sub.monitorCalls[1][0].ItemToMonitor.NodeID))
	require.Equal(t, [][]uint32{{2}}, sub.unmonitorCalls)
	sub.mu.Unlock()
	s.pushNotification(t, dataChange(2, sampleValue(100, time.Now()))) // stale handle
	s.pushNotification(t, dataChange(1, sampleValue(14, time.Now())))
	s.pushNotification(t, dataChange(3, sampleValue(16, time.Now())))
	waitForCondition(t, "only active changed samples", func() bool { return len(readEvents(t, w.body())) == 3 })
	events := readEvents(t, w.body())
	require.NotContains(t, string(events[0].Data), "Station")
	require.Contains(t, string(events[1].Data), `"nodeId":"ns=1;s=TempA"`)
	require.Contains(t, string(events[1].Data), `"name":"Station"`)
	require.Contains(t, string(events[2].Data), `"nodeId":"ns=1;s=TempC"`)
	cancel()
	require.NoError(t, <-done)
	s.mu.Lock()
	for _, batch := range s.reads {
		for _, node := range batch {
			require.False(t, node.AttributeID == ua.AttributeIDValue && node.NodeID.Namespace() == 1, "point value was polled")
		}
	}
	s.mu.Unlock()
	sub.mu.Lock()
	require.True(t, sub.canceled)
	sub.mu.Unlock()
}

func TestSubscribedDiscoveryCapacityAndStartup(t *testing.T) {
	s := newFakeWatchSession()
	const root = "ns=1;s=Line"
	addDiscoveryRoot(s, root)
	addVariable(s, nodeIDString(ua.NewNumericNodeID(0, id.Server_ServerCapabilities_MaxMonitoredItemsPerSubscription)), "", map[ua.AttributeID]*ua.DataValue{
		ua.AttributeIDValue: variantDataValue(uint32(2)),
	})
	addVariable(s, nodeIDString(ua.NewNumericNodeID(0, id.Server_ServerCapabilities_OperationLimits_MaxMonitoredItemsPerCall)), "", map[ua.AttributeID]*ua.DataValue{
		ua.AttributeIDValue: variantDataValue(uint32(1)),
	})
	for i := range 5 {
		name := "Temp" + strconv.Itoa(i)
		addChild(s, root, "ns=1;s="+name, name, nodeAttributes(name))
	}
	var pools []*fakeWatchSubscription
	gate := make(chan struct{})
	s.afterSubscribe = func(sub *fakeWatchSubscription) {
		pools = append(pools, sub)
		sub.monitorGates = map[string]chan struct{}{"ns=1;s=Temp4": gate}
	}
	w, _, done := startDiscoverySubscription(t, s)
	waitForCondition(t, "three split subscriptions and pending last monitor", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		if len(pools) != 3 {
			return false
		}
		pools[2].mu.Lock()
		defer pools[2].mu.Unlock()
		return len(pools[2].monitorCalls) == 1
	})
	require.False(t, w.headWritten())
	s.pushNotification(t, dataChange(4, sampleValue(11, time.Now())))
	require.Empty(t, w.body())
	close(gate)
	waitForHead(t, w)
	waitForCondition(t, "notification during initialization", func() bool { return len(readEvents(t, w.body())) == 1 })
	require.Contains(t, w.body(), `"nodeId":"ns=1;s=Temp3"`)
	s.pushNotification(t, &opcua.PublishNotificationData{Error: errors.New("server disconnected")})
	require.NoError(t, <-done)
	require.Equal(t, 5, strings.Count(w.body(), `"statusCode":"BadCommunicationError"`))
	require.Contains(t, w.body(), `"error":"SourceStream.protocolFailed"`)
	for i, pool := range pools {
		pool.mu.Lock()
		require.Len(t, pool.monitorCalls, []int{2, 2, 1}[i])
		for _, call := range pool.monitorCalls {
			require.Len(t, call, 1)
		}
		require.True(t, pool.canceled)
		pool.mu.Unlock()
	}
}

func TestSubscribedDiscoveryRefusedMonitorBeforeReady(t *testing.T) {
	s := newFakeWatchSession()
	const root = "ns=1;s=Line"
	addDiscoveryRoot(s, root)
	addChild(s, root, "ns=1;s=Temp", "Temp", nodeAttributes("Temp"))
	s.afterSubscribe = func(sub *fakeWatchSubscription) {
		sub.monitorStatus["ns=1;s=Temp"] = ua.StatusBadTooManyMonitoredItems
	}
	w, _, done := startDiscoverySubscription(t, s)
	require.ErrorIs(t, <-done, ua.StatusBadTooManyMonitoredItems)
	require.False(t, w.headWritten())
	require.Empty(t, w.body())
	s.sub.mu.Lock()
	require.True(t, s.sub.canceled)
	s.sub.mu.Unlock()
}

func TestDiscoveryQueueBackpressure(t *testing.T) {
	changes := []*ua.MonitoredItemNotification{
		{ClientHandle: 1, Value: sampleValue(1, time.Now())},
		{ClientHandle: 2, Value: sampleValue(2, time.Now())},
	}
	pending := make(chan *ua.MonitoredItemNotification)
	done := make(chan error, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() { done <- queueDiscoveryChanges(ctx, pending, changes) }()
	for _, want := range changes {
		select {
		case got := <-pending:
			require.Same(t, want, got)
		case err := <-done:
			t.Fatalf("queue ended early: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	require.NoError(t, <-done)

	require.ErrorIs(t, queueDiscoveryChanges(ctx, pending, changes), errDiscoveryOverflow)
	cancel()
	require.ErrorIs(t, queueDiscoveryChanges(ctx, pending, changes), context.Canceled)
}

const dataValueOverflow ua.StatusCode = 0x0480 // InfoTypeDataValue | Overflow

func TestServerOverflowPreservesPublishedValues(t *testing.T) {
	const root, nodeA, nodeB = "ns=1;s=Line", "ns=1;s=TempA", "ns=1;s=TempB"
	for _, mode := range []string{"scheduled", "fixed"} {
		t.Run(mode, func(t *testing.T) {
			s := newFakeWatchSession()
			addDiscoveryRoot(s, root)
			addChild(s, root, nodeA, "TempA", nodeAttributes("TempA"))
			addChild(s, root, nodeB, "TempB", nodeAttributes("TempB"))
			var w *recordingWriter
			var cancel context.CancelFunc
			var done <-chan error
			if mode == "scheduled" {
				w, cancel, done = startDiscoverySubscription(t, s)
			} else {
				ctx, stop := context.WithCancel(context.Background())
				cancel = stop
				t.Cleanup(stop)
				w = newRecordingWriter()
				result := make(chan error, 1)
				done = result
				go func() {
					result <- watch(ctx, s, watchDefinition(nodeA, nodeB), Request{SourceID: 7, PointSchema: true, PointIdentity: true}, w)
				}()
			}
			waitForHead(t, w)
			cases := []struct {
				handle uint32
				node   string
				status ua.StatusCode
				name   string
				good   bool
			}{
				{1, nodeA, ua.StatusGood, "Good", true},
				{1, nodeA, ua.StatusGood | dataValueOverflow, "Good#InfoTypeDataValue|Overflow", true},
				{2, nodeB, ua.StatusUncertainLastUsableValue | dataValueOverflow, "UncertainLastUsableValue#InfoTypeDataValue|Overflow", false},
				{2, nodeB, ua.StatusBadOutOfRange | dataValueOverflow, "BadOutOfRange#InfoTypeDataValue|Overflow", false},
				{1, nodeA, 0x3fff0000 | dataValueOverflow, "Bad#InfoTypeDataValue|Overflow", false},
				{2, nodeB, ua.StatusGood, "Good", true},
				{1, nodeA, ua.StatusGoodClamped, "GoodClamped", true},
			}
			var items []*ua.MonitoredItemNotification
			for i, tc := range cases {
				value := sampleValue(float64(i+1), time.UnixMilli(int64(i+1)))
				value.Status = tc.status
				items = append(items, &ua.MonitoredItemNotification{ClientHandle: tc.handle, Value: value})
			}
			// Items on both sides of the flagged readings share one Publish. The
			// final item arrives in a new Publish through the same subscription.
			s.pushNotification(t, &opcua.PublishNotificationData{
				SubscriptionID: 1,
				Value:          &ua.DataChangeNotification{MonitoredItems: items[:len(items)-1]},
			})
			last := items[len(items)-1]
			s.pushNotification(t, dataChange(last.ClientHandle, last.Value))
			waitForCondition(t, "all published values", func() bool { return len(readEvents(t, w.body())) == len(cases) })
			cancel()
			require.NoError(t, <-done)
			require.NotContains(t, w.body(), `"error"`)
			for i, event := range readEvents(t, w.body()) {
				var point struct {
					NodeID       string
					Value        float64
					StatusCode   string
					Good         bool
					SampleTime   int64
					Sample       map[string]float64
					SampleSchema json.RawMessage
					FolderPath   []discoveryFolderItem
				}
				require.NoError(t, json.Unmarshal(event.Data, &point))
				want := cases[i]
				require.Equal(t, want.node, point.NodeID)
				require.Equal(t, want.name, point.StatusCode)
				require.Equal(t, want.good, point.Good)
				require.Equal(t, int64(i+1), point.SampleTime)
				require.Equal(t, float64(i+1), point.Value)
				if want.good {
					require.Equal(t, map[string]float64{"value": float64(i + 1)}, point.Sample)
					require.NotEmpty(t, point.SampleSchema)
				}
				if mode == "scheduled" {
					require.NotEmpty(t, point.FolderPath)
					require.Equal(t, root, point.FolderPath[0].ID)
				}
			}
		})
	}
}

type countingDiscoveryWriter struct {
	*recordingWriter
	flushes atomic.Int32
}

func (w *countingDiscoveryWriter) Flush() {
	w.recordingWriter.Flush()
	w.flushes.Add(1)
}

func TestDiscoveryFlushesQueuedBurstAndSparseChange(t *testing.T) {
	s := newFakeWatchSession()
	const root = "ns=1;s=Line"
	addDiscoveryRoot(s, root)
	addChild(s, root, "ns=1;s=Temp", "Temp", nodeAttributes("Temp"))
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	defer release()
	s.afterSubscribe = func(sub *fakeWatchSubscription) {
		sub.monitorGates = map[string]chan struct{}{"ns=1;s=Temp": gate}
	}
	body := discoveryBody(discoveryRule(), true)
	body.Method = "subscribe"
	w := &countingDiscoveryWriter{recordingWriter: newRecordingWriter()}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- discoveryWatch(ctx, s, body, w) }()
	waitForCondition(t, "monitor request", func() bool { return subMonitorCalls(s) == 1 })

	const n = 2*discoveryBatchSize + 1
	for i := range n {
		value := sampleValue(float64(i), time.Now())
		if i == discoveryBatchSize {
			value.Status |= dataValueOverflow
		}
		s.pushNotification(t, dataChange(1, value))
	}
	s.pushNotification(t, nil) // All preceding changes are queued before ready.
	release()
	waitForCondition(t, "three burst flushes after ready", func() bool { return w.flushes.Load() == 4 })
	s.pushNotification(t, dataChange(1, sampleValue(n, time.Now())))
	waitForCondition(t, "single change flushed", func() bool { return w.flushes.Load() == 5 })
	cancel()
	require.NoError(t, <-done)
	events := readEvents(t, w.body())
	require.Len(t, events, n+1)
	for i, event := range events {
		require.Contains(t, string(event.Data), `"sample":{"value":`+strconv.Itoa(i)+`}`)
	}
}

type publishingModeChange struct {
	id      uint32
	enabled bool
}

type recordedDiscoveryPublishing chan publishingModeChange

func (p recordedDiscoveryPublishing) setPublishingMode(ctx context.Context, id uint32, enabled bool) error {
	select {
	case p <- publishingModeChange{id, enabled}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestDiscoveryPausesOnlyBusySubscriptionsUntilDrained(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	pending := make(chan *ua.MonitoredItemNotification, 4)
	notify := make(chan *opcua.PublishNotificationData)
	publishing := make(recordedDiscoveryPublishing, 8)
	stop, done := make(chan struct{}), make(chan struct{})
	go pumpDiscoveryChanges(ctx, publishing, notify, pending, cancel, stop, done)
	defer func() {
		cancel(nil)
		close(stop)
		<-done
		close(notify)
	}()
	// The first subscription fills three slots. Only the subsequent
	// contributing subscriptions are paused when they cross the watermark.
	for i, id := range []uint32{11, 11, 11, 12, 13} {
		data := dataChange(uint32(i+1), sampleValue(float64(i), time.Now()))
		data.SubscriptionID = id
		notify <- data
	}
	require.Equal(t, publishingModeChange{12, false}, <-publishing)
	require.Equal(t, publishingModeChange{13, false}, <-publishing)
	for i := range 5 {
		require.EqualValues(t, i+1, (<-pending).ClientHandle)
	}
	enabled := make([]publishingModeChange, 0, 2)
	for range 2 {
		select {
		case change := <-publishing:
			enabled = append(enabled, change)
		case <-time.After(time.Second):
			t.Fatal("publishing did not resume")
		}
	}
	require.ElementsMatch(t, []publishingModeChange{{12, true}, {13, true}}, enabled)
	require.NoError(t, context.Cause(ctx))
}
