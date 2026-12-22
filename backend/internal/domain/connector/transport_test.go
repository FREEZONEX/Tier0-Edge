package connector

// 验证连接器的地址限制、Webhook 消息格式与机器人业务错误，以及本地 SMTP TLS 投递。
// 所有请求只发给测试进程的服务，跳转、远端错误和签名 URL 均不可泄露凭据。

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"net/textproto"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTransportConfig(t *testing.T) {
	require.NoError(t, validateConfig("webhook", Config{URL: "http://10.20.30.40:8080/api?token=test"}))
	require.NoError(t, validateConfig("teams", Config{URL: "https://example.com/workflows/invoke?sig=test"}))
	for _, target := range []string{
		"http://127.0.0.1/", "http://[::ffff:127.0.0.1]/", "https://localhost./",
		"https://kubernetes.default.svc/", "https://169.254.169.254/", "https://100.100.100.200/",
		"https://user:secret@example.com", "https://example.com:70000", "javascript:alert(1)",
	} {
		require.Error(t, validateConfig("webhook", Config{URL: target}), target)
	}
	for _, kind := range []string{"teams", "wecom", "feishu", "slack", "discord", "unknown"} {
		require.Error(t, validateConfig(kind, Config{URL: "http://example.com"}))
	}
	conn, err := dialConnector(t.Context(), "tcp", "127.0.0.1:80")
	require.Nil(t, conn)
	require.ErrorContains(t, err, "restricted connector address")
	cfg := Config{Host: "mail.example.com", Port: 587, From: "a@example.com", To: "b@example.com, c@example.com"}
	require.NoError(t, validateConfig("smtp", cfg))
	require.Error(t, deliver(t.Context(), "smtp", cfg, Message{Title: "subject\r\nBcc: injected@example.com", Content: "body"}))
	cfg.Username = "u"
	require.Error(t, validateConfig("smtp", cfg))
	cfg.Password = "p"
	cfg.To = "b@example.com\r\nBcc: injected@example.com"
	require.Error(t, validateConfig("smtp", cfg))
	cfg.To = "b@example.com"
	cfg.Host = "backend"
	require.Error(t, validateConfig("smtp", cfg))
}

func TestWebhookPayloads(t *testing.T) {
	title, body := "设备 1", "超温"
	msg := Message{Title: title, Content: body}
	defaultBody, err := webhookBody("webhook", Config{}, msg)
	require.NoError(t, err)
	require.JSONEq(t, `{"title":"设备 1","content":"超温"}`, string(defaultBody))
	teams := teamsPayload(Config{}, msg)
	require.Equal(t, "message", teams["type"])
	attachment := teams["attachments"].([]map[string]any)[0]
	require.Equal(t, "application/vnd.microsoft.card.adaptive", attachment["contentType"])
	require.Contains(t, attachment, "contentUrl")
	require.Nil(t, attachment["contentUrl"])
	card := attachment["content"].(map[string]any)
	require.Equal(t, "AdaptiveCard", card["type"])
	blocks := card["body"].([]map[string]any)
	require.Equal(t, title, blocks[0]["text"])
	require.Equal(t, body, blocks[1]["text"])
	wecom, err := webhookBody("wecom", Config{}, msg)
	require.NoError(t, err)
	require.JSONEq(t, `{"msgtype":"text","text":{"content":"设备 1\n超温"}}`, string(wecom))
	unsigned := feishuPayload(Config{}, msg)
	require.NotContains(t, unsigned, "sign")
	signed := feishuPayload(Config{SigningSecret: "test-signing-key"}, msg)
	require.Equal(t, "设备 1\n超温", signed["content"].(map[string]string)["text"])
	mac := hmac.New(sha256.New, []byte(signed["timestamp"].(string)+"\ntest-signing-key"))
	require.Equal(t, base64.StdEncoding.EncodeToString(mac.Sum(nil)), signed["sign"])
}

func TestWebhookSubmission(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var data map[string]any
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" || json.NewDecoder(r.Body).Decode(&data) != nil {
			t.Error("invalid POST request")
		}
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, "/forbidden", http.StatusTemporaryRedirect)
		case "/forbidden":
			t.Error("redirect followed")
		case "/rejected":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, "sensitive")
		case "/error":
			_, _ = io.WriteString(w, `{"code":123,"errcode":99,"msg":"sensitive"}`)
		case "/ok":
			_, _ = io.WriteString(w, `{"code":0,"errcode":0}`)
		case "/slack":
			_, _ = io.WriteString(w, "ok\n")
		case "/discord":
			if r.URL.Query().Get("thread_id") != "123" || r.URL.Query().Get("wait") != "true" {
				t.Error("Discord must preserve thread and request delivery confirmation")
			}
			_, _ = io.WriteString(w, `{"id":"42"}`)
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	defer server.Close()
	client := server.Client()
	client.CheckRedirect = webhookClient.CheckRedirect
	for _, tc := range []struct{ kind, path, want string }{
		{"teams", "/accepted", ""}, {"webhook", "/accepted", ""},
		{"wecom", "/ok", ""}, {"feishu", "/ok", ""},
		{"slack", "/slack", ""}, {"slack", "/error", "Slack rejected message"},
		{"discord", "/rejected", "401"},
		{"feishu", "/error", "123"}, {"wecom", "/error", "99"}, {"wecom", "/empty", "invalid robot response"},
		{"teams", "/redirect", "307"}, {"webhook", "/rejected", "401"},
	} {
		err := postWebhook(t.Context(), client, tc.kind, Config{URL: server.URL + tc.path + "?sig=sensitive"}, Message{Title: "test", Content: "body"})
		if tc.want == "" {
			require.NoError(t, err)
		} else {
			require.ErrorContains(t, err, tc.want)
			require.NotContains(t, err.Error(), "sensitive")
		}
	}
	cfg := Config{URL: server.URL + "/discord?wait=false&thread_id=123"}
	require.NoError(t, postWebhook(t.Context(), client, "discord", cfg, TestMessage()))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := postWebhook(ctx, client, "webhook", Config{URL: server.URL + "?sig=sensitive"}, Message{Title: "test", Content: "body"})
	require.Error(t, err)
	require.NotContains(t, err.Error(), "sensitive")
}

