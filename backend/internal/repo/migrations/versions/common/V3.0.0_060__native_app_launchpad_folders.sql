ALTER TABLE public.sys_user_config
    ADD COLUMN IF NOT EXISTS launchpad_folders JSONB NOT NULL DEFAULT '[]' CHECK (jsonb_typeof(launchpad_folders) = 'array' AND jsonb_array_length(launchpad_folders) <= 100);
