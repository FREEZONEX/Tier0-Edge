ALTER TABLE sys_identity_provider ADD COLUMN IF NOT EXISTS icon_file_id BIGINT NOT NULL DEFAULT 0;
ALTER TABLE sys_identity_provider ADD COLUMN IF NOT EXISTS default_user_group_id BIGINT NOT NULL DEFAULT 0;
