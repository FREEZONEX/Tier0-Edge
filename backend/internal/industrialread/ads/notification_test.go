package ads

import (
	"encoding/binary"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func fixed(id, cmd uint32, payload []byte) []byte {
	b := reply(id, nil)[:38]
	le := binary.LittleEndian
	le.PutUint32(b[2:], uint32(32+len(payload)))
	le.PutUint16(b[22:], uint16(cmd))
	if cmd == 8 {
		le.PutUint16(b[24:], 4)
	}
	le.PutUint32(b[26:], uint32(len(payload)))
	return append(b, payload...)
}
func notice(h, v uint32) []byte                   { return fixed(0, 8, words(28, 1, 0, 0, 1, h, 4, v)) }
func (f *frames) SetReadDeadline(time.Time) error { return nil }

func TestADSNotificationSharedSession(t *testing.T) {
	// Each consumer owns only its registrations. The initial event for A
	// precedes the Add acknowledgement; B's event interrupts a normal poll.
	s, f := scripted(stateReply(1, 5), notice(10, 22), reply(2, words(0, 10, 0x716, 0)),
		stateReply(3, 5), fixed(4, 6, words(0, 11)), notice(11, 24), stateReply(5, 5), reply(6, words(0, 77)),
		fixed(7, 7, words(0)), notice(10, 99), notice(11, 25), fixed(8, 7, words(0)))
	a, err := s.Subscribe(t.Context(), []Point{{"a", "10:0", 4, "DINT"}, {"bad", "10:4", 4, "DINT"}}, 200)
	require.NoError(t, err)
	b, err := s.Subscribe(t.Context(), []Point{{"b", "10:8", 4, "DINT"}}, 100)
	require.NoError(t, err)
	got, err := s.Poll(t.Context(), []Point{{"c", "10:12", 4, "DINT"}})
	require.NoError(t, err)
	require.Equal(t, int32(77), got["ads:c"])
	events, err := a.Next(t.Context())
	require.NoError(t, err)
	require.Equal(t, []Event{{"bad", Bad("BadADS(0x716)"), 0}, {"a", int32(22), 0}}, events)
	a.Close()
	for _, v := range []int32{24, 25} {
		events, err = b.Next(t.Context())
		require.NoError(t, err)
		require.Equal(t, []Event{{"b", v, 0}}, events)
	}
	b.Close()
	require.Empty(t, s.notifications)
	require.Zero(t, f.input.Len())
	require.Contains(t, string(f.sent.Bytes()), string(words(10, 0, 4, 4, 0, 2000000, 0, 0, 0, 0)))
}

func TestADSNotificationStopRecoveryAndCorruption(t *testing.T) {
	invalid := notice(21, 12)
	binary.LittleEndian.PutUint32(invalid[62:], 100)
	s, f := scripted(stateReply(1, 5), fixed(2, 6, words(0, 20)), stateReply(3, 6), fixed(4, 7, words(0)),
		stateReply(5, 5), fixed(6, 6, words(0, 21)), notice(21, 24), invalid)
	w, err := s.Subscribe(t.Context(), []Point{{"a", "10:0", 4, "DINT"}}, 200)
	require.NoError(t, err)
	for _, v := range []any{Bad("BadADSState(6)"), int32(24)} {
		w.check = time.Time{}
		events, err := w.Next(t.Context())
		require.NoError(t, err)
		require.Equal(t, []Event{{"a", v, 0}}, events)
	}
	_, err = w.Next(t.Context())
	require.Error(t, err)
	require.True(t, f.closed)
	w.Close()
}

func TestADSNotificationDecoding(t *testing.T) {
	s := (&Driver{}).Session("")
	w := &Subscription{}
	s.notifications = map[uint32]registration{2: {watch: w, point: Point{"x", "10:1", 4, "STRING"}}}
	b := words(52, 2, 0, 0, 1, 2, 4, 255, 0, 0, 1, 2, 4, 65)
	require.NoError(t, s.dispatch(b))
	require.Equal(t, []Event{{"x", Bad("BadDecodingError"), 0}, {"x", "A", 0}}, w.pending)
	for i := range b {
		require.Error(t, s.dispatch(b[:i]))
	}
	w.pending = make([]Event, maxPending)
	require.NoError(t, s.dispatch(b))
	require.True(t, w.overflow)
}

func TestADSNotificationTerminalSample(t *testing.T) {
	s, f := scripted(stateReply(1, 5), fixed(2, 6, words(0, 7)), fixed(0, 8, words(24, 1, 0, 0, 1, 7, 0)), stateReply(3, 5), fixed(4, 6, words(0, 8)), notice(8, 27), fixed(5, 7, words(0)))
	w, err := s.Subscribe(t.Context(), []Point{{"speed", "10:0", 4, "DINT"}}, 200)
	require.NoError(t, err)
	events, err := w.Next(t.Context())
	require.NoError(t, err)
	require.Equal(t, []Event{{"speed", Bad("BadADS(0x711)"), 0}}, events)
	require.Empty(t, s.notifications)
	require.True(t, w.retry.After(time.Now()))
	w.check, w.retry = time.Time{}, time.Time{}
	events, err = w.Next(t.Context())
	require.NoError(t, err)
	require.Equal(t, []Event{{"speed", int32(27), 0}}, events)
	w.Close()
	require.Zero(t, f.input.Len())
}
