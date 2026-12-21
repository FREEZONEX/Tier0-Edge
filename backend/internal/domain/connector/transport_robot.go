package connector

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"backend/internal/domain/common"
)

const (
	teamsBodyBytes  = 28 << 10
	feishuBodyBytes = 20 << 10
	maxMentions     = 20
)

var (
	wecomUser     = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.@-]{0,63}$`)
	wecomMobile   = regexp.MustCompile(`^\+?[0-9]{5,20}$`)
	feishuMention = regexp.MustCompile(`(?i)<at([\s>])`)
	slackEscape   = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
)

func validateRobotSettings(kind string, cfg Config) error {
	if !isRobot(kind) && (cfg.TitleTemplate != "" || cfg.MessageTemplate != "") ||
		kind != "teams" && cfg.DetailURL != "" ||
		kind != "discord" && cfg.SenderName != "" ||
		kind != "feishu" && kind != "wecom" && cfg.MessageFormat != "" {
		return errors.New("unexpected message settings for connector type")
	}
	if cfg.DetailURL != "" {
		u, err := url.Parse(cfg.DetailURL)
		if err != nil || len(cfg.DetailURL) > 2048 || u.Scheme != "https" && u.Scheme != "http" ||
			u.User != nil || u.Hostname() == "" || strings.ContainsFunc(cfg.DetailURL, unicode.IsSpace) || strings.Contains(cfg.DetailURL, "\\") {
			return errors.New("invalid Teams detail URL")
		}
		if port := u.Port(); port != "" {
			if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
				return errors.New("invalid Teams detail URL")
			}
		}
	}
	if cfg.SenderName != "" && (!utf8.ValidString(cfg.SenderName) || strings.TrimSpace(cfg.SenderName) == "" || common.ExceedNameLimit(cfg.SenderName) ||
		strings.ContainsFunc(cfg.SenderName, unicode.IsControl)) {
		return errors.New("invalid Discord sender name")
	}
	if cfg.MessageFormat != "" && cfg.MessageFormat != "text" &&
		!(kind == "feishu" && cfg.MessageFormat == "card" || kind == "wecom" && cfg.MessageFormat == "markdown") {
		return errors.New("unsupported robot message format")
	}
	if len(cfg.MentionUsers)+len(cfg.MentionMobiles) > 0 {
		if kind != "wecom" || cfg.MessageFormat == "markdown" || len(cfg.MentionUsers) > maxMentions || len(cfg.MentionMobiles) > maxMentions {
			return errors.New("invalid WeCom text mentions")
		}
		for _, id := range cfg.MentionUsers {
			if !wecomUser.MatchString(id) {
				return errors.New("invalid WeCom user ID")
			}
		}
		for _, mobile := range cfg.MentionMobiles {
			if !wecomMobile.MatchString(mobile) {
				return errors.New("invalid WeCom mobile number")
			}
		}
	}
	if isRobot(kind) {
		return validateRobotTemplates(cfg)
	}
	return nil
}

func marshalRobot(kind string, cfg Config, msg Message) ([]byte, error) {
	switch kind {
	case "teams", "feishu":
		// These limits include JSON escaping, envelope, link and signature.
		// For oversized payloads find the largest fitting UTF-8 text bounds.
		limit := teamsBodyBytes
		if kind == "feishu" {
			limit = feishuBodyBytes
		}
		encode := func(n int) ([]byte, error) {
			capped := msg
			capped.Title, capped.Content = truncateBytes(msg.Title, n), truncateBytes(msg.Content, n)
			if kind == "teams" {
				return json.Marshal(teamsPayload(cfg, capped))
			}
			return json.Marshal(feishuPayload(cfg, capped))
		}
		body, err := encode(limit)
		if err != nil || len(body) <= limit {
			return body, err
		}
		firstOversize := sort.Search(limit+1, func(n int) bool {
			if n < len("…") {
				return false
			}
			b, err := encode(n)
			return err != nil || len(b) > limit
		})
		return encode(firstOversize - 1)
	case "wecom":
		// Only configured recipients may be mentioned. WeCom also parses
		// inline mention tags in both plain text and Markdown.
		text := strings.ReplaceAll(robotText(msg), "<@", "＜@")
		if cfg.MessageFormat == "markdown" {
			return json.Marshal(map[string]any{"msgtype": "markdown", "markdown": map[string]string{"content": truncateBytes(text, 4096)}})
		}
		fields := map[string]any{"content": truncateBytes(text, 2048)}
		if len(cfg.MentionUsers) != 0 {
			fields["mentioned_list"] = cfg.MentionUsers
		}
		if len(cfg.MentionMobiles) != 0 {
			fields["mentioned_mobile_list"] = cfg.MentionMobiles
		}
		return json.Marshal(map[string]any{"msgtype": "text", "text": fields})
	case "slack":
		return json.Marshal(map[string]any{
			"text":   truncateUnits(slackEscape.Replace(robotText(msg)), 40000),
			"mrkdwn": false, "unfurl_links": false, "unfurl_media": false,
		})
	case "discord":
		payload := map[string]any{
			"content":          truncateUnits(robotText(msg), 2000),
			"allowed_mentions": map[string][]string{"parse": {}},
		}
		if cfg.SenderName != "" {
			payload["username"] = cfg.SenderName
		}
		return json.Marshal(payload)
	default:
		return nil, errors.New("unsupported robot type")
	}
}

func robotText(msg Message) string {
	return strings.TrimSpace(msg.Title + "\n" + msg.Content)
}

func teamsPayload(cfg Config, msg Message) map[string]any {
	title := map[string]any{"type": "TextBlock", "text": msg.Title, "weight": "Bolder", "wrap": true}
	switch msg.Severity {
	case "warning":
		title["color"] = "Warning"
	case "critical":
		title["color"] = "Attention"
	}
	card := map[string]any{
		"$schema": "http://adaptivecards.io/schemas/adaptive-card.json",
		"type":    "AdaptiveCard", "version": "1.2",
		"body": []map[string]any{title, {"type": "TextBlock", "text": msg.Content, "wrap": true}},
	}
	if cfg.DetailURL != "" {
		card["actions"] = []map[string]string{{"type": "Action.OpenUrl", "title": "Tier0", "url": cfg.DetailURL}}
	}
	return map[string]any{"type": "message", "attachments": []map[string]any{{
		"contentType": "application/vnd.microsoft.card.adaptive", "contentUrl": nil, "content": card,
	}}}
}

func feishuPayload(cfg Config, msg Message) map[string]any {
	payload := map[string]any{}
	if cfg.MessageFormat == "card" {
		color := "blue"
		switch msg.Severity {
		case "warning":
			color = "orange"
		case "critical":
			color = "red"
		}
		payload["msg_type"] = "interactive"
		payload["card"] = map[string]any{
			"header": map[string]any{
				"template": color, "title": map[string]string{"tag": "plain_text", "content": msg.Title},
			},
			"elements": []map[string]any{{
				"tag": "div", "text": map[string]string{"tag": "plain_text", "content": msg.Content},
			}},
		}
	} else {
		payload["msg_type"] = "text"
		payload["content"] = map[string]string{"text": feishuMention.ReplaceAllString(robotText(msg), "＜at$1")}
	}
	if cfg.SigningSecret != "" {
		timestamp := strconv.FormatInt(time.Now().Unix(), 10)
		mac := hmac.New(sha256.New, []byte(timestamp+"\n"+cfg.SigningSecret))
		payload["timestamp"] = timestamp
		payload["sign"] = base64.StdEncoding.EncodeToString(mac.Sum(nil))
	}
	return payload
}

func truncateBytes(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	if limit < len("…") {
		return ""
	}
	end := limit - len("…")
	for end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end] + "…"
}

// Budget in UTF-16 units without splitting a supplementary character.
func truncateUnits(text string, limit int) string {
	length, end := 0, 0
	for i, r := range text {
		length += utf16.RuneLen(r)
		if length < limit {
			end = i + utf8.RuneLen(r)
		} else if length > limit {
			return text[:end] + "…"
		}
	}
	return text
}
