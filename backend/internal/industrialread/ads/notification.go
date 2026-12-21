package ads

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

const MaxCycleMs = 60000

// All registration and queue access is serialized by the session gate. A slow
// consumer never holds the connection while writing to the Stream.
type Subscription struct {
	s            *Session
	points       []Point
	ticks        uint32
	symbolic     bool
	active       map[string]uint32
	pending      []Event
	pendingBytes int
	overflow     bool
	check, retry time.Time
	stopped      uint16
}
type Event struct {
	ID         string
	Value      any
	SampleTime int64
}
type registration struct {
	watch         *Subscription
	point         Point
	group, offset uint32
}
type sample struct {
	handle uint32
	data   []byte
	at     int64
}

func (s *Session) Subscribe(ctx context.Context, points []Point, ms int) (*Subscription, error) {
	if len(points) == 0 || len(points) > MaxPoints || ms < 100 || ms > MaxCycleMs {
		return nil, fmt.Errorf("invalid ADS subscription")
	}
	w := &Subscription{s: s, points: points, ticks: uint32(ms) * 10000, active: make(map[string]uint32)}
	for _, p := range points {
		if err := ValidatePoint(p); err != nil {
			return nil, err
		}
		w.symbolic = w.symbolic || strings.HasPrefix(p.Address, "symbol:")
	}
	if err := s.runWatch(ctx, w.refresh); err != nil {
		return nil, err
	}
	return w, nil
}

func (w *Subscription) Close() {
	s := w.s
	s.gate <- struct{}{}
	defer func() { <-s.gate }()
	if len(w.active) > 0 {
		s.deadline = time.Now().Add(maxWatchOperation)
		s.conn.SetDeadline(s.deadline)
		if err := s.unsubscribe(w); err != nil {
			s.drop()
		}
	}
}

func (w *Subscription) refresh() error {
	s := w.s
	state, err := s.state()
	if err != nil {
		return err
	}
	if state != adsRun {
		if err := s.reset(); err != nil {
			return err
		}
		if w.stopped != state || w.check.IsZero() {
			w.pending = nil
			w.pendingBytes = 0
			for _, p := range w.points {
				w.enqueue(p.ID, Bad(fmt.Sprintf("BadADSState(%d)", state)), 0)
			}
		}
		w.stopped = state
		w.check = time.Now().Add(time.Second)
		return nil
	}
	w.stopped = 0
	s.trimCache()
	if w.symbolic {
		if err := w.guard(); err != nil {
			return err
		}
		if s.version == "" {
			if err := s.initVersion(); err != nil {
				return err
			}
		}
		for i := 0; i < len(w.points); i += chunkSize {
			if err := s.resolve(w.points[i:min(i+chunkSize, len(w.points))]); err != nil {
				return err
			}
		}
		// Runtimes without an online-change counter revalidate metadata on heartbeat.
		for _, p := range w.points {
			if h, ok := w.active[p.ID]; ok {
				_, off, bad := s.location(p)
				if bad != "" || s.notifications[h].offset != off {
					if err := s.unsubscribe(w); err != nil {
						return err
					}
					break
				}
			}
		}
		if err := s.releaseRetired(); err != nil {
			return err
		}
	}
	if time.Now().After(w.retry) {
		if err := w.register(); err != nil {
			return err
		}
		w.retry = time.Now().Add(retryInterval)
	}
	w.check = time.Now().Add(time.Second)
	return nil
}

func (w *Subscription) guard() error {
	s := w.s
	if !w.symbolic || s.version == "" {
		return nil
	}
	headers, size := s.guards()
	status, data, err := s.read(headers, size)
	if err != nil {
		return err
	}
	if !allOK(status) || string(data) != s.version {
		return s.reset()
	}
	return nil
}

// Next also drives idle reads. Yield the gate periodically so another watch,
// probe or poll can use the same AMS port even when the PLC is quiet.
func (w *Subscription) Next(ctx context.Context) ([]Event, error) {
	s := w.s
	for ctx.Err() == nil {
		var out []Event
		var overflow bool
		err := s.runWatch(ctx, func() error {
			if w.overflow {
				overflow = true
				return nil
			}
			if len(w.pending) == 0 && time.Now().Before(w.check) {
				if err := s.waitNotification(); err != nil {
					return err
				}
			}
			// Without an online-change counter, verify the declared metadata
			// before delivering a batch even between heartbeat checks.
			if !time.Now().Before(w.check) || w.symbolic && s.counterSize == 0 && len(w.pending) > 0 && w.stopped == 0 {
				if err := w.refresh(); err != nil {
					return err
				}
			}
			if len(w.pending) > 0 && w.stopped == 0 {
				if err := w.guard(); err != nil {
					return err
				}
			}
			overflow = w.overflow
			out, w.pending = w.pending, nil
			w.pendingBytes = 0
			return nil
		})
		if err != nil {
			return nil, err
		}
		if overflow {
			return nil, fmt.Errorf("ADS notification queue full")
		}
		if len(out) > 0 {
			return out, nil
		}
	}
	return nil, ctx.Err()
}

