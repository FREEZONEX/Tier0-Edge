package handler_test

// 真实路由与独立 PG，验证连接器管理和发送分权、API Key 显式授权及所属角色权限交集。
// 只核对入队结果和敏感字段，不启动投递 worker，也不向外部 Webhook 发送消息。
import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"backend/internal/domain/connector"
	"backend/internal/handler"
	"backend/internal/repo"
	"backend/internal/svc/svctest"

	"github.com/stretchr/testify/require"
	"github.com/zeromicro/go-zero/rest"
	"golang.org/x/crypto/bcrypt"
)

func TestConnectorHTTPPermissionsAndDelivery(t *testing.T) {
	ctx := t.Context()
	service := svctest.NewTestServiceContext(t)
	store := service.App.Store
	service.App.Connectors = connector.New(store, base64.StdEncoding.EncodeToString(make([]byte, 32)))
	server, err := rest.NewServer(service.Config.RestConf)
	require.NoError(t, err)
	defer server.Stop()
	handler.RegisterHandlers(server, service)
	engine, err := rest.NewServerless(server)
	require.NoError(t, err)
	const (
		core  = "/api/core/connectors"
		open  = "/openapi/v1/connectors"
		scope = "system.connector.send"
	)
	call := func(method, path, credential, body string, status int) json.RawMessage {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if credential != "" {
			if strings.HasPrefix(path, open) {
				req.Header.Set("X-API-Key", credential)
			} else {
				req.Header.Set("Authorization", "Bearer "+credential)
			}
		}
		w := httptest.NewRecorder()
		engine.Serve(w, req)
		require.NotContains(t, w.Body.String(), "fixture-signature")
		require.Equal(t, status, w.Code, "%s %s: %s", method, path, w.Body.String())
		if status != http.StatusOK {
			return nil
		}
		var result struct{ Data json.RawMessage }
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
		require.NotEmpty(t, result.Data)
		return result.Data
	}

	admin, err := service.App.Auth.Login(ctx, "tier0", "tier0")
	require.NoError(t, err)
	hash, err := bcrypt.GenerateFromPassword([]byte("operator-test-password"), bcrypt.MinCost)
	require.NoError(t, err)
	_, err = repo.NewIAMRepo(store).CreateUser(ctx, repo.UserCreate{UserName: "connector-operator", Password: string(hash), Status: 1, RoleID: repo.SystemRoleOperatorID})
	require.NoError(t, err)
	operator, err := service.App.Auth.Login(ctx, "connector-operator", "operator-test-password")
	require.NoError(t, err)

	call("GET", core+"/list", "", "", 401)
	call("GET", core+"/list", operator.Token, "", 403)
	const save = `{"name":"Teams fixture","kind":"teams","enabled":true,"config":{"url":"https://example.invalid/workflow?sig=fixture-signature"}}`
	call("POST", core+"/save", operator.Token, save, 403)
	var target connector.Option
	require.NoError(t, json.Unmarshal(call("POST", core+"/save", admin.Token, save, 200), &target))
	require.NotEmpty(t, target.ID)
	require.Positive(t, target.Revision)
	settings := string(call("GET", core+"/list", admin.Token, "", 200))
	require.Contains(t, settings, target.ID)
	require.NotContains(t, settings, "alarmEnabled")
	// Only managers can submit a draft. A disabled draft may be inspected
	// without saving. Invalid drafts must never make a network request.
	const webhook = `{"name":"MES","kind":"webhook","enabled":false,"config":{"method":"PUT","url":"https://example.invalid/notify?sig=fixture-signature","authType":"bearer","token":"draft-token","headers":[{"name":"X-API-Key","value":"draft-key"}],"bodyTemplate":"{\"message\":\"{{content}}\"}"}}`
	invalidDraft := `{"draft":` + strings.Replace(webhook, "PUT", "DELETE", 1) + `}`
	call("POST", core+"/test", operator.Token, invalidDraft, 403)
	call("POST", core+"/test", admin.Token, invalidDraft, 400)
	call("POST", core+"/test", admin.Token, `{"draft":`+strings.Replace(save, "https://", "http://", 1)+`}`, 400)
	call("POST", core+"/test", admin.Token, `{"draft":{"name":"SMTP","kind":"smtp","enabled":false,"config":{}}}`, 400)
	call("POST", core+"/test", admin.Token, `{"id":"unexpected","draft":`+webhook+`}`, 400)
	require.NotContains(t, string(call("GET", core+"/list", admin.Token, "", 200)), "MES")
	var webTarget connector.Option
	require.NoError(t, json.Unmarshal(call("POST", core+"/save", admin.Token, webhook, 200), &webTarget))
	settings = string(call("GET", core+"/list", admin.Token, "", 200))
	staleDraft := fmt.Sprintf(`{"draft":{"id":%q,"revision":%d,%s}`, webTarget.ID, webTarget.Revision+1, webhook[1:])
	call("POST", core+"/test", admin.Token, staleDraft, 409)
	require.Contains(t, settings, webTarget.ID)
	require.Contains(t, settings, "X-API-Key")
	require.Contains(t, settings, "{{content}}")
	require.NotContains(t, settings, "draft-key")
	require.NotContains(t, settings, "draft-token")
	// Manager-only fields must round-trip without entering either destination picker.
	const group = `{"name":"Duty","kind":"wecom","enabled":true,"config":{"url":"https://example.invalid/notify?key=fixture-signature","messageFormat":"text","titleTemplate":"[Fleet] {{title}}","messageTemplate":"{{severity}} | {{content}}","mentionUsers":["on-call-1"],"mentionMobiles":["13500000000"]}}`
	call("POST", core+"/save", admin.Token, group, 200)
	const discord = `{"name":"Plant","kind":"discord","enabled":true,"config":{"url":"https://example.invalid/messages/fixture-signature","senderName":"OpsBot"}}`
	call("POST", core+"/save", admin.Token, discord, 200)
	call("POST", core+"/save", admin.Token, strings.Replace(discord, "discord", "slack", 1), 400)
	call("POST", core+"/test", admin.Token, `{"draft":`+strings.Replace(group, "on-call-1", "@all", 1)+`}`, 400)
	call("POST", core+"/test", operator.Token, `{"draft":`+discord+`}`, 403)
	privateFields := []string{"on-call-1", "13500000000", "OpsBot"}
	managed := string(call("GET", core+"/list", admin.Token, "", 200))
	// A client that still sends the former connector fields cannot override a sender.
	require.NotContains(t, managed, "titleTemplate")
	require.NotContains(t, managed, "messageTemplate")
	for _, field := range privateFields {
		require.Contains(t, managed, field)
	}
	ref := fmt.Sprintf(`{"id":%q,"revision":%d}`, target.ID, target.Revision)
	send := fmt.Sprintf(`{"id":%q,"revision":%d,"title":"Test","content":"fixture-body","idempotencyKey":"send-1"}`, target.ID, target.Revision)
	require.Contains(t, string(call("POST", core+"/test", admin.Token, ref, 200)), "deliveryId")
	call("GET", core+"/options", operator.Token, "", 403)
	call("POST", core+"/send", operator.Token, send, 403)
	call("POST", open+"/options", "", "{}", 401)
	for _, profile := range []string{repo.APIKeyPermissionRead, repo.APIKeyPermissionWrite, repo.APIKeyPermissionFull} {
		issued, err := service.App.APIKey.Create(ctx, "connector-"+profile, admin.User.ID, profile, "external", "personal", nil)
		require.NoError(t, err)
		key := issued["apiKey"].(string)
		call("POST", open+"/options", key, "{}", 403)
		call("POST", open+"/send", key, send, 403)
	}
	keys := repo.NewAPIKeyRepo(store)
	_, readOnly, err := keys.CreateAPIKey(ctx, "connector-read", admin.User.ID, 1, repo.APIKeyPermissionRead, "external", "personal", []string{scope})
	require.NoError(t, err)
	call("POST", open+"/send", readOnly, send, 403)
	_, appData, err := keys.CreateAppDataKey(ctx, "connector-app", "test-app", admin.User.ID, 1, []string{scope})
	require.NoError(t, err)
	// App keys authenticate, but cannot send connector messages even with a matching scope.
	_, err = service.App.Auth.AuthenticateAPIKey(ctx, appData)
	require.NoError(t, err)
	call("POST", open+"/send", appData, send, http.StatusForbidden)
	_, key, err := keys.CreateAPIKey(ctx, "connector-send", operator.User.ID, 1, repo.APIKeyPermissionFull, "external", "personal", []string{scope})
	require.NoError(t, err)
	call("POST", open+"/options", key, "{}", 403)
	call("POST", open+"/send", key, send, 403)

	require.NoError(t, store.CommonDB().Exec(`INSERT INTO sys_role_resource(role_id,resource_id)
		SELECT ?,id FROM sys_resource_info WHERE resource_key=? AND enabled=1`, repo.SystemRoleOperatorID, scope).Error)
	call("GET", core+"/list", operator.Token, "", 403)
	call("POST", core+"/test", operator.Token, ref, 403)
	call("POST", core+"/test", operator.Token, invalidDraft, 403)
	for _, options := range []string{
		string(call("GET", core+"/options", operator.Token, "", 200)),
		string(call("POST", open+"/options", key, "{}", 200)),
	} {
		require.Contains(t, options, target.ID)
		require.Contains(t, options, "discord")
		require.Contains(t, options, "wecom")
		for _, field := range privateFields {
			require.NotContains(t, options, field)
		}
	}

	delivery := func(path, credential string) string {
		t.Helper()
		var receipt struct{ DeliveryID string }
		require.NoError(t, json.Unmarshal(call("POST", path, credential, send, 200), &receipt))
		require.NotEmpty(t, receipt.DeliveryID)
		return receipt.DeliveryID
	}
	fromSession := delivery(core+"/send", operator.Token)
	fromKey := delivery(open+"/send", key)
	require.NotEqual(t, fromSession, fromKey)
	require.Equal(t, fromKey, delivery(open+"/send", key))
	var pending int64
	require.NoError(t, store.CommonDB().Table("sys_outbox_event").Where("event_type = ?", connector.DeliveryEvent).Count(&pending).Error)
	require.EqualValues(t, 3, pending, "one test and one unique delivery per sender")
	history := string(call("GET", core+"/history", admin.Token, "", 200))
	require.Contains(t, history, fromKey)
	require.NotContains(t, history, "fixture-body")
}
