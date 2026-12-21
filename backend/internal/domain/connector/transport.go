package connector

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"

	"backend/internal/domain/sourcestream"
)

// Config is private to the connector. A webhook URL can contain a bearer secret.
type Config struct {
	URL             string   `json:"url,omitempty"`
	Method          string   `json:"method,omitempty"`
	AuthType        string   `json:"authType,omitempty"`
	Token           string   `json:"token,omitempty"`
	Headers         []Header `json:"headers,omitempty"`
	BodyTemplate    string   `json:"bodyTemplate,omitempty"`
	TitleTemplate   string   `json:"titleTemplate,omitempty"`
	MessageTemplate string   `json:"messageTemplate,omitempty"`
	DetailURL       string   `json:"detailUrl,omitempty"`
	MessageFormat   string   `json:"messageFormat,omitempty"`
	SenderName      string   `json:"senderName,omitempty"`
	MentionUsers    []string `json:"mentionUsers,omitempty"`
	MentionMobiles  []string `json:"mentionMobiles,omitempty"`
	SigningSecret   string   `json:"signingSecret,omitempty"`
	Host            string   `json:"host,omitempty"`
	Port            int      `json:"port,omitempty"`
	Username        string   `json:"username,omitempty"`
	Password        string   `json:"password,omitempty"`
	From            string   `json:"from,omitempty"`
	To              string   `json:"to,omitempty"`
}

func validateConfig(kind string, cfg Config) error {
	if kind != "webhook" && (cfg.Method != "" || cfg.AuthType != "" || cfg.Token != "" || len(cfg.Headers) != 0 || cfg.BodyTemplate != "") {
		return errors.New("custom HTTP settings require a generic webhook")
	}
	if kind != "smtp" && (cfg.Host != "" || cfg.Port != 0 || cfg.From != "" || cfg.To != "") ||
		kind != "smtp" && kind != "webhook" && (cfg.Username != "" || cfg.Password != "") ||
		kind == "smtp" && cfg.URL != "" || kind != "feishu" && cfg.SigningSecret != "" {
		return errors.New("unexpected settings for connector type")
	}
	if err := validateRobotSettings(kind, cfg); err != nil {
		return err
	}
	switch {
	case kind == "smtp":
		return validateSMTP(cfg)
	case kind == "webhook" || isRobot(kind):
		u, err := url.Parse(cfg.URL)
		if err != nil || u.User != nil || strings.ContainsAny(cfg.URL, "# \t\r\n") ||
			(u.Scheme != "https" && !(kind == "webhook" && u.Scheme == "http")) || !validHost(u.Hostname()) {
			return errors.New("invalid or restricted webhook URL")
		}
		if port := u.Port(); port != "" {
			n, err := strconv.ParseUint(port, 10, 16)
			if err != nil || n == 0 {
				return errors.New("invalid webhook port")
			}
		}
		if kind == "webhook" {
			return validateWebhook(cfg)
		}
		return nil
	default:
		return errors.New("unsupported connector type")
	}
}

func validHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.Zone() == "" && sourcestream.OutboundHTTPAddressAllowed(host, ip)
	}
	return host != "" && !strings.ContainsAny(host, " \t\r\n:/@?#%[]\\") &&
		host != "localhost" && !strings.HasSuffix(host, ".localhost") &&
		host != "metadata.google.internal" && !sourcestream.IsReservedPlatformHost(host)
}

// Check the actual destination of each socket after DNS resolution, before connect.
// The HTTP and SMTP clients share the Source policy for customer LAN addresses.
func dialConnector(ctx context.Context, network, address string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	d := net.Dialer{Timeout: 5 * time.Second}
	d.Control = func(_, target string, _ syscall.RawConn) error {
		addr, err := netip.ParseAddrPort(target)
		if err != nil || !sourcestream.OutboundHTTPAddressAllowed(host, addr.Addr()) {
			return errors.New("restricted connector address")
		}
		return nil
	}
	return d.DialContext(ctx, network, address)
}

func deliver(ctx context.Context, kind string, cfg Config, msg Message) error {
	if err := validateConfig(kind, cfg); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if kind == "smtp" {
		return sendSMTP(ctx, cfg, msg.Title, msg.Content)
	}
	return postWebhook(ctx, webhookClient, kind, cfg, msg)
}

var webhookClient = &http.Client{
	Transport: &http.Transport{
		DialContext:            dialConnector,
		MaxResponseHeaderBytes: 32 << 10,
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12},
		DisableKeepAlives:      true,
	},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func webhookBody(kind string, cfg Config, msg Message) ([]byte, error) {
	if kind == "webhook" {
		if cfg.BodyTemplate != "" {
			return renderWebhookTemplate(cfg.BodyTemplate, msg)
		}
		return json.Marshal(map[string]string{"title": msg.Title, "content": msg.Content})
	}
	msg, err := renderRobotMessage(cfg, msg)
	if err != nil {
		return nil, err
	}
	return marshalRobot(kind, cfg, msg)
}

func postWebhook(ctx context.Context, client *http.Client, kind string, cfg Config, msg Message) error {
	method := http.MethodPost
	if kind == "webhook" && cfg.Method != "" {
		method = cfg.Method
	}
	body, err := webhookBody(kind, cfg, msg)
	if err != nil {
		return errors.New("invalid webhook payload")
	}
	req, err := http.NewRequestWithContext(ctx, method, cfg.URL, bytes.NewReader(body))
	if err != nil {
		return errors.New("invalid webhook URL")
	}
	req.Header.Set("Content-Type", "application/json")
	if kind == "discord" {
		// Without wait, Discord can acknowledge messages that weren't saved.
		params, err := url.ParseQuery(req.URL.RawQuery)
		if err != nil {
			return errors.New("invalid Discord webhook query")
		}
		params.Set("wait", "true")
		req.URL.RawQuery = params.Encode()
	}
	if kind == "webhook" {
		for _, header := range cfg.Headers {
			req.Header.Set(header.Name, header.Value)
		}
		switch cfg.AuthType {
		case "basic":
			req.SetBasicAuth(cfg.Username, cfg.Password)
		case "bearer":
			req.Header.Set("Authorization", "Bearer "+cfg.Token)
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		// A url.Error includes the full URL. Never persist it in delivery history.
		return errors.New("webhook connection failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("webhook returned HTTP %d", resp.StatusCode)
	}
	if kind == "slack" {
		result, err := io.ReadAll(io.LimitReader(resp.Body, 128))
		if err != nil || len(result) == 128 || strings.TrimSpace(string(result)) != "ok" {
			return errors.New("Slack rejected message")
		}
		return nil
	}
	if kind != "wecom" && kind != "feishu" {
		return nil
	}
	// Both robot APIs also report rejections in HTTP 200 responses.
	var result struct {
		Code       *int `json:"code"`
		ErrCode    *int `json:"errcode"`
		StatusCode *int `json:"StatusCode"`
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	if err != nil || json.Unmarshal(raw, &result) != nil {
		return errors.New("invalid robot response")
	}
	code := result.ErrCode
	if kind == "feishu" {
		code = result.Code
		if code == nil {
			code = result.StatusCode
		}
	}
	if code == nil {
		return errors.New("missing robot response code")
	}
	if *code != 0 {
		return fmt.Errorf("robot rejected message (code %d)", *code)
	}
	return nil
}
