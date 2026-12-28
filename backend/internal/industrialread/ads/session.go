package ads

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"strings"
	"time"
)

const adsRun = 5

// A session owns one AMS connection. Requests and their responses (including
// cleanup) are serialized so concurrent Streams cannot consume each other's frames.
type Session struct {
	*Driver
	addr                                    string
	gate                                    chan struct{}
	conn                                    net.Conn
	closed                                  bool
	invoke                                  uint32
	cache                                   map[string]binding
	retired                                 []byte
	counter                                 uint32
	counterSize                             int
	version                                 string
	notifications                           map[uint32]registration
	adding                                  bool
	singleAdd, singleDelete                 bool
	singleLookup, singleRead, singleRelease bool
	early                                   []sample
	deadline                                time.Time
	done                                    <-chan struct{}
}

type binding struct {
	handle  uint32
	kind    string
	size    int
	failure Bad
	retry   time.Time
}

func (d *Driver) Session(addr string) *Session {
	return &Session{Driver: d, addr: addr, gate: make(chan struct{}, 1), cache: make(map[string]binding)}
}

func (s *Session) next() uint32 { s.invoke++; return s.invoke }

const maxWatchOperation = 10 * time.Second

func (s *Session) timeout() time.Duration {
	if ms := s.options.OperationTimeoutMs; ms > 0 {
		return time.Duration(ms) * time.Millisecond
	}
	return maxWatchOperation
}
func (s *Session) requestDeadline() time.Time {
	if d := time.Now().Add(s.timeout()); d.Before(s.deadline) {
		return d
	}
	return s.deadline
}

func (s *Session) run(ctx context.Context, f func() error) error {
	return s.runBounded(ctx, s.timeout(), f)
}

// A notification watch may require hundreds of individual commands on an
// older runtime. Cap the entire operation as well as each wire round-trip.
func (s *Session) runWatch(ctx context.Context, f func() error) error {
	return s.runBounded(ctx, maxWatchOperation, f)
}
func (s *Session) runBounded(ctx context.Context, limit time.Duration, f func() error) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	select {
	case s.gate <- struct{}{}:
		defer func() { <-s.gate }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if s.closed {
		return net.ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.conn == nil {
		c, err := (&net.Dialer{Timeout: s.timeout()}).DialContext(ctx, "tcp", s.addr)
		if err != nil {
			return err
		}
		s.conn = c
	}
	deadline, _ := ctx.Deadline()
	s.deadline = deadline
	c := s.conn
	if err := c.SetDeadline(deadline); err != nil {
		s.drop()
		return err
	}
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { c.SetDeadline(time.Now()); close(done) })
	s.done = ctx.Done()
	err := f()
	s.done = nil
	if !stop() {
		<-done
	}
	if err != nil {
		s.drop()
	}
	return err
}

func (s *Session) drop() {
	for _, r := range s.notifications {
		clear(r.watch.active)
		r.watch.resetPending()
	}
	clear(s.notifications)
	s.singleAdd, s.singleDelete = false, false
	s.singleLookup, s.singleRead, s.singleRelease = false, false, false
	if s.conn != nil {
		s.conn.Close()
		s.conn = nil
	}
	clear(s.cache)
	s.retired = nil
	s.counter, s.counterSize, s.version = 0, 0, ""
}

func (s *Session) Close() {
	s.gate <- struct{}{}
	defer func() { <-s.gate }()
	s.closed = true
	if s.conn != nil {
		s.deadline = time.Now().Add(time.Second)
		s.conn.SetDeadline(s.deadline)
		_ = s.reset()
		s.drop()
	}
}

func (s *Session) state() (uint16, error) {
	data, err := s.request(4, nil, 4)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint16(data), nil
}

// Release in bounded chunks. A failed cleanup poisons the connection, never
// the values from a previously completed poll.
func (s *Session) reset() error {
	if err := s.unsubscribe(nil); err != nil {
		return err
	}
	if s.counterSize > 0 {
		s.retired = append(s.retired, words(s.counter)...)
	}
	for _, b := range s.cache {
		if b.failure == "" {
			s.retired = append(s.retired, words(b.handle)...)
		}
	}
	clear(s.cache)
	s.counter, s.counterSize, s.version = 0, 0, ""
	return s.releaseRetired()
}

func (s *Session) releaseRetired() error {
	handles := s.retired
	s.retired = nil
	for len(handles) > 0 {
		n := min(4*chunkSize, len(handles))
		if err := s.releaseBatch(handles[:n]); err != nil {
			return err
		}
		handles = handles[n:]
	}
	return nil
}

// Reconfiguration must not release handles backing live notifications.
// Bound the inactive portion without forcing every watch to resubscribe.
func (s *Session) trimCache() {
	if len(s.cache) <= 4*MaxPoints+len(s.notifications) {
		return
	}
	pinned := make(map[string]bool, len(s.notifications))
	for _, r := range s.notifications {
		if name, ok := strings.CutPrefix(r.point.Address, "symbol:"); ok {
			pinned[name] = true
		}
	}
	for name, b := range s.cache {
		if pinned[name] {
			continue
		}
		if b.failure == "" {
			s.retired = append(s.retired, words(b.handle)...)
		}
		delete(s.cache, name)
	}
}

// ReadState is independent of the symbol table (STOP can still return values).
func (s *Session) Poll(ctx context.Context, points []Point) (map[string]any, error) {
	if len(points) == 0 || len(points) > MaxPoints {
		return nil, fmt.Errorf("invalid ADS batch")
	}
	for _, p := range points {
		if err := ValidatePoint(p); err != nil {
			return nil, err
		}
	}
	values := make(map[string]any, len(points))
	err := s.run(ctx, func() error {
		state, err := s.state()
		if err != nil {
			return err
		}
		if state != adsRun {
			for _, p := range points {
				values["ads:"+p.ID] = Bad(fmt.Sprintf("BadADSState(%d)", state))
			}
			if err := s.reset(); err != nil {
				s.drop()
			}
			return nil
		}
		s.trimCache()
		for i := 0; i < len(points); i += chunkSize {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := s.chunk(points[i:min(i+chunkSize, len(points))], values, true); err != nil {
				return err
			}
		}
		if err := s.releaseRetired(); err != nil {
			s.drop()
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return values, nil
}
