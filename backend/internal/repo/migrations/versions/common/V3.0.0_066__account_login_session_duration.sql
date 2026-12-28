-- Existing accounts inherit the system login duration.
ALTER TABLE sys_user_info ADD COLUMN IF NOT EXISTS login_session_duration VARCHAR(16) NOT NULL DEFAULT '';
