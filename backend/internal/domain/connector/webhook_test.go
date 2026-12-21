package connector

// 只向进程内测试服务发送，验证通用 Webhook 的方法、认证、模板、保留请求头与错误脱敏。
import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"backend/internal/domain/sourcestream"
	"github.com/stretchr/testify/require"
)

func TestWebhookRequest(t *testing.T) {
	msg := Message{Title: "设备 1", Content: "超温", Severity: "warning", Timestamp: 1234}
	type received struct {
		Method, Query, Authorization, Key, ContentType, Body string
	}
	requests := make(chan received, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requests <- received{r.Method, r.URL.RawQuery, r.Header.Get("Authorization"), r.Header.Get("X-API-Key"), r.Header.Get("Content-Type"), string(body)}
		if r.Method == http.MethodPut {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "sensitive-response")
		}
	}))
	defer server.Close()
	cfg := Config{URL: server.URL + "/notify?sig=sensitive-url", AuthType: "basic", Username: "user", Password: "pass", Headers: []Header{{Name: "X-API-Key", Value: "sensitive-key"}}}
	require.NoError(t, postWebhook(t.Context(), server.Client(), "webhook", cfg, msg))
	first := <-requests
	require.Equal(t, "POST", first.Method)
	require.Equal(t, "sig=sensitive-url", first.Query)
	require.Equal(t, "Basic dXNlcjpwYXNz", first.Authorization)
	require.Equal(t, "sensitive-key", first.Key)
	require.Equal(t, "application/json", first.ContentType)
	require.JSONEq(t, `{"title":"设备 1","content":"超温"}`, first.Body)

	cfg.Method = "PUT"
	cfg.AuthType, cfg.Token, cfg.Username, cfg.Password = "bearer", "sensitive-token", "", ""
	cfg.BodyTemplate = `{"text":"{{title}}: {{content}}","severity":"{{severity}}","at":"{{timestamp}}"}`
	err := postWebhook(t.Context(), server.Client(), "webhook", cfg, msg)
	require.EqualError(t, err, "webhook returned HTTP 403")
	second := <-requests
	require.Equal(t, "PUT", second.Method)
	require.Equal(t, "Bearer sensitive-token", second.Authorization)
	require.Equal(t, "sensitive-key", second.Key)
	require.JSONEq(t, `{"text":"设备 1: 超温","severity":"warning","at":"1970-01-01T00:00:01.234Z"}`, second.Body)
}

func TestWebhookTemplateSubstitutesOnlyStringValues(t *testing.T) {
	msg := Message{Title: `{{content}}`, Content: "中文\r\n\"},\"extra\":true,\"key\":\"\\end"}
	raw := `{"nested":[null,true,{"id":9007199254740993,"text":"{{title}} / {{content}} / {{title}}"}],"empty":"{{severity}}{{timestamp}}"}`
	body, err := renderWebhookTemplate(raw, msg)
	require.NoError(t, err)
	require.Contains(t, string(body), "9007199254740993")
	want, err := json.Marshal("{{content}} / " + msg.Content + " / {{content}}")
	require.NoError(t, err)
	require.JSONEq(t, `{"nested":[null,true,{"id":9007199254740993,"text":`+string(want)+`}],"empty":""}`, string(body))

	for _, invalid := range []string{
		"null", "[]", "{}{}", "true", `{"value":{{title}}}`, `{"{{title}}":"value"}`,
		`{"items":[{"x":"{{token}}"}]}`, `{"x":"{{ content }}"}`, `{"x":"{{title"}`, `{"x":"extra}}"}`,
		strings.Repeat(" ", maxWebhookTemplateBytes) + "{}",
	} {
		require.ErrorIs(t, validateWebhook(Config{BodyTemplate: invalid}), errWebhookTemplate)
	}
	_, err = renderWebhookTemplate(`{"message":"`+strings.Repeat("{{content}}", 110)+`"}`, Message{Content: strings.Repeat("x", 10000)})
	require.ErrorIs(t, err, errWebhookTemplate)
}

func TestWebhookConfig(t *testing.T) {
	const target = "http://10.1.2.3/service"
	check := func(cfg Config, wantOK bool) {
		t.Helper()
		cfg.URL = target
		err := validateConfig("webhook", cfg)
		if wantOK {
			require.NoError(t, err)
			return
		}
		require.Error(t, err)
		require.NotContains(t, err.Error(), "sensitive")
	}
	check(Config{Method: "PUT", AuthType: "basic", Username: "user", Password: "sensitive", BodyTemplate: `{"x":["{{title}}"]}`}, true)
	check(Config{Method: "POST", AuthType: "bearer", Token: "sensitive", Headers: []Header{{Name: "X-API-Key", Value: "token"}}}, true)
	for _, cfg := range []Config{
		{Method: "GET"}, {Method: "put"}, {AuthType: "oauth"}, {AuthType: "none", Token: "sensitive"},
		{AuthType: "basic", Username: "user"}, {AuthType: "basic", Username: "user:role", Password: "sensitive"},
		{AuthType: "basic", Username: "user", Password: "\r\nsensitive"}, {AuthType: "bearer", Token: "sensitive token"},
		{AuthType: "bearer", Token: "sensitive", Password: "mixed"}, {AuthType: "bearer", Token: " "},
		{Headers: []Header{{"X-Key", "sensitive"}, {"x-key", "duplicate"}}},
		{Headers: []Header{{"X-Key", "sensitive\nsecond"}}}, {Headers: []Header{{"X-Key", "   "}}},
		{Headers: []Header{{"X-Key", strings.Repeat("a", sourcestream.MaxSourceHTTPHeaderValue+1)}}},
		{Headers: []Header{{strings.Repeat("a", sourcestream.MaxSourceHTTPHeaderName+1), "sensitive"}}},
	} {
		check(cfg, false)
	}
	for _, name := range []string{
		"", "bad:name", "with space", "Host", "Content-Type", "AUTHORIZATION", "proxy-authorization", "Proxy-Connection",
		"content_length", "Connection", "Keep-Alive", "TE", "Trailer", "Upgrade", "Cookie", "X-Forwarded-Host", "Forwarded", "Transfer-Encoding",
	} {
		check(Config{Headers: []Header{{name, "sensitive"}}}, false)
	}
	var headers []Header
	for i := range maxWebhookHeaders {
		headers = append(headers, Header{"X-ID-" + string(rune('a'+i)), "v"})
	}
	check(Config{Headers: headers}, true)
	check(Config{Headers: append(headers, Header{"X-Extra", "sensitive"})}, false)
	for _, kind := range []string{"teams", "wecom", "feishu", "smtp"} {
		cfg := Config{URL: "https://example.invalid/hook", Host: "mail.example.invalid", Port: 465, From: "a@example.org", To: "b@example.org", Method: "PUT"}
		require.ErrorContains(t, validateConfig(kind, cfg), "custom HTTP settings")
	}
}