func TestAlarmMailSubject(t *testing.T) {
	for _, title := range []string{strings.Repeat("温", 200), strings.Repeat("🚨", 200), strings.Repeat("x", 1200)} {
		var out bytes.Buffer
		require.NoError(t, writeMail(&out, "a@example.com", []string{"b@example.com"}, title, "Reading"))
		for _, line := range strings.Split(out.String(), "\r\n") {
			require.LessOrEqual(t, len(line), 998)
		}
		msg, err := mail.ReadMessage(&out)
		require.NoError(t, err)
		decoded, err := new(mime.WordDecoder).DecodeHeader(msg.Header.Get("Subject"))
		require.NoError(t, err)
		if strings.HasPrefix(title, "x") {
			require.True(t, strings.HasSuffix(decoded, "…"))
		} else {
			require.Equal(t, title, decoded)
		}
	}
}

func TestSMTPSubmission(t *testing.T) {
	fixture := httptest.NewTLSServer(http.NotFoundHandler())
	defer fixture.Close()
	roots := x509.NewCertPool()
	roots.AddCert(fixture.Certificate())
	for _, port := range []int{465, 587} {
		t.Run(fmt.Sprint(port), func(t *testing.T) {
			client, server := net.Pipe()
			defer client.Close()
			defer server.Close()
			deadline := time.Now().Add(5 * time.Second)
			require.NoError(t, client.SetDeadline(deadline))
			require.NoError(t, server.SetDeadline(deadline))
			cfg := Config{Host: "127.0.0.1", Port: port, Username: "user", Password: "password", From: "a@example.com", To: "b@example.com, c@example.com"}
			result := make(chan error, 1)
			go func() {
				result <- submitMail(client, &tls.Config{ServerName: cfg.Host, RootCAs: roots}, cfg, "测试", "首行\n.正文")
			}()
			var reader *textproto.Reader
			expect := func(cmd, reply string) {
				line, err := reader.ReadLine()
				require.NoError(t, err)
				require.Equal(t, cmd, line)
				_, err = fmt.Fprintf(server, "%s\r\n", reply)
				require.NoError(t, err)
			}
			greet := func() {
				_, err := io.WriteString(server, "220 ready\r\n")
				require.NoError(t, err)
			}
			if port == 587 {
				reader = textproto.NewReader(bufio.NewReader(server))
				greet()
				expect("EHLO localhost", "250-test\r\n250 STARTTLS")
				expect("STARTTLS", "220 go")
			}
			server = tls.Server(server, fixture.TLS)
			reader = textproto.NewReader(bufio.NewReader(server))
			if port == 465 {
				greet()
			}
			expect("EHLO localhost", "250-test\r\n250 AUTH PLAIN")
			expect("AUTH PLAIN "+base64.StdEncoding.EncodeToString([]byte("\x00user\x00password")), "235 ok")
			expect("MAIL FROM:<a@example.com>", "250 ok")
			expect("RCPT TO:<b@example.com>", "250 ok")
			expect("RCPT TO:<c@example.com>", "250 ok")
			expect("DATA", "354 ok")
			data, err := reader.ReadDotBytes()
			require.NoError(t, err)
			message, err := mail.ReadMessage(bytes.NewReader(data))
			require.NoError(t, err)
			subject, err := new(mime.WordDecoder).DecodeHeader(message.Header.Get("Subject"))
			require.NoError(t, err)
			require.Equal(t, "测试", subject)
			body, err := io.ReadAll(quotedprintable.NewReader(message.Body))
			require.NoError(t, err)
			require.Equal(t, "首行\n.正文", strings.TrimSpace(string(body)))
			_, err = io.WriteString(server, "250 queued\r\n")
			require.NoError(t, err)
			expect("QUIT", "221 done")
			_, _ = io.Copy(io.Discard, server)
			require.NoError(t, <-result)
		})
	}
}

func TestSMTPRequiresTLSBeforeAuthentication(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	deadline := time.Now().Add(5 * time.Second)
	require.NoError(t, client.SetDeadline(deadline))
	require.NoError(t, server.SetDeadline(deadline))
	cfg := Config{Host: "mail.example.com", Port: 587, Username: "user", Password: "secret"}
	result := make(chan error, 1)
	go func() {
		result <- submitMail(client, &tls.Config{ServerName: cfg.Host}, cfg, "test", "body")
	}()
	_, err := io.WriteString(server, "220 ready\r\n")
	require.NoError(t, err)
	reader := textproto.NewReader(bufio.NewReader(server))
	line, err := reader.ReadLine()
	require.NoError(t, err)
	require.Equal(t, "EHLO localhost", line)
	_, err = io.WriteString(server, "250-server\r\n250 AUTH PLAIN\r\n")
	require.NoError(t, err)
	_, err = reader.ReadLine()
	require.ErrorIs(t, err, io.EOF)
	require.ErrorContains(t, <-result, "TLS")
}
