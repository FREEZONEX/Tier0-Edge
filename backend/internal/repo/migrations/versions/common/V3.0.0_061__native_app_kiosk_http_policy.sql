-- Missing policies and those for a previous release never admit HTTP.
-- Retain a disabled revision so an older approval cannot race re-enablement.
CREATE TABLE IF NOT EXISTS public.native_app_kiosk_http_policy (
    app_id TEXT PRIMARY KEY REFERENCES public.native_app_installation(app_id) ON DELETE CASCADE,
    release_id TEXT NOT NULL CHECK (release_id <> ''),
    enabled BOOLEAN NOT NULL DEFAULT FALSE,
    cidrs JSONB NOT NULL DEFAULT '[]' CHECK (jsonb_typeof(cidrs) = 'array'),
    revision BIGINT NOT NULL CHECK (revision > 0),
    CHECK (NOT enabled OR cidrs <> '[]')
);
REVOKE ALL ON public.native_app_kiosk_http_policy FROM PUBLIC;
