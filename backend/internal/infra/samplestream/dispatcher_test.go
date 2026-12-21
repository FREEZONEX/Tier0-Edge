package samplestream

import (
	"sync"
	"testing"
	"time"
)

func TestDispatcherCopiesSampleAndCloses(t *testing.T) {
	hub, err := New(200, 1<<20, 64<<10, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	point := Point{CollectionID: "machines", RecordID: "a"}
	sub, _, err := hub.Subscribe([]Point{point})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	d, err := NewDispatcher(hub, 2)
	if err != nil {
		t.Fatal(err)
	}
	sample := testSample(point, `{"value":1}`)
	if !d.Offer(sample) {
		t.Fatal("valid sample rejected")
	}
	for i := range sample.Data {
		sample.Data[i] = 'x'
	}
	select {
	case <-sub.Notify():
	case <-time.After(time.Second):
		t.Fatal("sample not delivered")
	}
	values, err := sub.Drain()
	if err != nil || len(values) != 1 || string(values[0].Data) != `{"value":1}` {
		t.Fatalf("sample mutated or missing: %+v %v", values, err)
	}
	d.Close()
	d.Close()
	if d.Offer(testSample(point, `{"value":2}`)) || d.Dropped() == 0 {
		t.Fatal("closed dispatcher accepted a sample")
	}
}

func TestDispatcherCoalescesBurstByPoint(t *testing.T) {
	hub, _ := New(200, 1<<20, 64<<10, time.Minute)
	point := Point{CollectionID: "machines", RecordID: "a"}
	sub, _, err := hub.Subscribe([]Point{point})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	d, err := NewDispatcher(hub, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	hub.mu.Lock()
	for i := 0; i < 100; i++ {
		if !d.Offer(testSample(point, `{"value":1}`)) {
			hub.mu.Unlock()
			t.Fatal("same point should be coalesced instead of filling the queue")
		}
	}
	hub.mu.Unlock()
	if d.Dropped() != 0 || d.Coalesced() == 0 {
		t.Fatalf("unexpected queue outcomes: dropped=%d coalesced=%d", d.Dropped(), d.Coalesced())
	}
	select {
	case <-sub.Notify():
	case <-time.After(time.Second):
		t.Fatal("sample not delivered")
	}
}

func TestDispatcherConcurrentCloseAndPublish(t *testing.T) {
	hub, _ := New(200, 1<<20, 64<<10, time.Minute)
	d, err := NewDispatcher(hub, 8)
	if err != nil {
		t.Fatal(err)
	}
	point := Point{CollectionID: "machines", RecordID: "a"}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			d.Offer(testSample(point, `{"value":1}`))
		}
	}()
	go func() { defer wg.Done(); d.Close() }()
	wg.Wait()
}
