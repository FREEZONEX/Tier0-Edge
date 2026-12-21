package sourceprotocol

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"backend/internal/domain/sourcestream"
	"github.com/stretchr/testify/require"
)

// fakeS7Transport scripts one controller.
type fakeS7Transport struct {
	mu       sync.Mutex
	memory   map[int]byte
	reads    int
	writes   int
	closed   int
	readErr  error
	writeErr error
	status   error
	lastArea string
}

func newFakeS7() *fakeS7Transport { return &fakeS7Transport{memory: map[int]byte{}} }

func (f *fakeS7Transport) Read(area string, dbNumber, start, size int) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	f.lastArea = area
	if f.readErr != nil {
		return nil, f.readErr
	}
	out := make([]byte, size)
	for i := 0; i < size; i++ {
		out[i] = f.memory[start+i]
	}
	return out, nil
}

func (f *fakeS7Transport) Write(area string, dbNumber, start int, data []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes++
	f.lastArea = area
	if f.writeErr != nil {
		return f.writeErr
	}
	for i, b := range data {
		f.memory[start+i] = b
	}
	return nil
}

func (f *fakeS7Transport) Status() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status
}

func (f *fakeS7Transport) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed++
	return nil
}

// s7Fixture builds a handler whose Source uses one fake controller.
func s7Fixture(t *testing.T, points []sourcestream.S7Point) (*s7Handler, *fakeS7Transport, wireRequest) {
	t.Helper()
	handler := &s7Handler{conns: map[int64]*s7Connection{}}
	fake := newFakeS7()
	handler.conns[7] = &s7Connection{address: "127.0.0.1:102", transport: fake}
	request := wireRequest{
		SourceID: 7,
		Definition: sourcestream.SourceDefinition{
			Name: "S7 fixture", Protocol: sourcestream.S7, Endpoint: "s7://127.0.0.1:102", RuntimeLocation: "local",
			S7: &sourcestream.S7Options{Rack: 0, Slot: 1, Points: points},
		},
	}
	return handler, fake, request
}

func TestS7AddressDefaultsPort(t *testing.T) {
	address, err := s7Address("s7://10.0.0.5")
	require.NoError(t, err)
	require.Equal(t, "10.0.0.5:102", address)
	address, err = s7Address("s7://10.0.0.5:1102")
	require.NoError(t, err)
	require.Equal(t, "10.0.0.5:1102", address)
	_, err = s7Address("s7://")
	require.Error(t, err)
}

func TestS7NativeResourceModels(t *testing.T) {
	read := s7NativeResource(sourcestream.S7Point{ID: "level", Area: "db", DBNumber: 1, Start: 0, Size: 4, DataType: "float32"})
	require.Equal(t, "s7:level", read.ID)
	require.Equal(t, []sourcestream.AccessModel{sourcestream.Publish, sourcestream.RequestReply}, read.Models)
	require.Equal(t, 1, read.Metadata["dbNumber"])

	writable := s7NativeResource(sourcestream.S7Point{ID: "setpoint", Area: "merker", Start: 8, Size: 2, DataType: "int16", Writable: true, Unit: "bar"})
	require.Contains(t, writable.Models, sourcestream.Subscribe)
	require.Equal(t, "bar", writable.Metadata["unit"])
	require.NotContains(t, writable.Metadata, "dbNumber")
}

func TestS7DecodePoint(t *testing.T) {
	buf4 := make([]byte, 4)
	binary.BigEndian.PutUint32(buf4, math.Float32bits(21.5))
	value, err := decodeS7Point(sourcestream.S7Point{ID: "t", Size: 4, DataType: "float32"}, buf4)
	require.NoError(t, err)
	require.Equal(t, 21.5, value)

	buf8 := make([]byte, 8)
	binary.BigEndian.PutUint64(buf8, math.Float64bits(-1.25))
	value, err = decodeS7Point(sourcestream.S7Point{ID: "d", Size: 8, DataType: "float64"}, buf8)
	require.NoError(t, err)
	require.Equal(t, -1.25, value)

	value, err = decodeS7Point(sourcestream.S7Point{ID: "b", Size: 1, DataType: "bool"}, []byte{1})
	require.NoError(t, err)
	require.Equal(t, true, value)

	value, err = decodeS7Point(sourcestream.S7Point{ID: "s", Size: 1, DataType: "int16"}, []byte{0xFF, 0xFE})
	require.NoError(t, err)
	require.Equal(t, int64(-2), value)

	value, err = decodeS7Point(sourcestream.S7Point{ID: "text", Size: 8, DataType: "string"}, []byte("ab\x00\x00\x00\x00\x00\x00"))
	require.NoError(t, err)
	require.Equal(t, "ab", value)

	_, err = decodeS7Point(sourcestream.S7Point{ID: "short", Size: 4, DataType: "int32"}, []byte{1})
	require.Error(t, err)
	_, err = decodeS7Point(sourcestream.S7Point{ID: "bad", Size: 4, DataType: "decimal"}, buf4)
	require.Error(t, err)
}

