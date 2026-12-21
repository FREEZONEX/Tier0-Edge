package samplestream

import (
	"sync"
	"sync/atomic"

	"github.com/zeromicro/go-zero/core/metric"
)

const dispatcherMaxBytes = 64 << 20

var dispatcherEvents = metric.NewCounterVec(&metric.CounterVecOpts{
	Namespace: "tier0", Subsystem: "sample_realtime", Name: "dispatcher_total",
	Help: "Realtime Sample dispatcher outcomes", Labels: []string{"result"},
})

type Dispatcher struct {
	hub       *Hub
	capacity  int
	mu        sync.Mutex
	pending   map[Point]Sample
	order     []Point
	head      int
	bytes     int
	wake      chan struct{}
	stop      chan struct{}
	done      chan struct{}
	closed    bool
	dropped   atomic.Uint64
	coalesced atomic.Uint64
}

func NewDispatcher(hub *Hub, capacity int) (*Dispatcher, error) {
	if hub == nil || capacity < 1 {
		return nil, ErrInvalid
	}
	d := &Dispatcher{hub: hub, capacity: capacity, pending: make(map[Point]Sample), order: make([]Point, capacity), wake: make(chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{})}
	go d.run()
	return d, nil
}

func (d *Dispatcher) drop(reason string) {
	d.dropped.Add(1)
	dispatcherEvents.Inc(reason)
}

func (d *Dispatcher) Offer(sample Sample) bool {
	if !validPoint(sample.Point) || len(sample.Data) == 0 || len(sample.Data) > d.hub.maxSample {
		d.drop("invalid")
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		d.drop("closed")
		return false
	}
	previous, exists := d.pending[sample.Point]
	nextBytes := d.bytes + len(sample.Data)
	if exists {
		nextBytes -= len(previous.Data)
	}
	if (!exists && len(d.pending) >= d.capacity) || nextBytes > dispatcherMaxBytes {
		d.drop("capacity")
		return false
	}
	if exists {
		d.coalesced.Add(1)
		dispatcherEvents.Inc("coalesced")
	} else {
		d.order[(d.head+len(d.pending))%d.capacity] = sample.Point
	}
	d.pending[sample.Point] = copySample(sample)
	d.bytes = nextBytes
	select {
	case d.wake <- struct{}{}:
	default:
	}
	return true
}

func (d *Dispatcher) Dropped() uint64   { return d.dropped.Load() }
func (d *Dispatcher) Coalesced() uint64 { return d.coalesced.Load() }
func (d *Dispatcher) RecordDrop()       { d.drop("upstream") }

func (d *Dispatcher) run() {
	defer close(d.done)
	for {
		select {
		case <-d.stop:
			return
		case <-d.wake:
		}
		for {
			d.mu.Lock()
			if d.closed || len(d.pending) == 0 {
				d.mu.Unlock()
				break
			}
			point := d.order[d.head]
			d.order[d.head] = Point{}
			d.head = (d.head + 1) % d.capacity
			sample := d.pending[point]
			delete(d.pending, point)
			d.bytes -= len(sample.Data)
			d.mu.Unlock()
			if d.hub.Publish(sample) != nil {
				d.drop("invalid")
			}
		}
	}
}

func (d *Dispatcher) Close() {
	d.mu.Lock()
	if !d.closed {
		d.closed = true
		if count := len(d.pending); count > 0 {
			d.dropped.Add(uint64(count))
			dispatcherEvents.Add(float64(count), "shutdown")
		}
		clear(d.pending)
		d.bytes = 0
		close(d.stop)
	}
	d.mu.Unlock()
	<-d.done
}
