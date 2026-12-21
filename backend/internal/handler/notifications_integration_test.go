package handler_test

// 真实生成路由 + SessionAuth + 独立 PG：验证个人收件箱操作与错误 HTTP 状态，不 mock 业务接口。
import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"backend/internal/domain/notify"
	"backend/internal/handler"
	"backend/internal/repo"
	"backend/internal/svc/svctest"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
	"github.com/zeromicro/go-zero/rest"
)

func TestNotificationsHTTPReadUnreadFiltersAndIsolation(t *testing.T) {
	service := svctest.NewTestServiceContext(t)
	service.App.Notify = notify.New(service.App.Store)
	db := service.App.Store.DB()
	require.NoError(t, db.Exec("INSERT INTO sys_user_info(user_id,user_name,password,status) VALUES(11,'notify-operator','unused-test-password',1)").Error)
	require.NoError(t, db.Exec("INSERT INTO sys_workspace_user(id,workspace_id,user_id,role_id,role_code) VALUES(101,1,11,2,'operator')").Error)
	message := &repo.NotifyMessage{Type: "inbox", Title: "HTTP fixture", Content: "unique needle", GroupCode: "7"}
	require.NoError(t, repo.NewNotifyMessageRepo(service.App.Store).InsertTxWithUserMessages(nil, message, []int64{1, 11}))
	rows, _, err := service.App.Notify.ListUserMessages(context.Background(), 11, notify.UserMessageQuery{}, 1, 20)
	require.NoError(t, err)
	own := fmt.Sprint(rows[0].Link.ID)
	others, _, err := service.App.Notify.ListUserMessages(context.Background(), 1, notify.UserMessageQuery{}, 1, 20)
	require.NoError(t, err)
	other := fmt.Sprint(others[0].Link.ID)
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"uid": 11, "exp": time.Now().Add(time.Hour).Unix()}).SignedString([]byte(service.Config.Security.JwtSecret))
	require.NoError(t, err)
	server, err := rest.NewServer(service.Config.RestConf)
	require.NoError(t, err)
	defer server.Stop()
	handler.RegisterHandlers(server, service)
	require.Len(t, service.PublicRoutes, len(server.Routes()), "generator must register every route before discovery snapshot")
	engine, err := rest.NewServerless(server)
	require.NoError(t, err)
	live := httptest.NewServer(http.HandlerFunc(engine.Serve))
	defer live.Close()
	call := func(method, path, body string, authenticated bool) (int, map[string]any) {
		t.Helper()
		r, e := http.NewRequest(method, live.URL+path, strings.NewReader(body))
		require.NoError(t, e)
		r.Header.Set("Content-Type", "application/json")
		if authenticated {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		response, e := live.Client().Do(r)
		require.NoError(t, e)
		defer response.Body.Close()
		raw, e := io.ReadAll(response.Body)
		require.NoError(t, e)
		var envelope map[string]any
		if response.StatusCode != 401 {
			require.NoError(t, json.Unmarshal(raw, &envelope), string(raw))
		}
		return response.StatusCode, envelope
	}
	status, _ := call("POST", "/api/core/notifications/unread", `{"ids":["`+own+`"]}`, false)
	require.Equal(t, 401, status)
	status, payload := call("POST", "/api/core/notifications/read", `{"ids":["`+own+`","`+other+`"]}`, true)
	require.Equal(t, 200, status, payload)
	require.EqualValues(t, 1, payload["data"].(map[string]any)["count"])
	status, payload = call("GET", "/api/core/notifications?readStatus=read&keyword=needle", "", true)
	require.Equal(t, 200, status, payload)
	require.EqualValues(t, 1, payload["data"].(map[string]any)["total"])
	status, payload = call("POST", "/api/core/notifications/unread", `{"ids":["`+own+`"]}`, true)
	require.Equal(t, 200, status, payload)
	require.EqualValues(t, 1, payload["data"].(map[string]any)["count"])
	status, payload = call("GET", "/api/core/notifications?readStatus=unread", "", true)
	require.Equal(t, 200, status, payload)
	require.EqualValues(t, 1, payload["data"].(map[string]any)["total"])
	for _, endpoint := range []string{"read", "unread", "delete"} {
		for _, body := range []string{`{"ids":[]}`, `{"ids":["` + own + `","invalid"]}`} {
			status, payload = call("POST", "/api/core/notifications/"+endpoint, body, true)
			require.Equal(t, 400, status, payload)
		}
	}
	status, payload = call("GET", "/api/core/notifications?readStatus=typo", "", true)
	require.Equal(t, 400, status, payload)
	status, payload = call("GET", "/api/core/notifications/"+other, "", true)
	require.Equal(t, 404, status, payload)
	status, payload = call("POST", "/api/core/notifications/read-all", `{"keyword":"absent"}`, true)
	require.Equal(t, 200, status, payload)
	require.EqualValues(t, 0, payload["data"].(map[string]any)["count"])
	status, payload = call("POST", "/api/core/notifications/delete", `{"ids":["`+own+`","`+other+`"]}`, true)
	require.Equal(t, 200, status, payload)
	_, total, err := service.App.Notify.ListUserMessages(context.Background(), 1, notify.UserMessageQuery{}, 1, 20)
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	status, payload = call("GET", "/api/core/notifications/"+own, "", true)
	require.Equal(t, 404, status, payload)
}
