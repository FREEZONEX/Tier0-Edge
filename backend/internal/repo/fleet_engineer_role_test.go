package repo_test

import (
	"backend/internal/repo"
	"backend/internal/testkit"
	"context"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestFleetEngineerAssignmentsFollowMembershipAndRevision(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db := store.CommonDB()
	ctx := context.Background()
	require.NoError(t, db.Exec("INSERT INTO sys_user_group(id,group_name) VALUES (881,'Maintenance')").Error)
	require.NoError(t, db.Exec("INSERT INTO sys_user_group_member(group_id,user_id) VALUES (881,1)").Error)
	role := repo.FleetEngineerRole{Name: "Engineer", Actions: []string{"read", "edit"}, Grants: []repo.FleetEngineerGrant{
		{PrincipalType: "group", PrincipalID: "881", NodeID: "local", StreamIDs: []string{"10", "25"}},
		{PrincipalType: "user", PrincipalID: "1", NodeID: "local", StreamIDs: []string{"25", "30"}},
	}}
	saved, err := repo.SaveFleetEngineerRole(ctx, role, 0)
	require.NoError(t, err)
	require.EqualValues(t, 1, saved.Revision)
	assertScope := func(action string, all bool, ids []string) {
		t.Helper()
		got, streams, err := repo.FleetEngineerScope(ctx, 1, "local", action)
		require.NoError(t, err)
		require.Equal(t, all, got)
		require.ElementsMatch(t, ids, streams)
	}
	assertScope("edit", false, []string{"10", "25", "30"})
	assertScope("execute", false, nil)
	current, err := repo.FleetEngineerCurrent(ctx, 1)
	require.NoError(t, err)
	require.Len(t, current, 1)
	require.Equal(t, "local", current[0].NodeID)
	none, err := repo.FleetEngineerCurrent(ctx, 938)
	require.NoError(t, err)
	require.Empty(t, none)
	require.NoError(t, db.Exec("DELETE FROM sys_user_group_member WHERE group_id=881 AND user_id=1").Error)
	assertScope("read", false, []string{"25", "30"})
	saved.Actions = []string{"read", "execute"}
	saved.Grants[1].StreamIDs = []string{}
	updated, err := repo.SaveFleetEngineerRole(ctx, saved, saved.Revision)
	require.NoError(t, err)
	require.EqualValues(t, 2, updated.Revision)
	assertScope("execute", true, nil)
	assertScope("edit", false, nil)
	_, err = repo.SaveFleetEngineerRole(ctx, saved, saved.Revision)
	require.ErrorIs(t, err, repo.ErrConflict)
	saved.Grants[1].PrincipalID = "989498"
	_, err = repo.SaveFleetEngineerRole(ctx, saved, updated.Revision)
	require.ErrorIs(t, err, repo.ErrEngineerGrantTarget)
	assertScope("execute", true, nil)
	allRoles, err := repo.FleetEngineerRoles(ctx)
	require.NoError(t, err)
	require.Len(t, allRoles, 1)
	require.Len(t, allRoles[0].Grants, 2)
	require.ErrorIs(t, repo.DeleteFleetEngineerRole(ctx, saved.ID, 1), repo.ErrConflict)
	require.NoError(t, repo.DeleteFleetEngineerRole(ctx, saved.ID, 2))
	assertScope("read", false, nil)
	role.Grants = []repo.FleetEngineerGrant{}
	recreated, err := repo.SaveFleetEngineerRole(ctx, role, 0)
	require.NoError(t, err)
	require.NotEqual(t, saved.ID, recreated.ID)
	assertScope("read", false, nil)
}
