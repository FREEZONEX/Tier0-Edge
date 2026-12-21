-- Keep existing home page and language settings while moving personal Launchpad state.
ALTER TABLE public.sys_user_config
    ADD COLUMN IF NOT EXISTS launchpad_revision BIGINT NOT NULL DEFAULT 0 CHECK (launchpad_revision >= 0),
    ADD COLUMN IF NOT EXISTS launchpad_ordered_app_ids JSONB NOT NULL DEFAULT '[]' CHECK (jsonb_typeof(launchpad_ordered_app_ids) = 'array' AND jsonb_array_length(launchpad_ordered_app_ids) <= 2000),
    ADD COLUMN IF NOT EXISTS launchpad_pinned_app_ids JSONB NOT NULL DEFAULT '[]' CHECK (jsonb_typeof(launchpad_pinned_app_ids) = 'array' AND jsonb_array_length(launchpad_pinned_app_ids) <= 2000),
    ADD COLUMN IF NOT EXISTS launchpad_user_id BIGINT GENERATED ALWAYS AS (
        CASE WHEN launchpad_revision > 0 OR launchpad_ordered_app_ids <> '[]'::jsonb
            OR launchpad_pinned_app_ids <> '[]'::jsonb THEN user_id END
    ) STORED REFERENCES public.sys_user_info(user_id) ON DELETE CASCADE;
REVOKE ALL ON public.sys_user_config FROM PUBLIC;

DO $merge$
BEGIN
    IF to_regclass('public.native_app_launchpad_preferences') IS NULL THEN
        RETURN;
    END IF;

    LOCK TABLE public.native_app_launchpad_preferences IN ACCESS EXCLUSIVE MODE;
    INSERT INTO public.sys_user_config (user_id, launchpad_revision, launchpad_ordered_app_ids, launchpad_pinned_app_ids)
    SELECT user_id, revision, ordered_app_ids, pinned_app_ids
    FROM public.native_app_launchpad_preferences
    ON CONFLICT (user_id) DO UPDATE
        SET launchpad_revision = EXCLUDED.launchpad_revision,
            launchpad_ordered_app_ids = EXCLUDED.launchpad_ordered_app_ids,
            launchpad_pinned_app_ids = EXCLUDED.launchpad_pinned_app_ids;
    DROP TABLE public.native_app_launchpad_preferences;
END
$merge$;
