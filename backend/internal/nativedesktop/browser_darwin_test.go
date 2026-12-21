package nativedesktop

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBrowserSocketDirectionAndProcess(t *testing.T) {
	const client = "127.0.0.1:49152->127.0.0.1:18080"
	const chrome = "p1\x00cGoogle Chrome Helper (Aperitif)\x00\nf17\x00n"
	const node = "p2\x00cnode\x00\nf18\x00n"
	const server = "127.0.0.1:18080->127.0.0.1:49152"
	require.True(t, browserSocket(node+server+"\x00\n"+chrome+client+"\x00\n", client))
	require.False(t, browserSocket(chrome+server+"\x00\n"+node+client+"\x00\n", client))
	require.False(t, browserSocket(chrome+client+"1\x00\n", client))
}
