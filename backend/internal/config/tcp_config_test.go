package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTCPSourcePortDefaultsAndEnvironment(t *testing.T) {
	t.Setenv("SOURCE_TCP_PORT_START", "")
	t.Setenv("SOURCE_TCP_PORT_END", "")
	var c Config
	c.Normalize()
	require.Equal(t, 31200, c.SourceStream.TCPPortStart)
	require.Equal(t, 31209, c.SourceStream.TCPPortEnd)

	t.Setenv("SOURCE_TCP_PORT_START", "32500")
	t.Setenv("SOURCE_TCP_PORT_END", "32519")
	c = Config{}
	c.Normalize()
	require.Equal(t, 32500, c.SourceStream.TCPPortStart)
	require.Equal(t, 32519, c.SourceStream.TCPPortEnd)
}
