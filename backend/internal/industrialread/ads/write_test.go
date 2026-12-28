package ads

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"testing"

	"backend/internal/industrialread/wire"
	"github.com/stretchr/testify/require"
)

func TestTwinCAT2Symbols(t *testing.T) {
	for _, name := range []string{".DB3[1]", ".DB3[3]", "TEST.MW100", ".machine[-1].v[0,1]"} {
		require.NoError(t, ValidatePoint(Point{"t", "symbol:" + name, 4, "DINT"}))
		items, err := parseSymbols(entry(name, "DINT"), 1, "")
		require.NoError(t, err)
		require.Len(t, items, 1)
		require.Equal(t, name, items[0].Name)
	}
	for _, name := range []string{".", "..a", "x..y", ".x.", "[1]", "a\x00b"} {
		require.Error(t, ValidatePoint(Point{"t", "symbol:" + name, 2, "INT"}))
	}
}

func TestADSEncode(t *testing.T) {
	for _, c := range []struct {
		kind    string
		width   int
		text    string
		decoded any
	}{
		{"BOOL", 1, "false", false}, {"SINT", 1, "-128", int8(-128)}, {"WORD", 2, "65535", uint16(65535)}, {"DINT", 4, "-2147483648", int32(-2147483648)},
		{"LINT", 8, `"-9223372036854775808"`, "-9223372036854775808"}, {"ULINT", 8, `"18446744073709551615"`, "18446744073709551615"},
		{"REAL", 4, "1.25", 1.25}, {"LREAL", 8, "-0.5", -0.5}, {"STRING", 4, `"中"`, "中"}, {"STRING_LATIN1", 2, `"é"`, "é"}, {"WSTRING", 4, `"中"`, "中"},
	} {
		p := Point{"x", "symbol:.x", c.width, c.kind}
		b, err := encode(p, []byte(c.text))
		require.NoError(t, err)
		v, err := decode(p, b)
		require.NoError(t, err)
		require.Equal(t, c.decoded, v)
		_, err = encode(p, []byte("null"))
		require.Error(t, err)
	}
	for _, c := range []struct {
		kind  string
		width int
		text  string
	}{
		{"BOOL", 1, "1"}, {"SINT", 1, "128"}, {"INT", 2, "-32769"}, {"WORD", 2, "-1"}, {"DWORD", 4, "1.5"}, {"ULINT", 8, "9007199254740993"}, {"REAL", 4, "1e39"}, {"STRING", 3, `"中"`}, {"STRING_LATIN1", 4, `"中"`}, {"WSTRING", 8, `"😀"`}, {"STRING", 6, `"a\u0000"`},
	} {
		_, err := encode(Point{"x", "symbol:.x", c.width, c.kind}, []byte(c.text))
		require.Error(t, err, c.kind)
	}
}

func TestADSWriteOutcome(t *testing.T) {
	p := Point{"x", "0x4020:4", 2, "INT"}
	for _, tc := range []struct {
		name    string
		reply   []byte
		unknown bool
	}{
		{"ok", fixed(2, 3, words(0)), false}, {"rejected", fixed(2, 3, words(0x704)), false}, {"lost", nil, true}, {"wrongID", fixed(3, 3, words(0)), true}, {"invalidLength", fixed(2, 3, words(0, 1)), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f := scripted(stateReply(1, adsRun), tc.reply)
			s.options.WritePoints = []Point{p}
			require.Error(t, s.Write(t.Context(), "ads:x", []byte("10")))
			require.Error(t, s.Write(t.Context(), "ads:write:x", []byte("65536")))
			require.Zero(t, f.sent.Len())
			err := s.Write(t.Context(), "ads:write:x", []byte("-2"))
			if tc.unknown {
				require.ErrorIs(t, err, wire.ErrWriteUnconfirmed)
			} else if tc.name == "ok" {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, resultError(0x704))
				require.NotErrorIs(t, err, wire.ErrWriteUnconfirmed)
			}
			require.Len(t, f.sent.Bytes(), 38+38+12+2)
			require.Equal(t, uint16(3), binary.LittleEndian.Uint16(f.sent.Bytes()[38+22:]))
			require.True(t, bytes.HasSuffix(f.sent.Bytes(), append(words(0x4020, 4, 2), 254, 255)))
		})
	}
	s, f := scripted(stateReply(1, 6))
	s.options.WritePoints = []Point{p}
	require.ErrorContains(t, s.Write(t.Context(), "ads:write:x", []byte("2")), "not running")
	require.Len(t, f.sent.Bytes(), 38)
}

func TestADSWriteSymbolGuard(t *testing.T) {
	for _, tc := range []struct {
		kind     string
		revision byte
		failure  string
	}{{"DINT", 1, ""}, {"REAL", 1, "BadTypeMismatch"}, {"DINT", 2, "changed"}} {
		s, f := scripted(stateReply(1, 5), reply(2, words(0, 4, 6)), versionReply(3, 1, 2), reply(4, lookupResult(entry(".DB3[1]", tc.kind))), reply(5, words(0, 4, 7)), versionReply(6, tc.revision, 2), fixed(7, 3, words(0)))
		s.options.WritePoints = []Point{{"x", "symbol:.DB3[1]", 4, "DINT"}}
		err := s.Write(t.Context(), "ads:write:x", json.RawMessage("123"))
		if tc.failure != "" {
			require.ErrorContains(t, err, tc.failure)
			require.Equal(t, 42, f.input.Len())
			continue
		}
		require.NoError(t, err)
		require.True(t, bytes.HasSuffix(f.sent.Bytes(), words(0xf005, 7, 4, 123)))
	}
}

func TestADSIndividualCommandsAfterUnsupportedSum(t *testing.T) {
	s, f := scripted(stateReply(1, 5), fixed(2, 9, words(0x702)), fixed(3, 9, words(0x710)), fixed(4, 9, words(0x701)),
		fixed(5, 2, append(words(0, 1), 1)), reply(6, entry(".DB3[3]", "DINT")), reply(7, words(9)),
		fixed(8, 2, append(words(0, 1), 1)), fixed(9, 2, words(0, 4, 42)), fixed(10, 9, words(0x702)), fixed(11, 3, words(0)))
	values, err := s.Poll(t.Context(), []Point{{"x", "symbol:.DB3[3]", 4, "DINT"}})
	require.NoError(t, err)
	require.Equal(t, int32(42), values["ads:x"])
	s.Close()
	require.Zero(t, f.input.Len())
	require.True(t, bytes.HasSuffix(f.sent.Bytes(), words(0xf006, 0, 4, 9)))
}

func TestADSWriteAllowlist(t *testing.T) {
	p := Point{"set", "symbol:.set", 2, "INT"}
	for _, points := range [][]Point{
		{p, {"set", "symbol:.other", 2, "INT"}},
		{p, {"alias", "symbol:.SET", 2, "INT"}},
		{{"set", "0xf005:2", 2, "INT"}},
		{{"set", "0x4020:4294967295", 2, "INT"}},
		{{"set", "0x4020:0", 2, "INT"}, {"alias", "16416:0", 2, "INT"}},
		{{"set", "symbol:.set", 4, "INT"}},
		{{"write:set", "symbol:.set", 2, "INT"}},
	} {
		require.Error(t, validateWritePoints(points))
	}
	require.NoError(t, validateWritePoints(nil))
	require.NoError(t, validateWritePoints([]Point{p}))
}
