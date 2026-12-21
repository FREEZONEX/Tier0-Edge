package ads

import (
	"encoding/binary"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func scalePoints(n int) []Point {
	points := make([]Point, n)
	for i := range points {
		points[i] = Point{fmt.Sprintf("p%d", i), fmt.Sprintf("10:%d", 4*i), 4, "DINT"}
	}
	return points
}

func TestADSNotificationFullTable(t *testing.T) {
	le := binary.LittleEndian
	const batches = MaxPoints / chunkSize
	frames := [][]byte{stateReply(1, 5)}
	for i := 0; i < batches; i++ {
		var result []byte
		for j := 0; j < chunkSize; j++ {
			h := uint32(1 + i*chunkSize + j)
			result = append(result, words(0, h)...)
		}
		// Samples are not necessarily in registration order.
		frames = append(frames, notice(uint32((i+1)*chunkSize), 2), notice(uint32(i*chunkSize+1), 1), reply(uint32(i+2), result))
	}
	for i := 0; i < batches; i++ {
		frames = append(frames, reply(uint32(i+2+batches), make([]byte, 4*chunkSize)))
	}
	s, f := scripted(frames...)
	points := scalePoints(MaxPoints)
	sub, err := s.Subscribe(t.Context(), points, 300)
	require.NoError(t, err)
	require.Len(t, sub.active, MaxPoints)
	events, err := sub.Next(t.Context())
	require.NoError(t, err)
	require.Len(t, events, batches*2)
	for i := 0; i < batches; i++ {
		require.Equal(t, Event{points[(i+1)*chunkSize-1].ID, int32(2), 0}, events[2*i])
		require.Equal(t, Event{points[i*chunkSize].ID, int32(1), 0}, events[2*i+1])
	}
	sub.Close()
	require.False(t, f.closed)
	require.Empty(t, s.notifications)
	require.Zero(t, f.input.Len())
	requests := f.sent.Bytes()[38:]
	deleted := map[uint32]bool{}
	for _, cmd := range []struct{ group, read, write uint32 }{{0xf085, 8, 40}, {0xf086, 4, 4}} {
		for i := 0; i < batches; i++ {
			require.Equal(t, uint16(9), le.Uint16(requests[22:]))
			require.Equal(t, words(cmd.group, chunkSize, chunkSize*cmd.read, chunkSize*cmd.write), requests[38:54])
			requests = requests[54:]
			for j := 0; j < chunkSize; j++ {
				if cmd.group == 0xf085 {
					require.Equal(t, words(10, uint32((i*chunkSize+j)*4), 4, 4, 0, 3000000, 0, 0, 0, 0), requests[:40])
				} else {
					h := le.Uint32(requests)
					require.True(t, h >= 1 && h <= MaxPoints)
					deleted[h] = true
				}
				requests = requests[cmd.write:]
			}
		}
	}
	require.Len(t, deleted, MaxPoints)
	require.Empty(t, requests)
}

func TestADSNotificationLegacyCapabilities(t *testing.T) {
	deny := func(id uint32) []byte { return fixed(id, 9, words(0x701, 0)) }
	s, f := scripted(stateReply(1, 5), deny(2), fixed(3, 6, words(0, 1)), fixed(4, 6, words(0, 2)),
		deny(5), fixed(6, 7, words(0)), fixed(7, 7, words(0x714)),
		stateReply(8, 5), fixed(9, 6, words(0, 3)), fixed(10, 6, words(0, 4)), fixed(11, 7, words(0)), fixed(12, 7, words(0)))
	for range 2 {
		sub, err := s.Subscribe(t.Context(), scalePoints(2), 100)
		require.NoError(t, err)
		require.Len(t, sub.active, 2)
		sub.Close()
		require.False(t, f.closed)
	}
	require.Zero(t, f.input.Len())
	require.True(t, s.singleAdd && s.singleDelete)
	s.Close()
	require.False(t, s.singleAdd || s.singleDelete)
}

func TestADSNotificationNeverReplayUncertainBatch(t *testing.T) {
	for name, resp := range map[string][]byte{
		"busy":      fixed(2, 9, words(0x708, 0)),
		"short":     reply(2, words(0, 1)),
		"duplicate": reply(2, words(0, 1, 0, 1)),
		"zero":      reply(2, words(0, 1, 0, 0)),
		"ambiguous": reply(2, words(0, 1, 0x716, 2)),
		"eof":       nil,
	} {
		t.Run(name, func(t *testing.T) {
			s, f := scripted(stateReply(1, 5), resp)
			_, err := s.Subscribe(t.Context(), scalePoints(2), 100)
			require.Error(t, err)
			require.True(t, f.closed)
			require.Empty(t, s.notifications)
			require.Equal(t, 38+38+16+80, f.sent.Len())
		})
	}
}

func TestADSNotificationBurstAndSlowWatch(t *testing.T) {
	s, f := scripted(stateReply(1, 5), fixed(2, 6, words(0, 1)), stateReply(3, 5), fixed(4, 6, words(0, 2)), fixed(5, 7, words(0)), notice(2, 12), fixed(6, 7, words(0)))
	slow, err := s.Subscribe(t.Context(), scalePoints(1), 100)
	require.NoError(t, err)
	fast, err := s.Subscribe(t.Context(), scalePoints(1), 100)
	require.NoError(t, err)
	burst := words(16+12*(maxPending+1), 1, 0, 0, maxPending+1)
	for i := range maxPending + 1 {
		burst = append(burst, words(1, 4, uint32(i))...)
	}
	require.NoError(t, s.dispatch(burst))
	require.NoError(t, s.dispatch(notice(2, 11)[38:]))
	_, err = slow.Next(t.Context())
	require.ErrorContains(t, err, "queue full")
	slow.Close()
	for _, v := range []int32{11, 12} {
		events, e := fast.Next(t.Context())
		require.NoError(t, e)
		require.Equal(t, []Event{{"p0", v, 0}}, events)
	}
	fast.Close()
	require.False(t, f.closed)
	require.Zero(t, f.input.Len())
	w := &Subscription{}
	str := strings.Repeat("x", 1024)
	for range 2049 {
		w.enqueue("text", str, 0)
	}
	require.True(t, w.overflow)
	require.Empty(t, w.pending)
}

func TestADSNotificationCachePressure(t *testing.T) {
	s := (&Driver{}).Session("")
	s.cache["MAIN.live"] = binding{handle: 1}
	s.notifications = map[uint32]registration{17: {point: Point{Address: "symbol:MAIN.live"}, offset: 1}}
	for i := range 4*MaxPoints + 1 {
		s.cache[fmt.Sprint(i)] = binding{handle: uint32(i + 2)}
	}
	s.trimCache()
	require.Len(t, s.cache, 1)
	require.Equal(t, uint32(1), s.cache["MAIN.live"].handle)
	require.Len(t, s.retired, 4*(4*MaxPoints+1))
}

func TestADSNotificationBufferedTimestamps(t *testing.T) {
	const start int64 = 1700000000000
	b := words(52, 2, 0, 0, 1, 1, 4, 111, 0, 0, 1, 1, 4, 222)
	for i, offset := range []int{8, 32} {
		binary.LittleEndian.PutUint64(b[offset:], uint64(start+300*int64(i)+11644473600000)*10000)
	}
	s, _ := scripted(stateReply(1, 5), fixed(0, 8, b), fixed(2, 6, words(0, 1)), fixed(3, 7, words(0)))
	sub, err := s.Subscribe(t.Context(), scalePoints(1), 300)
	require.NoError(t, err)
	defer sub.Close()
	events, err := sub.Next(t.Context())
	require.NoError(t, err)
	require.Equal(t, []Event{{"p0", int32(111), start}, {"p0", int32(222), start + 300}}, events)
	require.Zero(t, notificationTime(^uint64(0)))
	require.Zero(t, notificationTime(0))
}
