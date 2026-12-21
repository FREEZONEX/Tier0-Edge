package repo_test

// 验证存储策略合并会保留三份配置和已接收队列的调度快照，且重启不会恢复旧表。
// 验证首次设置上传策略和更新同步范围时，其他策略及各自 revision 保持独立。

import (
	"context"
	"os"
	"testing"

	"backend/internal/repo"
	"backend/internal/testkit"

	"github.com/stretchr/testify/require"
)

func TestStoragePolicyMigrationPreservesIndependentSettings(t *testing.T) {
	ctx := context.Background()
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	for _, legacy := range []string{
		"042__global_storage_policy",
		"047__storage_sync_scope",
		"058__storage_upload_policy",
	} {
		sql, err := os.ReadFile("migrations/versions/sink/V3.0.0_" + legacy + ".sql")
		require.NoError(t, err)
		require.NoError(t, db.Exec(string(sql)).Error)
	}
	require.NoError(t, db.Exec(`
INSERT INTO public.uns_global_storage_policy VALUES ('edge','both',7,'old-center',123);
INSERT INTO public.uns_storage_sync_scope VALUES ('edge','selected','["collection"]',9), ('other','all','[]',2);
INSERT INTO public.uns_storage_upload_policy VALUES ('edge','periodic',60000,11,345);
INSERT INTO public.uns_collection_storage_outbox(event_id,event_type,payload,release_at_ms,upload_policy_revision)
VALUES ('accepted-event','fixture','{}',420000,10);
DELETE FROM sys_schema_migration WHERE scope='sink' AND version='3.0.0' AND sequence=77 AND name='merge_storage_policy';
`).Error)

	for i := 0; i < 2; i++ {
		require.NoError(t, store.Migrate(ctx))

		destination, err := repo.GlobalStorage(db)
		require.NoError(t, err)
		require.Equal(t, repo.GlobalStoragePolicy{ID: "edge", Mode: "both", Revision: 7, CenterID: "old-center", UpdatedAt: 123}, destination)
		scope, err := repo.CollectionSyncScope(db)
		require.NoError(t, err)
		require.Equal(t, repo.StorageSyncScope{ID: "edge", Mode: "selected", Revision: 9, CollectionIDs: []string{"collection"}}, scope)
		upload, err := repo.GetStorageUploadPolicy(ctx)
		require.NoError(t, err)
		require.Equal(t, "periodic", upload.Mode)
		require.NotNil(t, upload.FlushIntervalMS)
		require.EqualValues(t, 60000, *upload.FlushIntervalMS)
		require.EqualValues(t, 11, upload.Revision)
		require.EqualValues(t, 345, upload.EffectiveAt)

		var legacyScopeRevision int64
		require.NoError(t, db.Raw("SELECT scope_revision FROM public.uns_storage_policy WHERE id='other'").Scan(&legacyScopeRevision).Error)
		require.EqualValues(t, 2, legacyScopeRevision)
		var preserved int64
		require.NoError(t, db.Raw(`SELECT count(*) FROM public.uns_collection_storage_outbox
			WHERE event_id='accepted-event' AND release_at_ms=420000 AND upload_policy_revision=10`).Scan(&preserved).Error)
		require.EqualValues(t, 1, preserved)
		for _, oldTable := range []string{"uns_global_storage_policy", "uns_storage_sync_scope", "uns_storage_upload_policy"} {
			var exists bool
			require.NoError(t, db.Raw("SELECT to_regclass(?) IS NOT NULL", "public."+oldTable).Scan(&exists).Error)
			require.False(t, exists, oldTable)
		}
	}
}

func TestStorageUploadPolicyFirstSavePreservesOtherSettings(t *testing.T) {
	ctx := context.Background()
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	destination := repo.GlobalStoragePolicy{ID: "edge", Mode: "both", Revision: 6, CenterID: "target", UpdatedAt: 333}
	require.NoError(t, repo.SaveGlobalStorage(db, destination))

	scope, err := repo.CollectionSyncScope(db)
	require.NoError(t, err)
	require.Equal(t, repo.StorageSyncScope{ID: "edge", Mode: "selected", CollectionIDs: []string{}}, scope)
	scope.Mode, scope.Revision = "all", 5
	require.NoError(t, repo.SaveStorageSyncScope(db, scope))
	upload, err := repo.GetStorageUploadPolicy(ctx)
	require.NoError(t, err)
	require.Equal(t, repo.StorageUploadPeriodic, upload.Mode)
	require.EqualValues(t, 5000, *upload.FlushIntervalMS)
	require.Zero(t, upload.Revision)

	config := repo.StorageUploadConfig{Mode: "immediate"}
	upload, updated, err := repo.SaveStorageUploadPolicy(ctx, 0, config)
	require.NoError(t, err)
	require.True(t, updated)
	require.EqualValues(t, 1, upload.Revision)
	upload, updated, err = repo.SaveStorageUploadPolicy(ctx, 0, config)
	require.NoError(t, err)
	require.False(t, updated)
	require.EqualValues(t, 1, upload.Revision)
	upload, updated, err = repo.SaveStorageUploadPolicy(ctx, 1, config)
	require.NoError(t, err)
	require.True(t, updated)
	require.EqualValues(t, 2, upload.Revision)

	gotScope, err := repo.CollectionSyncScope(db)
	require.NoError(t, err)
	require.Equal(t, scope, gotScope)
	gotDestination, err := repo.GlobalStorage(db)
	require.NoError(t, err)
	require.Equal(t, destination, gotDestination)
}
