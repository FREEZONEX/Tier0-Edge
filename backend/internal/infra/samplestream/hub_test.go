package samplestream

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func testSample(point Point, value string) Sample {
	return Sample{Point: point, Data: json.RawMessage(value), Time: 1, ReceivedAt: 1, Quality: "Good"}
}

func TestCacheTTLCanBeChanged(t *testing.T) {
	hub, err := New(10, 4096, 1024, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	point := Point{CollectionID: "machines", RecordID: "a"}
	if err := hub.Publish(testSample(point, `{"value":1}`)); err != nil {
		t.Fatal(err)
	}
	if err := hub.SetTTL(0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected invalid TTL, got %v", err)
	}
	if err := hub.SetTTL(time.Nanosecond); err != nil {
		t.Fatal(err)
	}
	sub, snapshot, err := hub.Subscribe([]Point{point})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	if len(snapshot) != 0 {
		t.Fatalf("expired sample was retained: %+v", snapshot)
	}
}

func TestSnapshotAndLatestWins(t *testing.T) {
	hub, err := New(200, 4096, 1024, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	point := Point{CollectionID: "machines", RecordID: "a"}
	if err := hub.Publish(testSample(point, `{"value":1}`)); err != nil {
		t.Fatal(err)
	}
	sub, snapshot, err := hub.Subscribe([]Point{point})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	if string(snapshot[point].Data) != `{"value":1}` {
		t.Fatalf("unexpected snapshot: %s", snapshot[point].Data)
	}
	for _, value := range []string{`{"value":2}`, `{"value":3}`} {
		if err := hub.Publish(testSample(point, value)); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-sub.Notify():
	default:
		t.Fatal("missing notification")
	}
	changes, err := sub.Drain()
	if err != nil || len(changes) != 1 || string(changes[0].Data) != `{"value":3}` || changes[0].Sequence <= snapshot[point].Sequence {
		t.Fatalf("unexpected changes: %+v, %v", changes, err)
	}
}

func TestReplaceSubscriptionPoints(t *testing.T) {
	hub, err := New(10, 4096, 1024, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	a := Point{CollectionID: "machines", RecordID: "a"}
	b := Point{CollectionID: "machines", RecordID: "b"}
	if err := hub.Publish(testSample(b, `{"value":2}`)); err != nil {
		t.Fatal(err)
	}
	sub, _, err := hub.Subscribe([]Point{a})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	if err := hub.Publish(testSample(a, `{"value":1}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := sub.Replace([]Point{b, b}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("duplicate points: %v", err)
	}
	snapshot, err := sub.Replace([]Point{b})
	if err != nil || string(snapshot[b].Data) != `{"value":2}` {
		t.Fatalf("snapshot: %+v, %v", snapshot, err)
	}
	if changes, err := sub.Drain(); err != nil || len(changes) != 0 {
		t.Fatalf("removed point remained pending: %+v, %v", changes, err)
	}
	if err := hub.Publish(testSample(a, `{"value":3}`)); err != nil {
		t.Fatal(err)
	}
	if err := hub.Publish(testSample(b, `{"value":4}`)); err != nil {
		t.Fatal(err)
	}
	changes, err := sub.Drain()
	if err != nil || len(changes) != 1 || changes[0].Point != b {
		t.Fatalf("unexpected changes: %+v, %v", changes, err)
	}
	if _, err := sub.Replace(nil); err != nil {
		t.Fatal(err)
	}
	sub.Close()
	if _, err := sub.Replace([]Point{a}); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed subscription: %v", err)
	}
}

func TestConcurrentReplaceAndPublish(t *testing.T) {
	hub, err := New(10, 4096, 1024, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	a := Point{CollectionID: "machines", RecordID: "a"}
	b := Point{CollectionID: "machines", RecordID: "b"}
	sub, _, err := hub.Subscribe([]Point{a})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 1000; i++ {
			_ = hub.Publish(testSample(a, `{"value":1}`))
			_ = hub.Publish(testSample(b, `{"value":2}`))
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 1000; i++ {
			_, _ = sub.Replace([]Point{a, b})
			_, _ = sub.Replace([]Point{b})
			_, _ = sub.Drain()
		}
	}()
	wg.Wait()
}

func TestCacheEvictsLeastRecentlyPublished(t *testing.T) {
	hub, err := New(2, 4096, 1024, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	a := Point{CollectionID: "machines", RecordID: "a"}
	b := Point{CollectionID: "machines", RecordID: "b"}
	c := Point{CollectionID: "machines", RecordID: "c"}
	for _, point := range []Point{a, b, a, c} {
		if err := hub.Publish(testSample(point, `{"value":1}`)); err != nil {
			t.Fatal(err)
		}
	}
	snapshot, err := hub.Snapshot([]Point{a, b})
	if err != nil || len(snapshot) != 1 {
		t.Fatalf("unexpected snapshot: %+v %v", snapshot, err)
	}
	if _, ok := snapshot[a]; !ok {
		t.Fatal("most recently published point was evicted")
	}
	if hub.cacheOrder.Len() != 2 {
		t.Fatalf("invalid cache order size: %d", hub.cacheOrder.Len())
	}
}

func TestIsolationEvictionAndClose(t *testing.T) {
	hub, err := New(1, 100, 100, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	a := Point{CollectionID: "machines", RecordID: "a"}
	b := Point{CollectionID: "machines", RecordID: "b"}
	sub, _, err := hub.Subscribe([]Point{a})
	if err != nil {
		t.Fatal(err)
	}
	if err := hub.Publish(testSample(b, `{"value":2}`)); err != nil {
		t.Fatal(err)
	}
	if changes, _ := sub.Drain(); len(changes) != 0 {
		t.Fatal("received an unregistered point")
	}
	if err := hub.Publish(testSample(a, `{"value":1}`)); err != nil {
		t.Fatal(err)
	}
	other, snapshot, err := hub.Subscribe([]Point{b})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if len(snapshot) != 0 {
		t.Fatal("oldest cache entry was not evicted")
	}
	sub.Close()
	sub.Close()
	if _, err := sub.Drain(); !errors.Is(err, ErrClosed) {
		t.Fatalf("expected closed, got %v", err)
	}
}

func TestConcurrentPublishAndClose(t *testing.T) {
	hub, err := New(200, 4096, 1024, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	point := Point{CollectionID: "machines", RecordID: "a"}
	sub, _, err := hub.Subscribe([]Point{point})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			_ = hub.Publish(testSample(point, `{"value":1}`))
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			_, _ = sub.Drain()
		}
		sub.Close()
	}()
	wg.Wait()
}

func TestLateSampleCannotReplaceNewerRecordRevision(t *testing.T) {
	hub, err := New(200, 4096, 1024, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	point := Point{CollectionID: "machines", RecordID: "a"}
	newer := testSample(point, `{"value":3}`)
	newer.RecordRevision = 3
	if err := hub.Publish(newer); err != nil {
		t.Fatal(err)
	}
	older := testSample(point, `{"value":1}`)
	older.RecordRevision = 1
	if err := hub.Publish(older); err != nil {
		t.Fatal(err)
	}
	sub, snapshot, err := hub.Subscribe([]Point{point})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	if got := snapshot[point]; got.RecordRevision != 3 || string(got.Data) != `{"value":3}` {
		t.Fatalf("late sample replaced current record: %+v", got)
	}
}

func TestSnapshotExpires(t *testing.T) {
	hub, err := New(200, 4096, 1024, time.Nanosecond)
	if err != nil {
		t.Fatal(err)
	}
	point := Point{CollectionID: "machines", RecordID: "a"}
	if err := hub.Publish(testSample(point, `{"value":1}`)); err != nil {
		t.Fatal(err)
	}
	sub, snapshot, err := hub.Subscribe([]Point{point})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	if len(snapshot) != 0 {
		t.Fatal("expired sample was returned")
	}
}

func TestInvalidSamplesAndScope(t *testing.T) {
	hub, err := New(200, 4096, 1024, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	point := Point{CollectionID: "machines", RecordID: "a"}
	if err := hub.Publish(testSample(point, `{`)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected invalid JSON error, got %v", err)
	}
	if _, _, err := hub.Subscribe([]Point{point, point}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected duplicate point error, got %v", err)
	}
}

func TestTwoHundredPointsSlowSubscriberConverges(t *testing.T) {
	const pointsCount, rounds = 200, 50
	hub, err := New(pointsCount, 8<<20, 64<<10, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	points := make([]Point, pointsCount)
	for i := range points {
		points[i] = Point{CollectionID: "machines", RecordID: fmt.Sprintf("point-%03d", i)}
	}
	slow, snapshot, err := hub.Subscribe(points)
	if err != nil || len(snapshot) != 0 {
		t.Fatalf("subscribe slow: snapshot=%d error=%v", len(snapshot), err)
	}
	defer slow.Close()
	fast, _, err := hub.Subscribe(points)
	if err != nil {
		t.Fatal(err)
	}
	defer fast.Close()
	for round := range rounds {
		for _, point := range points {
			if err := hub.Publish(testSample(point, fmt.Sprintf(`{"value":%d}`, round))); err != nil {
				t.Fatal(err)
			}
		}
		changes, err := fast.Drain()
		if err != nil || len(changes) != pointsCount || fast.Dropped() != 0 {
			t.Fatalf("fast subscriber at round %d: changes=%d dropped=%d error=%v", round, len(changes), fast.Dropped(), err)
		}
	}
	changes, err := slow.Drain()
	if err != nil || len(changes) != pointsCount || slow.Dropped() != pointsCount*(rounds-1) {
		t.Fatalf("slow subscriber: changes=%d dropped=%d error=%v", len(changes), slow.Dropped(), err)
	}
	for i, sample := range changes {
		if string(sample.Data) != fmt.Sprintf(`{"value":%d}`, rounds-1) || (i > 0 && sample.Sequence <= changes[i-1].Sequence) {
			t.Fatalf("unexpected slow subscriber result: %+v", sample)
		}
	}
}

func TestPendingBufferFitsTwoHundredLargeSamples(t *testing.T) {
	const count = 200
	hub, err := New(count, 64<<20, 64<<10, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	points := make([]Point, count)
	for i := range points {
		points[i] = Point{CollectionID: "machines", RecordID: fmt.Sprintf("point-%03d", i)}
	}
	sub, _, err := hub.Subscribe(points)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	value := `{"payload":"` + strings.Repeat("x", 16<<10) + `"}`
	for _, point := range points {
		if err := hub.Publish(testSample(point, value)); err != nil {
			t.Fatal(err)
		}
	}
	changes, err := sub.Drain()
	if err != nil || len(changes) != count || sub.Dropped() != 0 {
		t.Fatalf("expected %d changes without eviction, got %d (dropped %d): %v", count, len(changes), sub.Dropped(), err)
	}
}

func TestSlowSubscriberIsBounded(t *testing.T) {
	hub, err := New(200, 24, 20, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	a := Point{CollectionID: "machines", RecordID: "a"}
	b := Point{CollectionID: "machines", RecordID: "b"}
	sub, _, err := hub.Subscribe([]Point{a, b})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	for _, sample := range []Sample{testSample(a, `{"value":123}`), testSample(b, `{"value":456}`)} {
		if err := hub.Publish(sample); err != nil {
			t.Fatal(err)
		}
	}
	changes, err := sub.Drain()
	if err != nil || len(changes) != 1 || changes[0].Point != b || sub.Dropped() != 1 {
		t.Fatalf("unexpected changes=%v dropped=%d error=%v", changes, sub.Dropped(), err)
	}
}
