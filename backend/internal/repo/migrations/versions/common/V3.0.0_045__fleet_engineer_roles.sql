CREATE TABLE fleet_engineer_role (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    revision BIGINT NOT NULL CHECK (revision > 0),
    actions JSONB NOT NULL CHECK (jsonb_typeof(actions) = 'array')
);
CREATE UNIQUE INDEX fleet_engineer_role_name ON fleet_engineer_role (lower(name));
CREATE TABLE fleet_engineer_grant (
    role_id TEXT NOT NULL REFERENCES fleet_engineer_role(id) ON DELETE CASCADE,
    principal_type TEXT NOT NULL CHECK (principal_type IN ('user','group')),
    principal_id TEXT NOT NULL,
    node_id TEXT NOT NULL,
    stream_ids JSONB NOT NULL CHECK (jsonb_typeof(stream_ids) = 'array'),
    PRIMARY KEY (role_id,principal_type,principal_id,node_id)
);
CREATE INDEX fleet_engineer_grant_member ON fleet_engineer_grant(principal_type,principal_id,node_id);
