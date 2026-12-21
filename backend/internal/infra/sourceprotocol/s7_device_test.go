package sourceprotocol

import (
	"context"
	"os"
	"testing"
	"time"

	"backend/internal/domain/sourcestream"
	"github.com/stretchr/testify/require"
)

// TestS7AgainstRealController exercises the adapter against an independent S7
// implementation (Snap7's server), so the COTP/S7comm exchange and the point
// encoding are checked beyond the fake transport. It is opt-in:
//
//	TEST_S7_ENDPOINT=s7://127.0.0.1:1102 go test -run TestS7AgainstRealController
//
// The simulator's DB1 layout is described in the script that starts it.
func TestS7AgainstRealController(t *testing.T) {
	endpoint := os.Getenv("TEST_S7_ENDPOINT")
	if endpoint == "" {
		t.Skip("set TEST_S7_ENDPOINT to an S7 controller to run this integration check")
	}
	handler := NewS7Handler()
	t.Cleanup(handler.Close)
	request := wireRequest{
		SourceID: 91,
		Definition: sourcestream.SourceDefinition{
			Name: "S7 integration", Protocol: sourcestream.S7, Endpoint: endpoint, RuntimeLocation: "local",
			S7: &sourcestream.S7Options{Rack: 0, Slot: 1, Points: []sourcestream.S7Point{
				{ID: "temperature", Area: "db", DBNumber: 1, Start: 0, Size: 4, DataType: "float32", Unit: "°C"},
				{ID: "setpoint", Area: "db", DBNumber: 1, Start: 4, Size: 4, DataType: "float32", Writable: true},
				{ID: "signed", Area: "db", DBNumber: 1, Start: 8, Size: 2, DataType: "int16"},
				{ID: "switch", Area: "db", DBNumber: 1, Start: 10, Size: 1, DataType: "bool"},
				{ID: "label", Area: "db", DBNumber: 1, Start: 12, Size: 8, DataType: "string"},
			}},
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	require.NoError(t, handler.Probe(ctx, request))

	resources, err := handler.Discover(ctx, request)
	require.NoError(t, err)
	require.Len(t, resources, 5)

	value, err := handler.Invoke(ctx, request, "s7:temperature", map[string]any{"operation": "read"})
	require.NoError(t, err)
	require.Equal(t, 21.5, value)

	value, err = handler.Invoke(ctx, request, "s7:signed", map[string]any{"operation": "read"})
	require.NoError(t, err)
	require.Equal(t, int64(-2), value)

	value, err = handler.Invoke(ctx, request, "s7:switch", map[string]any{"operation": "read"})
	require.NoError(t, err)
	require.Equal(t, true, value)

	value, err = handler.Invoke(ctx, request, "s7:label", map[string]any{"operation": "read"})
	require.NoError(t, err)
	require.Equal(t, "snap7", value)

	// Whatever is written must read back from the device. The simulator keeps
	// its memory between runs, so the check is round-trip, not an initial value.
	before, err := handler.Invoke(ctx, request, "s7:setpoint", map[string]any{"operation": "read"})
	require.NoError(t, err)
	target := 42.5
	if before == target {
		target = 21.5
	}
	_, err = handler.Invoke(ctx, request, "s7:setpoint", map[string]any{"operation": "write", "value": target})
	require.NoError(t, err)
	after, err := handler.Invoke(ctx, request, "s7:setpoint", map[string]any{"operation": "read"})
	require.NoError(t, err)
	require.Equal(t, target, after)
}
