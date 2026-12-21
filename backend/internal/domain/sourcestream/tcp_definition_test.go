package sourcestream

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTCPDefinitionValidation(t *testing.T) {
	valid := SourceDefinition{Name: "TCP", Protocol: TCP, Endpoint: "tcp://127.0.0.1:1234", RuntimeLocation: "local", TCP: &TCPOptions{Framing: "delimiter", DelimiterHex: "0d0a", MaxFrameBytes: 1024}}
	require.NoError(t, valid.Validate())
	require.True(t, valid.Supports(Publish))
	require.False(t, valid.Supports(Subscribe))
	for _, options := range []TCPOptions{
		{Framing: "delimiter", DelimiterHex: "a", MaxFrameBytes: 1024},
		{Framing: "delimiter", MaxFrameBytes: 1024},
		{Framing: "fixed", FixedSize: 10, MaxFrameBytes: 9},
		{Framing: "chunk", MaxFrameBytes: 65537},
		{Framing: "chunk", MaxFrameBytes: 10, IdleTimeoutMs: 500},
	} {
		copy := valid
		copy.TCP = &options
		require.Error(t, copy.Validate())
	}
	server := valid
	server.Role = ServerRole
	server.Endpoint = "tcp://managed:31200"
	require.NoError(t, server.Validate())
	server.Endpoint = "tcp://127.0.0.1:31200"
	require.Error(t, server.Validate())
}
