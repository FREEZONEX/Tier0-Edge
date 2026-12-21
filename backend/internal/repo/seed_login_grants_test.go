package repo_test

import (
	"context"
	"testing"

	"backend/internal/config"
	"backend/internal/testkit"
	"github.com/stretchr/testify/require"
)

func TestSeedPreservesLegacyLoginGrants(t *testing.T) {
	for _, legacy := range []bool{true, false} {
		t.Run(map[bool]string{true: "legacy_login", false: "export_only"}[legacy], func(t *testing.T) {
			store, _ := testkit.NewTestDB(t)
			db := store.CommonDB()
			// 模拟旧权限形态及自定义角色，不修改系统角色的默认授权。
			require.NoError(t, db.Exec(`INSERT INTO sys_role_resource(role_id, resource_id) VALUES (9001, 191)`).Error)
			if legacy {
				require.NoError(t, db.Exec(`DELETE FROM sys_resource_info WHERE id = 192`).Error)
				require.NoError(t, db.Exec(`UPDATE sys_resource_info SET resource_key = 'system.login.log' WHERE id = 191`).Error)
			}
			for range 2 {
				require.NoError(t, store.Seed(context.Background(), config.SecurityConf{InitialAdminPassword: t.Name()}, config.GatewayConf{}))
			}
			var count int64
			require.NoError(t, db.Table("sys_role_resource").Where("role_id = 9001 AND resource_id = 192 AND deleted_time = 0").Count(&count).Error)
			if legacy {
				require.EqualValues(t, 1, count)
			} else {
				require.Zero(t, count)
			}
		})
	}
}

func TestSeedSplitsConnectAndDataOnce(t *testing.T) {
	ctx := context.Background()
	store, _ := testkit.NewTestDB(t)
	db := store.CommonDB()
	require.NoError(t, db.Exec("DELETE FROM sys_resource_info WHERE resource_key='uns.connect.page'").Error)
	require.NoError(t, db.Exec("INSERT INTO sys_role_resource(role_id,resource_id) VALUES (9101,212),(9101,3300),(9102,199),(9103,3300)").Error)
	seed := func() {
		require.NoError(t, store.Seed(ctx, config.SecurityConf{InitialAdminPassword: t.Name()}, config.GatewayConf{}))
	}
	grants := func(role int64, expected []int64) {
		var ids []int64
		require.NoError(t, db.Table("sys_role_resource").Where("role_id=? AND deleted_time=0", role).Order("resource_id").Pluck("resource_id", &ids).Error)
		require.Equal(t, expected, ids)
	}
	seed()
	grants(9101, []int64{199, 212, 3300, 3320})
	grants(9102, []int64{199})
	grants(9103, []int64{3300})
	require.NoError(t, db.Exec("DELETE FROM sys_role_resource WHERE role_id=9101 AND resource_id IN (199,3320)").Error)
	seed()
	grants(9101, []int64{212, 3300})
}
