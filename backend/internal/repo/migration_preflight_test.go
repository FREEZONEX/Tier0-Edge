package repo_test

// 验证启动迁移的只读预检：旧存储、已知校验和异常仍在基线 DDL 前停止；
// 未知条目保留并跳过本次全部迁移/维护写，两个数据库须完整检查。
import (
	"context"
	"fmt"
	"testing"

	"backend/internal/config"
	"backend/internal/repo"
	"backend/internal/testkit"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestMigrationPreflightRejectsLegacyStorageBeforeDDL(t *testing.T) {
	for _, table := range []string{"uns_meta", "uns_record", "uns_sample"} {
		t.Run(table, func(t *testing.T) {
			store, _ := testkit.NewTestDB(t)
			db := store.UnsDB()
			insertUnknownMigration(t, db, "common")
			require.NoError(t, db.Exec(fmt.Sprintf(`CREATE SCHEMA uns;
				CREATE TABLE uns.%s (id text PRIMARY KEY, data jsonb NOT NULL);
				INSERT INTO uns.%s VALUES ('preserved', '{"value":42}');`, table, table)).Error)
			dropPreflightProbeIndex(t, db)
			err := store.Migrate(context.Background())
			require.ErrorContains(t, err, "legacy uns storage")
			require.ErrorContains(t, err, "one-time offline cutover")
			assertPreflightProbeIndexAbsent(t, db)
			var value int
			require.NoError(t, db.Raw("SELECT (data->>'value')::int FROM uns."+table+" WHERE id='preserved'").Scan(&value).Error)
			require.Equal(t, 42, value)
		})
	}
}

func TestMigrationPreflightRejectsChangedLedgerBeforeDDL(t *testing.T) {
	for _, scope := range []string{"common", "sink"} {
		t.Run(scope, func(t *testing.T) {
			store, _ := testkit.NewTestDB(t)
			db := store.CommonDB()
			var id int64
			require.NoError(t, db.Raw("SELECT id FROM public.sys_schema_migration WHERE scope=? ORDER BY id LIMIT 1", scope).Scan(&id).Error)
			require.Positive(t, id)
			require.NoError(t, db.Exec("UPDATE public.sys_schema_migration SET checksum=repeat('f',64) WHERE id=?", id).Error)
			dropPreflightProbeIndex(t, db)
			err := store.Migrate(context.Background())
			require.ErrorContains(t, err, "migration preflight: migration checksum mismatch")
			assertPreflightProbeIndexAbsent(t, db)
			var unchanged bool
			require.NoError(t, db.Raw("SELECT checksum=repeat('f',64) AND success FROM public.sys_schema_migration WHERE id=?", id).Scan(&unchanged).Error)
			require.True(t, unchanged, "preflight must not rewrite the existing ledger")
		})
	}
}

func TestQueryUnicodeCollationFreshAndUpgrade(t *testing.T) {
	ctx := context.Background()
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	check := func() (bool, int64) {
		t.Helper()
		var present bool
		require.NoError(t, db.Raw(`SELECT EXISTS(SELECT 1 FROM pg_collation c JOIN pg_namespace n ON n.oid=c.collnamespace
			WHERE n.nspname='public' AND c.collname='tier0_unicode_en_us' AND c.collprovider='i' AND NOT c.collisdeterministic)`).Scan(&present).Error)
		var entries int64
		require.NoError(t, db.Raw(`SELECT count(*) FROM public.sys_schema_migration WHERE scope='sink' AND sequence=96 AND name='query_unicode_collation' AND success`).Scan(&entries).Error)
		return present, entries
	}
	initiallyPresent, entries := check()
	require.EqualValues(t, 1, entries)
	// Reconstruct the pre-migration state in this test-owned database and
	// keep an existing row across the normal startup migration.
	require.NoError(t, db.Exec(`DROP COLLATION IF EXISTS public.tier0_unicode_en_us`).Error)
	require.NoError(t, db.Exec(`DELETE FROM public.sys_schema_migration WHERE scope='sink' AND sequence=96 AND name='query_unicode_collation'`).Error)
	require.NoError(t, db.Exec(`CREATE TABLE query_collation_upgrade_probe (value integer NOT NULL); INSERT INTO query_collation_upgrade_probe VALUES (42)`).Error)
	require.NoError(t, store.Migrate(ctx))
	require.NoError(t, store.Migrate(ctx))
	present, entries := check()
	require.Equal(t, initiallyPresent, present)
	require.EqualValues(t, 1, entries)
	var value int
	require.NoError(t, db.Raw(`SELECT value FROM query_collation_upgrade_probe`).Scan(&value).Error)
	require.Equal(t, 42, value)

	// Exercise the native no-ICU SQLSTATE even on the ICU-enabled CI image.
	require.NoError(t, db.Exec(`
		DROP COLLATION IF EXISTS public.tier0_unicode_en_us;
		DELETE FROM public.sys_schema_migration WHERE scope='sink' AND sequence=96 AND name='query_unicode_collation';
		CREATE FUNCTION reject_icu_for_upgrade_probe() RETURNS event_trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE feature_not_supported USING MESSAGE='ICU unavailable in this fixture'; END;
		$$;
		CREATE EVENT TRIGGER reject_icu_for_upgrade_probe ON ddl_command_start WHEN TAG IN ('CREATE COLLATION')
		EXECUTE FUNCTION reject_icu_for_upgrade_probe();`).Error)
	require.NoError(t, store.Migrate(ctx))
	present, entries = check()
	require.False(t, present)
	require.EqualValues(t, 1, entries)
}

func TestMigrationPreflightUnknownPreservesSchemaLedgerAndData(t *testing.T) {
	for _, scope := range []string{"common", "sink"} {
		t.Run(scope, func(t *testing.T) {
			store, _ := testkit.NewTestDB(t)
			db := store.CommonDB()
			insertUnknownMigration(t, db, scope)
			// 留下一条本版本的待执行迁移，并放置会被旧维护逻辑改写的联系人。
			require.NoError(t, db.Exec(`DELETE FROM public.sys_schema_migration WHERE id=
				(SELECT id FROM public.sys_schema_migration WHERE scope='common' ORDER BY id LIMIT 1);
				UPDATE public.sys_user_info SET email='preserved@example.invalid' WHERE user_id=1;`).Error)
			dropPreflightProbeIndex(t, db)
			ledger := preflightSnapshot(t, db, "public.sys_schema_migration")
			users := preflightSnapshot(t, db, "public.sys_user_info")
			for range 2 {
				require.NoError(t, store.Migrate(context.Background()))
				require.NoError(t, store.Ping(context.Background()))
				assertPreflightProbeIndexAbsent(t, db)
				require.Equal(t, ledger, preflightSnapshot(t, db, "public.sys_schema_migration"))
				require.Equal(t, users, preflightSnapshot(t, db, "public.sys_user_info"))
			}
		})
	}
}

func TestMigrationPreflightUnknownDoesNotBypassKnownChecksum(t *testing.T) {
	for _, tc := range []struct{ unknownScope, changedScope string }{
		{"common", "common"}, {"common", "sink"}, {"sink", "sink"},
	} {
		t.Run(tc.unknownScope+"/"+tc.changedScope, func(t *testing.T) {
			store, _ := testkit.NewTestDB(t)
			db := store.CommonDB()
			insertUnknownMigration(t, db, tc.unknownScope)
			require.NoError(t, db.Exec(`UPDATE public.sys_schema_migration SET checksum=repeat('f',64)
				WHERE id=(SELECT id FROM public.sys_schema_migration WHERE scope=? ORDER BY id LIMIT 1)`, tc.changedScope).Error)
			dropPreflightProbeIndex(t, db)
			ledger := preflightSnapshot(t, db, "public.sys_schema_migration")
			require.ErrorContains(t, store.Migrate(context.Background()), "migration checksum mismatch")
			assertPreflightProbeIndexAbsent(t, db)
			require.Equal(t, ledger, preflightSnapshot(t, db, "public.sys_schema_migration"))
		})
	}
}

func TestMigrationPreflightUnknownWithSeparateUNSSkipsBothBaselines(t *testing.T) {
	common, commonDSN := testkit.NewTestDB(t)
	sink, sinkDSN := testkit.NewTestDB(t)
	insertUnknownMigration(t, sink.UnsDB(), "sink")
	dropPreflightProbeIndex(t, common.CommonDB())
	dropPreflightProbeIndex(t, sink.UnsDB())
	store, err := repo.Open(context.Background(), config.DatabaseConf{UnsDbUrl: commonDSN, SinkDbUrl: sinkDSN})
	require.NoError(t, err)
	t.Cleanup(store.Close)
	commonLedger := preflightSnapshot(t, common.CommonDB(), "public.sys_schema_migration")
	sinkLedger := preflightSnapshot(t, sink.UnsDB(), "public.sys_schema_migration")
	require.NoError(t, store.Migrate(context.Background()))
	require.NoError(t, store.Ping(context.Background()))
	assertPreflightProbeIndexAbsent(t, common.CommonDB())
	assertPreflightProbeIndexAbsent(t, sink.UnsDB())
	require.Equal(t, commonLedger, preflightSnapshot(t, common.CommonDB(), "public.sys_schema_migration"))
	require.Equal(t, sinkLedger, preflightSnapshot(t, sink.UnsDB(), "public.sys_schema_migration"))
}

func insertUnknownMigration(t *testing.T, db *gorm.DB, scope string) {
	t.Helper()
	// 该身份排在已知迁移前，确保发现未知后仍检查后面的校验和。
	require.NoError(t, db.Exec(`INSERT INTO public.sys_schema_migration
		(scope,version,sequence,name,checksum,success)
		VALUES (?,'0.0.0',1,'not_in_target_release',repeat('a',64),true)`, scope).Error)
}

func preflightSnapshot(t *testing.T, db *gorm.DB, table string) string {
	t.Helper()
	var snapshot string
	require.NoError(t, db.Raw("SELECT COALESCE(jsonb_agg(to_jsonb(r) ORDER BY to_jsonb(r)::text),'[]'::jsonb)::text FROM "+table+" r").Scan(&snapshot).Error)
	return snapshot
}

func TestMigrationPreflightChecksSeparateUNSBeforeCommonDDL(t *testing.T) {
	common, commonDSN := testkit.NewTestDB(t)
	sink, sinkDSN := testkit.NewTestDB(t)
	require.NoError(t, sink.UnsDB().Exec("CREATE SCHEMA uns; CREATE TABLE uns.uns_meta (id text PRIMARY KEY)").Error)
	dropPreflightProbeIndex(t, common.CommonDB())
	store, err := repo.Open(context.Background(), config.DatabaseConf{UnsDbUrl: commonDSN, SinkDbUrl: sinkDSN})
	require.NoError(t, err)
	t.Cleanup(store.Close)
	err = store.Migrate(context.Background())
	require.ErrorContains(t, err, "legacy uns storage")
	assertPreflightProbeIndexAbsent(t, common.CommonDB())
}

func dropPreflightProbeIndex(t *testing.T, db *gorm.DB) {
	t.Helper()
	// Baseline DDL would recreate this index. Its absence proves that the error
	// occurred before baseline writes, not just before versioned migrations.
	require.NoError(t, db.Exec("DROP INDEX public.idx_uns_meta_parent").Error)
}

func assertPreflightProbeIndexAbsent(t *testing.T, db *gorm.DB) {
	t.Helper()
	var exists bool
	require.NoError(t, db.Raw("SELECT to_regclass('public.idx_uns_meta_parent') IS NOT NULL").Scan(&exists).Error)
	require.False(t, exists, "rejected upgrade must not run baseline DDL")
}

func TestProjectAppPrincipalMigrationBackfillsOnce(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	db := store.CommonDB()
	r := repo.NewProjectRepo(db)
	project := testkit.Insert(t, db, &repo.Project{ProjectKey: "principal-upgrade", Name: "Upgrade", Status: "active", OwnerUserID: 1})
	for _, name := range []string{"live", "retired"} {
		app, err := r.CreateProjectApp(ctx, aliasTestApp(project.ID, name, nil))
		require.NoError(t, err)
		if name == "retired" {
			require.NoError(t, r.DeleteProjectApp(ctx, project.ID, app.ID, 1))
		}
	}
	// Reconstruct the pre-migration schema only inside this disposable test DB.
	require.NoError(t, db.Exec(`DROP TRIGGER project_app_principal_immutable ON project_app;
		DROP FUNCTION tier0_project_app_principal_immutable();
		ALTER TABLE project_app DROP COLUMN app_principal_id;
		DELETE FROM sys_schema_migration WHERE scope='common' AND version='3.0.0' AND sequence=32 AND name='project_app_principal';`).Error)
	require.NoError(t, store.Migrate(ctx))
	var apps []repo.ProjectApp
	require.NoError(t, db.Unscoped().Order("id").Find(&apps).Error)
	require.Len(t, apps, 2)
	for _, app := range apps {
		parsed, err := uuid.Parse(app.AppPrincipalID)
		require.NoError(t, err)
		require.NotEqual(t, uuid.Nil, parsed)
	}
	require.NotEqual(t, apps[0].AppPrincipalID, apps[1].AppPrincipalID)
	require.NoError(t, store.Migrate(ctx))
	var again []repo.ProjectApp
	require.NoError(t, db.Unscoped().Order("id").Find(&again).Error)
	require.Equal(t, apps, again, "repeated startup never rotates live or retired App identities")
	var count int64
	require.NoError(t, db.Table("sys_schema_migration").Where("scope='common' AND name='project_app_principal' AND success").Count(&count).Error)
	require.Equal(t, int64(1), count)
}
