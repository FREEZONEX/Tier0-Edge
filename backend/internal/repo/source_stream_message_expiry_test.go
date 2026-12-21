package repo

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDurableRawMessageIdentity(t *testing.T) {
	for _, size := range []int{16, 32} {
		identity := bytes.Repeat([]byte{0xab}, size)
		id := StreamDurableRawMessageID(identity)
		require.True(t, IsDurableRawMessageID(id))
		require.Zero(t, StreamRawExpiry(id))
		require.Equal(t, id, StreamDurableRawMessageID(identity))
		require.LessOrEqual(t, len(id), 64)
		require.False(t, IsDurableRawMessageID(id+"="))
		require.False(t, IsDurableRawMessageID(strings.ToUpper(id[:5])+id[5:]))
	}
	for _, invalid := range []string{"", "raw2.", "raw2.!", "raw2." + strings.Repeat("a", 21), "raw2." + strings.Repeat("A", 21) + "B", StreamDurableRawMessageID(make([]byte, 15))} {
		require.False(t, IsDurableRawMessageID(invalid), invalid)
	}
	legacy := StreamRawMessageID(bytes.Repeat([]byte{0xab}, 16), time.Unix(2_000_000_000, 0))
	require.False(t, IsDurableRawMessageID(legacy))
	require.Equal(t, int64(2_000_000_000_000), StreamRawExpiry(legacy))
}
