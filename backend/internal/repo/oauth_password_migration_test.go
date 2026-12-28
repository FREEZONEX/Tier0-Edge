package repo_test

// 旧版本仅记录了浏览器会话撤销时间。升级只收回该时间之前的用户授权。
import (
	"context"
	"testing"

	"backend/internal/testkit"

	"github.com/stretchr/testify/require"
)

func TestMigrateOAuthAfterPasswordChange(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db := store.CommonDB()
	require.NoError(t, db.Exec(`
DELETE FROM sys_schema_migration WHERE scope='common' AND name='revoke_oauth_before_password_change';
INSERT INTO sys_browser_session_revocation(token_hash,expires_at,revoked_at)
VALUES ('password:1','infinity',now() - interval '1 hour');
INSERT INTO sys_mcp_oauth_client(client_id,name,redirect_uris,scope,created_at)
VALUES ('migration','test','[]','uns.read',0);
INSERT INTO sys_mcp_oauth_grant(grant_id,client_id,user_id,resource,issuer,scope,created_at,expires_at)
SELECT id,'migration',uid,'test','test','uns.read',
       (extract(epoch FROM issued)*1000)::bigint,(extract(epoch FROM now()+interval '1 day')*1000)::bigint
FROM (VALUES ('before',1,now()-interval '2 hours'),('after',1,now()),('other',2,now()-interval '2 hours')) v(id,uid,issued);
INSERT INTO sys_oauth_token(token_hash,token_type,client_id,user_id,created_time,expires_time)
SELECT grant_id,'access',client_id,user_id,to_timestamp(created_at/1000.0),expires_at FROM sys_mcp_oauth_grant WHERE client_id='migration';
`).Error)
	for range 2 {
		require.NoError(t, store.Migrate(context.Background()))
		var grants, tokens []string
		require.NoError(t, db.Table("sys_mcp_oauth_grant").Where("client_id = ? AND revoked_at > 0", "migration").Pluck("grant_id", &grants).Error)
		require.NoError(t, db.Table("sys_oauth_token").Where("client_id = ? AND revoked_time > 0", "migration").Pluck("token_hash", &tokens).Error)
		require.Equal(t, []string{"before"}, grants)
		require.Equal(t, []string{"before"}, tokens)
	}
}
