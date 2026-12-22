package mcpserver

import (
	"backend/internal/testkit"
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"backend/internal/config"
	"backend/internal/domain/auth"
	"backend/internal/domain/mcpoauth"
	"backend/internal/domain/mqtt"
	"backend/internal/domain/unsmeta"
	"backend/internal/domain/unsv2"
	"backend/internal/mcpaccess"
	"backend/internal/permission"
	"backend/internal/repo"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestMQTTDeviceTools(t *testing.T) {
	t.Setenv("TIER0_RUNTIME_MODE", "native")
	testkit.NewTestDB(t)
	ctx := t.Context()
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()
	cfg := config.MCPConf{PublicURL: server.URL + EndpointPath}
	authority := auth.New(ctx, uuid.NewString())
	oauth := mcpoauth.New(ctx, authority, cfg)
	service, err := New(unsv2.New(unsmeta.New(), oauth.RefreshSubject), "test", cfg)
	require.NoError(t, err)
	devices := mqtt.New(ctx, authority, nil, "")
	service.SetMQTT(devices, nil, oauth.RefreshSubject)
	mux.HandleFunc(EndpointPath, oauth.Protect(permission.New(ctx), service.ServeHTTP))
	limited := userToken(t, oauth, cfg.PublicURL)
	token := userToken(t, oauth, cfg.PublicURL, mcpaccess.MQTTManageScope)
	rpc := func(bearer, method string, params any) map[string]any {
		t.Helper()
		body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		require.NoError(t, err)
		req, err := http.NewRequestWithContext(ctx, "POST", cfg.PublicURL, bytes.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+bearer)
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Content-Type", "application/json")
		res, err := server.Client().Do(req)
		require.NoError(t, err)
		defer res.Body.Close()
		require.Equal(t, http.StatusOK, res.StatusCode)
		var payload struct {
			Result map[string]any
			Error  *struct{ Code int }
		}
		require.NoError(t, json.NewDecoder(res.Body).Decode(&payload))
		require.Nil(t, payload.Error)
		return payload.Result
	}
	tools := func(s string) []string {
		var names []string
		for _, tool := range rpc(s, "tools/list", map[string]any{})["tools"].([]any) {
			names = append(names, tool.(map[string]any)["name"].(string))
		}
		return names
	}
	denied, allowed := tools(limited), tools(token)
	for _, name := range []string{"list_mqtt_devices", "create_mqtt_device", "set_mqtt_device_enabled", "reset_mqtt_device_password", "delete_mqtt_device"} {
		require.NotContains(t, denied, name)
		require.Contains(t, allowed, name)
	}
	call := func(name string, args map[string]any, success bool) map[string]any {
		t.Helper()
		result := rpc(token, "tools/call", map[string]any{"name": name, "arguments": args})
		require.Equal(t, !success, result["isError"] == true, name)
		if !success {
			return nil
		}
		return result["structuredContent"].(map[string]any)
	}
	system, err := devices.GenerateClient(ctx, mqtt.ClientCommand{Name: "system", Type: "system", UserID: 1})
	require.NoError(t, err)
	systemID := strconv.FormatInt(system["id"].(int64), 10)
	for _, id := range []string{systemID, "0", "-1", "001"} {
		call("reset_mqtt_device_password", map[string]any{"deviceId": id}, false)
		call("set_mqtt_device_enabled", map[string]any{"deviceId": id, "enabled": false}, false)
		call("delete_mqtt_device", map[string]any{"deviceId": id}, false)
	}
	list := func() []any { return call("list_mqtt_devices", map[string]any{}, true)["devices"].([]any) }
	require.Empty(t, list())
	created := call("create_mqtt_device", map[string]any{"name": "tester", "clientIdRandomSuffixEnabled": true}, true)
	require.NotEmpty(t, created["password"])
	target := map[string]any{"deviceId": created["deviceId"].(string)}
	items := list()
	require.Len(t, items, 1)
	item := items[0].(map[string]any)
	require.NotContains(t, item, "password")
	require.Equal(t, created["deviceId"], item["deviceId"])
	require.Equal(t, true, item["clientIdRandomSuffixEnabled"])
	authOK := func(password any) bool {
		decision, err := devices.Auth(ctx, item["username"].(string), password.(string), item["clientId"].(string)+"-A", "")
		require.NoError(t, err)
		return decision["allow"] == true
	}
	require.True(t, authOK(created["password"]))
	reset := call("reset_mqtt_device_password", target, true)
	require.False(t, authOK(created["password"]))
	require.True(t, authOK(reset["password"]))
	for _, enabled := range []bool{false, true} {
		out := call("set_mqtt_device_enabled", map[string]any{"deviceId": created["deviceId"], "enabled": enabled}, true)
		require.NotContains(t, out, "password")
		require.Equal(t, enabled, authOK(reset["password"]))
	}
	call("delete_mqtt_device", target, true)
	require.Empty(t, list())
	require.False(t, authOK(reset["password"]))
	_, err = repo.NewConnectClientRepo(ctx).GetConnectClient(ctx, system["id"].(int64))
	require.NoError(t, err)
}
