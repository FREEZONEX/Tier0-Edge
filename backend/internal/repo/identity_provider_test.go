package repo_test

// 测试目标：身份源配置存储，覆盖版本并发、不可变标识与软删除。
// 异常情况：陈旧版本更新、issuer/client_id 变更、删除后读写与重复主键。

import (
	"context"
	"testing"

	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/stretchr/testify/require"
)

func TestIdentityProviderRevisionAndDeletion(t *testing.T) {
	testkit.NewTestDB(t)
	ctx := context.Background()
	r := repo.NewIdentityProviderRepo(ctx)
	row := repo.IdentityProvider{Name: "SSO", Issuer: "https://idp.example", ClientID: "client", AuthMethod: "none", Enabled: true}
	require.NoError(t, r.Create(ctx, &row))
	require.NotEmpty(t, row.ID)
	require.EqualValues(t, 1, row.Revision)
	duplicate := row
	require.Error(t, r.Create(ctx, &duplicate))
	stale := row
	row.Name = "Renamed"
	require.NoError(t, r.Update(ctx, &row))
	require.EqualValues(t, 2, row.Revision)
	require.ErrorIs(t, r.Update(ctx, &stale), repo.ErrConflict)
	for _, mutate := range []func(*repo.IdentityProvider){
		func(p *repo.IdentityProvider) { p.Issuer = "https://different.example" },
		func(p *repo.IdentityProvider) { p.ClientID = "other-client" },
	} {
		changed := row
		mutate(&changed)
		require.ErrorIs(t, r.Update(ctx, &changed), repo.ErrConflict)
	}
	stored, err := r.Get(ctx, row.ID)
	require.NoError(t, err)
	require.Equal(t, row, stored)
	rows, err := r.List(ctx)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.NoError(t, r.Delete(ctx, row.ID))
	_, err = r.Get(ctx, row.ID)
	require.ErrorIs(t, err, repo.ErrNotFound)
	require.ErrorIs(t, r.Update(ctx, &row), repo.ErrConflict)
	rows, err = r.List(ctx)
	require.NoError(t, err)
	require.Empty(t, rows)
	require.ErrorIs(t, r.Delete(ctx, row.ID), repo.ErrNotFound)
}
