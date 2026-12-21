-- Record future assignment events without inventing dates for existing grants.
ALTER TABLE workspace_business_role
    ADD COLUMN IF NOT EXISTS user_granted_at JSONB NOT NULL DEFAULT '{}',
    ADD COLUMN IF NOT EXISTS group_granted_at JSONB NOT NULL DEFAULT '{}';
