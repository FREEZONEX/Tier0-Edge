package samplestream

import (
	"container/list"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"sync"
	"time"
)

var ErrInvalid = errors.New("invalid sample stream input")
var ErrClosed = errors.New("sample stream closed")

const maxPendingBytes = 4 << 20

type Point struct {
	CollectionID string `json:"collectionId"`
	RecordID     string `json:"recordId"`
}

type Sample struct {
	Point
	Data           json.RawMessage `json:"data"`
	Time           int64           `json:"time"`
	ReceivedAt     int64           `json:"receivedAt"`
	Quality        string          `json:"quality"`
	SourceID       string          `json:"-"`
	StreamID       string          `json:"-"`
	BindingID      string          `json:"-"`
	StreamEpoch    string          `json:"streamEpoch"`
	Sequence       uint64          `json:"-"`
	RecordRevision int64           `json:"-"`
	RecordInstance string          `json:"-"`
}

type cachedSample struct {
	sample  Sample
	expires time.Time
	order   *list.Element
}

type Hub struct {
	mu          sync.Mutex
	epoch       string
	sequence    uint64
	maxPoints   int
	maxBytes    int
	maxSample   int
	ttl         time.Duration
	bytes       int
	latest      map[Point]cachedSample
	cacheOrder  list.List
	subscribers map[Point]map[*Subscription]struct{}
}

type Subscription struct {
	hub          *Hub
	points       map[Point]struct{}
	pending      map[Point]Sample
	pendingBytes int
	dropped      uint64
	notify       chan struct{}
	closed       bool
}

func New(maxPoints, maxBytes, maxSample int, ttl time.Duration) (*Hub, error) {
	if maxPoints < 1 || maxBytes < 1 || maxSample < 1 || maxSample > maxBytes || ttl <= 0 {
		return nil, ErrInvalid
	}
	var epoch [16]byte
	if _, err := rand.Read(epoch[:]); err != nil {
		return nil, err
	}
	return &Hub{epoch: hex.EncodeToString(epoch[:]), maxPoints: maxPoints, maxBytes: maxBytes, maxSample: maxSample, ttl: ttl, latest: make(map[Point]cachedSample), subscribers: make(map[Point]map[*Subscription]struct{})}, nil
}

