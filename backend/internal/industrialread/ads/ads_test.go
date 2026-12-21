package ads

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestADSSymbolsAndValues(t *testing.T) {
	entry := append(words(45, 0x4020, 1, 4, 4, 0), []byte("\x09\x00\x03\x00\x00\x00MAIN.temp\x00INT\x00\x00")...)
	le := binary.LittleEndian
	le.PutUint32(entry, uint32(len(entry)))
	le.PutUint32(entry[12:], 2)
	items, e := parseSymbols(entry, 1, "temp")
	require.NoError(t, e)
	require.Equal(t, []Symbol{{Name: "MAIN.temp", Size: 2, PLCType: "INT", DataType: "INT"}}, items)
	for i := range entry {
		_, e = parseSymbols(entry[:i], 1, "")
		require.Error(t, e)
	}
	le.PutUint16(entry[24:], 65535)
	_, e = parseSymbols(entry, 1, "")
	require.Error(t, e)
	require.Empty(t, scalarType("ST_Recipe", 4))
	require.Equal(t, "STRING", scalarType("STRING(12)", 13))
	for _, tc := range []struct {
		k     string
		data  []byte
		value any
	}{
		{"BOOL", []byte{1}, true}, {"INT", []byte{254, 255}, int16(-2)}, {"REAL", words(math.Float32bits(12.5)), 12.5}, {"ULINT", bytes.Repeat([]byte{255}, 8), "18446744073709551615"}, {"STRING", []byte("ABC\x00x"), "ABC"}} {
		v, e := decode(Point{DataType: tc.k, Count: len(tc.data)}, tc.data)
		require.NoError(t, e)
		require.Equal(t, tc.value, v)
	}
	_, e = decode(Point{DataType: "REAL", Count: 4}, words(0x7fc00000))
	require.Error(t, e)
}

// A real AMS/TCP reply must match addresses, command, invoke ID and data size.
func reply(id uint32, data []byte) []byte {
	raw := make([]byte, 46)
	le := binary.LittleEndian
	le.PutUint32(raw[2:], uint32(40+len(data)))
	le.PutUint16(raw[22:], 9)
	le.PutUint16(raw[24:], 5)
	le.PutUint32(raw[26:], uint32(8+len(data)))
	le.PutUint32(raw[34:], id)
	le.PutUint32(raw[42:], uint32(len(data)))
	return append(raw, data...)
}

// Script wire responses without a live PLC. The session still writes and checks
// complete AMS/TCP headers, invocation IDs, result widths and subcommands.
type frames struct {
	net.Conn
	input  *bytes.Reader
	sent   bytes.Buffer
	closed bool
}

func (f *frames) Read(data []byte) (int, error)  { return f.input.Read(data) }
func (f *frames) Write(data []byte) (int, error) { return f.sent.Write(data) }
func (f *frames) SetDeadline(time.Time) error    { return nil }
func (f *frames) Close() error                   { f.closed = true; return nil }

func stateReply(id, state uint32) []byte {
	data := reply(id, nil)
	binary.LittleEndian.PutUint16(data[22:], 4)
	binary.LittleEndian.PutUint32(data[42:], state)
	return data
}
func scripted(parts ...[]byte) (*Session, *frames) {
	f := &frames{input: bytes.NewReader(bytes.Join(parts, nil))}
	session := (&Driver{}).Session("")
	session.conn = f
	return session, f
}
func entry(name, kind string) []byte {
	n := 33 + len(name) + len(kind)
	data := words(uint32(n), 0x4020, 0, 4, 3, 0)
	data = append(data, byte(len(name)), 0, byte(len(kind)), 0, 0, 0)
	return append(data, name+"\x00"+kind+"\x00\x00"...)
}
func lookupResult(data []byte) []byte { return append(words(0, uint32(len(data))), data...) }
func versionReply(id uint32, version byte, counter uint32, values ...uint32) []byte {
	data := append(make([]byte, 4*(2+len(values))), version)
	data = append(data, words(counter)...)
	return reply(id, append(data, words(values...)...))
}

func TestADSSumReadHandles(t *testing.T) {
	points := []Point{{"speed", "symbol:MAIN.speed", 4, "DINT"}, {"run", "0x4020:4", 1, "BOOL"}, {"missing", "symbol:MAIN.missing", 4, "DINT"}}
	info := entry("MAIN.speed", "DINT")
	metadata := append(words(0, uint32(len(info)), 0x710, 0), info...)
	mixed := append(words(0, 0, 0, 0), 1)
	mixed = append(mixed, words(2, 123)...)
	s, f := scripted(stateReply(1, 5), reply(2, words(0, 4, 6)), versionReply(3, 1, 2), reply(4, metadata), reply(5, words(0, 4, 7)), reply(6, append(mixed, 1)),
		stateReply(7, 5), reply(8, append(mixed, 2)), reply(9, words(0, 0x712)))
	for i := range 2 {
		got, err := s.Poll(t.Context(), points)
		require.NoError(t, err)
		require.Equal(t, int32(123), got["ads:speed"])
		require.Equal(t, Bad("BadADS(0x710)"), got["ads:missing"])
		if i == 0 {
			require.Equal(t, true, got["ads:run"])
		} else {
			require.Equal(t, Bad("BadDecodingError"), got["ads:run"])
		}
	}
	s.Close()
	require.True(t, f.closed)
	require.Zero(t, f.input.Len())
	require.True(t, bytes.Contains(f.sent.Bytes(), words(0xf005, 7, 4, 0x4020, 4, 1)))
	require.True(t, bytes.HasSuffix(f.sent.Bytes(), words(0xf081, 2, 8, 32, 0xf006, 0, 4, 0xf006, 0, 4, 6, 7)))
}

