package connector

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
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
	URL           string `json:"url,omitempty"`
	SigningSecret string `json:"signingSecret,omitempty"`
	Host          string `json:"host,omitempty"`
	Port          int    `json:"port,omitempty"`
	Username      string `json:"username,omitempty"`
	Password      string `json:"password,omitempty"`
	From          string `json:"from,omitempty"`
	To            string `json:"to,omitempty"`
}

func validateConfig(kind string, cfg Config) error {
	switch kind {
	case "smtp":
		return validateSMTP(cfg)
	case "webhook", "teams", "wecom", "feishu":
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

func deliver(ctx context.Context, kind string, cfg Config, title, content string) error {
	if err := validateConfig(kind, cfg); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if kind == "smtp" {
		return sendSMTP(ctx, cfg, title, content)
	}
	return postWebhook(ctx, webhookClient, kind, cfg, title, content)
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

func webhookPayload(kind string, cfg Config, title, content string) map[string]any {
	text := strings.TrimSpace(title + "\n" + content)
	switch kind {
	case "teams":
		card := map[string]any{
			"$schema": "http://adaptivecards.io/schemas/adaptive-card.json",
			"type":    "AdaptiveCard", "version": "1.2",
			"body": []map[string]any{
				{"type": "TextBlock", "text": title, "weight": "Bolder", "wrap": true},
				{"type": "TextBlock", "text": content, "wrap": true},
			},
		}
		return map[string]any{"type": "message", "attachments": []map[string]any{{
			"contentType": "application/vnd.microsoft.card.adaptive", "contentUrl": nil, "content": card,
		}}}
	case "wecom":
		return map[string]any{"msgtype": "text", "text": map[string]string{"content": text}}
	case "feishu":
		payload := map[string]any{"msg_type": "text", "content": map[string]string{"text": text}}
		if cfg.SigningSecret != "" {
			timestamp := strconv.FormatInt(time.Now().Unix(), 10)
			mac := hmac.New(sha256.New, []byte(timestamp+"\n"+cfg.SigningSecret))
			payload["timestamp"] = timestamp
			payload["sign"] = base64.StdEncoding.EncodeToString(mac.Sum(nil))
		}
		return payload
	default:
		return map[string]any{"title": title, "content": content}
	}
}

func postWebhook(ctx context.Context, client *http.Client, kind string, cfg Config, title, content string) error {
	body, err := json.Marshal(webhookPayload(kind, cfg, title, content))
	if err != nil {
		return errors.New("invalid webhook payload")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.URL, bytes.NewReader(body))
	if err != nil {
		return errors.New("invalid webhook URL")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		// A url.Error includes the full URL. Never persist it in delivery history.
		return errors.New("webhook connection failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("webhook returned HTTP %d", resp.StatusCode)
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
