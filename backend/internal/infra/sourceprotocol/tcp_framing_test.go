package sourceprotocol

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTCPFramer(t *testing.T) {
	t.Run("delimiter across chunks and multiple frames", func(t *testing.T) {
		f := tcpFramer{mode: tcpFrameDelimiter, delimiter: []byte("\r\n"), maxFrame: 8}
		var frames [][]byte
		emit := func(frame []byte) error { frames = append(frames, bytes.Clone(frame)); return nil }
		require.NoError(t, f.feed([]byte("one\r"), emit))
		require.Empty(t, frames)
		require.NoError(t, f.feed([]byte("\ntwo\r\npar"), emit))
		require.Equal(t, [][]byte{[]byte("one"), []byte("two")}, frames)
		require.NoError(t, f.feed([]byte("t\r\n"), emit))
		require.Equal(t, []byte("part"), frames[2])
	})
	t.Run("fixed binary frames", func(t *testing.T) {
		f := tcpFramer{mode: tcpFrameFixed, fixedSize: 3, maxFrame: 3}
		var frames [][]byte
		emit := func(frame []byte) error { frames = append(frames, bytes.Clone(frame)); return nil }
		require.NoError(t, f.feed([]byte{0, 1}, emit))
		require.NoError(t, f.feed([]byte{2, 3, 4, 5}, emit))
		require.Equal(t, [][]byte{{0, 1, 2}, {3, 4, 5}}, frames)
	})
	t.Run("limits and invalid configuration", func(t *testing.T) {
		emit := func([]byte) error { return nil }
		f := tcpFramer{mode: tcpFrameDelimiter, delimiter: []byte("\r\n"), maxFrame: 2}
		require.ErrorIs(t, f.feed([]byte("abc\r\n"), emit), errTCPFrameTooLarge)
		require.ErrorIs(t, (&tcpFramer{mode: tcpFrameFixed, maxFrame: 2}).feed([]byte("a"), emit), ErrProtocol)
	})
}
