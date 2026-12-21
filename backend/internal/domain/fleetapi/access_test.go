package fleetapi

import (
	"context"
	"testing"

	"backend/internal/contextx"
	"backend/internal/domain/cluster"

	"github.com/stretchr/testify/require"
)

func TestEdgeOperationsDenyCenterAndUnknownRequests(t *testing.T) {
	user := contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{
		"cluster.edge.manage": {}, "fleet.ssh.manage": {}, "fleet.connection.manage": {}, "uns.read": {},
	}}
	ctx := contextx.WithSubject(context.Background(), user)
	for _, op := range []string{"nodesList", "runtimeExecute", "collectionSyncCatalog", "sshConnect", "connectionAccessUnknown", ""} {
		require.False(t, OperationAllowed(op, user), op)
		_, err := (&Service{}).Execute(ctx, op, []byte("{}"))
		require.ErrorIs(t, err, cluster.ErrUnauthorized, op)
	}
	require.True(t, OperationAllowed("connectionAccessGet", user))
	require.False(t, OperationAllowed("connectionUsers", user))
	user.MCPRestricted = true
	user.MCPScopes = []string{"fleet.local"}
	require.True(t, OperationAllowed("localStorageGet", user))
	require.False(t, OperationAllowed("controlGrantsSave", user))
	user.MCPScopes = []string{"fleet.control.grant"}
	require.True(t, OperationAllowed("controlGrantsSave", user))
	user.APIKeyAppID = "app"
	require.False(t, OperationAllowed("controlGrantsSave", user))
}
