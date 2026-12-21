package connector

// 验证专用机器人配置隔离、模板成品、意外提及拦截和平台长度限制。
// 通过序列化结果检查转义、多字节截断和签名，不连接任何真实机器人。

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf16"
	"unicode/utf8"

	"backend/internal/domain/common"

	"github.com/stretchr/testify/require"
)

func TestRobotConfig(t *testing.T) {
	const endpoint = "https://example.invalid/hook?secret=test"
	for _, tc := range []struct {
		kind string
		cfg  Config
	}{
		{"teams", Config{DetailURL: "http://factory.local:8080/alarm#details"}},
		{"feishu", Config{MessageFormat: "card", SigningSecret: "test"}},
		{"wecom", Config{MessageFormat: "markdown"}},
		{"wecom", Config{MessageFormat: "text", MentionUsers: []string{"u.name-01@us", "A_1"}, MentionMobiles: []string{"+12345678"}}},
		{"slack", Config{MessageTemplate: "{{content}}"}},
		{"discord", Config{SenderName: strings.Repeat("泵", common.NameMaxLen)}},
	} {
		tc.cfg.URL = endpoint
		require.NoError(t, validateConfig(tc.kind, tc.cfg), tc.kind)
	}
	tooMany := strings.Split(strings.Repeat("12345,", maxMentions)+"12345", ",")
	for _, tc := range []struct {
		kind string
		cfg  Config
	}{
		{"webhook", Config{TitleTemplate: "{{title}}"}},
		{"smtp", Config{MessageTemplate: "{{title}}", Host: "mail.example.invalid", From: "a@example.invalid", To: "b@example.invalid", Port: 587}},
		{"teams", Config{MessageFormat: "text"}},
		{"teams", Config{SigningSecret: "sensitive"}},
		{"teams", Config{Username: "sensitive"}},
		{"teams", Config{Port: 443}},
		{"teams", Config{DetailURL: "javascript:alert(1)"}},
		{"teams", Config{DetailURL: "https://user:sensitive@example.invalid"}},
		{"teams", Config{DetailURL: "https://example.invalid:70000"}},
		{"teams", Config{DetailURL: "https://example.invalid/" + strings.Repeat("泵", 700)}},
		{"feishu", Config{MessageFormat: "markdown"}},
		{"feishu", Config{MentionUsers: []string{"person"}}},
		{"wecom", Config{MessageFormat: "card"}},
		{"wecom", Config{MessageFormat: "markdown", MentionUsers: []string{"person"}}},
		{"wecom", Config{MentionUsers: []string{"@all"}}},
		{"wecom", Config{MentionUsers: []string{"a b"}}},
		{"wecom", Config{MentionMobiles: []string{"@all"}}},
		{"wecom", Config{MentionMobiles: []string{"1234"}}},
		{"wecom", Config{MentionUsers: tooMany}},
		{"wecom", Config{MentionMobiles: tooMany}},
		{"slack", Config{SenderName: "Tier0"}},
		{"slack", Config{DetailURL: "https://example.invalid"}},
		{"discord", Config{SenderName: strings.Repeat("泵", common.NameMaxLen+1)}},
		{"discord", Config{SenderName: "a\nb"}},
		{"discord", Config{TitleTemplate: "{{invalid}}"}},
	} {
		if tc.kind != "smtp" {
			tc.cfg.URL = endpoint
		}
		err := validateConfig(tc.kind, tc.cfg)
		require.Error(t, err, tc.kind)
		require.NotContains(t, err.Error(), "sensitive")
	}
}

