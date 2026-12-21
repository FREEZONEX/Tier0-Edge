package opcuaruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"backend/internal/domain/sourcestream"
	"github.com/google/uuid"
	"github.com/gopcua/opcua/ua"
	"github.com/stretchr/testify/require"
)

type discoveryConnection struct{ *fakeWatchSession }

func (*discoveryConnection) RevisedTimeout() time.Duration { return sessionTimeout }
func (*discoveryConnection) Close(context.Context) error   { return nil }

func discoveryGet(a *Adapter, id, params string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	a.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/watch/points?watchId="+id+"&"+params, nil))
	return w
}

func TestDiscoveryPointsWatch(t *testing.T) {
	for _, method := range []string{"subscribe", "poll"} {
		t.Run(method, func(t *testing.T) {
			s := newFakeWatchSession()
			a, _ := newHandlerAdapter(t, nil, func(Request) (connection, error) { return &discoveryConnection{s}, nil }, nil)
			body := discoveryBody(discoveryRule(), false)
			body.Method = method
			root := body.Discovery.Root
			addDiscoveryRoot(s, root)
			for _, name := range []string{"TempB", "TempA", "Pressure"} {
				addChild(s, root, "ns=1;s="+name, name, valueAttributes(name, 22.5, time.Now()))
			}
			gate := make(chan struct{})
			s.afterSubscribe = func(sub *fakeWatchSubscription) { sub.monitorGate = gate }
			id := uuid.NewString()
			raw, err := json.Marshal(body)
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(t.Context())
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/watch", bytes.NewReader(raw))
			req.Header.Set("X-Tier0-Discovery-Watch", id)
			w := newRecordingWriter()
			done := make(chan struct{})
			go func() { defer close(done); a.ServeHTTP(w, req) }()
			defer cancel()
			const first = "page=1&size=1"
			if method == "subscribe" {
				waitForCondition(t, "monitor waiting", func() bool { return subMonitorCalls(s) == 1 })
				require.Equal(t, http.StatusNotFound, discoveryGet(a, id, first).Code)
				close(gate)
			}
			waitForHead(t, w)
			require.Equal(t, http.StatusOK, w.headCodeValue())
			require.Equal(t, http.StatusNotFound, discoveryGet(a, uuid.NewString(), first).Code)
			page := discoveryGet(a, id, first)
			require.Equal(t, http.StatusOK, page.Code)
			require.JSONEq(t, `{"list":[{"nodeId":"ns=1;s=TempA","namespaceUri":"urn:test","name":"TempA","dataType":"ns=0;i=11"}],"total":2}`, page.Body.String())
			require.JSONEq(t, `{"list":[{"nodeId":"ns=1;s=TempB","namespaceUri":"urn:test","name":"TempB","dataType":"ns=0;i=11"}],"total":2}`, discoveryGet(a, id, "page=2&size=1&search=TEMP").Body.String())
			require.JSONEq(t, `{"list":[],"total":2}`, discoveryGet(a, id, "page=3&size=1").Body.String())
			require.JSONEq(t, `{"list":[],"total":0}`, discoveryGet(a, id, first+"&search=Pressure").Body.String())
			cancel()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("watch did not terminate")
			}
			require.Equal(t, http.StatusNotFound, discoveryGet(a, id, first).Code)
		})
	}
}

func discoveryFixture(count int) []*discoveredPoint {
	points := make([]*discoveredPoint, count)
	for i := range points {
		id := fmt.Sprintf("ns=2;s=T%05d", count-i)
		resource := &sourcestream.NativeResource{ID: "opcua:" + id, Name: fmt.Sprintf("Line %05d", count-i), Metadata: map[string]any{
			"nodeId": id, "namespaceUri": "urn:line", "dataType": "i=11", "engineeringUnit": json.RawMessage(`{"symbol":"°C","unitId":123}`),
		}}
		points[i] = &discoveredPoint{resource: resource, identity: pointIdentity(1, resource)}
	}
	return points
}