func TestS7EncodePoint(t *testing.T) {
	raw, err := encodeS7Point(sourcestream.S7Point{ID: "f", Size: 4, DataType: "float32"}, float64(3.5))
	require.NoError(t, err)
	require.Equal(t, math.Float32bits(3.5), binary.BigEndian.Uint32(raw))

	raw, err = encodeS7Point(sourcestream.S7Point{ID: "i", Size: 2, DataType: "int16"}, float64(-2))
	require.NoError(t, err)
	require.Equal(t, []byte{0xFF, 0xFE}, raw)

	raw, err = encodeS7Point(sourcestream.S7Point{ID: "b", Size: 1, DataType: "bool"}, true)
	require.NoError(t, err)
	require.Equal(t, []byte{1}, raw)

	raw, err = encodeS7Point(sourcestream.S7Point{ID: "s", Size: 4, DataType: "string"}, "ab")
	require.NoError(t, err)
	require.Equal(t, []byte("ab\x00\x00"), raw)

	// Type and range mismatches fail instead of being coerced.
	_, err = encodeS7Point(sourcestream.S7Point{ID: "f", Size: 4, DataType: "float32"}, "3.5")
	require.Error(t, err)
	_, err = encodeS7Point(sourcestream.S7Point{ID: "u", Size: 1, DataType: "byte"}, float64(300))
	require.Error(t, err)
	_, err = encodeS7Point(sourcestream.S7Point{ID: "s", Size: 2, DataType: "string"}, "abcd")
	require.Error(t, err)
}

func TestS7ProbeAndInvoke(t *testing.T) {
	handler, fake, request := s7Fixture(t, []sourcestream.S7Point{
		{ID: "level", Area: "db", DBNumber: 1, Start: 0, Size: 4, DataType: "float32"},
		{ID: "setpoint", Area: "db", DBNumber: 1, Start: 4, Size: 4, DataType: "float32", Writable: true},
		{ID: "locked", Area: "merker", Start: 0, Size: 1, DataType: "bool"},
	})
	ctx := context.Background()
	require.NoError(t, handler.Probe(ctx, request))

	binary.BigEndian.PutUint32([]byte{0, 0, 0, 0}, 0)
	fake.memory[0], fake.memory[1], fake.memory[2], fake.memory[3] = 0x41, 0xA0, 0x00, 0x00
	value, err := handler.Invoke(ctx, request, "s7:level", map[string]any{"operation": "read"})
	require.NoError(t, err)
	require.Equal(t, 20.0, value)
	require.Equal(t, "db", fake.lastArea)

	_, err = handler.Invoke(ctx, request, "s7:setpoint", map[string]any{"operation": "write", "value": float64(12.5)})
	require.NoError(t, err)
	require.Equal(t, 1, fake.writes)
	readBack, err := handler.Invoke(ctx, request, "s7:setpoint", map[string]any{"operation": "read"})
	require.NoError(t, err)
	require.Equal(t, 12.5, readBack)

	// A point that is not declared writable is rejected before any write.
	_, err = handler.Invoke(ctx, request, "s7:locked", map[string]any{"operation": "write", "value": true})
	require.Error(t, err)
	require.Equal(t, 1, fake.writes)

	// An undeclared resource is rejected.
	_, err = handler.Invoke(ctx, request, "s7:absent", map[string]any{"operation": "read"})
	require.Error(t, err)

	// A device failure on write is reported as an unknown result so the caller
	// verifies instead of replaying.
	fake.writeErr = errors.New("connection reset")
	_, err = handler.Invoke(ctx, request, "s7:setpoint", map[string]any{"operation": "write", "value": float64(1)})
	require.Error(t, err)

	handler.Release(7)
	require.Equal(t, 1, fake.closed)
	handler.Close()
}

