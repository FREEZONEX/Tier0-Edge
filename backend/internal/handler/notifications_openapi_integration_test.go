package handler_test

// 真实 APIKey HTTP 契约：幂等、归属、scope，以及兼容渠道不会冒充互联网推送送达。
import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"backend/internal/domain/notify"
	"backend/internal/handler"
	"backend/internal/repo"
	"backend/internal/svc/svctest"
	"github.com/stretchr/testify/require"
	"github.com/zeromicro/go-zero/rest"
)

func TestNotificationOpenAPIInboxCompatibilityAndScope(t *testing.T) {
	service := svctest.NewTestServiceContext(t)
	service.App.Notify = notify.New(service.App.Store)
	keys := repo.NewAPIKeyRepo(service.App.Store)
	_, key, err := keys.CreateAPIKey(context.Background(), "notifications-contract", 1, 1, "full_access", "external", "personal", []string{"notifications.send", "notifications.read"})
	require.NoError(t, err)
	_, other, err := keys.CreateAPIKey(context.Background(), "other-notifications", 1, 1, "full_access", "external", "personal", []string{"notifications.send", "notifications.read"})
	require.NoError(t, err)
	_, limited, err := keys.CreateAPIKey(context.Background(), "notifications-readonly", 1, 1, "read_only", "external", "personal", []string{"notifications.read"})
	require.NoError(t, err)
	server, err := rest.NewServer(service.Config.RestConf)
	require.NoError(t, err)
	defer server.Stop()
	handler.RegisterHandlers(server, service)
	engine, err := rest.NewServerless(server)
	require.NoError(t, err)
	live := httptest.NewServer(http.HandlerFunc(engine.Serve))
	defer live.Close()
	call := func(path, credential, body string) (int, map[string]any) {
		t.Helper()
		r, e := http.NewRequest("POST", live.URL+path, strings.NewReader(body))
		require.NoError(t, e)
		r.Header.Set("Content-Type", "application/json")
		if credential != "" {
			r.Header.Set("X-API-Key", credential)
		}
		response, e := live.Client().Do(r)
		require.NoError(t, e)
		defer response.Body.Close()
		raw, e := io.ReadAll(response.Body)
		require.NoError(t, e)
		var result map[string]any
		require.NoError(t, json.Unmarshal(raw, &result), string(raw))
		return response.StatusCode, result
	}
	payload := `{"recipientUserId":"1","type":"inbox","title":"Local notification","content":"Inbox only","idempotencyKey":"http-inbox-1","channels":["web","mobile"]}`
	status, result := call("/openapi/v2/notifications/send", key, payload)
	require.Equal(t, 200, status, result)
	id, ok := result["messageId"].(string)
	require.True(t, ok, result)
	require.Equal(t, "accepted", result["status"])
	status, same := call("/openapi/v2/notifications/send", key, payload)
	require.Equal(t, 200, status, same)
	require.Equal(t, id, same["messageId"])
	status, result = call("/openapi/v2/notifications/send", key, strings.Replace(payload, "Inbox only", "Changed body", 1))
	require.Equal(t, 409, status, result)
	status, result = call("/openapi/v2/notifications/send", limited, payload)
	require.Equal(t, 403, status, result)
	status, result = call("/openapi/v2/notifications/send", key, strings.ReplaceAll(payload, `["web","mobile"]`, `["wechat"]`))
	require.Equal(t, 400, status, result)
	status, result = call("/openapi/v2/notifications/send", key, strings.Replace(strings.Replace(payload, `"recipientUserId":"1"`, `"recipientUserId":"999999999"`, 1), "http-inbox-1", "http-inbox-missing-user", 1))
	require.Equal(t, 404, status, result)
	requestID, err := strconv.ParseInt(id, 10, 64)
	require.NoError(t, err)
	require.NoError(t, service.App.Notify.HandleCreateInbox(context.Background(), notify.CreateInboxPayload{RequestID: requestID}))
	query := `{"messageId":"` + id + `"}`
	status, result = call("/openapi/v2/notifications/get", key, query)
	require.Equal(t, 200, status, result)
	require.Equal(t, "sent", result["status"])
	channels, ok := result["channels"].([]any)
	require.True(t, ok, result)
	require.Len(t, channels, 3)
	require.Equal(t, "sent", channels[0].(map[string]any)["status"])
	for _, channel := range channels[1:] {
		require.Equal(t, "not_configured", channel.(map[string]any)["status"])
		require.EqualValues(t, 0, channel.(map[string]any)["successCount"])
	}
	for _, path := range []string{"/openapi/v2/notifications/get", "/openapi/v2/notifications/status/get"} {
		status, result = call(path, other, query)
		require.Equal(t, 404, status, result)
	}
	status, result = call("/openapi/v2/notifications/list", key, `{"messageId":"`+id+`","page":1,"size":20}`)
	require.Equal(t, 200, status, result)
	require.EqualValues(t, 1, result["total"])
	// v1 兼容发送仍为本实例站内信，错误状态不降级为 200。
	status, result = call("/openapi/v1/notifications/send", key, strings.Replace(payload, "http-inbox-1", "http-inbox-v1", 1))
	require.Equal(t, 200, status, result)
	require.NotEmpty(t, result["messageId"])
}
