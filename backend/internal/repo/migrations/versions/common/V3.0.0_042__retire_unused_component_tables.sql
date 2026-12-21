-- Leave historical data in public so normal backup and restore still include it.
-- The earlier Vision and AI migrations also run on new installations.
SET LOCAL lock_timeout = '10s';

DO $retire$
DECLARE
    table_name text;
    target_table regclass;
    occupied boolean;
    vision_seeded_at timestamptz;
BEGIN
    -- The old migration inserts its templates in the same transaction that
    -- writes applied_at. Platform users are seeded only after migration.
    SELECT applied_at INTO vision_seeded_at
    FROM public.sys_schema_migration
    WHERE scope = 'common' AND version = '1.0.0' AND sequence = 6
      AND name = 'add_vision_algorithm_tables' AND success
      AND NOT EXISTS (SELECT 1 FROM public.sys_user_info);

    FOREACH table_name IN ARRAY ARRAY[
        'anchor_instance',
        'anchor_model',
        'anchor_scene',
        'anchor_scene_item',
        'project_role_permission',
        'sys_ai_provider_config',
        'sys_video_camera',
        'sys_video_channel',
        'sys_vision_alarm',
        'sys_vision_algorithm',
        'sys_vision_event',
        'sys_vision_job_assignment',
        'sys_vision_latest_result',
        'sys_vision_model',
        'sys_vision_publish_outbox',
        'sys_vision_task',
        'sys_vision_worker',
        'uns_dashboard',
        'uns_dashboard_ref',
        'uns_dashboard_top_recodes',
        'uns_folder',
        'uns_namespace_node_version',
        'uns_notebook',
        'uns_notebook_session',
        'uns_notebook_snapshot',
        'uns_notebook_tag'
    ] LOOP
        target_table := to_regclass(format('public.%I', table_name));
        IF NOT EXISTS (SELECT 1 FROM pg_class WHERE oid = target_table AND relkind IN ('r', 'p')) THEN
            CONTINUE;
        END IF;

        EXECUTE format('LOCK TABLE public.%I IN ACCESS EXCLUSIVE MODE', table_name);
        EXECUTE format('SELECT EXISTS (SELECT 1 FROM public.%I)', table_name) INTO occupied;

        -- Only the migration's own unconfigured templates can be discarded
        -- before the installation has any users. An installed database keeps
        -- even its built-in algorithm rows as part of its historical data.
        IF occupied AND table_name = 'sys_vision_algorithm' AND vision_seeded_at IS NOT NULL THEN
            SELECT EXISTS (
                SELECT 1 FROM public.sys_vision_algorithm
                WHERE created_time IS DISTINCT FROM vision_seeded_at
                   OR updated_time IS DISTINCT FROM vision_seeded_at
                   OR algorithm_code NOT IN ('object_detection', 'hard_hat', 'static_delimitation_area', 'line_counting')
                   OR source <> 'builtin' OR scene <> '' OR model_format <> 'onnx' OR model_status <> 'missing'
                   OR model_id <> 0 OR model_key <> '' OR model_file <> '' OR model_error <> ''
                   OR created_by <> 0 OR updated_by <> 0 OR deleted_time <> 0
            ) INTO occupied;
        END IF;

        IF NOT occupied THEN
            BEGIN
                EXECUTE format('DROP TABLE public.%I RESTRICT', table_name);
            EXCEPTION WHEN dependent_objects_still_exist THEN
                RAISE NOTICE 'Retaining public.% because other database objects depend on it', table_name;
            END;
        END IF;
    END LOOP;
END $retire$;
