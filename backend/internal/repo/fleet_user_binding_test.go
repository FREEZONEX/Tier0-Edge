package repo_test

import (
	"context"
	"testing"

	"backend/internal/repo"
	"backend/internal/testkit"

	"github.com/stretchr/testify/require"
)

// Edge 接收中心用户快照后，本机维护账号不依赖中心的分配表，也不能接受过期快照。
func TestFleetUserSyncWithoutCenterAssignments(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db := store.CommonDB()
	require.NoError(t, db.Exec("ALTER TABLE IF EXISTS fleet_account_assignment RENAME TO unused_center_assignments").Error)

	ctx := context.Background()
	iam := repo.NewIAMRepo(db)
	input := repo.ClusterUserSyncApplyInput{
		CenterIdentity: "center-a", CenterType: "host", FleetNodeID: "edge-a",
		SourceRevision: 2, Complete: true, DefaultPasswordHash: "disabled", ActorID: 1,
		Users: []repo.ClusterUserSyncItem{{UserID: 72, UserName: "edge-operator", Status: 1}},
	}
	result, err := iam.ApplyFleetUserSnapshot(ctx, input)
	require.NoError(t, err)
	require.Len(t, result.CreatedUsers, 1)
	ids, err := iam.FleetSyncedUserIDs(ctx, input.CenterIdentity, input.FleetNodeID)
	require.NoError(t, err)
	require.Len(t, ids, 1)

	input.SourceRevision = 1
	input.Users = nil
	_, err = iam.ApplyFleetUserSnapshot(ctx, input)
	require.ErrorIs(t, err, repo.ErrConflict)

	info, err := iam.UpdateUser(ctx, repo.UserUpdate{UserID: ids[0], ActorID: 1, NickName: "Local Operator", Status: 1})
	require.NoError(t, err)
	require.Equal(t, "Local Operator", info["nickName"])
	require.NoError(t, iam.BatchUpdateUsers(ctx, repo.UserBatchUpdate{
		UserIDs: ids, ActorID: 1, HasRole: true, RoleID: repo.SystemRoleOperatorID,
	}))
	require.NoError(t, iam.DeleteUser(ctx, ids[0], 1))
}
