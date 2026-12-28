package fleetapi

import (
	"testing"

	"backend/internal/contextx"
	"github.com/stretchr/testify/require"
)

func TestFleetReconnectPermission(t *testing.T) {
	const op = "connectionReconnect"
	user := contextx.Subject{UserID: 1, AuthType: "session"}
	require.False(t, OperationAllowed(op, user))
	user.ResourceKeys = map[string]struct{}{"fleet.connection.manage": {}}
	require.True(t, OperationAllowed(op, user))
	user.MCPRestricted = true
	user.MCPScopes = []string{"fleet.local"}
	require.False(t, OperationAllowed(op, user))
	user.MCPRestricted = false
	user.AuthType = "apiKey"
	require.False(t, OperationAllowed(op, user))
}
