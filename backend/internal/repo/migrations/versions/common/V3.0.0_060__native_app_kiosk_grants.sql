-- A new pairing uses a fresh device credential. A revoked or expired digest
-- cannot be claimed again. Purging the App removes its device bindings.
CREATE TABLE IF NOT EXISTS public.native_app_kiosk_grant (
    id TEXT PRIMARY KEY CHECK (id <> ''),
    origin TEXT NOT NULL CHECK (origin <> ''),
    device_hash TEXT NOT NULL UNIQUE CHECK (device_hash <> ''),
    app_id TEXT NOT NULL REFERENCES public.native_app_installation(app_id) ON DELETE CASCADE,
    release_id TEXT NOT NULL CHECK (release_id <> ''),
    view_key TEXT NOT NULL CHECK (view_key <> ''),
    scope_hash TEXT NOT NULL CHECK (scope_hash <> ''),
    name TEXT NOT NULL,
    created_by BIGINT NOT NULL CHECK (created_by > 0),
    created_at BIGINT NOT NULL CHECK (created_at > 0),
    expires_at BIGINT NOT NULL DEFAULT 0 CHECK (expires_at = 0 OR expires_at > created_at),
    last_seen_at BIGINT NOT NULL DEFAULT 0 CHECK (last_seen_at >= 0),
    revoked_at BIGINT NOT NULL DEFAULT 0 CHECK (revoked_at >= 0)
);
CREATE INDEX IF NOT EXISTS idx_native_app_kiosk_grant_app
    ON public.native_app_kiosk_grant(app_id, created_at DESC, id);
REVOKE ALL ON public.native_app_kiosk_grant FROM PUBLIC;
