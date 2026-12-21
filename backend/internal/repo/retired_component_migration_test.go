package repo_test

import (
	"context"
	"testing"

	"backend/internal/testkit"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// 新装及二次启动都不保留已下线组件的表，包括旧迁移播种的 Vision 模板。
func TestRetiredComponentTablesFreshAndRestart(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	tables := []string{
		"anchor_instance", "anchor_model", "anchor_scene", "anchor_scene_item",
		"project_role_permission", "sys_ai_provider_config", "sys_video_camera", "sys_video_channel",
		"sys_vision_alarm", "sys_vision_algorithm", "sys_vision_event", "sys_vision_job_assignment",
		"sys_vision_latest_result", "sys_vision_model", "sys_vision_publish_outbox", "sys_vision_task",
		"sys_vision_worker", "uns_dashboard", "uns_dashboard_ref", "uns_dashboard_top_recodes",
		"uns_folder", "uns_namespace_node_version", "uns_notebook", "uns_notebook_session",
		"uns_notebook_snapshot", "uns_notebook_tag",
	}

	assertRetiredTablesAbsent := func() {
		for _, table := range tables {
			require.False(t, retiredComponentTableExists(t, store.CommonDB(), table), table)
		}
	}
	assertRetiredTablesAbsent()
	require.NoError(t, store.Migrate(context.Background()))
	assertRetiredTablesAbsent()
}

// 升级只清空表，有历史数据或外部依赖的表保留在默认备份覆盖的 public。
func TestRetiredComponentTablesUpgradePreservesData(t *testing.T) {
	store, _ := testkit.NewRetiredComponentTestDB(t)
	db := store.CommonDB()
	require.NoError(t, db.Exec(`
INSERT INTO public.anchor_model(name) VALUES ('historic model');
UPDATE public.sys_vision_algorithm SET description = 'historic algorithm'
WHERE algorithm_code = 'object_detection';
CREATE TABLE public.uns_dashboard_ref (id bigint PRIMARY KEY);
CREATE VIEW public.dashboard_reference_export AS SELECT id FROM public.uns_dashboard_ref;
DELETE FROM public.sys_schema_migration
WHERE scope = 'common' AND version = '3.0.0' AND sequence = 42
  AND name = 'retire_unused_component_tables';
`).Error)

	require.NoError(t, store.Migrate(context.Background()))
	require.NoError(t, store.Migrate(context.Background()))
	require.False(t, retiredComponentTableExists(t, db, "anchor_instance"))
	require.True(t, retiredComponentTableExists(t, db, "uns_dashboard_ref"))

	var name string
	require.NoError(t, db.Raw("SELECT name FROM public.anchor_model WHERE id = 1").Scan(&name).Error)
	require.Equal(t, "historic model", name)

	var description string
	require.NoError(t, db.Raw("SELECT description FROM public.sys_vision_algorithm WHERE algorithm_code = 'object_detection'").Scan(&description).Error)
	require.Equal(t, "historic algorithm", description)

	var exportRows int64
	require.NoError(t, db.Raw("SELECT COUNT(*) FROM public.dashboard_reference_export").Scan(&exportRows).Error)
	require.Zero(t, exportRows)
}

func retiredComponentTableExists(t *testing.T, db *gorm.DB, table string) bool {
	t.Helper()
	var exists bool
	require.NoError(t, db.Raw("SELECT to_regclass(?) IS NOT NULL", "public."+table).Scan(&exists).Error)
	return exists
}