func (s *Session) waitNotification() error {
	var first [1]byte
	until := time.Now().Add(25 * time.Millisecond)
	if until.After(s.deadline) {
		until = s.deadline
	}
	if err := s.conn.SetReadDeadline(until); err != nil {
		return err
	}
	_, err := io.ReadFull(s.conn, first[:])
	if e := s.conn.SetReadDeadline(s.requestDeadline()); e != nil {
		return e
	}
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return nil
	}
	if err != nil {
		return err
	}
	resp, err := s.frame(io.MultiReader(bytes.NewReader(first[:]), s.conn), 0)
	if err != nil {
		return err
	}
	if binary.LittleEndian.Uint16(resp[16:]) != 8 {
		return fmt.Errorf("unexpected ADS response")
	}
	return s.dispatch(resp[32:])
}

func (w *Subscription) resetPending() {
	w.pending = nil
	w.pendingBytes = 0
	w.check, w.retry = time.Time{}, time.Time{}
}

// Bound both event count and decoded payload. A saturated Stream fails
// independently after the current frame, leaving other Streams synchronized.
const maxPending = 16 * MaxPoints

func (w *Subscription) enqueue(id string, value any, at int64) {
	if w.overflow {
		return
	}
	if str, ok := value.(string); ok {
		w.pendingBytes += len(str)
	}
	if len(w.pending) >= maxPending || w.pendingBytes > 2<<20 {
		w.overflow = true
		w.pending = nil
		return
	}
	w.pending = append(w.pending, Event{id, value, at})
}

func (r registration) deliver(raw []byte, at int64) {
	w := r.watch
	if w.overflow {
		return
	}
	// TwinCAT can terminate an invalidated symbol with a zero-byte sample.
	if len(raw) == 0 {
		delete(w.s.notifications, w.active[r.point.ID])
		delete(w.active, r.point.ID)
		w.s.invalidate(r.point, r.offset)
		w.retry = time.Now().Add(retryInterval)
		w.enqueue(r.point.ID, rejected(0x711), at)
		return
	}
	v, err := decode(r.point, raw)
	if err != nil {
		v = Bad("BadDecodingError")
	}
	w.enqueue(r.point.ID, v, at)
}

func (s *Session) dispatch(b []byte) error {
	le := binary.LittleEndian
	invalid := errors.New("invalid ADS notification stream")
	if len(b) < 8 || int(le.Uint32(b)) != len(b)-4 && int(le.Uint32(b)) != len(b) {
		return invalid
	}
	stamps := le.Uint32(b[4:])
	b = b[8:]
	for ; stamps > 0; stamps-- {
		if len(b) < 12 {
			return invalid
		}
		at := notificationTime(le.Uint64(b))
		count := le.Uint32(b[8:])
		b = b[12:]
		for ; count > 0; count-- {
			if len(b) < 8 {
				return invalid
			}
			h, n := le.Uint32(b), int(le.Uint32(b[4:]))
			b = b[8:]
			if n > len(b) {
				return invalid
			}
			if r, ok := s.notifications[h]; ok {
				r.deliver(b[:n], at)
			} else if s.adding {
				// An initial notification may precede the Add response.
				if len(s.early) >= MaxPoints || n > 1024 {
					return invalid
				}
				s.early = append(s.early, sample{h, bytes.Clone(b[:n]), at})
			}
			b = b[n:]
		}
	}
	if len(b) != 0 {
		return invalid
	}
	return nil
}

// Each ADS timestamp covers an entire set of samples. Keep acquisition
// time separate from delivery time when the PLC buffers multiple cycles.
func notificationTime(ticks uint64) int64 {
	const epochMillis = 11644473600000 // FILETIME starts in 1601, in 100 ns ticks.
	ms := int64(ticks/10000) - epochMillis
	if ms <= 0 || ms > 253402300799999 {
		return 0
	} // outside positive Unix time through year 9999
	return ms
}
