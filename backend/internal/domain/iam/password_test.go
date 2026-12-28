// 验证新密码长度边界、既有凭据兼容性和导入缺省密码。
// 非法密码不能创建用户或覆盖有效凭据。
package iam

import (
	"bytes"
	"strings"
	"testing"

	"backend/internal/repo"

	"github.com/stretchr/testify/require"
	"github.com/xuri/excelize/v2"
	"golang.org/x/crypto/bcrypt"
)

func TestUserPasswordBoundaries(t *testing.T) {
	svc, ctx := newTestIAM(t)
	cmd := UserSaveCommand{Username: "bounds", RoleList: []UserRoleCommand{{RoleID: repo.SystemRoleOperatorID}}, UserID: 1}
	invalid := []string{"short12", strings.Repeat("a", 32) + "1"}
	for _, password := range invalid {
		cmd.Password = password
		_, err := svc.CreateUser(ctx, cmd)
		require.ErrorIs(t, err, ErrInvalidPassword)
	}

	cmd.Password = "initial8"
	created, err := svc.CreateUser(ctx, cmd)
	require.NoError(t, err)
	id := created["userId"].(int64)
	reset := func(password string) error {
		return svc.ResetUserPassword(ctx, UserPasswordResetCommand{UserID: id, Password: password, ActorID: 1})
	}
	change := func(old, password string) error {
		return svc.ChangeCurrentUserPassword(ctx, CurrentUserPasswordCommand{UserID: id, OldPassword: old, NewPassword: password})
	}
	for _, password := range invalid {
		require.ErrorIs(t, reset(password), ErrInvalidPassword)
		require.ErrorIs(t, change(cmd.Password, password), ErrInvalidPassword)
	}
	maxPassword := strings.Repeat("a", 31) + "1"
	require.NoError(t, change(cmd.Password, maxPassword))
	require.NoError(t, change(maxPassword, "changed8"))
	require.NoError(t, reset(maxPassword))
	require.NoError(t, change(maxPassword, "changed9"))

	// Managed sites can already have an initial password longer than the new maximum.
	legacy := strings.Repeat("a", 39) + "2"
	hash, err := bcrypt.GenerateFromPassword([]byte(legacy), bcrypt.MinCost)
	require.NoError(t, err)
	current, err := svc.repo.GetUserByID(ctx, id)
	require.NoError(t, err)
	require.NoError(t, svc.repo.ChangeUserPassword(ctx, current, string(hash)))
	require.NoError(t, change(legacy, "newpass8"))
}

func TestNewPasswordCharacterCount(t *testing.T) {
	require.ErrorIs(t, validateNewPassword(strings.Repeat("界", 7)), ErrInvalidPassword)
	require.NoError(t, validateNewPassword(strings.Repeat("界", 8)))
	require.ErrorIs(t, validateNewPassword(strings.Repeat("界", 25)), ErrInvalidPassword)
}

func TestUserImportPasswordDefault(t *testing.T) {
	svc, ctx := newTestIAM(t)
	raw, err := svc.BuildUserImportTemplate()
	require.NoError(t, err)
	workbook, err := excelize.OpenReader(bytes.NewReader(raw))
	require.NoError(t, err)
	defer workbook.Close()
	require.NoError(t, workbook.SetCellValue("Users", "A2", "imported"))
	require.NoError(t, workbook.SetCellValue("Users", "A3", "invalid"))
	require.NoError(t, workbook.SetCellValue("Users", "F3", "tier0"))
	buf, err := workbook.WriteToBuffer()
	require.NoError(t, err)
	result, err := svc.ImportUsersWorkbook(ctx, "users.xlsx", buf.Bytes(), 1)
	require.NoError(t, err)
	require.Equal(t, map[string]int{"success": 1, "failed": 1, "skipped": 0}, result.Result["users"])
	imported, err := svc.repo.GetUserByUsername(ctx, "imported")
	require.NoError(t, err)
	require.True(t, imported.IsRandomPwd)
	require.NoError(t, bcrypt.CompareHashAndPassword([]byte(imported.Password), []byte("tier0")))
}
