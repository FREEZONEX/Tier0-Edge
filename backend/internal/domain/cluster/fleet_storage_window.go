package cluster

import (
	"sync"
	"time"
)

const (
	storageWindowMax          = 6
	storageWindowCenters      = 16
	storageWindowMinLoaded    = 250 * time.Millisecond
	storageWindowProbeLoaded  = 500 * time.Millisecond
	storageWindowCooldown     = 15 * time.Second
	storageWindowRequiredGain = 1.08
)

type storageWindowCongestion uint8

const (
	storageWindowNormal storageWindowCongestion = iota
	storageWindowBusy                           // Authenticated BUSY / HTTP 429, not a business rejection.
	storageWindowTimeout
	storageWindowDisconnected
)

type storageWindowSample struct {
	At               time.Time
	StartedAt        time.Time // Optional: reject feedback from a superseded window generation.
	Window           int
	LoadedFor        time.Duration
	AckedItems       int64
	AckedBytes       int64
	MeanReceiptDelay time.Duration
	Backlogged       bool
	Saturated        bool
	Congestion       storageWindowCongestion
	TransportOK      bool // An authenticated response, even without a durable throughput sample.
}

// One controller belongs to one Service. It only changes the ceiling for new
// dispatches; the scheduler owns byte budgets, parent order and all live work.
// LoadedFor is non-overlapping loaded wall time, including the local ACK work
// that holds the lease. Never sum overlapping requests' durations here, or use
// Center receipts as AckedItems before their durable Edge completion.
type storageWindowController struct {
	mu      sync.Mutex
	centers map[string]*storageWindowState
}

type storageWindowState struct {
	limit         int
	bootstrapped  bool
	changedAt     time.Time
	lastSampleAt  time.Time
	lastSignalAt  time.Time
	lastSeenAt    time.Time
	cooldownUntil time.Time
	timeouts      int
	stable        int
	slow          int
	baseline      storageWindowMeasure
	probe         *storageWindowProbe
}

type storageWindowMeasure struct {
	items, bytes, loaded float64
	delay                float64
}

type storageWindowProbe struct {
	previous  int
	reference storageWindowMeasure
	measured  storageWindowMeasure
	samples   int
}

