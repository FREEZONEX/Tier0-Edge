-- Generic inbound OIDC is independent of Microsoft identities and OAuth clients.
-- Additive only: existing users, tokens and sys_user_identity remain unchanged.
CREATE TABLE IF NOT EXISTS sys_identity_provider (
    id VARCHAR(32) PRIMARY KEY,
    name VARCHAR(63) NOT NULL,
    issuer VARCHAR(2048) NOT NULL,
    client_id VARCHAR(512) NOT NULL,
    client_secret_encrypted TEXT NOT NULL DEFAULT '',
    auth_method VARCHAR(32) NOT NULL DEFAULT 'client_secret_basic',
    scopes VARCHAR(512) NOT NULL DEFAULT 'openid profile email',
    enabled BOOLEAN NOT NULL DEFAULT false,
    allow_registration BOOLEAN NOT NULL DEFAULT false,
    revision BIGINT NOT NULL DEFAULT 1,
    deleted_at TIMESTAMPTZ
);

CREATE TABLE IF NOT EXISTS sys_oidc_identity (
    id BIGSERIAL PRIMARY KEY,
    provider_id VARCHAR(32) NOT NULL REFERENCES sys_identity_provider(id),
    issuer VARCHAR(2048) NOT NULL,
    subject_id VARCHAR(255) NOT NULL,
    user_id BIGINT NOT NULL REFERENCES sys_user_info(user_id),
    created_time TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_time TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_sys_oidc_identity_subject
    ON sys_oidc_identity(provider_id, issuer, subject_id);
CREATE INDEX IF NOT EXISTS idx_sys_oidc_identity_user ON sys_oidc_identity(user_id);
