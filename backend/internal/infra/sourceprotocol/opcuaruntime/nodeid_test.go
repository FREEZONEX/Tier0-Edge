package opcuaruntime

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/gopcua/opcua/ua"
	"github.com/stretchr/testify/require"
)

// nodeIDFixture is testdata/nodeid_strings.json, recorded from node-opcua
// 2.186.17 resolveNodeId and NodeId.toString, which wrote the opcua:
// references already stored for existing Stream configurations.
type nodeIDFixture struct {
	Accept []struct {
		Input  string `json:"input"`
		NodeID string `json:"nodeId"`
	} `json:"accept"`
	Reject []string `json:"reject"`
}

func loadNodeIDFixture(t *testing.T) nodeIDFixture {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "nodeid_strings.json"))
	require.NoError(t, err)
	var fixture nodeIDFixture
	require.NoError(t, json.Unmarshal(raw, &fixture))
	require.NotEmpty(t, fixture.Accept)
	require.NotEmpty(t, fixture.Reject)
	return fixture
}

// TestParseNodeIDParity pins parsing and spelling against the recorded
// node-opcua behavior, plus a load-spell-load round trip per accepted id.
func TestParseNodeIDParity(t *testing.T) {
	fixture := loadNodeIDFixture(t)
	for _, tc := range fixture.Accept {
		tc := tc
		t.Run(tc.Input, func(t *testing.T) {
			id, err := parseNodeID(tc.Input)
			require.NoError(t, err)
			require.Equal(t, tc.NodeID, nodeIDString(id))
			again, err := parseNodeID(tc.NodeID)
			require.NoError(t, err)
			require.True(t, id.Equal(again))
		})
	}
	for _, input := range fixture.Reject {
		t.Run("reject "+input, func(t *testing.T) {
			_, err := parseNodeID(input)
			require.Error(t, err)
		})
	}
}

func TestNodeIDStringNil(t *testing.T) {
	require.Equal(t, "", nodeIDString(nil))
}

// TestNodeIDStringAlwaysNamespaces pins the reason nodeIDString exists:
// node-opcua spells every node id with the ns= prefix, including namespace 0
// and the compressed wire types, where gopcua omits it.
func TestNodeIDStringAlwaysNamespaces(t *testing.T) {
	require.Equal(t, "ns=0;i=85", nodeIDString(ua.NewTwoByteNodeID(85)))
	require.Equal(t, "ns=0;i=85", nodeIDString(ua.NewFourByteNodeID(0, 85)))
	require.Equal(t, "ns=1;i=4444", nodeIDString(ua.NewFourByteNodeID(1, 4444)))
}

// TestParseNodeIDDivergences pins the two inputs node-opcua resolves but
// parseNodeID rejects. A well-known browse name resolves through node-opcua's
// generated alias table rather than a node id spelling. A GUID with trailing
// junk is kept verbatim by node-opcua after g= or as a bare string; gopcua's
// GUID cannot store the junk, so accepting would silently rewrite the stored
// reference and rejecting keeps the mismatch visible.
func TestParseNodeIDDivergences(t *testing.T) {
	for _, input := range []string{
		"ObjectsFolder",
		"g=72962B91-FA75-4AE6-8D28-B404DC7DAF63XYZ",
		"72962B91-FA75-4AE6-8D28-B404DC7DAF63XYZ",
	} {
		_, err := parseNodeID(input)
		require.Error(t, err, input)
	}
}