func (c *storageWindowController) Limit(key string, now time.Time) int {
	if key == "" {
		return 1
	}
	if now.IsZero() {
		now = time.Now()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state(key, now).limit
}

// Congestion signals can carry zero duration and arrive immediately. Normal
// learning is only for fully acknowledged leases. A zero-duration TransportOK
// resets the timeout streak without crediting any unacknowledged work.
func (c *storageWindowController) Observe(key string, sample storageWindowSample) int {
	if key == "" {
		return 1
	}
	if sample.At.IsZero() {
		sample.At = time.Now()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.state(key, sample.At)
	if sample.Congestion > storageWindowDisconnected {
		return s.limit
	}
	if !sample.At.Before(s.lastSignalAt) {
		switch sample.Congestion {
		case storageWindowBusy:
			s.lastSignalAt = sample.At
			s.reduce(sample.At, max(1, s.limit/2))
			return s.limit
		case storageWindowDisconnected:
			// Cap new sends before the first retry. Do not raise a window
			// already reduced to one or interrupt existing page leases.
			s.lastSignalAt = sample.At
			s.reduce(sample.At, min(2, s.limit))
			return s.limit
		case storageWindowTimeout:
			s.lastSignalAt = sample.At
			s.timeouts++
			s.stable = 0
			if s.timeouts >= 2 {
				s.reduce(sample.At, max(1, s.limit/2))
			}
			return s.limit
		default:
			// A durable ACK can arrive after a newer transport failure.
			// The response itself was observed at the point of receipt.
			if sample.TransportOK {
				s.lastSignalAt, s.timeouts = sample.At, 0
			}
		}
	} else if sample.Congestion != storageWindowNormal {
		return s.limit
	}
	if sample.Window != s.limit || !sample.At.After(s.lastSampleAt) || sample.At.Before(s.changedAt) ||
		(!sample.StartedAt.IsZero() && (sample.StartedAt.Before(s.changedAt) || sample.StartedAt.After(sample.At))) ||
		sample.AckedItems <= 0 || sample.AckedBytes < 0 || sample.LoadedFor < storageWindowMinLoaded || sample.MeanReceiptDelay < 0 {
		return s.limit
	}
	s.lastSampleAt = sample.At
	m := storageWindowMeasure{float64(sample.AckedItems), float64(sample.AckedBytes), float64(sample.LoadedFor), float64(sample.MeanReceiptDelay)}
	if !sample.Saturated {
		// A partially occupied window cannot prove or negate a probe.
		s.stable, s.slow = 0, 0
		return s.limit
	}
	if s.probe != nil {
		p := s.probe
		if !p.reference.comparable(m) {
			// A changed payload population needs a fresh same-window baseline.
			// Neither credit a gain nor infer congestion from incomparable work.
			s.probe, s.baseline, s.stable = nil, m, 1
			return s.limit
		}
		p.measured.add(m)
		p.samples++
		if p.measured.loaded < float64(storageWindowProbeLoaded) {
			return s.limit
		}
		gain := p.measured.gain(p.reference)
		latencyLost := p.reference.delay > 0 && p.measured.delay > max(p.reference.delay*1.5, p.reference.delay+float64(25*time.Millisecond))
		switch {
		case gain >= storageWindowRequiredGain && (!latencyLost || gain >= 1.15):
			s.probe, s.baseline, s.stable = nil, p.measured, 1
		case gain <= 0.93 || latencyLost || p.samples >= 2:
			s.reduce(sample.At, p.previous)
		default:
			// One inconclusive loaded lease is not enough to oscillate.
		}
		return s.limit
	}
	if s.baseline.loaded > 0 && s.baseline.comparable(m) && m.slowerThan(s.baseline) && m.gain(s.baseline) <= 1.03 {
		// Keep the recent healthy baseline through the first spike. Absorbing
		// it would hide a second sustained slowdown at an established window.
		s.slow++
		s.stable = 0
		if s.slow >= 2 {
			s.reduce(sample.At, max(1, s.limit/2))
		}
		return s.limit
	}
	s.slow = 0
	if s.baseline.loaded == 0 || !s.baseline.comparable(m) {
		s.baseline, s.stable = m, 1
	} else {
		s.baseline.add(m)
		s.baseline.items, s.baseline.bytes, s.baseline.loaded = s.baseline.items/2, s.baseline.bytes/2, s.baseline.loaded/2
		s.stable = min(2, s.stable+1)
	}
	if !sample.Backlogged || sample.At.Before(s.cooldownUntil) || s.limit >= storageWindowMax {
		return s.limit
	}
	if !s.bootstrapped || s.stable >= 2 {
		s.bootstrapped = true
		s.probe = &storageWindowProbe{previous: s.limit, reference: s.baseline}
		s.limit++
		s.changedAt, s.stable = sample.At, 0
	}
	return s.limit
}

func (c *storageWindowController) state(key string, now time.Time) *storageWindowState {
	if s := c.centers[key]; s != nil {
		if now.After(s.lastSeenAt) {
			s.lastSeenAt = now
		}
		return s
	}
	if c.centers == nil {
		c.centers = make(map[string]*storageWindowState)
	}
	if len(c.centers) >= storageWindowCenters {
		oldest := ""
		for k, s := range c.centers {
			if oldest == "" || s.lastSeenAt.Before(c.centers[oldest].lastSeenAt) {
				oldest = k
			}
		}
		delete(c.centers, oldest)
	}
	s := &storageWindowState{limit: collectionStorageWindowBatchSize, lastSeenAt: now}
	c.centers[key] = s
	return s
}

func (s *storageWindowState) reduce(at time.Time, limit int) {
	s.limit, s.changedAt = max(1, min(limit, storageWindowMax)), at
	s.cooldownUntil = at.Add(storageWindowCooldown)
	s.timeouts, s.stable, s.slow, s.bootstrapped = 0, 0, 0, true
	s.probe, s.baseline = nil, storageWindowMeasure{}
}

func (m storageWindowMeasure) comparable(other storageWindowMeasure) bool {
	// Very different lease populations have different fixed-cost amortization.
	// They need a fresh baseline even when their per-item density is identical.
	items := other.items / m.items
	if items < 0.25 || items > 4 {
		return false
	}
	if m.bytes == 0 || other.bytes == 0 {
		return m.bytes == other.bytes
	}
	ratio := (other.bytes / other.items) / (m.bytes / m.items)
	return ratio >= 0.8 && ratio <= 1.25
}

func (m storageWindowMeasure) slowerThan(reference storageWindowMeasure) bool {
	return reference.delay > 0 && m.delay > max(reference.delay*1.5, reference.delay+float64(25*time.Millisecond))
}

func (m storageWindowMeasure) gain(reference storageWindowMeasure) float64 {
	ratio := (m.items / m.loaded) / (reference.items / reference.loaded)
	if m.bytes > 0 && reference.bytes > 0 {
		ratio = min(ratio, (m.bytes/m.loaded)/(reference.bytes/reference.loaded))
	}
	return ratio
}

func (m *storageWindowMeasure) add(other storageWindowMeasure) {
	if other.delay > 0 {
		if m.delay > 0 {
			m.delay = (m.delay*m.loaded + other.delay*other.loaded) / (m.loaded + other.loaded)
		} else {
			m.delay = other.delay
		}
	}
	m.items += other.items
	m.bytes += other.bytes
	m.loaded += other.loaded
}