func TestDiscoveryPointsOnlyPublishSuccessfulReconciliation(t *testing.T) {
	s := newFakeWatchSession()
	s.afterSubscribe = func(sub *fakeWatchSubscription) {
		sub.monitorStatus["ns=2;s=T00002"] = ua.StatusBadTooManyMonitoredItems
	}
	lease := &watchLease{discoveryID: uuid.NewString()}
	m := discoveryMonitors{watch: lease, session: s, perPool: 10, perCall: 1, byNode: map[string]*monitoredDiscoveryPoint{}, byHandle: map[uint32]*monitoredDiscoveryPoint{}}
	ctx := t.Context()
	require.NoError(t, m.reconcile(ctx, nil))
	require.Empty(t, lease.snapshot.Load().rows())
	require.NoError(t, m.reconcile(ctx, discoveryFixture(1)))
	prev := lease.snapshot.Load()
	require.ErrorIs(t, m.reconcile(ctx, discoveryFixture(3)), ua.StatusBadTooManyMonitoredItems)
	require.Same(t, prev, lease.snapshot.Load())
	require.Equal(t, "°C", prev.rows()[0].Unit)
	require.NoError(t, m.reconcile(ctx, discoveryFixture(3)[:1]))
	require.Equal(t, "ns=2;s=T00003", lease.snapshot.Load().rows()[0].NodeID)
	require.Equal(t, "ns=2;s=T00001", prev.rows()[0].NodeID)
}

func TestDiscoveryPointsQueryValidation(t *testing.T) {
	a := &Adapter{watching: make(map[string]*watchLease)}
	id := uuid.NewString()
	lease := &watchLease{discoveryID: id}
	require.True(t, a.acquireWatch("one", lease))
	require.False(t, a.acquireWatch("two", &watchLease{discoveryID: id}))
	ctx, cancel := context.WithCancel(t.Context())
	lease.publishDiscovery(ctx, discoveryFixture(2))
	for _, q := range []string{"page=0&size=1", "page=1&size=0", "page=1&size=201", "page=a&size=20"} {
		require.Equal(t, http.StatusBadRequest, discoveryGet(a, id, q).Code)
	}
	require.Equal(t, http.StatusBadRequest, discoveryGet(a, "bad", "page=1&size=20").Code)
	page := discoveryGet(a, id, "page=1&size=200&search=line+00002")
	require.JSONEq(t, `{"list":[{"nodeId":"ns=2;s=T00002","namespaceUri":"urn:line","name":"Line 00002","dataType":"i=11","unit":"°C"}],"total":1}`, page.Body.String())
	cancel()
	require.Equal(t, http.StatusNotFound, discoveryGet(a, id, "page=1&size=20").Code)
}

func TestDiscoveryPointsConcurrent10000(t *testing.T) {
	lease := &watchLease{discoveryID: uuid.NewString()}
	a := &Adapter{watching: map[string]*watchLease{"test": lease}}
	points := discoveryFixture(10000)
	ctx := t.Context()
	lease.publishDiscovery(ctx, points)
	// Keep a reader inside the old snapshot's index build while a new scan
	// publishes. Neither the lease lock nor the watch should wait on it.
	initial := lease.snapshot.Load()
	started, resume := make(chan struct{}), make(chan struct{})
	lease.snapshot.Store(&discoverySnapshot{
		done: ctx.Done(),
		rows: sync.OnceValue(func() []discoveryRow {
			close(started)
			<-resume
			return initial.rows()
		}),
	})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 12 {
				result := discoveryGet(a, lease.discoveryID, "page=1&size=20&search=s%3DT")
				var page discoveryPage
				if result.Code != http.StatusOK || json.Unmarshal(result.Body.Bytes(), &page) != nil || len(page.List) != 20 || page.Total != 10000 && page.Total != 5000 ||
					page.List[0].NodeID != fmt.Sprintf("ns=2;s=T%05d", 10001-page.Total) {
					t.Errorf("inconsistent page: status %d, total %d", result.Code, page.Total)
					return
				}
			}
		})
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		close(resume)
		t.Fatal("reader never reached the index")
	}
	published := make(chan struct{})
	go func() {
		lease.publishDiscovery(ctx, points[:5000])
		a.discoverySnapshot(lease.discoveryID)
		close(published)
	}()
	select {
	case <-published:
		close(resume)
	case <-time.After(5 * time.Second):
		close(resume)
		t.Fatal("reader blocked publication or lease access")
	}
	wg.Wait()
	require.Len(t, lease.snapshot.Load().rows(), 5000)
}

func BenchmarkDiscoveryPoints10000(b *testing.B) {
	points := discoveryFixture(10000)
	lease := &watchLease{discoveryID: uuid.NewString()}
	ctx := b.Context()
	b.Run("publish", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			lease.publishDiscovery(ctx, points)
		}
	})
	b.Run("first_page_after_scan", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			lease.publishDiscovery(ctx, points)
			_ = lease.snapshot.Load().page(1, 20, "")
		}
	})
	lease.publishDiscovery(ctx, points)
	snapshot := lease.snapshot.Load()
	snapshot.rows()
	for _, search := range []string{"", "T098"} {
		b.Run("parallel_page_"+search, func(b *testing.B) {
			b.ReportAllocs()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					_ = snapshot.page(1, 20, search)
				}
			})
		})
	}
}