func (h *Hub) SetTTL(ttl time.Duration) error {
	if h == nil || ttl <= 0 {
		return ErrInvalid
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for point, entry := range h.latest {
		entry.expires = entry.expires.Add(-h.ttl).Add(ttl)
		h.latest[point] = entry
	}
	h.ttl = ttl
	return nil
}

func validPoint(point Point) bool {
	return point.CollectionID != "" && len(point.CollectionID) <= 128 && point.RecordID != "" && len(point.RecordID) <= 128
}

func copySample(sample Sample) Sample {
	sample.Data = append(json.RawMessage(nil), sample.Data...)
	return sample
}

func (h *Hub) Publish(sample Sample) error {
	if !validPoint(sample.Point) || len(sample.Data) == 0 || len(sample.Data) > h.maxSample || !json.Valid(sample.Data) || sample.Time <= 0 || sample.ReceivedAt <= 0 || len(sample.Quality) > 64 {
		return ErrInvalid
	}
	now := time.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	if old, ok := h.latest[sample.Point]; ok && old.sample.RecordInstance == sample.RecordInstance && old.sample.RecordRevision > 0 && sample.RecordRevision > 0 && sample.RecordRevision < old.sample.RecordRevision {
		return nil
	}
	h.sequence++
	sample.StreamEpoch, sample.Sequence = h.epoch, h.sequence
	sample = copySample(sample)
	if old, ok := h.latest[sample.Point]; ok {
		h.bytes -= len(old.sample.Data)
		h.cacheOrder.Remove(old.order)
		delete(h.latest, sample.Point)
	}
	for len(h.latest) >= h.maxPoints || h.bytes+len(sample.Data) > h.maxBytes {
		oldest := h.cacheOrder.Front()
		if oldest == nil {
			return ErrInvalid
		}
		point := oldest.Value.(Point)
		h.bytes -= len(h.latest[point].sample.Data)
		delete(h.latest, point)
		h.cacheOrder.Remove(oldest)
	}
	h.latest[sample.Point] = cachedSample{sample: sample, expires: now.Add(h.ttl), order: h.cacheOrder.PushBack(sample.Point)}
	h.bytes += len(sample.Data)
	for sub := range h.subscribers[sample.Point] {
		if previous, exists := sub.pending[sample.Point]; exists {
			sub.pendingBytes -= len(previous.Data)
			delete(sub.pending, sample.Point)
			sub.dropped++
		}
		for sub.pendingBytes+len(sample.Data) > min(h.maxBytes, maxPendingBytes) {
			var oldest Point
			var oldestSeq uint64
			for key, pending := range sub.pending {
				if oldestSeq == 0 || pending.Sequence < oldestSeq {
					oldest, oldestSeq = key, pending.Sequence
				}
			}
			if oldestSeq == 0 {
				sub.dropped++
				break
			}
			sub.pendingBytes -= len(sub.pending[oldest].Data)
			delete(sub.pending, oldest)
			sub.dropped++
		}
		if sub.pendingBytes+len(sample.Data) > min(h.maxBytes, maxPendingBytes) {
			continue
		}
		sub.pending[sample.Point] = sample
		sub.pendingBytes += len(sample.Data)
		select {
		case sub.notify <- struct{}{}:
		default:
		}
	}
	return nil
}

func (h *Hub) Snapshot(points []Point) (map[Point]Sample, error) {
	if h == nil || len(points) == 0 || len(points) > h.maxPoints {
		return nil, ErrInvalid
	}
	seen := make(map[Point]struct{}, len(points))
	for _, point := range points {
		if !validPoint(point) {
			return nil, ErrInvalid
		}
		if _, exists := seen[point]; exists {
			return nil, ErrInvalid
		}
		seen[point] = struct{}{}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	snapshot := make(map[Point]Sample, len(points))
	for _, point := range points {
		if cached, ok := h.latest[point]; ok && now.Before(cached.expires) {
			snapshot[point] = copySample(cached.sample)
		}
	}
	return snapshot, nil
}

func (h *Hub) Subscribe(points []Point) (*Subscription, map[Point]Sample, error) {
	if len(points) == 0 || len(points) > h.maxPoints {
		return nil, nil, ErrInvalid
	}
	sub := &Subscription{hub: h, points: make(map[Point]struct{}, len(points)), pending: make(map[Point]Sample), notify: make(chan struct{}, 1)}
	for _, point := range points {
		if !validPoint(point) {
			return nil, nil, ErrInvalid
		}
		if _, exists := sub.points[point]; exists {
			return nil, nil, ErrInvalid
		}
		sub.points[point] = struct{}{}
	}
	now := time.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	snapshot := make(map[Point]Sample, len(points))
	for _, point := range points {
		if cached, ok := h.latest[point]; ok && now.Before(cached.expires) {
			snapshot[point] = copySample(cached.sample)
		}
	}
	for point := range sub.points {
		if h.subscribers[point] == nil {
			h.subscribers[point] = make(map[*Subscription]struct{})
		}
		h.subscribers[point][sub] = struct{}{}
	}
	return sub, snapshot, nil
}

func (s *Subscription) Replace(points []Point) (map[Point]Sample, error) {
	if len(points) > s.hub.maxPoints {
		return nil, ErrInvalid
	}
	next := make(map[Point]struct{}, len(points))
	for _, point := range points {
		if !validPoint(point) {
			return nil, ErrInvalid
		}
		if _, exists := next[point]; exists {
			return nil, ErrInvalid
		}
		next[point] = struct{}{}
	}
	s.hub.mu.Lock()
	defer s.hub.mu.Unlock()
	if s.closed {
		return nil, ErrClosed
	}
	snapshot := make(map[Point]Sample)
	now := time.Now()
	for point := range s.points {
		if _, keep := next[point]; keep {
			continue
		}
		delete(s.hub.subscribers[point], s)
		if len(s.hub.subscribers[point]) == 0 {
			delete(s.hub.subscribers, point)
		}
		if sample, ok := s.pending[point]; ok {
			s.pendingBytes -= len(sample.Data)
			delete(s.pending, point)
		}
	}
	for point := range next {
		if _, exists := s.points[point]; exists {
			continue
		}
		if s.hub.subscribers[point] == nil {
			s.hub.subscribers[point] = make(map[*Subscription]struct{})
		}
		s.hub.subscribers[point][s] = struct{}{}
		if cached, ok := s.hub.latest[point]; ok && now.Before(cached.expires) {
			snapshot[point] = copySample(cached.sample)
		}
	}
	s.points = next
	return snapshot, nil
}

func (s *Subscription) Notify() <-chan struct{} { return s.notify }

func (s *Subscription) Dropped() uint64 {
	s.hub.mu.Lock()
	defer s.hub.mu.Unlock()
	return s.dropped
}

func (s *Subscription) Drain() ([]Sample, error) {
	s.hub.mu.Lock()
	defer s.hub.mu.Unlock()
	if s.closed {
		return nil, ErrClosed
	}
	out := make([]Sample, 0, len(s.pending))
	for point, sample := range s.pending {
		out = append(out, copySample(sample))
		delete(s.pending, point)
	}
	s.pendingBytes = 0
	select {
	case <-s.notify:
	default:
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Sequence < out[j].Sequence })
	return out, nil
}

func (s *Subscription) Close() {
	s.hub.mu.Lock()
	defer s.hub.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	for point := range s.points {
		delete(s.hub.subscribers[point], s)
		if len(s.hub.subscribers[point]) == 0 {
			delete(s.hub.subscribers, point)
		}
	}
	close(s.notify)
}
