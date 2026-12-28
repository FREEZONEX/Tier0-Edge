// 验证管理员查询、分页和单条撤销，覆盖角色降级、非会话、跨站和个人授权边界。
// 使用真实授权流程，确认撤销后的访问、刷新和异步授权检查均失败，其他授权不受影响。
package mcpoauth

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"backend/internal/config"
	"backend/internal/contextx"
	"backend/internal/domain/auth"
	"backend/internal/repo"
	"backend/internal/testkit"
	"backend/internal/types"
	"github.com/stretchr/testify/require"
)

func TestMcpOAuthAdminGrants(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := t.Context()
	const origin = "http://localhost"
	const resource, redirect = origin + "/mcp", "http://127.0.0.1/callback"
	const path = "/api/core/mcp/oauth/admin/grants"
	svc := New(ctx, auth.New(ctx, "test"), config.MCPConf{PublicURL: resource})
	iam := repo.NewIAMRepo(ctx)
	user, err := iam.CreateUser(ctx, repo.UserCreate{UserName: "alice", RoleID: repo.SystemRoleAdminID, UserID: 1, Password: "unused", Status: 1})
	require.NoError(t, err)
	admin := contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{"apikey.manage": {}, "uns.read": {}}}
	owner := admin
	owner.UserID = user["userId"].(int64)

	type page struct {
		Total int
		List  []struct {
			UserID                        int64
			UserName, ClientName, GrantID string
			RevokedAt                     int64
			Expired                       bool
		}
	}
	list := func(actor contextx.Subject, query string, status int) page {
		t.Helper()
		r := httptest.NewRequestWithContext(contextx.WithSubject(ctx, actor), "GET", path+query, nil)
		w := httptest.NewRecorder()
		svc.Handle("McpOAuthAdminGrants", w, r)
		require.Equal(t, status, w.Code)
		var result struct{ Data page }
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
		return result.Data
	}
	revoke := func(actor contextx.Subject, id, from string, status int) {
		t.Helper()
		body := strings.NewReader(`{"grantId":"` + id + `"}`)
		r := httptest.NewRequestWithContext(contextx.WithSubject(ctx, actor), "POST", path+"/revoke", body)
		r.Header.Set("Origin", from)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		svc.Handle("McpOAuthAdminGrantRevoke", w, r)
		require.Equal(t, status, w.Code)
	}

	// 仍有 API Key 页面权限的原管理员，使用同一会话也必须立即失去跨用户权限。
	list(owner, "", 200)
	role, err := iam.CreateRole(ctx, "MCP reader", "", admin.UserID)
	require.NoError(t, err)
	require.NoError(t, iam.UpdateRole(ctx, role.ID, role.Name, []string{"uns.read", "apikey.manage"}, "", admin.UserID))
	_, err = iam.UpdateUser(ctx, repo.UserUpdate{UserID: owner.UserID, Status: 1, RoleID: role.ID, HasRole: true, ActorID: admin.UserID})
	require.NoError(t, err)

	client, err := svc.Register(ctx, types.McpOAuthRegisterReq{ClientName: "Console", RedirectUris: []string{redirect}})
	require.NoError(t, err)
	clientID := client.(map[string]any)["client_id"].(string)
	verifier := strings.Repeat("v", 43)
	challenge := sha256.Sum256([]byte(verifier))
	type issued struct{ id, access, refresh string }
	authorize := func(actor contextx.Subject) issued {
		t.Helper()
		pending, cookie, err := svc.Begin(ctx, types.McpOAuthAuthorizeReq{
			ClientId: clientID, ResponseType: "code", Resource: resource, RedirectUri: redirect,
			CodeChallengeMethod: "S256", CodeChallenge: base64.RawURLEncoding.EncodeToString(challenge[:]), State: "test",
		})
		require.NoError(t, err)
		decision, err := svc.Decide(contextx.WithSubject(ctx, actor), types.McpOAuthDecisionReq{
			RequestId: pending.RequestID, Allow: true, Scopes: []string{"uns.read"},
		}, cookie)
		require.NoError(t, err)
		callback, err := url.Parse(decision.(map[string]any)["redirectUri"].(string))
		require.NoError(t, err)
		reply, err := svc.Exchange(ctx, types.McpOAuthTokenReq{
			GrantType: "authorization_code", ClientId: clientID, Resource: resource,
			Code: callback.Query().Get("code"), CodeVerifier: verifier, RedirectUri: redirect,
		})
		require.NoError(t, err)
		tokens := reply.(map[string]any)
		access := tokens["access_token"].(string)
		subject, err := svc.Authenticate(httptest.NewRequest("POST", resource, nil), access)
		require.NoError(t, err)
		return issued{subject.MCPGrantID, access, tokens["refresh_token"].(string)}
	}
	target, sibling, own := authorize(owner), authorize(owner), authorize(admin)
	expired := authorize(owner)
	require.NoError(t, store.CommonDB().Model(&repo.McpOAuthGrant{}).Where("grant_id = ?", expired.id).Update("expires_at", now()-1).Error)

	list(owner, "", 403)
	revoke(owner, own.id, origin, 403)
	key := admin
	key.AuthType = "apiKey"
	list(key, "", 401)
	revoke(key, target.id, origin, 401)
	revoke(admin, target.id, "https://foreign.example", 403)
	_, err = svc.RevokeGrant(contextx.WithSubject(ctx, admin), target.id)
	require.ErrorContains(t, err, "not_found", "个人接口不会因管理员身份扩大范围")

	list(admin, "?size=101", 400)
	require.Equal(t, 3, list(admin, "?keyword=console", 200).Total)
	first := list(admin, "?keyword=alice&size=1", 200)
	second := list(admin, "?keyword=alice&size=1&page=2", 200)
	require.Equal(t, 2, first.Total)
	require.Len(t, first.List, 1)
	require.Len(t, second.List, 1)
	require.ElementsMatch(t, []string{target.id, sibling.id}, []string{first.List[0].GrantID, second.List[0].GrantID})
	require.Equal(t, owner.UserID, first.List[0].UserID)
	require.Equal(t, "alice", first.List[0].UserName)
	require.Equal(t, "Console", first.List[0].ClientName)

	req := httptest.NewRequest("POST", resource, nil)
	before, err := svc.Authenticate(req, target.access)
	require.NoError(t, err)
	revoke(admin, target.id, origin, 200)
	_, err = svc.Authenticate(req, target.access)
	require.ErrorContains(t, err, "invalid_token")
	_, err = svc.RefreshSubject(ctx, before)
	require.ErrorContains(t, err, "invalid_grant")
	_, err = svc.Exchange(ctx, types.McpOAuthTokenReq{GrantType: "refresh_token", ClientId: clientID, Resource: resource, RefreshToken: target.refresh})
	require.ErrorContains(t, err, "invalid_grant")
	for _, kept := range []issued{sibling, own} {
		_, err = svc.Authenticate(req, kept.access)
		require.NoError(t, err)
	}
	require.Equal(t, 2, list(admin, "", 200).Total)
	history := list(admin, "?keyword=alice&includeHistory=true", 200)
	require.Len(t, history.List, 3)
	for _, row := range history.List {
		require.Equal(t, row.GrantID == target.id, row.RevokedAt > 0)
		require.Equal(t, row.GrantID == expired.id, row.Expired)
	}
	_, err = svc.RevokeGrant(contextx.WithSubject(ctx, owner), sibling.id)
	require.NoError(t, err)
}