func TestADSOnlineChangeAndDownload(t *testing.T) {
	points := []Point{{"speed", "symbol:MAIN.speed", 4, "DINT"}}
	for _, change := range []struct {
		version byte
		counter uint32
	}{{1, 3}, {2, 2}} {
		v, n := change.version, change.counter
		s, f := scripted(stateReply(1, 5), reply(2, words(0, 4, 6)), versionReply(3, 1, 2), reply(4, lookupResult(entry("MAIN.speed", "DINT"))), reply(5, words(0, 4, 7)),
			versionReply(6, v, n, math.Float32bits(1)), reply(7, words(0, 0)), reply(8, words(0, 4, 8)), versionReply(9, v, n),
			reply(10, lookupResult(entry("MAIN.speed", "REAL"))), reply(11, words(0, 4, 9)), versionReply(12, v, n))
		got, err := s.Poll(t.Context(), points)
		require.NoError(t, err)
		require.Equal(t, Bad("BadTypeMismatch"), got["ads:speed"])
		require.Zero(t, f.input.Len())
	}
}

func TestADSIsolateLastPoint(t *testing.T) {
	var points []Point
	parts := [][]byte{stateReply(1, 5)}
	for i := range MaxPoints {
		points = append(points, Point{fmt.Sprint(i), fmt.Sprintf("0x4020:%d", i*4), 4, "DINT"})
	}
	for i := range MaxPoints / chunkSize {
		data := make([]byte, chunkSize*8)
		if i == MaxPoints/chunkSize-1 {
			binary.LittleEndian.PutUint32(data[4*(chunkSize-1):], 0x710)
		}
		parts = append(parts, reply(uint32(i+2), data))
	}
	s, f := scripted(parts...)
	values, err := s.Poll(t.Context(), points)
	require.NoError(t, err)
	require.Len(t, values, MaxPoints)
	for i := range MaxPoints - 1 {
		require.Equal(t, int32(0), values[fmt.Sprintf("ads:%d", i)])
	}
	require.Equal(t, Bad("BadADS(0x710)"), values["ads:511"])
	require.Zero(t, f.input.Len())
}

func TestADSStopAndInvalidFrames(t *testing.T) {
	points := []Point{{"a", "0x4020:0", 1, "BOOL"}}
	s, f := scripted(stateReply(1, 6), stateReply(2, 5), reply(3, append(words(0), 1)), stateReply(4, 5), reply(9, append(words(0), 1)))
	values, err := s.Poll(t.Context(), points)
	require.NoError(t, err)
	require.Equal(t, Bad("BadADSState(6)"), values["ads:a"])
	values, err = s.Poll(t.Context(), points)
	require.NoError(t, err)
	require.Equal(t, true, values["ads:a"])
	values, err = s.Poll(t.Context(), points)
	require.ErrorContains(t, err, "identity")
	require.Nil(t, values)
	require.True(t, f.closed)
}

func TestADSRetryOnlyStaleSymbolAndKeepGoodValuesOnReleaseFailure(t *testing.T) {
	points := []Point{{"speed", "symbol:MAIN.speed", 4, "DINT"}, {"run", "0x4020:4", 1, "BOOL"}}
	metadata := lookupResult(entry("MAIN.speed", "DINT"))
	first := append(words(0, 0, 0x711, 0), 1)
	first = append(first, words(2, 0)...)
	s, f := scripted(stateReply(1, 5), reply(2, words(0, 4, 6)), versionReply(3, 1, 2),
		reply(4, metadata), reply(5, words(0, 4, 7)), reply(6, append(first, 1)),
		reply(7, metadata), reply(8, words(0, 4, 8)), versionReply(9, 1, 2, 123), reply(10, words(0x712)))
	got, err := s.Poll(t.Context(), points)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"ads:speed": int32(123), "ads:run": true}, got)
	require.True(t, f.closed)
	require.Empty(t, s.cache)
	require.True(t, bytes.HasSuffix(f.sent.Bytes(), words(0xf081, 1, 4, 16, 0xf006, 0, 4, 7)))
}

func TestADSNoCounterRevalidatesType(t *testing.T) {
	points := []Point{{"speed", "symbol:MAIN.speed", 4, "DINT"}}
	version := append(words(0), 1)
	first := append(words(0, 0), 1)
	s, f := scripted(stateReply(1, 5), reply(2, words(0x710, 0)), reply(3, version),
		reply(4, lookupResult(entry("MAIN.speed", "DINT"))), reply(5, words(0, 4, 7)), reply(6, append(first, words(42)...)),
		stateReply(7, 5), reply(8, lookupResult(entry("MAIN.speed", "REAL"))), reply(9, words(0, 4, 8)), reply(10, version), reply(11, words(0)))
	got, err := s.Poll(t.Context(), points)
	require.NoError(t, err)
	require.Equal(t, int32(42), got["ads:speed"])
	got, err = s.Poll(t.Context(), points)
	require.NoError(t, err)
	require.Equal(t, Bad("BadTypeMismatch"), got["ads:speed"])
	require.Zero(t, f.input.Len())
}

func TestADSCancelBlockedPoll(t *testing.T) {
	c, server := net.Pipe()
	defer server.Close()
	s := (&Driver{}).Session("")
	s.conn = c
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	points := []Point{{"run", "0x4020:4", 1, "BOOL"}}
	go func() { _, err := s.Poll(ctx, points); done <- err }()
	_, err := io.ReadFull(server, make([]byte, 38))
	require.NoError(t, err)
	waiting, stop := context.WithCancel(t.Context())
	stop()
	_, err = s.Poll(waiting, points)
	require.ErrorIs(t, err, context.Canceled)
	cancel()
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(time.Second):
		t.Fatal("cancel did not interrupt blocked read")
	}
	require.Nil(t, s.conn)
}
