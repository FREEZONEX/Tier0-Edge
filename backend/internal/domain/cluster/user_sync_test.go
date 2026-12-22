package cluster

import (
	"backend/internal/domain/auth"
	"backend/internal/testkit"
	"context"
	"crypto/rand"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
	"os"
	"path/filepath"
	"testing"

	"backend/internal/repo"

	"github.com/stretchr/testify/assert"
)

func TestCompleteUserSyncLogInput(t *testing.T) {
	completeUserSyncLogInput(nil, repo.ClusterUserSyncApplyResult{}, nil)

	input := &userSyncLogInput{Transport: "http"}
	completeUserSyncLogInput(input, repo.ClusterUserSyncApplyResult{CreatedUsers: []map[string]any{{"u": 1}}}, nil)
	assert.Equal(t, repo.CloudSyncLogStatusSuccess, input.Status)
	assert.Equal(t, syncResultCodeUserApplied, input.ResultCode)
	assert.Contains(t, input.Summary, "created=1")
	assert.Contains(t, input.Details, "transport")
	assert.Equal(t, "defaultPassword", input.Details["passwordPolicy"])

	completeUserSyncLogInput(input, repo.ClusterUserSyncApplyResult{}, context.DeadlineExceeded)
	assert.Equal(t, repo.CloudSyncLogStatusFailed, input.Status)
	assert.Equal(t, syncResultCodeUserFailed, input.ResultCode)

	completeUserSyncLogInput(input, repo.ClusterUserSyncApplyResult{Conflicts: []map[string]any{{"x": 1}}}, nil)
	assert.Equal(t, repo.CloudSyncLogStatusPartial, input.Status)
	assert.Equal(t, syncResultCodeUserPartial, input.ResultCode)
}

func TestUserSyncLogResponse(t *testing.T) {
	assert.Empty(t, userSyncLogResponse(nil))
	row := &repo.UnsCloudSyncLog{ID: 3, Status: repo.CloudSyncLogStatusSuccess, Summary: "s"}
	resp := userSyncLogResponse(row)
	assert.Equal(t, int64(3), resp["id"])
	assert.Equal(t, "s", resp["summary"])
}

func TestDisplayEndpoint(t *testing.T) {
	assert.Equal(t, "", displayEndpoint(""))
	assert.Equal(t, "https://e.x/a", displayEndpoint("https://e.x/a?token=1&b=2"))
	assert.Equal(t, "not-a-url", displayEndpoint("not-a-url"))
}

func TestFleetFirstLoginAndResync(t *testing.T) {
	ctx := t.Context()
	store, _ := testkit.NewTestDB(t)
	svc := &Service{}
	svc.cfg.IdentityDir = t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(svc.cfg.IdentityDir, "connection.json"), []byte(`{"nodeId":"edge-1","centerId":"center-1"}`), 0600))
	claims := FleetServiceClaims{Issuer: "center-1", Scope: "users.apply", ResourceID: "node"}
	const name = "synced-operator"
	req := FleetUserSnapshotRequest{EventID: "initial", Snapshot: repo.FleetAssignedUserSnapshot{
		FleetNodeID: "edge-1", Revision: 1,
		Users: []repo.ClusterUserSyncItem{{UserID: 72, UserName: name, Status: 1}},
	}}
	_, err := svc.ApplyFleetUserSnapshot(ctx, claims, req)
	require.NoError(t, err)
	login := auth.New(ctx, rand.Text())
	first, err := login.Login(ctx, name, defaultSyncedUserPassword)
	require.NoError(t, err)
	require.True(t, first.ForceChangePassword)
	password := rand.Text()
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	require.NoError(t, err)
	require.NoError(t, repo.NewIAMRepo(store.CommonDB()).ChangeUserPassword(ctx, first.User.ID, string(hash)))
	req.EventID, req.Snapshot.Revision = "next", 2
	_, err = svc.ApplyFleetUserSnapshot(ctx, claims, req)
	require.NoError(t, err)
	_, err = login.Login(ctx, name, defaultSyncedUserPassword)
	require.Error(t, err)
	next, err := login.Login(ctx, name, password)
	require.NoError(t, err)
	require.False(t, next.ForceChangePassword)
}
