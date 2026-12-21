CREATE TABLE IF NOT EXISTS fleet_security_exception (
    id TEXT PRIMARY KEY,
    node_id TEXT NOT NULL,
    installation_id TEXT NOT NULL,
    endpoint TEXT NOT NULL,
    config_digest TEXT NOT NULL CHECK (config_digest ~ '^[0-9a-f]{64}$'),
    approval_reference TEXT NOT NULL,
    approving_authority TEXT NOT NULL,
    first_secure_point TEXT NOT NULL,
    compensating_measures TEXT NOT NULL,
    approved_by BIGINT NOT NULL CHECK (approved_by > 0),
    approved_at BIGINT NOT NULL CHECK (approved_at > 0),
    expires_at BIGINT NOT NULL CHECK (expires_at > approved_at),
    revoked_by BIGINT NOT NULL DEFAULT 0,
    revoked_at BIGINT NOT NULL DEFAULT 0,
    CHECK ((revoked_at = 0 AND revoked_by = 0) OR (revoked_at >= approved_at AND revoked_by > 0)),
    UNIQUE (node_id, installation_id, endpoint, config_digest, approval_reference)
);

CREATE INDEX IF NOT EXISTS idx_fleet_security_exception_node_created
    ON fleet_security_exception (node_id, approved_at DESC, id);
