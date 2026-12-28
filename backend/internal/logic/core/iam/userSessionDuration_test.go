// 验证账号级登录时长的签发、继承与重置，保护已有会话，拒绝非法值与非管理员写入。
package iam

import (
	"testing"
	"time"

	"backend/internal/domain/auth"
	"backend/internal/repo"
	"backend/internal/svc/svctest"
	"backend/internal/types"

	"github.com/stretchr/testify/require"
)

func TestUserLoginSessionDuration(t *testing.T) {
	svc, ctx := newSvcEnv(t)
	settings := repo.NewSystemSettingRepo(ctx)
	require.NoError(t, settings.PutSetting(ctx, auth.SystemSettingKeyLoginSessionDuration, auth.SessionDuration1d))

	create := NewUserCreateLogic(ctx, svc)
	req := types.UserSaveReq{
		Username: "display", Password: "Display@123", Enabled: true,
		RoleList: []types.UserRoleReq{{RoleId: repo.SystemRoleOperatorID}},
	}
	permanent := auth.SessionDurationPermanent
	req.LoginSessionDuration = &permanent
	resp, err := create.UserCreate(&req)
	require.NoError(t, err)
	display := respData(t, resp)
	require.Equal(t, permanent, display["loginSessionDuration"])
	id := display["userId"].(int64)

	req.Username, req.LoginSessionDuration = "ordinary", nil
	_, err = create.UserCreate(&req)
	require.NoError(t, err)
	login := func(name, duration string) string {
		t.Helper()
		result, err := svc.App.Auth.Login(ctx, name, req.Password)
		require.NoError(t, err)
		_, expires, err := svc.App.Auth.ValidateMiniEntrySession(ctx, result.Token)
		require.NoError(t, err)
		require.WithinDuration(t, time.Now().Add(auth.TTLForLoginSessionDuration(duration)), expires, 3*time.Second)
		require.Equal(t, result.SessionExpireAt, expires.UTC().Format(time.RFC3339))
		return result.Token
	}
	original := login("display", permanent)
	login("ordinary", auth.SessionDuration1d)

	update := NewUserUpdateLogic(ctx, svc)
	edit := types.UserUpdateReq{Id: id, FirstName: "Workshop"}
	_, err = update.UserUpdate(&edit)
	require.NoError(t, err)
	users, err := svc.App.IAM.Users(ctx)
	require.NoError(t, err)
	found := false
	for _, user := range users {
		if user["userId"] == id {
			found = true
			require.Equal(t, permanent, user["loginSessionDuration"])
		}
	}
	require.True(t, found)

	week := auth.SessionDuration7d
	edit = types.UserUpdateReq{Id: id, LoginSessionDuration: &week}
	_, err = update.UserUpdate(&edit)
	require.NoError(t, err)
	require.NoError(t, settings.PutSetting(ctx, auth.SystemSettingKeyLoginSessionDuration, auth.SessionDuration12h))
	login("display", week)
	login("ordinary", auth.SessionDuration12h)
	inherit := ""
	edit.LoginSessionDuration = &inherit
	_, err = update.UserUpdate(&edit)
	require.NoError(t, err)
	login("display", auth.SessionDuration12h)
	_, expires, err := svc.App.Auth.ValidateMiniEntrySession(ctx, original)
	require.NoError(t, err)
	require.WithinDuration(t, time.Now().Add(auth.TTLForLoginSessionDuration(permanent)), expires, 10*time.Second)
}

func TestUserLoginSessionDurationValidation(t *testing.T) {
	svc, ctx := newSvcEnv(t)
	id := mustCreateUser(t, svc, ctx, "ordinary", repo.SystemRoleOperatorID)
	operator := svctest.CtxWithUser(id)
	create := types.UserSaveReq{
		Username: "unapproved", Password: "Screen@123",
		RoleList: []types.UserRoleReq{{RoleId: repo.SystemRoleOperatorID}},
	}
	edit := types.UserUpdateReq{Id: id}
	for _, value := range []string{auth.SessionDurationPermanent, ""} {
		create.LoginSessionDuration, edit.LoginSessionDuration = &value, &value
		_, err := NewUserCreateLogic(operator, svc).UserCreate(&create)
		requireHTTPError(t, err, 403)
		_, err = NewUserUpdateLogic(operator, svc).UserUpdate(&edit)
		requireHTTPError(t, err, 403)
	}
	invalid := "1000d"
	create.LoginSessionDuration, edit.LoginSessionDuration = &invalid, &invalid
	_, err := NewUserCreateLogic(ctx, svc).UserCreate(&create)
	requireHTTPError(t, err, 400)
	_, err = NewUserUpdateLogic(ctx, svc).UserUpdate(&edit)
	requireHTTPError(t, err, 400)
	user, err := repo.NewIAMRepo(ctx).GetUserByID(ctx, id)
	require.NoError(t, err)
	require.Empty(t, user.LoginSessionDuration)
}
