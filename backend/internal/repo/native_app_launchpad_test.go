package repo_test

// 验证 Launchpad 偏好迁入用户配置后保留旧数据、默认值、约束及并发版本检查。
import (
	"context"
	"os"
	"testing"

	"backend/internal/config"
	"backend/internal/repo"
	"backend/internal/testkit"

	"github.com/stretchr/testify/require"
)

func TestNativeAppLaunchpadPreferencesConcurrentFirstWrite(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db := store.CommonDB()
	ctx := context.Background()
	const userID int64 = 92
	require.NoError(t, db.Exec("INSERT INTO sys_user_info(user_id,user_name,password) VALUES (?,'launchpad-user','')", userID).Error)
	prefs := repo.NewNativeAppLaunchpadRepo(db)
	initial, err := prefs.Preferences(ctx, userID)
	require.NoError(t, err)
	require.Equal(t, repo.NativeAppLaunchpadPreferences{
		UserID: userID, OrderedAppIDs: []string{}, PinnedAppIDs: []string{}, Folders: []repo.NativeAppLaunchpadFolder{},
	}, initial)

	input := initial
	input.OrderedAppIDs = []string{"app-a"}
	input.PinnedAppIDs = []string{"app-a"}
	start := make(chan struct{})
	type result struct {
		preferences repo.NativeAppLaunchpadPreferences
		err         error
	}
	done := make(chan result, 2)
	for range 2 {
		go func() {
			<-start
			saved, saveErr := prefs.SavePreferences(ctx, input)
			done <- result{saved, saveErr}
		}()
	}
	close(start)
	winners := 0
	for range 2 {
		saved := <-done
		if saved.err == nil {
			require.EqualValues(t, 1, saved.preferences.Revision)
			winners++
		} else {
			require.ErrorIs(t, saved.err, repo.ErrConflict)
		}
	}
	require.Equal(t, 1, winners)
	expected := input
	expected.Revision++
	profile, err := prefs.Preferences(ctx, userID)
	require.NoError(t, err)
	require.Equal(t, expected, profile)

	cfg := repo.NewUserConfigRepo(db)
	config, err := cfg.GetUserConfig(ctx, userID)
	require.NoError(t, err)
	require.Equal(t, repo.DefaultHomePage, config.HomePage)
	require.Empty(t, config.MainLanguage)
	locale, home := "en-US", "/launchpad"
	_, err = cfg.UpdateUserConfig(ctx, userID, &home, &locale)
	require.NoError(t, err)
	profile, err = prefs.Preferences(ctx, userID)
	require.NoError(t, err)
	require.Equal(t, expected, profile)

	require.NoError(t, db.Exec("DELETE FROM sys_user_info WHERE user_id=?", userID).Error)
	profile, err = prefs.Preferences(ctx, userID)
	require.NoError(t, err)
	require.Equal(t, initial, profile)
	config, err = cfg.GetUserConfig(ctx, userID)
	require.NoError(t, err)
	require.Equal(t, repo.UserConfig{UserID: userID, HomePage: repo.DefaultHomePage}, config)
	_, err = prefs.SavePreferences(ctx, input)
	require.ErrorContains(t, err, "23503")
}