func TestS7DiscoverWithoutPointsIsEmpty(t *testing.T) {
	handler, _, request := s7Fixture(t, nil)
	request.Definition.S7.Points = nil
	resources, err := handler.Discover(context.Background(), request)
	require.NoError(t, err)
	require.Empty(t, resources)
}

func TestS7ReadPropagatesConnectFailureAndRedials(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	var accepts atomic.Int32
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			accepts.Add(1)
			_ = conn.Close()
		}
	}()
	transport := newS7Transport(listener.Addr().String(), 0, 1, 200*time.Millisecond)
	defer transport.Close()
	for attempt := 0; attempt < 2; attempt++ {
		buffer, err := transport.Read("db", 1, 0, 2)
		require.Error(t, err, "a failed S7 session must not return a zero buffer")
		require.Nil(t, buffer)
		require.Equal(t, wireUnavailable, wireCodeOf(err))
	}
	require.Eventually(t, func() bool { return accepts.Load() >= 2 }, 2*time.Second, 10*time.Millisecond,
		"a failed session must clear the underlying handler before the next dial")
}

func TestS7CancelledContextIsUnavailable(t *testing.T) {
	handler, _, request := s7Fixture(t, []sourcestream.S7Point{{ID: "x", Area: "db", DBNumber: 1, Start: 0, Size: 1, DataType: "byte"}})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := handler.Invoke(ctx, request, "s7:x", map[string]any{"operation": "read"})
	require.Error(t, err)
	require.Equal(t, wireUnavailable, wireCodeOf(err))
}

type limitedS7 struct {
	*fakeS7Transport
	rejected int
}

func (l *limitedS7) Read(area string, db, start, size int) ([]byte, error) {
	if size > 2 {
		l.rejected++
		return nil, wireFailure(wirePointRejected, errors.New("device block limit"))
	}
	return l.fakeS7Transport.Read(area, db, start, size)
}

func TestS7WatchContiguous(t *testing.T) {
	points := []sourcestream.S7Point{
		{ID: "p", Area: "db", DBNumber: 1, Start: 0, Size: 2, DataType: "int16"},
		{ID: "q", Area: "db", DBNumber: 1, Start: 2, Size: 2, DataType: "uint16"},
		{ID: "r", Area: "db", DBNumber: 2, Start: 4, Size: 2, DataType: "uint16"},
		{ID: "s", Area: "db", DBNumber: 2, Start: 8, Size: 2, DataType: "uint16"},
	}
	h, f, req := s7Fixture(t, points)
	f.memory[0], f.memory[1], f.memory[3] = 255, 254, 42
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got, err := h.watchPoll(ctx, req)()
	require.NoError(t, err)
	require.Equal(t, 3, f.reads)
	require.Equal(t, map[string]any{"s7:p": int64(-2), "s7:q": int64(42), "s7:r": int64(0), "s7:s": int64(0)}, got)
	limited := &limitedS7{fakeS7Transport: f}
	h.conns[7].transport = limited
	poll := h.watchPoll(ctx, req)
	for i := 0; i < 2; i++ {
		split, err := poll()
		require.NoError(t, err)
		require.Equal(t, got, split)
	}
	require.Equal(t, 1, limited.rejected)
	require.Equal(t, 11, f.reads)
	cancel()
	_, err = poll()
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 11, f.reads)
}

func TestS7WatchTransportFailureDoesNotSplit(t *testing.T) {
	h, f, req := s7Fixture(t, []sourcestream.S7Point{
		{ID: "a", Area: "db", DBNumber: 1, Start: 0, Size: 2, DataType: "int16"},
		{ID: "b", Area: "db", DBNumber: 1, Start: 2, Size: 2, DataType: "int16"},
	})
	f.readErr = net.ErrClosed
	poll := h.watchPoll(t.Context(), req)
	_, err := poll()
	require.ErrorIs(t, err, net.ErrClosed)
	require.Equal(t, 1, f.reads)
	f.readErr = nil
	got, err := poll()
	require.NoError(t, err)
	require.Len(t, got, 2)
	require.Equal(t, 2, f.reads)
	require.ErrorIs(t, wireDriverError(wirePointRejected, nil), sourcestream.ErrSourcePointRejected)
}
