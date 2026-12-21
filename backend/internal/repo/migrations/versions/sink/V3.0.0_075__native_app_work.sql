CREATE TABLE IF NOT EXISTS public.native_app_work (
    user_id BIGINT NOT NULL,
    app_kind VARCHAR(32) NOT NULL DEFAULT 'app' CHECK (app_kind = 'app'),
    app_id VARCHAR(256) NOT NULL,
    list_type TEXT NOT NULL CHECK (list_type IN ('recent', 'favorite')),
    recorded_at BIGINT NOT NULL,
    PRIMARY KEY (user_id, list_type, app_id),
    FOREIGN KEY (app_kind, app_id) REFERENCES public.uns_meta(kind, id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_native_app_work_time
    ON public.native_app_work (user_id, list_type, recorded_at DESC, app_id);
REVOKE ALL ON public.native_app_work FROM PUBLIC;
