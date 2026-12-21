package ads

import (
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"
)

func typeEntry(name, kind string, size uint32, children ...[]byte) []byte {
	b := words(0, 1, 0, 0, size, 0, 65, 1)
	b = append(b, byte(len(name)), 0, byte(len(kind)), 0, 0, 0, 0, 0, byte(len(children)), 0)
	b = append(b, name+"\x00"+kind+"\x00\x00"...)
	for _, child := range children {
		b = append(b, child...)
	}
	binary.LittleEndian.PutUint32(b, uint32(len(b)))
	return b
}

func TestADSBrowseComposite(t *testing.T) {
	table := entry("MAIN.cell", "ARRAY [-1..0, 2..3] OF ST_Cell")
	binary.LittleEndian.PutUint32(table[12:], 64)
	types := typeEntry("ST_Cell", "", 16, typeEntry("name", "WSTRING(3)", 8), typeEntry("amps", "ARRAY [1..2] OF REAL", 8))
	read := func(id uint32, data []byte) []byte {
		r := reply(id, data)
		binary.LittleEndian.PutUint16(r[22:], 2)
		return r
	}
	s, _ := scripted(read(1, words(1, uint32(len(table)))), read(2, table), read(3, words(1, uint32(len(table)), 1, uint32(len(types)), 0, 0)), read(4, types))
	got, err := s.Symbols(t.Context(), "[-1,3]", false)
	require.NoError(t, err)
	require.Equal(t, []Symbol{{"MAIN.cell[-1,3].name", "WSTRING(3)", "WSTRING", 8}, {"MAIN.cell[-1,3].amps[1]", "REAL", "REAL", 4}, {"MAIN.cell[-1,3].amps[2]", "REAL", "REAL", 4}}, got)
	for _, p := range got {
		require.NoError(t, ValidatePoint(Point{Address: "symbol:" + p.Name, DataType: p.DataType, Count: p.Size}))
	}
	for i := range types {
		_, _, err := parseType(types[:i], 0)
		require.Error(t, err)
	}
	for _, bad := range []string{"0..-1", "1..3", "1..2147483648", "1...4"} {
		_, width := dimensions(bad, 4)
		require.Zero(t, width)
	}
	b := browser{seen: map[string]bool{}}
	require.False(t, b.expand(Symbol{Name: "MAIN.x", PLCType: "ARRAY [0..65535] OF BOOL", Size: 65536}, 0))
	require.Len(t, b.items, MaxPoints+1)
}
func TestADSStringEncodings(t *testing.T) {
	for _, tc := range []struct {
		kind string
		raw  []byte
		want string
	}{
		{"STRING_LATIN1", []byte{'C', 'a', 'f', 0xe9, 0, 1}, "Café"},
		{"STRING", []byte("速度\x00x"), "速度"},
		{"WSTRING", []byte{0x35, 0x75, 0x3a, 0x67, 0, 0, 0, 0xd8}, "电机"},
	} {
		v, e := decode(Point{DataType: tc.kind, Count: len(tc.raw)}, tc.raw)
		require.NoError(t, e)
		require.Equal(t, tc.want, v)
	}
	require.Empty(t, scalarType("WSTRING(8)", 16))
	require.Empty(t, scalarType("STRING_LATIN1", 8))
	for _, raw := range [][]byte{{1}, {0, 0xd8}, {0, 0xdc}} {
		_, err := decode(Point{DataType: "WSTRING", Count: len(raw)}, raw)
		require.Error(t, err)
	}
	s, f := scripted(stateReply(1, 5), reply(2, append(words(0, 0), 0xe9, 0, 0xe9, 0)))
	out, err := s.Poll(t.Context(), []Point{{"a", "10:0", 2, "STRING_LATIN1"}, {"b", "10:2", 2, "STRING"}})
	require.NoError(t, err)
	require.Equal(t, "é", out["ads:a"])
	require.Equal(t, Bad("BadDecodingError"), out["ads:b"])
	require.Zero(t, f.input.Len())
}
