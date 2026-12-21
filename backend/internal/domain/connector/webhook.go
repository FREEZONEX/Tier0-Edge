package connector

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"backend/internal/domain/sourcestream"
	"golang.org/x/net/http/httpguts"
)

type Header struct {
	Name  string `json:"name"`
	Value string `json:"value,omitempty"`
}

const (
	maxWebhookHeaders       = 20
	maxWebhookTemplateBytes = 16 << 10
	maxWebhookBodyBytes     = maxTemplateExpansionBytes
)

func validWebhookValue(value string) bool {
	return len(value) <= sourcestream.MaxSourceHTTPHeaderValue && strings.TrimSpace(value) != "" && !strings.ContainsFunc(value, unicode.IsControl)
}

func reservedWebhookHeader(name string) bool {
	// Some HTTP gateways normalize underscores to hyphens.
	name = strings.ReplaceAll(name, "_", "-")
	switch name {
	case "host", "authorization", "content-type", "content-length", "content-encoding",
		"connection", "keep-alive", "transfer-encoding", "te", "trailer", "upgrade", "expect",
		"cookie", "set-cookie", "forwarded", "via", "x-real-ip", "proxy":
		return true
	}
	return strings.HasPrefix(name, "proxy-") || strings.HasPrefix(name, "x-forwarded-")
}

func validateWebhook(cfg Config) error {
	switch cfg.Method {
	case "", http.MethodPost, http.MethodPut:
	default:
		return errors.New("webhook method must be POST or PUT")
	}
	switch cfg.AuthType {
	case "", "none":
		if cfg.Username != "" || cfg.Password != "" || cfg.Token != "" {
			return errors.New("unexpected webhook credentials")
		}
	case "basic":
		if !validWebhookValue(cfg.Username) || strings.Contains(cfg.Username, ":") || !validWebhookValue(cfg.Password) || cfg.Token != "" {
			return errors.New("invalid webhook Basic credentials")
		}
	case "bearer":
		if !validWebhookValue(cfg.Token) || strings.ContainsFunc(cfg.Token, unicode.IsSpace) || cfg.Username != "" || cfg.Password != "" {
			return errors.New("invalid webhook Bearer credentials")
		}
	default:
		return errors.New("unsupported webhook authentication")
	}
	if len(cfg.Headers) > maxWebhookHeaders {
		return errors.New("too many webhook headers")
	}
	seen := make(map[string]bool, len(cfg.Headers))
	for _, header := range cfg.Headers {
		name := strings.ToLower(header.Name)
		if len(header.Name) > sourcestream.MaxSourceHTTPHeaderName || !httpguts.ValidHeaderFieldName(header.Name) ||
			reservedWebhookHeader(name) || seen[name] || !validWebhookValue(header.Value) {
			return errors.New("invalid, duplicate or reserved webhook header")
		}
		seen[name] = true
	}
	if cfg.BodyTemplate != "" {
		_, err := renderWebhookTemplate(cfg.BodyTemplate, Message{})
		return err
	}
	return nil
}

var errWebhookTemplate = errors.New("invalid webhook JSON template")

// Decode first so variables can only affect string values, never JSON structure.
// UseNumber keeps large numeric IDs intact. Replacements are never re-evaluated.
func renderWebhookTemplate(raw string, msg Message) ([]byte, error) {
	if len(raw) > maxWebhookTemplateBytes || !utf8.ValidString(raw) || !json.Valid([]byte(raw)) {
		return nil, errWebhookTemplate
	}
	var body map[string]any
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&body) != nil || body == nil {
		return nil, errWebhookTemplate
	}
	replace := messageExpander(msg)
	var expand func(any) (any, error)
	expand = func(value any) (any, error) {
		switch v := value.(type) {
		case map[string]any:
			for key, item := range v {
				if strings.Contains(key, "{{") || strings.Contains(key, "}}") {
					return nil, errWebhookTemplate
				}
				replaced, err := expand(item)
				if err != nil {
					return nil, err
				}
				v[key] = replaced
			}
		case []any:
			for i, item := range v {
				replaced, err := expand(item)
				if err != nil {
					return nil, err
				}
				v[i] = replaced
			}
		case string:
			replaced, err := replace(v)
			if err != nil {
				return nil, errWebhookTemplate
			}
			return replaced, nil
		}
		return value, nil
	}
	if _, err := expand(body); err != nil {
		return nil, err
	}
	data, err := json.Marshal(body)
	if err != nil || len(data) > maxWebhookBodyBytes {
		return nil, errWebhookTemplate
	}
	return data, nil
}
