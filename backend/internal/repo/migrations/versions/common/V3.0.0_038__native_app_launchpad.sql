-- Personal Native App presentation only; these rows never grant App access.
CREATE TABLE IF NOT EXISTS native_app_launchpad_preferences (
    user_id BIGINT PRIMARY KEY REFERENCES sys_user_info(user_id) ON DELETE CASCADE,
    revision BIGINT NOT NULL DEFAULT 0 CHECK (revision >= 0),
    ordered_app_ids JSONB NOT NULL DEFAULT '[]' CHECK (jsonb_typeof(ordered_app_ids) = 'array' AND jsonb_array_length(ordered_app_ids) <= 2000),
    pinned_app_ids JSONB NOT NULL DEFAULT '[]' CHECK (jsonb_typeof(pinned_app_ids) = 'array' AND jsonb_array_length(pinned_app_ids) <= 2000)
);
CREATE TABLE IF NOT EXISTS native_app_launchpad_view (
    user_id BIGINT NOT NULL REFERENCES sys_user_info(user_id) ON DELETE CASCADE,
    app_id UUID NOT NULL,
    last_opened_at BIGINT NOT NULL,
    PRIMARY KEY (user_id, app_id)
);
REVOKE ALL ON native_app_launchpad_preferences, native_app_launchpad_view FROM PUBLIC;
