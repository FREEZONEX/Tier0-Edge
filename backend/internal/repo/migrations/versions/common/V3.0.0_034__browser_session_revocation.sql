-- Store only digests, never browser credentials. Existing JWTs remain usable
-- until explicitly revoked or expired; revocation survives Backend restarts.
CREATE TABLE IF NOT EXISTS sys_browser_session_revocation (
    token_hash CHAR(64) PRIMARY KEY,
    expires_at TIMESTAMPTZ NOT NULL,
    revoked_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_browser_session_revocation_expiry
    ON sys_browser_session_revocation(expires_at);
