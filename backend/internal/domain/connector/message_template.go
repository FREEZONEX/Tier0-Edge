package connector

import (
	"encoding/json"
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
	// The outbox stores a JSON message in a single sealed credential value (64 KiB).
	// Leave space for the envelope even when every byte needs escaping again.
	maxAlarmSnapshotBytes = 63 << 10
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
	vars := map[string]string{
		"title": msg.Title, "content": msg.Content, "severity": msg.Severity, "timestamp": timestamp,
		"deviceName": msg.DeviceName, "streamName": msg.StreamName, "pointName": msg.PointName,
		"value": msg.Value, "threshold": msg.Threshold, "unit": msg.Unit,
	}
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

// ValidateAlarmTemplates checks the external message configured on an alarm policy.
func ValidateAlarmTemplates(titleTemplate, messageTemplate string) error {
	if utf8.RuneCountInString(titleTemplate) > maxTitleTemplateRunes ||
		utf8.RuneCountInString(messageTemplate) > maxMessageTemplateRunes ||
		strings.ContainsFunc(titleTemplate, unicode.IsControl) || strings.ContainsRune(messageTemplate, '\x00') {
		return errMessageTemplate
	}
	expand := messageExpander(Message{})
	if _, err := expand(titleTemplate); err != nil {
		return err
	}
	_, err := expand(messageTemplate)
	return err
}

// RenderAlarmMessage snapshots the final title and body before enqueueing. The
// transport only handles the destination protocol, including Webhook JSON mapping.
func RenderAlarmMessage(msg Message, titleTemplate, messageTemplate string) Message {
	if titleTemplate == "" && messageTemplate == "" {
		return msg
	}
	// Templates are validated on save. Repeating a long field can still overflow
	// at runtime. Keep the original notification instead of aborting the alarm.
	expand := messageExpander(msg)
	title, err := expand(titleTemplate)
	if err != nil {
		return msg
	}
	body, err := expand(messageTemplate)
	if err != nil {
		return msg
	}
	result := msg
	if title = strings.TrimSpace(title); title != "" {
		result.Title = strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ").Replace(title)
	}
	if strings.TrimSpace(body) != "" {
		result.Content = body
	}
	if snapshot, err := json.Marshal(result); err != nil || len(snapshot) > maxAlarmSnapshotBytes {
		return msg
	}
	return result
}
