package repo_test

// 测试目标：独立 OIDC 账号映射与增量迁移。
// 覆盖按 provider/issuer/sub 精确匹配、隔离微软映射、注册事务、重复绑定回滚和迁移幂等。
// 异常情况：不存在的用户/身份源、重复 subject、无效输入，确保不残留用户或角色配置。

import (
	"context"
	"sync"
	"testing"

	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/stretchr/testify/require"
)

func newOIDCRepoProvider(t *testing.T, ctx context.Context, name string) repo.IdentityProvider {
	t.Helper()
	p := repo.IdentityProvider{Name: name, Issuer: "https://idp.example", ClientID: "client", AuthMethod: "none", Enabled: true}
	require.NoError(t, repo.NewIdentityProviderRepo(ctx).Create(ctx, &p))
	return p
}

func TestOIDCIdentityIsolatedMapping(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	r := repo.NewIAMRepo(ctx)
	p := newOIDCRepoProvider(t, ctx, "First source")
	identity := repo.OIDCIdentity{ProviderID: p.ID, Issuer: p.Issuer, SubjectID: "employee"}
	require.NoError(t, r.LinkExternalIdentity(ctx, 1, repo.ExternalIdentity{Provider: "microsoft", Issuer: p.Issuer, TenantID: "tenant", SubjectID: "employee"}))
	_, err := r.FindOIDCIdentity(ctx, p.ID, p.Issuer, "employee")
	require.ErrorIs(t, err, repo.ErrNotFound)
	require.NoError(t, r.LinkOIDCIdentity(ctx, 1, identity))
	linked, err := r.FindOIDCIdentity(ctx, p.ID, p.Issuer, "employee")
	require.NoError(t, err)
	require.EqualValues(t, 1, linked.UserID)
	require.NotZero(t, linked.ID)
	require.False(t, linked.CreatedAt.IsZero())
	require.Equal(t, linked.CreatedAt, linked.UpdatedAt)
	require.Error(t, r.LinkOIDCIdentity(ctx, 1, identity))
	for _, keys := range [][3]string{{"other", p.Issuer, "employee"}, {p.ID, p.Issuer + "/", "employee"}, {p.ID, p.Issuer, "Employee"}} {
		_, err := r.FindOIDCIdentity(ctx, keys[0], keys[1], keys[2])
		require.ErrorIs(t, err, repo.ErrNotFound)
	}
	other := newOIDCRepoProvider(t, ctx, "Second source")
	identity.ProviderID = other.ID
	require.NoError(t, r.LinkOIDCIdentity(ctx, 1, identity))
	for _, invalid := range []repo.OIDCIdentity{{}, {ProviderID: p.ID, Issuer: p.Issuer}, {ProviderID: p.ID, SubjectID: "x"}, {Issuer: p.Issuer, SubjectID: "x"}} {
		require.ErrorIs(t, r.LinkOIDCIdentity(ctx, 1, invalid), repo.ErrInvalidArgument)
		_, err := r.CreateOIDCUser(ctx, repo.UserCreate{}, invalid)
		require.ErrorIs(t, err, repo.ErrInvalidArgument)
	}
	require.ErrorIs(t, r.LinkOIDCIdentity(ctx, 0, identity), repo.ErrInvalidArgument)
	require.ErrorIs(t, r.LinkOIDCIdentity(ctx, 999999, identity), repo.ErrNotFound)
	identity.ProviderID = "missing-provider"
	require.Error(t, r.LinkOIDCIdentity(ctx, 1, identity))
	require.NoError(t, repo.NewIdentityProviderRepo(ctx).Delete(ctx, p.ID))
	// Soft deletion preserves the immutable identity mapping for audit, not login.
	_, err = r.FindOIDCIdentity(ctx, p.ID, p.Issuer, "employee")
	require.NoError(t, err)
	var microsoftCount int64
	require.NoError(t, store.CommonDB().Table("sys_user_identity").Count(&microsoftCount).Error)
	require.EqualValues(t, 1, microsoftCount)
}

