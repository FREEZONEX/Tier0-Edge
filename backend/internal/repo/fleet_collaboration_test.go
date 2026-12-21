package repo_test

import (
	"context"
	"strings"
	"testing"

	"backend/internal/repo"
	"backend/internal/testkit"

	"github.com/stretchr/testify/require"
)

func TestFleetEnrollmentRepairsPinOnlyForRegisteredIdentity(t *testing.T) {
	ctx := context.Background()
	store, _ := testkit.NewTestDB(t)
	fleet := repo.NewFleetRepo(store)
	node := repo.FleetCollaborationNode{
		NodeID: "fn_pin_refresh", InstallationID: "installation",
		PublicKey: "public-key", KeyID: "key-id", Endpoint: "https://edge.example.com",
	}
	_, err := fleet.CreateCollaborationNode(ctx, repo.CreateFleetNodeInput{
		FleetNodeID: node.NodeID, Name: "Legacy enrollment", BranchLimit: repo.FleetNodeQuotaUnlimited,
	})
	require.NoError(t, err)

	mint := func(code string) {
		t.Helper()
		require.NoError(t, fleet.CreateCollaborationEnrollment(ctx, repo.FleetCollaborationEnrollment{
			CodeHash: code, NodeID: node.NodeID, ExpiresAt: 10000,
		}))
	}
	mint("original")
	registered, err := fleet.EnrollCollaborationNode(ctx, "original", "original-proof", node, 100)
	require.NoError(t, err)
	require.Empty(t, registered.TLSFingerprint)

	mint("repair")
	repair := node
	repair.Endpoint = "https://edge.example.com:9443"
	repair.TLSFingerprint = strings.Repeat("a", 64)
	other := repair
	other.PublicKey = "other-public-key"
	_, err = fleet.EnrollCollaborationNode(ctx, "repair", "different-key", other, 200)
	require.ErrorIs(t, err, repo.ErrInvalidArgument)
	repaired, err := fleet.EnrollCollaborationNode(ctx, "repair", "pinned-proof", repair, 210)
	require.NoError(t, err)
	require.Equal(t, registered.RegisteredAt, repaired.RegisteredAt)
	require.Equal(t, repair.Endpoint, repaired.Endpoint)
	require.Equal(t, repair.TLSFingerprint, repaired.TLSFingerprint)

	mint("downgrade")
	_, err = fleet.EnrollCollaborationNode(ctx, "downgrade", "unpinned-proof", node, 300)
	require.ErrorIs(t, err, repo.ErrInvalidArgument)
	_, err = fleet.EnrollCollaborationNode(ctx, "repair", "other-proof", repair, 300)
	require.ErrorIs(t, err, repo.ErrInvalidArgument)

	replayed, err := fleet.EnrollCollaborationNode(ctx, "original", "original-proof", node, 12000)
	require.NoError(t, err)
	require.Equal(t, repaired.RegisteredAt, replayed.RegisteredAt)
	require.Equal(t, repaired.Endpoint, replayed.Endpoint)
	require.Equal(t, repaired.TLSFingerprint, replayed.TLSFingerprint)
}
