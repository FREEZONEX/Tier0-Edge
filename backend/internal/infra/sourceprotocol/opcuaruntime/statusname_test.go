package opcuaruntime

import (
	"encoding/json"
	"os"
	"strconv"
	"testing"

	"github.com/gopcua/opcua/ua"
	"github.com/stretchr/testify/require"
)

// loadStatusSnapshot reads the node-opcua snapshot: decimal value -> name.
func loadStatusSnapshot(t *testing.T) map[ua.StatusCode]string {
	t.Helper()
	data, err := os.ReadFile("testdata/node_opcua_status_codes.json")
	require.NoError(t, err)
	var raw map[string]string
	require.NoError(t, json.Unmarshal(data, &raw))
	require.NotEmpty(t, raw)
	out := make(map[ua.StatusCode]string, len(raw))
	for value, name := range raw {
		code, err := strconv.ParseUint(value, 10, 32)
		require.NoError(t, err)
		out[ua.StatusCode(code)] = name
	}
	return out
}

func TestStatusNameMatchesNodeOPCUASnapshot(t *testing.T) {
	for code, name := range loadStatusSnapshot(t) {
		require.Equal(t, name, statusName(code), "code 0x%08X", uint32(code))
	}
}

func TestStatusNameSpecialCodes(t *testing.T) {
	require.Equal(t, "Good", statusName(ua.StatusOK))
	require.Equal(t, "Uncertain", statusName(ua.StatusUncertain))
	require.Equal(t, "Bad", statusName(ua.StatusBad))
}

func TestStatusNameUnknownCode(t *testing.T) {
	// node-opcua falls back to its Bad constant for a code outside its table.
	require.Equal(t, "Bad", statusName(ua.StatusCode(0xA5A50000)))
	// Named info bits are appended after masking, as node-opcua does.
	require.Equal(t, "Bad#Overflow", statusName(ua.StatusCode(0xA5A50080)))
	require.Equal(t, "BadUnexpectedError#Overflow", statusName(ua.StatusCode(0x80010080)))
}

func TestStatusNameCoversGopcuaCodes(t *testing.T) {
	for code := range ua.StatusCodes {
		require.NotEmpty(t, statusName(code), "gopcua code 0x%08X", uint32(code))
	}
}
