package connector

import (
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	maxTitleTemplateRunes     = 200
	maxMessageTemplateRunes   = 4096
	maxTemplateExpansionBytes = 1 << 20
)

func isRobot(kind string) bool {
	switch kind {
	case "teams", "feishu", "wecom", "slack", "discord":
		return true
	}
	return false
}

var errMessageTemplate = errors.New("invalid message template")

// A single pass treats substituted values as data, even when an alarm contains
// more placeholder text. All fields of one payload share the expansion limit.
func messageExpander(msg Message) func(string) (string, error) {
	timestamp := ""
	if msg.Timestamp != 0 {
		timestamp = time.UnixMilli(msg.Timestamp).UTC().Format(time.RFC3339Nano)
	}
	vars := map[string]string{"title": msg.Title, "content": msg.Content, "severity": msg.Severity, "timestamp": timestamp}
	remaining := maxTemplateExpansionBytes
	return func(v string) (string, error) {
		var out strings.Builder
		for {
			prefix, rest, found := strings.Cut(v, "{{")
			if strings.Contains(prefix, "}}") {
				return "", errMessageTemplate
			}
			out.WriteString(prefix)
			if !found {
				return out.String(), nil
			}
			name, tail, closed := strings.Cut(rest, "}}")
			replacement, ok := vars[name]
			if !closed || !ok || len(replacement) > remaining {
				return "", errMessageTemplate
			}
			remaining -= len(replacement)
			out.WriteString(replacement)
			v = tail
		}
	}
}

func validateRobotTemplates(cfg Config) error {
	if utf8.RuneCountInString(cfg.TitleTemplate) > maxTitleTemplateRunes ||
		utf8.RuneCountInString(cfg.MessageTemplate) > maxMessageTemplateRunes ||
		strings.ContainsFunc(cfg.TitleTemplate, unicode.IsControl) || strings.ContainsRune(cfg.MessageTemplate, '\x00') {
		return errMessageTemplate
	}
	_, err := renderRobotMessage(cfg, Message{})
	return err
}

func renderRobotMessage(cfg Config, msg Message) (Message, error) {
	if cfg.TitleTemplate == "" && cfg.MessageTemplate == "" {
		return msg, nil
	}
	expand := messageExpander(msg)
	if cfg.TitleTemplate != "" {
		title, err := expand(cfg.TitleTemplate)
		if err != nil {
			return Message{}, err
		}
		// A template can use a multiline body in a single-line title.
		if title = strings.TrimSpace(title); title != "" {
			msg.Title = strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ").Replace(title)
		}
	}
	if cfg.MessageTemplate != "" {
		body, err := expand(cfg.MessageTemplate)
		if err != nil {
			return Message{}, err
		}
		if strings.TrimSpace(body) != "" {
			msg.Content = body
		}
	}
	return msg, nil
}
