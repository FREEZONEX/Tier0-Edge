-- Earlier builds recorded password changes but revoked only browser sessions.
-- Keep grants issued after the change and accounts without a password marker.
UPDATE sys_mcp_oauth_grant AS g
SET revoked_at = floor(extract(epoch FROM CURRENT_TIMESTAMP) * 1000)::bigint
FROM sys_browser_session_revocation AS m
WHERE m.token_hash = 'password:' || g.user_id
  AND g.revoked_at = 0
  AND g.expires_at > extract(epoch FROM CURRENT_TIMESTAMP) * 1000
  AND g.created_at < extract(epoch FROM m.revoked_at) * 1000;

UPDATE sys_oauth_token AS t
SET revoked_time = floor(extract(epoch FROM CURRENT_TIMESTAMP) * 1000)::bigint
FROM sys_browser_session_revocation AS m
WHERE m.token_hash = 'password:' || t.user_id
  AND t.revoked_time = 0
  AND t.expires_time > extract(epoch FROM CURRENT_TIMESTAMP) * 1000
  AND t.created_time < m.revoked_at;