func TestNativeAppLaunchpadPreferencesMigration(t *testing.T) {
	store, dsn := testkit.NewTestDB(t)
	db := store.CommonDB()
	ctx := context.Background()
	var oldTableAbsent bool
	require.NoError(t, db.Raw("SELECT to_regclass('public.native_app_launchpad_preferences') IS NULL").Scan(&oldTableAbsent).Error)
	require.True(t, oldTableAbsent)

	// Reconstruct the target tables and ledger as they were before this migration.
	require.NoError(t, db.Exec(`
ALTER TABLE public.sys_user_config
    DROP COLUMN launchpad_user_id,
    DROP COLUMN launchpad_revision,
    DROP COLUMN launchpad_ordered_app_ids,
    DROP COLUMN launchpad_pinned_app_ids,
    DROP COLUMN launchpad_folders;
DELETE FROM public.sys_schema_migration
WHERE scope='common' AND version='3.0.0' AND (
    (sequence=43 AND name='merge_native_app_launchpad_preferences') OR
    (sequence=60 AND name='native_app_launchpad_folders')
);
`).Error)
	legacy, err := os.ReadFile("migrations/versions/common/V3.0.0_038__native_app_launchpad.sql")
	require.NoError(t, err)
	require.NoError(t, db.Exec(string(legacy)).Error)
	require.NoError(t, db.Exec(`
INSERT INTO sys_user_info (user_id,user_name,password) VALUES
    (90,'existing-config',''),
    (91,'no-config','');
INSERT INTO sys_user_config (user_id, home_page, main_language, created_time, updated_time) VALUES
    (90, '/custom', 'zh-CN', '2026-01-01 00:00:00+00', '2026-01-02 00:00:00+00'),
    (93, '/historical', 'en-US', '2026-01-01 00:00:00+00', '2026-01-02 00:00:00+00');
INSERT INTO native_app_launchpad_preferences (user_id, revision, ordered_app_ids, pinned_app_ids) VALUES
    (90, 6, '["app-b","app-a"]', '["app-a"]'),
    (91, 3, '["app-c"]', '[]');
`).Error)
	cfg := repo.NewUserConfigRepo(db)
	original, err := cfg.GetUserConfig(ctx, 90)
	require.NoError(t, err)
	historical, err := cfg.GetUserConfig(ctx, 93)
	require.NoError(t, err)

	// The upgraded process opens a new pool instead of reusing statements
	// prepared against the old sys_user_config columns.
	upgraded, err := repo.Open(ctx, config.DatabaseConf{UnsDbUrl: dsn})
	require.NoError(t, err)
	t.Cleanup(upgraded.Close)
	db = upgraded.CommonDB()
	cfg = repo.NewUserConfigRepo(db)
	require.NoError(t, upgraded.Migrate(ctx))
	require.NoError(t, upgraded.Migrate(ctx))
	require.NoError(t, db.Raw("SELECT to_regclass('public.native_app_launchpad_preferences') IS NULL").Scan(&oldTableAbsent).Error)
	require.True(t, oldTableAbsent)
	existing, err := cfg.GetUserConfig(ctx, 90)
	require.NoError(t, err)
	require.Equal(t, original, existing)
	stillHistorical, err := cfg.GetUserConfig(ctx, 93)
	require.NoError(t, err)
	require.Equal(t, historical, stillHistorical)
	missing, err := cfg.GetUserConfig(ctx, 91)
	require.NoError(t, err)
	require.Equal(t, repo.DefaultHomePage, missing.HomePage)
	require.Empty(t, missing.MainLanguage)

	prefs := repo.NewNativeAppLaunchpadRepo(db)
	first, err := prefs.Preferences(ctx, 90)
	require.NoError(t, err)
	require.Equal(t, repo.NativeAppLaunchpadPreferences{
		UserID: 90, Revision: 6, OrderedAppIDs: []string{"app-b", "app-a"}, PinnedAppIDs: []string{"app-a"}, Folders: []repo.NativeAppLaunchpadFolder{},
	}, first)
	second, err := prefs.Preferences(ctx, 91)
	require.NoError(t, err)
	require.Equal(t, repo.NativeAppLaunchpadPreferences{
		UserID: 91, Revision: 3, OrderedAppIDs: []string{"app-c"}, PinnedAppIDs: []string{}, Folders: []repo.NativeAppLaunchpadFolder{},
	}, second)
	second.PinnedAppIDs = []string{"app-c"}
	next, err := prefs.SavePreferences(ctx, second)
	require.NoError(t, err)
	require.EqualValues(t, 4, next.Revision)
	_, err = prefs.SavePreferences(ctx, second)
	require.ErrorIs(t, err, repo.ErrConflict)

	for _, statement := range []string{
		"UPDATE sys_user_config SET launchpad_folders='{}' WHERE user_id=91",
		"UPDATE sys_user_config SET launchpad_folders=to_jsonb(array_fill('{}'::jsonb, ARRAY[101])) WHERE user_id=91",
		"UPDATE sys_user_config SET launchpad_revision=-1 WHERE user_id=91",
		"UPDATE sys_user_config SET launchpad_ordered_app_ids='{}' WHERE user_id=91",
		"UPDATE sys_user_config SET launchpad_pinned_app_ids=to_jsonb(array_fill('app'::text, ARRAY[2001])) WHERE user_id=91",
	} {
		require.Error(t, db.Exec(statement).Error)
	}
}
