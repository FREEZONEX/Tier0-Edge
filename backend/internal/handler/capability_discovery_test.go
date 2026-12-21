package handler_test

// 已生成真实路由 + 正常session/APIKey中间件；只读请求在独立测试库上执行。
import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"backend/internal/contextx"
	"backend/internal/handler"
	"backend/internal/repo"
	"backend/internal/svc"
	"backend/internal/svc/svctest"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
	"github.com/zeromicro/go-zero/rest"
)

func TestPublicInfoRegisteredWithoutCredentialMiddleware(t *testing.T) {
	deny := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) }
	}
	keyAuth := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/openapi/v2/auth/whoami" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			next(w, r.WithContext(contextx.WithSubject(r.Context(), contextx.Subject{UserID: 1, APIKeyID: 2, AuthType: "apiKey", KeyType: "service", ResourceKeys: map[string]struct{}{"openapi.base": {}}})))
		}
	}
	service := &svc.ServiceContext{SessionAuth: deny, Permission: deny, ApiKeyAuth: keyAuth, FleetAuth: deny}
	server, err := rest.NewServer(rest.RestConf{})
	require.NoError(t, err)
	defer server.Stop()
	handler.RegisterHandlers(server, service)
	engine, err := rest.NewServerless(server)
	require.NoError(t, err)
	for _, key := range []string{"", "invalid-key"} {
		request := httptest.NewRequest("POST", "/openapi/v2/info", strings.NewReader(`{}`))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-API-Key", key)
		response := httptest.NewRecorder()
		engine.Serve(response, request)
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		var body struct {
			Data struct {
				Capabilities []string `json:"capabilities"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
		require.Contains(t, body.Data.Capabilities, "uns")
		require.Contains(t, body.Data.Capabilities, "assets")
		require.NotContains(t, body.Data.Capabilities, "openapi.base")
	}
	for _, path := range []string{"/openapi/v2/info", "/openapi/v2/auth/whoami"} {
		for _, test := range []struct {
			body, content string
			status        int
		}{{"", "", 200}, {"   ", "", 200}, {`{}`, "application/json", 200}, {`{}`, "", 415}, {`{"other":true}`, "application/json", 400}} {
			var body io.Reader
			if test.body != "" {
				body = strings.NewReader(test.body)
			}
			request := httptest.NewRequest("POST", path, body)
			if test.content != "" {
				request.Header.Set("Content-Type", test.content)
			}
			response := httptest.NewRecorder()
			engine.Serve(response, request)
			require.Equal(t, test.status, response.Code, path+" "+response.Body.String())
		}
	}
	request := httptest.NewRequest("POST", "/openapi/v2/platform/info/get", strings.NewReader(`{}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	engine.Serve(response, request)
	require.Equal(t, http.StatusUnauthorized, response.Code)
}

func TestCapabilityDiscoveryRegisteredPublicAndSession(t *testing.T) {
	service := svctest.NewTestServiceContext(t)
	service.Config.RestConf.Middlewares.MaxBytes = true
	server, err := rest.NewServer(service.Config.RestConf)
	require.NoError(t, err)
	defer server.Stop()
	handler.RegisterHandlers(server, service)
	engine, err := rest.NewServerless(server)
	require.NoError(t, err)
	require.Len(t, service.PublicRoutes, len(server.Routes()), "all generators must snapshot routes only after the final registration")
	require.True(t, service.PublicRoutes["POST /openapi/v2/uns/streams/program/invoke"])
	require.True(t, service.PublicRoutes["POST /openapi/v2/capabilities/discover"])
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"uid": 1, "exp": time.Now().Add(time.Hour).Unix()}).SignedString([]byte(service.Config.Security.JwtSecret))
	require.NoError(t, err)
	_, key, err := repo.NewAPIKeyRepo(service.App.Store).CreateAPIKey(context.Background(), "discovery test", 1, 1, "full_access", "external", "personal", []string{"openapi.base", "uns.read", "uns.source", "uns.source.manage", "uns.stream", "uns.stream.manage", "uns.stream.deploy", "uns.stream.execute"})
	require.NoError(t, err)
	_, limitedKey, err := repo.NewAPIKeyRepo(service.App.Store).CreateAPIKey(context.Background(), "limited discovery test", 1, 1, "read_only", "external", "personal", []string{"asset.file.read"})
	require.NoError(t, err)
	call := func(path, header, value, body, content string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		r.Header.Set("Content-Type", content)
		if header != "" {
			r.Header.Set(header, value)
		}
		w := httptest.NewRecorder()
		engine.Serve(w, r)
		return w
	}
	live := httptest.NewServer(http.HandlerFunc(engine.Serve))
	defer live.Close()
	callHTTP := func(path, header, value, body string) *httptest.ResponseRecorder {
		t.Helper()
		r, err := http.NewRequest(http.MethodPost, live.URL+path, strings.NewReader(body))
		require.NoError(t, err)
		r.Header.Set("Content-Type", "application/json")
		if header != "" {
			r.Header.Set(header, value)
		}
		response, err := live.Client().Do(r)
		require.NoError(t, err)
		defer response.Body.Close()
		data, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		w := httptest.NewRecorder()
		w.Code = response.StatusCode
		_, err = w.Body.Write(data)
		require.NoError(t, err)
		return w
	}
	assertError := func(w *httptest.ResponseRecorder, status int, code string) {
		t.Helper()
		require.Equal(t, status, w.Code, w.Body.String())
		var fault map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &fault))
		require.Len(t, fault, 2)
		require.Equal(t, code, fault["errorCode"])
		require.IsType(t, "", fault["message"])
	}
	// Discovery is published for any of its resources: one of them admits the
	// key, and the response covers only what that key may use.
	_, baseKey, err := repo.NewAPIKeyRepo(service.App.Store).CreateAPIKey(context.Background(), "base discovery test", 1, 1, "read_only", "external", "personal", []string{"openapi.base"})
	require.NoError(t, err)
	base := call("/openapi/v2/capabilities/discover", "X-API-Key", baseKey, "{}", "application/json")
	require.Equal(t, 200, base.Code, base.Body.String())
	require.NotContains(t, base.Body.String(), "namespace.v2")
	// The OpenAPI quickstart uses this read-only key and an empty JSON body.
	info := callHTTP("/openapi/v2/platform/info/get", "X-API-Key", baseKey, "{}")
	require.Equal(t, http.StatusOK, info.Code, info.Body.String())
	var infoBody struct {
		Code int `json:"code"`
		Data struct {
			APIVersion string `json:"apiVersion"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(info.Body.Bytes(), &infoBody))
	require.Equal(t, http.StatusOK, infoBody.Code)
	require.Equal(t, "v2", infoBody.Data.APIVersion)
	assertError(call("/openapi/v2/capabilities/discover", "X-API-Key", limitedKey, "{}", "application/json"), 403, "CAPABILITY_FORBIDDEN")
	assertError(callHTTP("/openapi/v2/capabilities/discover", "X-API-Key", limitedKey, strings.Repeat(" ", 1048577)+"{}"), 403, "CAPABILITY_FORBIDDEN")
	for _, c := range []struct{ path, header, value string }{{"/openapi/v2/capabilities/discover", "X-API-Key", key}, {"/api/core/v2/capabilities/discover", "Authorization", "Bearer " + token}} {
		w := call(c.path, c.header, c.value, "{}", "application/json")
		require.Equal(t, 200, w.Code, w.Body.String())
		var body map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		require.Equal(t, "enterprise", body["product"])
		require.NotContains(t, body, "data")
		require.NotContains(t, body, "code")
		require.Equal(t, "2.0", body["contractVersion"])
		assertError(call(c.path+"?scope=all", c.header, c.value, "{}", "application/json"), 400, "CAPABILITY_INVALID_REQUEST")
		require.Equal(t, 400, call(c.path, c.header, c.value, `{"scope":"all"}`, "application/json").Code)
		assertError(call(c.path, c.header, c.value, "{}", "text/plain"), 400, "CAPABILITY_INVALID_REQUEST")
		for _, size := range []int{4097, 1048577} {
			assertError(callHTTP(c.path, c.header, c.value, strings.Repeat(" ", size)+"{}"), 400, "CAPABILITY_INVALID_REQUEST")
		}
		assertError(callHTTP(c.path, "", "", strings.Repeat(" ", 1048577)+"{}"), 401, "INVALID_CREDENTIAL")
	}
	assertError(call("/openapi/v2/capabilities/discover", "", "", "{}", "application/json"), 401, "INVALID_CREDENTIAL")
	// A session token cannot enter the APIKey public route, or vice versa.
	require.Equal(t, 401, call("/openapi/v2/capabilities/discover", "Authorization", "Bearer "+token, "{}", "application/json").Code)
	require.Equal(t, 401, call("/api/core/v2/capabilities/discover", "X-API-Key", key, "{}", "application/json").Code)
	// Preserve the existing platform error envelope outside discovery.
	unrelated := call("/openapi/v2/platform/info/get", "", "", "{}", "application/json")
	require.Equal(t, 401, unrelated.Code)
	var original map[string]any
	require.NoError(t, json.Unmarshal(unrelated.Body.Bytes(), &original))
	require.Contains(t, original, "code")
	require.NotContains(t, original, "errorCode")
	// The unrelated route retains its existing engine size guard and empty 413.
	unrelatedLarge := call("/openapi/v2/platform/info/get", "X-API-Key", key, strings.Repeat(" ", 1048577)+"{}", "application/json")
	require.Equal(t, 413, unrelatedLarge.Code)
	require.Empty(t, unrelatedLarge.Body.String())
	store := service.App.Store
	service.App.Store = nil
	assertError(call("/openapi/v2/capabilities/discover", "X-API-Key", key, "{}", "application/json"), 503, "CAPABILITY_UNAVAILABLE")
	service.App.Store = store
	if module := os.Getenv("CAPABILITY_SDK_MODULE"); module != "" {
		script, err := filepath.Abs("../../../packages/app-data-client/capabilities-sdk-errors.mjs")
		require.NoError(t, err)
		for _, test := range []struct{ status, code, key string }{{"400", "CAPABILITY_INVALID_REQUEST", key}, {"401", "INVALID_CREDENTIAL", ""}, {"403", "CAPABILITY_FORBIDDEN", limitedKey}, {"503", "CAPABILITY_UNAVAILABLE", key}} {
			if test.status == "503" {
				service.App.Store = nil
			}
			command := exec.Command("node", script)
			command.Env = append(os.Environ(), "CAPABILITY_TEST_BASE="+live.URL, "CAPABILITY_TEST_KEY="+test.key, "CAPABILITY_EXPECTED_STATUS="+test.status, "CAPABILITY_EXPECTED_CODE="+test.code)
			output, err := command.CombinedOutput()
			service.App.Store = store
			require.NoError(t, err, "SDK HTTP %s: %s", test.status, output)
			t.Logf("real middleware/handler -> SDK: HTTP %s %s", test.status, test.code)
		}
	}

}