func TestOIDCIdentityRegistrationRollbackAndConcurrency(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	r := repo.NewIAMRepo(ctx)
	p := newOIDCRepoProvider(t, ctx, "Source")
	identity := repo.OIDCIdentity{ProviderID: p.ID, Issuer: p.Issuer, SubjectID: "employee"}
	input := repo.UserCreate{UserName: "employee", Email: "same@example.com", Password: "hashed-password", Status: 1, RoleID: repo.SystemRoleOperatorID}
	user, err := r.CreateOIDCUser(ctx, input, identity)
	require.NoError(t, err)
	linked, err := r.FindOIDCIdentity(ctx, p.ID, p.Issuer, "employee")
	require.NoError(t, err)
	require.Equal(t, user.ID, linked.UserID)
	var workspaceCount, configCount int64
	require.NoError(t, store.CommonDB().Table("sys_workspace_user").Where("user_id = ?", user.ID).Count(&workspaceCount).Error)
	require.NoError(t, store.CommonDB().Table("sys_user_config").Where("user_id = ?", user.ID).Count(&configCount).Error)
	require.EqualValues(t, 1, workspaceCount)
	require.EqualValues(t, 1, configCount)
	input.UserName = "must-rollback"
	_, err = r.CreateOIDCUser(ctx, input, identity)
	require.Error(t, err)
	_, err = r.GetUserByUsername(ctx, input.UserName)
	require.ErrorIs(t, err, repo.ErrNotFound)
	badInput := input
	badInput.RoleID = -1
	_, err = r.CreateOIDCUser(ctx, badInput, identity)
	require.Error(t, err)
	identity.SubjectID = "new-subject"
	identity.ProviderID = "missing-provider"
	_, err = r.CreateOIDCUser(ctx, input, identity)
	require.Error(t, err)
	_, err = r.GetUserByUsername(ctx, input.UserName)
	require.ErrorIs(t, err, repo.ErrNotFound)
	identity.ProviderID = p.ID
	// Separate usernames racing to claim one external subject must produce one user.
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for _, name := range []string{"concurrent-a", "concurrent-b"} {
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			candidate := input
			candidate.UserName = name
			_, createErr := r.CreateOIDCUser(ctx, candidate, identity)
			results <- createErr
		}(name)
	}
	wg.Wait()
	close(results)
	successes := 0
	for err := range results {
		if err == nil {
			successes++
		}
	}
	require.Equal(t, 1, successes)
	var userCount int64
	require.NoError(t, store.CommonDB().Table("sys_user_info").Where("user_name IN ?", []string{"concurrent-a", "concurrent-b"}).Count(&userCount).Error)
	require.EqualValues(t, 1, userCount)
	// Email is display data: a distinct subject may create a distinct account.
	identity.SubjectID = "another-subject"
	input.UserName = "another-employee"
	another, err := r.CreateOIDCUser(ctx, input, identity)
	require.NoError(t, err)
	require.NotEqual(t, user.ID, another.ID)
}

func TestOIDCAdditiveMigrationIdempotent(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db := store.CommonDB()
	ctx := context.Background()
	r := repo.NewIAMRepo(ctx)
	legacy := repo.ExternalIdentity{Provider: "microsoft", Issuer: "https://login.microsoftonline.com/tenant/v2.0", TenantID: "tenant", SubjectID: "employee"}
	require.NoError(t, r.LinkExternalIdentity(ctx, 1, legacy))
	before, err := r.GetUserByID(ctx, 1)
	require.NoError(t, err)
	// An existing 3.0 installation already has newer migrations in both ledgers.
	require.NoError(t, db.Exec("DROP TABLE sys_oidc_identity; DROP TABLE sys_identity_provider").Error)
	oidcLedger := db.Table("sys_schema_migration").Where("scope = ? AND version = ? AND sequence IN (6, 7)", "common", "2.2.7")
	require.NoError(t, db.Exec("DELETE FROM sys_schema_migration WHERE scope='common' AND version='2.2.7' AND sequence IN (6, 7)").Error)
	require.NoError(t, store.Migrate(ctx))
	var applied int64
	require.NoError(t, oidcLedger.Where("success").Count(&applied).Error)
	require.EqualValues(t, 2, applied)
	p := newOIDCRepoProvider(t, ctx, "After upgrade")
	require.NoError(t, r.LinkOIDCIdentity(ctx, 1, repo.OIDCIdentity{ProviderID: p.ID, Issuer: p.Issuer, SubjectID: "employee"}))
	require.NoError(t, store.Migrate(ctx))
	mapping, err := r.FindOIDCIdentity(ctx, p.ID, p.Issuer, "employee")
	require.NoError(t, err)
	require.EqualValues(t, 1, mapping.UserID)
	_, err = r.FindExternalIdentity(ctx, legacy.Provider, legacy.Issuer, legacy.TenantID, legacy.SubjectID)
	require.NoError(t, err)
	after, err := r.GetUserByID(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.False(t, db.Migrator().HasTable("sys_auth_session"))
	require.False(t, db.Migrator().HasColumn("sys_user_info", "auth_not_before"))
}

func TestOIDCIdentityDefaultGroup(t *testing.T) {
	testkit.NewTestDB(t)
	ctx := context.Background()
	r := repo.NewIAMRepo(ctx)
	provider := newOIDCRepoProvider(t, ctx, "Group source")
	groups := repo.NewUserGroupRepo(ctx)
	group, err := groups.Create(ctx, "SSO Employees", "", 1)
	require.NoError(t, err)
	input := repo.UserCreate{UserName: "group-employee", Password: "hashed-password", Status: 1, RoleID: repo.SystemRoleOperatorID}
	identity := repo.OIDCIdentity{ProviderID: provider.ID, Issuer: provider.Issuer, SubjectID: "employee"}
	user, err := r.CreateOIDCUser(ctx, input, identity, group.ID)
	require.NoError(t, err)
	members, err := groups.ListMembers(ctx, group.ID)
	require.NoError(t, err)
	require.Len(t, members, 1)
	require.Equal(t, user.ID, members[0].UserID)
	require.NoError(t, groups.Delete(ctx, group.ID, 1))
	input.UserName, identity.SubjectID = "removed-group-employee", "other"
	next, err := r.CreateOIDCUser(ctx, input, identity, group.ID)
	require.NoError(t, err)
	require.NotZero(t, next.ID)
	members, err = groups.ListMembers(ctx, group.ID)
	require.NoError(t, err)
	require.Empty(t, members)
}