func TestRobotPayloads(t *testing.T) {
	msg := Message{Title: "泵站", Content: "超温", Severity: "critical"}
	cfg := Config{TitleTemplate: "[{{severity}}] {{title}}", MessageTemplate: "{{content}}!", DetailURL: "https://example.invalid/alarm"}
	body, err := webhookBody("teams", cfg, msg)
	require.NoError(t, err)
	require.JSONEq(t, `{"type":"message","attachments":[{
		"contentType":"application/vnd.microsoft.card.adaptive","contentUrl":null,
		"content":{"type":"AdaptiveCard","version":"1.2","$schema":"http://adaptivecards.io/schemas/adaptive-card.json",
			"body":[{"type":"TextBlock","text":"[critical] 泵站","color":"Attention","wrap":true,"weight":"Bolder"},
				{"type":"TextBlock","text":"超温!","wrap":true}],
			"actions":[{"type":"Action.OpenUrl","title":"Tier0","url":"https://example.invalid/alarm"}]}}]}`, string(body))
	body, err = webhookBody("feishu", Config{MessageFormat: "card"}, msg)
	require.NoError(t, err)
	require.JSONEq(t, `{"msg_type":"interactive","card":{
		"header":{"template":"red","title":{"tag":"plain_text","content":"泵站"}},
		"elements":[{"tag":"div","text":{"tag":"plain_text","content":"超温"}}]}}`, string(body))
	body, err = webhookBody("wecom", Config{MessageFormat: "markdown"}, msg)
	require.NoError(t, err)
	require.JSONEq(t, `{"msgtype":"markdown","markdown":{"content":"泵站\n超温"}}`, string(body))
	msg.Content = "<@unapproved>"
	body, err = webhookBody("wecom", Config{MentionUsers: []string{"operator"}, MentionMobiles: []string{"+123456"}}, msg)
	require.NoError(t, err)
	require.JSONEq(t, `{"msgtype":"text","text":{"content":"泵站\n＜@unapproved>","mentioned_list":["operator"],"mentioned_mobile_list":["+123456"]}}`, string(body))
	msg.Content = `<at user_id="all">所有人</at>`
	body, err = webhookBody("feishu", Config{}, msg)
	require.NoError(t, err)
	require.JSONEq(t, `{"msg_type":"text","content":{"text":"泵站\n＜at user_id=\"all\">所有人</at>"}}`, string(body))
	msg.Content = "<!channel> & <@USER>"
	body, err = webhookBody("slack", Config{}, msg)
	require.NoError(t, err)
	require.JSONEq(t, `{"text":"泵站\n&lt;!channel&gt; &amp; &lt;@USER&gt;","mrkdwn":false,"unfurl_links":false,"unfurl_media":false}`, string(body))
	msg.Content = "@everyone <@123>"
	body, err = webhookBody("discord", Config{SenderName: "Tier0"}, msg)
	require.NoError(t, err)
	require.JSONEq(t, `{"content":"泵站\n@everyone <@123>","username":"Tier0","allowed_mentions":{"parse":[]}}`, string(body))
}

func TestRobotPayloadLimits(t *testing.T) {
	msg := Message{Title: "测试", Content: strings.Repeat("泵💡\n<&", 12000)}
	for _, tc := range []struct {
		kind  string
		cfg   Config
		limit int
	}{
		{"teams", Config{DetailURL: "https://example.invalid/factory?" + strings.Repeat("&", 1980)}, teamsBodyBytes},
		{"feishu", Config{SigningSecret: "secret"}, feishuBodyBytes},
		{"feishu", Config{MessageFormat: "card", SigningSecret: "secret"}, feishuBodyBytes},
	} {
		body, err := webhookBody(tc.kind, tc.cfg, msg)
		require.NoError(t, err)
		require.LessOrEqual(t, len(body), tc.limit)
		require.Greater(t, len(body), tc.limit-32)
		require.True(t, json.Valid(body))
		require.Contains(t, string(body), "…")
		require.NotContains(t, string(body), `\ufffd`)
	}
	for format, limit := range map[string]int{"text": 2048, "markdown": 4096} {
		body, err := webhookBody("wecom", Config{MessageFormat: format}, msg)
		require.NoError(t, err)
		var payload map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(body, &payload))
		var field struct{ Content string }
		require.NoError(t, json.Unmarshal(payload[format], &field))
		require.LessOrEqual(t, len(field.Content), limit)
		require.GreaterOrEqual(t, len(field.Content), limit-3)
		require.True(t, strings.HasSuffix(field.Content, "…"))
		require.NotContains(t, field.Content, string(utf8.RuneError))
	}
	for kind, limit := range map[string]int{"slack": 40000, "discord": 2000} {
		body, err := webhookBody(kind, Config{}, msg)
		require.NoError(t, err)
		var fields struct{ Text, Content string }
		require.NoError(t, json.Unmarshal(body, &fields))
		value := fields.Text + fields.Content
		length := len(utf16.Encode([]rune(value)))
		require.LessOrEqual(t, length, limit)
		require.GreaterOrEqual(t, length, limit-1)
		require.True(t, strings.HasSuffix(value, "…"))
		require.NotContains(t, value, string(utf8.RuneError))
	}
	require.Equal(t, "泵💡", truncateBytes("泵💡", 7))
	require.Equal(t, "泵💡", truncateUnits("泵💡", 3))
	require.Equal(t, "泵…", truncateUnits("泵💡!", 3))
}
