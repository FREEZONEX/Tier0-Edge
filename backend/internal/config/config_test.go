package config

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"backend/internal/runtimeenv"

	"github.com/zeromicro/go-zero/core/conf"
)

func TestNormalizeManagedMQTTDeployment(t *testing.T) {
	deployment := runtimeenv.BuildDeployment
	t.Cleanup(func() { runtimeenv.BuildDeployment = deployment })
	for _, tc := range []struct {
		deployment, setting string
		enabled             bool
	}{
		{runtimeenv.K3s, "", false},
		{runtimeenv.K3s, "true", true},
		{runtimeenv.Docker, "", true},
		{runtimeenv.Native, "", true},
	} {
		t.Run(tc.deployment+"/"+tc.setting, func(t *testing.T) {
			runtimeenv.BuildDeployment = tc.deployment
			t.Setenv("TIER0_MANAGED_MQTT_ENABLED", tc.setting)
			t.Setenv("DATAINGEST_ENABLED", "true")
			t.Setenv("DATAINGEST_MQTT_ENABLED", "true")
			t.Setenv("DATAINGEST_MQTT_BROKERS", "tcp://broker.example.invalid:1883")
			t.Setenv("MQTT_WS_UPSTREAM_URL", "ws://broker.example.invalid:8083/mqtt")
			t.Setenv("EMQX_URL", "http://broker.example.invalid:18083")
			c := Config{}
			c.Normalize()
			host, port, err := c.SDKMQTTAddress()
			if err != nil || !c.DataIngest.Enabled || c.ManagedMQTTEnabled() != tc.enabled ||
				c.DataIngest.MqttEnabled != tc.enabled || c.Gateway.ManagedMQTTDisabled() == tc.enabled {
				t.Fatalf("expected general ingest and managed MQTT %v, SDK error %v", tc.enabled, err)
			}
			if tc.enabled && (host != "broker.example.invalid" || port != "8083" || c.Gateway.EmqxUrl == "" || c.Gateway.MqttWsUpstreamUrl == "") {
				t.Fatal("the configured Broker endpoints must remain available")
			}
			if !tc.enabled && (host != "" || port != "" || c.Gateway.EmqxUrl != "" || c.Gateway.MqttWsUpstreamUrl != "" || c.DataIngest.MqttBrokers != "") {
				t.Fatal("Broker endpoints must be cleared when disabled")
			}
		})
	}
}

func TestNormalizeSampleCacheTTL(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value string
		want  int
	}{
		{"default", "", DefaultSampleCacheTTLSeconds},
		{"custom", "120", 120},
		{"capped", "999999999", MaxSampleCacheTTLSeconds},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SAMPLE_REALTIME_CACHE_TTL_SECONDS", tc.value)
			var c Config
			c.Normalize()
			if got := c.SourceStream.SampleCacheTTLSeconds; got != tc.want {
				t.Fatalf("TTL=%d, want %d", got, tc.want)
			}
		})
	}
}

func TestNormalize_AppGatewayPortRangeDefaults(t *testing.T) {
	c := Config{}
	c.Normalize()

	if c.AppGateway.PortRangeStart != 30000 {
		t.Errorf("PortRangeStart = %d, want 30000", c.AppGateway.PortRangeStart)
	}
	if c.AppGateway.PortRangeEnd != 30099 {
		t.Errorf("PortRangeEnd = %d, want 30099", c.AppGateway.PortRangeEnd)
	}
}

func TestNormalizeDatabaseMaxOpenConns(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		want        int
	}{
		{"default", "", 10},
		{"configured", "24", 24},
		{"explicit", "", 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TIER0_DB_MAX_OPEN_CONNS", tc.value)
			c := Config{Database: DatabaseConf{MaxOpenConns: tc.want}}
			if tc.name != "explicit" {
				c.Database.MaxOpenConns = 0
			}
			c.Normalize()
			if c.Database.MaxOpenConns != tc.want {
				t.Fatalf("MaxOpenConns=%d, want %d", c.Database.MaxOpenConns, tc.want)
			}
		})
	}
}

func TestNormalize_LogCapacityProtection(t *testing.T) {
	for _, key := range []string{"BACKEND_LOG_MODE", "BACKEND_LOG_ROTATION", "BACKEND_LOG_KEEP_DAYS", "BACKEND_LOG_MAX_SIZE_MB", "BACKEND_LOG_MAX_BACKUPS"} {
		t.Setenv(key, "")
	}
	for _, mode := range []string{"file", "volume"} {
		t.Run(mode+" legacy daily", func(t *testing.T) {
			t.Setenv("BACKEND_LOG_ROTATION", "daily")
			c := Config{}
			c.Log.Mode = mode
			c.Log.Rotation = "daily"
			c.Normalize()
			if c.Log.Rotation != "size" || c.Log.KeepDays != 14 || c.Log.MaxSize != 256 || c.Log.MaxBackups != 10 {
				t.Fatalf("legacy configuration must gain finite log limits: %+v", c.Log)
			}
		})
	}
	t.Run("custom limits", func(t *testing.T) {
		t.Setenv("BACKEND_LOG_KEEP_DAYS", "30")
		t.Setenv("BACKEND_LOG_MAX_SIZE_MB", "512")
		t.Setenv("BACKEND_LOG_MAX_BACKUPS", "20")
		c := Config{}
		c.Log.Mode = "file"
		c.Normalize()
		if c.Log.KeepDays != 30 || c.Log.MaxSize != 512 || c.Log.MaxBackups != 20 {
			t.Fatalf("custom finite limits were not applied: %+v", c.Log)
		}
	})
	for _, value := range []string{"0", "-1", "invalid", "9999999999999999999999999999999"} {
		t.Run("unsafe limits "+value, func(t *testing.T) {
			t.Setenv("BACKEND_LOG_KEEP_DAYS", value)
			t.Setenv("BACKEND_LOG_MAX_SIZE_MB", value)
			t.Setenv("BACKEND_LOG_MAX_BACKUPS", value)
			c := Config{}
			c.Log.Mode = "file"
			c.Log.KeepDays, c.Log.MaxSize, c.Log.MaxBackups = -1, -1, -1
			c.Normalize()
			if c.Log.KeepDays != 14 || c.Log.MaxSize != 256 || c.Log.MaxBackups != 10 {
				t.Fatalf("invalid settings disabled log protection: %+v", c.Log)
			}
		})
	}
	t.Run("valid file limits survive malformed environment", func(t *testing.T) {
		t.Setenv("BACKEND_LOG_MAX_SIZE_MB", "invalid")
		c := Config{}
		c.Log.Mode = "file"
		c.Log.KeepDays, c.Log.MaxSize, c.Log.MaxBackups = 30, 512, 20
		c.Normalize()
		if c.Log.KeepDays != 30 || c.Log.MaxSize != 512 || c.Log.MaxBackups != 20 {
			t.Fatalf("valid file settings were lost: %+v", c.Log)
		}
	})
	t.Run("environment limits cannot overflow duration or bytes", func(t *testing.T) {
		t.Setenv("BACKEND_LOG_KEEP_DAYS", "9223372036854775807")
		t.Setenv("BACKEND_LOG_MAX_SIZE_MB", "9223372036854775807")
		c := Config{}
		c.Normalize()
		if c.Log.KeepDays != 14 || c.Log.MaxSize != 256 {
			t.Fatalf("overflowing environment limits disabled protection: %+v", c.Log)
		}
	})
	t.Run("file limits cannot overflow duration or bytes", func(t *testing.T) {
		c := Config{}
		c.Log.KeepDays, c.Log.MaxSize = math.MaxInt, math.MaxInt
		c.Normalize()
		if c.Log.KeepDays != 14 || (math.MaxInt > math.MaxInt64/(1<<20) && c.Log.MaxSize != 256) {
			t.Fatalf("overflowing file limits disabled protection: %+v", c.Log)
		}
	})
}

func TestNormalize_VideoStreamPort(t *testing.T) {
	t.Setenv("ZLM_RTSP_PORT", "554")
	t.Setenv("ZLM_STREAM_PORT", "854")
	c := Config{}
	c.Normalize()
	if c.Video.ZLMRTSPPort != 554 || c.Video.ZLMStreamPort != 854 {
		t.Fatalf("snapshot and worker ports must be independent: %+v", c.Video)
	}
	t.Setenv("ZLM_STREAM_PORT", "")
	c = Config{Video: VideoConf{ZLMRTSPPort: 8554}}
	c.Normalize()
	if c.Video.ZLMStreamPort != 8554 {
		t.Fatalf("legacy stream port fallback = %d", c.Video.ZLMStreamPort)
	}
}

func TestExternalSSOBaseURLFromLoginURL(t *testing.T) {
	if got := ExternalSSOBaseURL(AppGatewayConfig{LoginURL: "https://edge.example.com/login"}); got != "https://edge.example.com" {
		t.Fatalf("unexpected OIDC callback origin %q", got)
	}
}

func TestExternalSSOBaseURLUsesPublicGatewayPort(t *testing.T) {
	t.Setenv("APP_GATEWAY_LOGIN_URL", "")
	t.Setenv("ENTRANCE_URL", "")
	t.Setenv("ENTRANCE_DOMAIN", "")
	c := Config{AppGateway: AppGatewayConfig{
		Scheme:       "https",
		ExternalHost: "edge.example.com",
		ExternalPort: 8443,
	}}
	c.Normalize()

	const want = "https://edge.example.com:8443"
	if got := ExternalSSOBaseURL(c.AppGateway); got != want {
		t.Fatalf("callback origin = %q, want %q", got, want)
	}
}

func TestNormalize_AppGatewayPortRangeEnv(t *testing.T) {
	t.Setenv("APP_GATEWAY_PORT_RANGE_START", "31000")
	t.Setenv("APP_GATEWAY_PORT_RANGE_END", "31099")

	c := Config{}
	c.Normalize()

	if c.AppGateway.PortRangeStart != 31000 {
		t.Errorf("PortRangeStart = %d, want 31000", c.AppGateway.PortRangeStart)
	}
	if c.AppGateway.PortRangeEnd != 31099 {
		t.Errorf("PortRangeEnd = %d, want 31099", c.AppGateway.PortRangeEnd)
	}
}

func TestNormalize_AppGatewayPortRangeSwapsWhenReversed(t *testing.T) {
	c := Config{
		AppGateway: AppGatewayConfig{
			PortRangeStart: 30099,
			PortRangeEnd:   30000,
		},
	}
	c.Normalize()

	if c.AppGateway.PortRangeStart != 30000 {
		t.Errorf("PortRangeStart = %d, want 30000", c.AppGateway.PortRangeStart)
	}
	if c.AppGateway.PortRangeEnd != 30099 {
		t.Errorf("PortRangeEnd = %d, want 30099", c.AppGateway.PortRangeEnd)
	}
}

func TestNormalize_AppGatewayPortRangeResetsWhenTooSmall(t *testing.T) {
	c := Config{
		AppGateway: AppGatewayConfig{
			PortRangeStart: 30000,
			PortRangeEnd:   30003,
		},
	}
	c.Normalize()

	if c.AppGateway.PortRangeStart != 30000 {
		t.Errorf("PortRangeStart = %d, want 30000", c.AppGateway.PortRangeStart)
	}
	if c.AppGateway.PortRangeEnd != 30099 {
		t.Errorf("PortRangeEnd = %d, want 30099", c.AppGateway.PortRangeEnd)
	}
}

func TestNormalize_AppGatewayPortRangePreservesValidCustomRange(t *testing.T) {
	c := Config{
		AppGateway: AppGatewayConfig{
			PortRangeStart: 40000,
			PortRangeEnd:   40199,
		},
	}
	c.Normalize()

	if c.AppGateway.PortRangeStart != 40000 {
		t.Errorf("PortRangeStart = %d, want 40000", c.AppGateway.PortRangeStart)
	}
	if c.AppGateway.PortRangeEnd != 40199 {
		t.Errorf("PortRangeEnd = %d, want 40199", c.AppGateway.PortRangeEnd)
	}
}

func TestNormalize_AppGatewaySchemeEnv(t *testing.T) {
	t.Setenv("ENTRANCE_PROTOCOL", "https")

	c := Config{}
	c.Normalize()

	if c.AppGateway.Scheme != "https" {
		t.Errorf("Scheme = %q, want https", c.AppGateway.Scheme)
	}
}

func TestNormalizeAppGatewayScheme(t *testing.T) {
	// Clear environment to avoid interference from the host.
	os.Unsetenv("ENTRANCE_PROTOCOL")

	if got := NormalizeAppGatewayScheme(""); got != "http" {
		t.Errorf("NormalizeAppGatewayScheme(\"\") = %q, want http", got)
	}
	if got := NormalizeAppGatewayScheme("HTTPS"); got != "https" {
		t.Errorf("NormalizeAppGatewayScheme(HTTPS) = %q, want https", got)
	}
	if got := NormalizeAppGatewayScheme("http"); got != "http" {
		t.Errorf("NormalizeAppGatewayScheme(http) = %q, want http", got)
	}
}

func TestNormalizeAppGatewayListenerScheme(t *testing.T) {
	if got := NormalizeAppGatewayListenerScheme("", "https"); got != "https" {
		t.Errorf("empty listener scheme = %q, want https", got)
	}
	if got := NormalizeAppGatewayListenerScheme("http", "https"); got != "http" {
		t.Errorf("explicit listener scheme = %q, want http", got)
	}
}

func TestAppGatewayPublicAuthority(t *testing.T) {
	tests := []struct {
		name string
		conf AppGatewayConfig
		host string
		want string
	}{
		{name: "legacy without port", conf: AppGatewayConfig{Scheme: "https"}, host: "app.example.com", want: "app.example.com"},
		{name: "standard https", conf: AppGatewayConfig{Scheme: "https", ExternalPort: 443}, host: "app.example.com", want: "app.example.com"},
		{name: "non-standard https", conf: AppGatewayConfig{Scheme: "https", ExternalPort: 8443}, host: "app.example.com", want: "app.example.com:8443"},
		{name: "standard http", conf: AppGatewayConfig{Scheme: "http", ExternalPort: 80}, host: "app.example.com", want: "app.example.com"},
		{name: "non-standard http", conf: AppGatewayConfig{Scheme: "http", ExternalPort: 8088}, host: "app.example.com", want: "app.example.com:8088"},
		{name: "ipv6", conf: AppGatewayConfig{Scheme: "https", ExternalPort: 8443}, host: "2001:db8::1", want: "[2001:db8::1]:8443"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := AppGatewayPublicAuthority(tt.conf, tt.host); got != tt.want {
				t.Fatalf("AppGatewayPublicAuthority() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestNormalize_AppGatewayCanonicalEnv(t *testing.T) {
	t.Setenv("APP_GATEWAY_ACCESS_MODE", "SUBDOMAIN")
	t.Setenv("APP_GATEWAY_DOMAIN_SUFFIX", "Apps.Example.com")
	c := Config{}
	c.Normalize()
	if c.AppGateway.DefaultAccessMode != "subdomain" {
		t.Fatalf("DefaultAccessMode = %q, want subdomain", c.AppGateway.DefaultAccessMode)
	}
	if c.AppGateway.SubdomainSuffix != "apps.example.com" {
		t.Fatalf("SubdomainSuffix = %q, want apps.example.com", c.AppGateway.SubdomainSuffix)
	}
	if err := ValidateAppGatewayConfig(c.AppGateway); err != nil {
		t.Fatalf("ValidateAppGatewayConfig(valid) = %v", err)
	}
}

func TestValidateAppGatewayConfig(t *testing.T) {
	boolPtr := func(v bool) *bool { return &v }
	tests := []struct {
		name string
		conf AppGatewayConfig
		ok   bool
	}{
		{name: "path default", conf: AppGatewayConfig{DefaultAccessMode: "path"}, ok: true},
		{name: "path with port mode disabled", conf: AppGatewayConfig{DefaultAccessMode: "path", PortModeEnabled: boolPtr(false)}, ok: true},
		{name: "port default", conf: AppGatewayConfig{DefaultAccessMode: "port"}, ok: true},
		{name: "port with port mode enabled", conf: AppGatewayConfig{DefaultAccessMode: "port", PortModeEnabled: boolPtr(true)}, ok: true},
		{name: "port with port mode disabled", conf: AppGatewayConfig{DefaultAccessMode: "port", PortModeEnabled: boolPtr(false)}},
		{name: "port with public port", conf: AppGatewayConfig{DefaultAccessMode: "port", ExternalPort: 8443}, ok: true},
		{name: "negative public port", conf: AppGatewayConfig{DefaultAccessMode: "port", ExternalPort: -1}},
		{name: "out of range public port", conf: AppGatewayConfig{DefaultAccessMode: "port", ExternalPort: 70000}},
		{name: "subdomain", conf: AppGatewayConfig{DefaultAccessMode: "subdomain", SubdomainSuffix: "apps.example.com"}, ok: true},
		{name: "subdomain with port mode disabled", conf: AppGatewayConfig{DefaultAccessMode: "subdomain", SubdomainSuffix: "apps.example.com", PortModeEnabled: boolPtr(false)}, ok: true},
		{name: "empty suffix", conf: AppGatewayConfig{DefaultAccessMode: "subdomain"}},
		{name: "wildcard suffix", conf: AppGatewayConfig{DefaultAccessMode: "subdomain", SubdomainSuffix: "*.apps.example.com"}},
		{name: "url suffix", conf: AppGatewayConfig{DefaultAccessMode: "subdomain", SubdomainSuffix: "https://apps.example.com"}},
		{name: "ip suffix", conf: AppGatewayConfig{DefaultAccessMode: "subdomain", SubdomainSuffix: "192.168.1.10"}},
		{name: "localhost", conf: AppGatewayConfig{DefaultAccessMode: "subdomain", SubdomainSuffix: "localhost"}},
		{name: "unknown mode", conf: AppGatewayConfig{DefaultAccessMode: "auto"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateAppGatewayConfig(tt.conf)
			if (err == nil) != tt.ok {
				t.Fatalf("ValidateAppGatewayConfig(%+v) error = %v, want ok=%v", tt.conf, err, tt.ok)
			}
		})
	}
}

func TestNormalize_AppGatewayPathAndPortModeDisabled(t *testing.T) {
	t.Run("explicit path and disabled port mode", func(t *testing.T) {
		t.Setenv("APP_GATEWAY_ACCESS_MODE", "path")
		t.Setenv("APP_GATEWAY_PORT_MODE_ENABLED", "false")
		c := Config{}
		c.Normalize()
		if c.AppGateway.DefaultAccessMode != "path" {
			t.Fatalf("DefaultAccessMode = %q, want path", c.AppGateway.DefaultAccessMode)
		}
		if c.AppGateway.IsPortModeEnabled() {
			t.Fatal("IsPortModeEnabled() = true, want false")
		}
		if err := ValidateAppGatewayConfig(c.AppGateway); err != nil {
			t.Fatalf("ValidateAppGatewayConfig = %v", err)
		}
	})
	t.Run("disabled port mode without explicit access mode defaults to path", func(t *testing.T) {
		t.Setenv("APP_GATEWAY_ACCESS_MODE", "")
		t.Setenv("APP_GATEWAY_PORT_MODE_ENABLED", "false")
		c := Config{}
		c.Normalize()
		if c.AppGateway.DefaultAccessMode != "path" {
			t.Fatalf("DefaultAccessMode = %q, want path", c.AppGateway.DefaultAccessMode)
		}
		if c.AppGateway.IsPortModeEnabled() {
			t.Fatal("IsPortModeEnabled() = true, want false")
		}
		if err := ValidateAppGatewayConfig(c.AppGateway); err != nil {
			t.Fatalf("ValidateAppGatewayConfig = %v", err)
		}
	})
	t.Run("explicit struct false survives Normalize without env override", func(t *testing.T) {
		t.Setenv("APP_GATEWAY_ACCESS_MODE", "")
		t.Setenv("APP_GATEWAY_PORT_MODE_ENABLED", "")
		disabled := false
		full := Config{AppGateway: AppGatewayConfig{
			DefaultAccessMode: "path",
			PortModeEnabled:   &disabled,
		}}
		full.Normalize()
		if full.AppGateway.IsPortModeEnabled() {
			t.Fatal("explicit PortModeEnabled=false was overwritten to true")
		}
		if full.AppGateway.DefaultAccessMode != "path" {
			t.Fatalf("DefaultAccessMode = %q, want path", full.AppGateway.DefaultAccessMode)
		}
	})
	t.Run("default preserves backward-compatible port mode", func(t *testing.T) {
		t.Setenv("APP_GATEWAY_ACCESS_MODE", "")
		t.Setenv("APP_GATEWAY_PORT_MODE_ENABLED", "")
		c := Config{}
		c.Normalize()
		if !c.AppGateway.IsPortModeEnabled() {
			t.Fatal("default IsPortModeEnabled() = false, want true")
		}
		if c.AppGateway.DefaultAccessMode != "port" {
			t.Fatalf("DefaultAccessMode = %q, want port", c.AppGateway.DefaultAccessMode)
		}
	})
}

func TestNormalize_HttpsConfigDefaultsDisabled(t *testing.T) {
	os.Unsetenv("BACKEND_HTTPS_PORT")
	os.Unsetenv("BACKEND_TLS_CERT_FILE")
	os.Unsetenv("BACKEND_TLS_KEY_FILE")

	c := Config{}
	c.Normalize()

	if c.Https.Port != 0 {
		t.Errorf("Https.Port = %d, want 0 (disabled by default)", c.Https.Port)
	}
	if c.Https.CertFile != "/app/certs/cert.pem" {
		t.Errorf("Https.CertFile = %q, want /app/certs/cert.pem", c.Https.CertFile)
	}
	if c.Https.KeyFile != "/app/certs/key.pem" {
		t.Errorf("Https.KeyFile = %q, want /app/certs/key.pem", c.Https.KeyFile)
	}
	// 顶层 RestConf 证书保持为空：8080 HTTP listener 始终 HTTP
	if c.CertFile != "" || c.KeyFile != "" {
		t.Errorf("top-level CertFile/KeyFile should stay empty, got %q/%q", c.CertFile, c.KeyFile)
	}
}

func TestNormalize_HttpsConfigEnvOverride(t *testing.T) {
	t.Setenv("BACKEND_HTTPS_PORT", "8443")
	t.Setenv("BACKEND_TLS_CERT_FILE", "/tmp/custom-cert.pem")
	t.Setenv("BACKEND_TLS_KEY_FILE", "/tmp/custom-key.pem")

	c := Config{}
	c.Normalize()

	if c.Https.Port != 8443 {
		t.Errorf("Https.Port = %d, want 8443", c.Https.Port)
	}
	if c.Https.CertFile != "/tmp/custom-cert.pem" {
		t.Errorf("Https.CertFile = %q, want /tmp/custom-cert.pem", c.Https.CertFile)
	}
	if c.Https.KeyFile != "/tmp/custom-key.pem" {
		t.Errorf("Https.KeyFile = %q, want /tmp/custom-key.pem", c.Https.KeyFile)
	}
}

func TestNormalize_LaunchpadDomainEnv(t *testing.T) {
	t.Setenv("LAUNCHPAD_DOMAIN", "launchpad.example.com")

	c := Config{}
	c.Normalize()

	if c.Gateway.LaunchpadDomain != "launchpad.example.com" {
		t.Errorf("LaunchpadDomain = %q, want launchpad.example.com", c.Gateway.LaunchpadDomain)
	}
}

func TestNormalize_TrustProxyHeadersEnv(t *testing.T) {
	t.Setenv("GATEWAY_TRUST_PROXY_HEADERS", "true")

	c := Config{}
	c.Normalize()

	if !c.Gateway.TrustProxyHeaders {
		t.Fatal("Gateway.TrustProxyHeaders = false, want true")
	}
}

func TestPrepareTrustedProxies(t *testing.T) {
	for _, test := range []struct {
		name   string
		cidrs  string
		trust  bool
		k3s    bool
		valid  bool
		active bool
	}{
		{name: "K3s default", k3s: true, valid: true},
		{name: "K3s with a known proxy", cidrs: "192.0.2.10/32, 2001:db8::/64", k3s: true, valid: true, active: true},
		{name: "K3s blanket trust rejected", trust: true, k3s: true},
		{name: "legacy trust retained", trust: true, valid: true, active: true},
		{name: "malformed", cidrs: "edge.example.invalid"},
		{name: "unrestricted IPv4", cidrs: "0.0.0.0/0"},
		{name: "unrestricted IPv6", cidrs: "::/0"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("GATEWAY_TRUSTED_PROXY_CIDRS", test.cidrs)
			t.Setenv("GATEWAY_TRUST_PROXY_HEADERS", strconv.FormatBool(test.trust))
			c := Config{}
			c.Normalize()
			err := c.Gateway.PrepareTrustedProxies(test.k3s)
			if (err == nil) != test.valid {
				t.Fatalf("PrepareTrustedProxies error = %v, want success %v", err, test.valid)
			}
			if err == nil && c.Gateway.TrustProxyHeaders != test.active {
				t.Fatalf("TrustProxyHeaders = %v, want %v", c.Gateway.TrustProxyHeaders, test.active)
			}
		})
	}
}

func TestNormalize_HSTSDisabledEnv(t *testing.T) {
	t.Setenv("HTTPS_HSTS_DISABLED", "")
	c := Config{}
	c.Normalize()
	if c.Gateway.HSTSDisabled {
		t.Fatal("HSTS should be enabled by default")
	}
	t.Setenv("HTTPS_HSTS_DISABLED", "true")
	c.Normalize()
	if !c.Gateway.HSTSDisabled {
		t.Fatal("HTTPS_HSTS_DISABLED did not enable revocation")
	}
}

func TestNormalize_LegacyMQTTDataIngestOptIn(t *testing.T) {
	t.Setenv("DATAINGEST_ENABLED", "true")
	t.Setenv("DATAINGEST_MQTT_ENABLED", "")
	var defaults Config
	defaults.Normalize()
	if !defaults.DataIngest.Enabled || defaults.DataIngest.MqttEnabled {
		t.Fatalf("data ingest default enabled=%t, MQTT enabled=%t", defaults.DataIngest.Enabled, defaults.DataIngest.MqttEnabled)
	}

	t.Setenv("DATAINGEST_MQTT_ENABLED", "true")
	var legacy Config
	legacy.Normalize()
	if !legacy.DataIngest.MqttEnabled {
		t.Fatal("legacy MQTT ingestion should be enabled by explicit configuration")
	}
}

func TestNormalize_MqttWsUpstreamUrl(t *testing.T) {
	t.Run("explicit env wins", func(t *testing.T) {
		t.Setenv("MQTT_WS_UPSTREAM_URL", "ws://broker.internal:8083/mqtt")
		c := Config{}
		c.Normalize()
		if c.Gateway.MqttWsUpstreamUrl != "ws://broker.internal:8083/mqtt" {
			t.Fatalf("MqttWsUpstreamUrl = %q, want explicit env", c.Gateway.MqttWsUpstreamUrl)
		}
	})

	t.Run("default derives from DataIngest broker", func(t *testing.T) {
		t.Setenv("MQTT_WS_UPSTREAM_URL", "")
		c := Config{}
		c.Normalize()
		if c.Gateway.MqttWsUpstreamUrl != "ws://emqx:8083/mqtt" {
			t.Fatalf("MqttWsUpstreamUrl = %q, want ws://emqx:8083/mqtt", c.Gateway.MqttWsUpstreamUrl)
		}
	})

	t.Run("default follows DataIngest broker host", func(t *testing.T) {
		t.Setenv("MQTT_WS_UPSTREAM_URL", "")
		c := Config{}
		c.DataIngest.MqttBrokers = "tcp://10.0.0.8:1883"
		c.Normalize()
		if c.Gateway.MqttWsUpstreamUrl != "ws://10.0.0.8:8083/mqtt" {
			t.Fatalf("MqttWsUpstreamUrl = %q, want ws://10.0.0.8:8083/mqtt", c.Gateway.MqttWsUpstreamUrl)
		}
	})

	t.Run("SDK public override does not leak into internal upstream", func(t *testing.T) {
		// TIER0_SDK_MQTT_HOST/PORT 面向 App SDK 公网接入（可能是公网域名 + WSS 8084），
		// 网关上游必须始终是 backend 可达的内部明文 WS。
		t.Setenv("MQTT_WS_UPSTREAM_URL", "")
		c := Config{}
		c.Tier0Sdk.MqttHost = "mqtt-public.example.com"
		c.Tier0Sdk.MqttPort = "8084"
		c.Normalize()
		if c.Gateway.MqttWsUpstreamUrl != "ws://emqx:8083/mqtt" {
			t.Fatalf("MqttWsUpstreamUrl = %q, want ws://emqx:8083/mqtt", c.Gateway.MqttWsUpstreamUrl)
		}
	})
}

func TestValidateTLSCert_MissingFiles(t *testing.T) {
	err := ValidateTLSCert("/nonexistent/cert.pem", "/nonexistent/key.pem")
	if err == nil {
		t.Fatal("ValidateTLSCert should fail for missing files")
	}
}

func TestValidateHTTPSListenerConflicts(t *testing.T) {
	tests := []struct {
		name string
		port int
	}{
		{name: "http", port: 8080},
		{name: "launchpad", port: 8089},
		{name: "app gateway", port: 30001},
		{name: "out of range", port: 65536},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := Config{}
			c.Port = 8080
			c.Https.Port = tt.port
			c.Gateway.LaunchpadPort = "8089"
			c.AppGateway.PortRangeStart = 30000
			c.AppGateway.PortRangeEnd = 30099
			if err := ValidateHTTPSListener(c); err == nil {
				t.Fatalf("ValidateHTTPSListener accepted conflicting port %d", tt.port)
			}
		})
	}

	c := Config{}
	c.Port = 8080
	c.Https.Port = 8443
	c.Gateway.LaunchpadPort = "8089"
	c.AppGateway.PortRangeStart = 30000
	c.AppGateway.PortRangeEnd = 30099
	if err := ValidateHTTPSListener(c); err != nil {
		t.Fatalf("ValidateHTTPSListener rejected valid port: %v", err)
	}

	disabled := false
	cDisabled := Config{}
	cDisabled.Port = 8080
	cDisabled.Https.Port = 30001
	cDisabled.Gateway.LaunchpadPort = "8089"
	cDisabled.AppGateway.PortModeEnabled = &disabled
	cDisabled.AppGateway.PortRangeStart = 30000
	cDisabled.AppGateway.PortRangeEnd = 30099
	if err := ValidateHTTPSListener(cDisabled); err != nil {
		t.Fatalf("ValidateHTTPSListener should skip AppGateway port range when port mode is disabled: %v", err)
	}
}

func TestValidateTLSCert_EmptyPaths(t *testing.T) {
	if err := ValidateTLSCert("", ""); err == nil {
		t.Fatal("ValidateTLSCert should fail for empty paths")
	}
}

func TestValidateTLSCert_ValidPair(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile := genTestCertificate(t, dir)
	if err := ValidateTLSCert(certFile, keyFile); err != nil {
		t.Fatalf("ValidateTLSCert(valid test certificate) = %v, want nil", err)
	}
}

func TestValidateTLSCertNames(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile := genTestCertificate(t, dir, "example.com", "launchpad.example.com", "*.apps.launchpad.com")
	if err := ValidateTLSCertNames(certFile, keyFile, "example.com", "launchpad.example.com", "*.apps.launchpad.com"); err != nil {
		t.Fatalf("ValidateTLSCertNames(valid SANs) = %v", err)
	}
	if err := ValidateTLSCertNames(certFile, keyFile, "missing.example.com"); err == nil {
		t.Fatal("ValidateTLSCertNames should reject an uncovered name")
	}
}

// genTestCertificate 生成只用于校验器测试的证书对并写入临时目录。
func genTestCertificate(t *testing.T, dir string, names ...string) (string, string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "test-cert"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	for _, name := range names {
		if ip := net.ParseIP(name); ip != nil {
			tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
		} else {
			tmpl.DNSNames = append(tmpl.DNSNames, name)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	certFile := filepath.Join(dir, "cert.pem")
	keyFile := filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatalf("write cert: %v", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}
	return certFile, keyFile
}

func TestNormalizeExternalLogin(t *testing.T) {
	for _, tc := range []struct {
		env    string
		policy *ExternalLoginConf
		want   bool
	}{
		{"", nil, false},
		{"", &ExternalLoginConf{Enabled: true}, true},
		{"", &ExternalLoginConf{Enabled: false}, false},
		{"false", &ExternalLoginConf{Enabled: true}, false},
		{"true", &ExternalLoginConf{Enabled: false}, true},
	} {
		t.Setenv("EXTERNAL_LOGIN_ENABLED", tc.env)
		c := Config{ExternalLogin: tc.policy}
		c.Normalize()
		if got := c.ExternalLoginEnabled(); got != tc.want {
			t.Fatalf("env=%q config=%v got %v, want %v", tc.env, tc.policy, got, tc.want)
		}
	}
}

func TestShippedExternalLoginPolicy(t *testing.T) {
	data, err := os.ReadFile("../../etc/backend.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range backendYamlEnvVars(t, strings.Split(string(data), "\n")) {
		value := "test-value"
		if strings.Contains(key, "PORT") {
			value = "8080"
		}
		t.Setenv(key, value)
	}
	t.Setenv("LICENSE_DIR", t.TempDir())
	t.Setenv("EXTERNAL_LOGIN_ENABLED", "")
	var c Config
	if err := conf.Load("../../etc/backend.yaml", &c); err != nil {
		t.Fatal(err)
	}
	c.Normalize()
	if c.ExternalLoginEnabled() {
		t.Fatal("Edge should leave external login disabled by default")
	}
}

func TestNormalize_FleetHTTPSConnectionDefaults(t *testing.T) {
	for _, origin := range []string{"https://center.example.test", "https://center.example.test:8443"} {
		c := Config{Cluster: ClusterConf{ExternalHTTPBaseURL: origin}}
		c.Normalize()
		if c.Cluster.NetworkBootstrapURL != origin {
			t.Fatal("HTTPS Fleet entrance not derived")
		}
		c.Cluster.NetworkBootstrapURL = "https://bootstrap.example.test"
		c.Normalize()
		if c.Cluster.NetworkBootstrapURL != "https://bootstrap.example.test" {
			t.Fatal("explicit Fleet bootstrap override changed")
		}
	}
	c := Config{Cluster: ClusterConf{ExternalHTTPBaseURL: "http://192.0.2.1:8088"}}
	c.Normalize()
	if c.Cluster.NetworkBootstrapURL != "" {
		t.Fatal("insecure automatic enrollment enabled")
	}
}
func TestLoad_BackendYamlWithoutBootstrapBuckets(t *testing.T) {
	data, err := os.ReadFile("../../etc/backend.yaml")
	if err != nil {
		t.Fatalf("read backend.yaml: %v", err)
	}
	// 模拟旧版本（如 2.2.4）的 backend.yaml：Storage.S3 下没有 BootstrapBuckets 字段。
	lines := strings.Split(string(data), "\n")
	kept := make([]string, 0, len(lines))
	removed := 0
	for _, line := range lines {
		if strings.Contains(line, "BootstrapBuckets") {
			removed++
			continue
		}
		kept = append(kept, line)
	}
	if removed == 0 {
		t.Fatal("backend.yaml no longer declares BootstrapBuckets; update this test")
	}

	for _, env := range backendYamlEnvVars(t, kept) {
		val := "test-value"
		if strings.Contains(env, "PORT") {
			val = "8080"
		}
		t.Setenv(env, val)
	}
	// Normalize persists the node identity beneath the license directory.
	t.Setenv("LICENSE_DIR", t.TempDir())

	yamlFile := filepath.Join(t.TempDir(), "backend.yaml")
	if err := os.WriteFile(yamlFile, []byte(strings.Join(kept, "\n")), 0o600); err != nil {
		t.Fatalf("write yaml: %v", err)
	}

	var c Config
	if err := conf.Load(yamlFile, &c); err != nil {
		t.Fatalf("load yaml without BootstrapBuckets: %v", err)
	}
	if c.Storage.S3.BootstrapBuckets {
		t.Error("BootstrapBuckets should default to false when absent from yaml")
	}

	t.Setenv("FILESTORE_S3_BOOTSTRAP_BUCKETS", "true")
	c.Normalize()
	if !c.Storage.S3.BootstrapBuckets {
		t.Error("FILESTORE_S3_BOOTSTRAP_BUCKETS=true should enable BootstrapBuckets")
	}
}

func backendYamlEnvVars(t *testing.T, lines []string) []string {
	t.Helper()
	seen := map[string]bool{}
	var out []string
	for _, line := range lines {
		for _, match := range yamlEnvPattern.FindAllStringSubmatch(line, -1) {
			if !seen[match[1]] {
				seen[match[1]] = true
				out = append(out, match[1])
			}
		}
	}
	return out
}

var yamlEnvPattern = regexp.MustCompile(`\$\{([A-Z0-9_]+)(?::-[^}]*)?\}`)

func TestNormalizeSourceStreamExecutorConfig(t *testing.T) {
	setExecutorEnv := func() {
		t.Helper()
		t.Setenv("STREAM_EXECUTOR_MODE", "")
		t.Setenv("STREAM_EXECUTOR_BINARY", "")
		t.Setenv("STREAM_EXECUTOR_SLOTS", "")
		t.Setenv("STREAM_EXECUTOR_SOCKET", "")
		t.Setenv("STREAM_EXECUTOR_SOCKETS", "")
		t.Setenv("STREAM_EXECUTOR_HTTPS_URL", "")
		t.Setenv("STREAM_EXECUTOR_SERVICE_SLOTS", "")
		t.Setenv("STREAM_EXECUTOR_TLS_CA_FILE", "")
		t.Setenv("STREAM_EXECUTOR_LOCAL_TOKEN", "")
	}

	t.Run("defaults to local without socket endpoints", func(t *testing.T) {
		setExecutorEnv()
		c := Config{}
		c.Normalize()
		if got := c.SourceStream.ResolvedExecutorMode(); got != "local" {
			t.Fatalf("executor mode = %q, want local", got)
		}
		if c.SourceStream.ExecutorBinary != "/app/stream-executor" || c.SourceStream.ExecutorSlots != 8 || c.SourceStream.ExecutorServiceSlots != 1 {
			t.Fatalf("unexpected local executor defaults: %+v", c.SourceStream)
		}
	})

	t.Run("automatically preserves configured socket mode", func(t *testing.T) {
		setExecutorEnv()
		t.Setenv("STREAM_EXECUTOR_SOCKETS", "/run/stream-executor/one.sock,/run/stream-executor/two.sock")
		c := Config{}
		c.Normalize()
		if got := c.SourceStream.ResolvedExecutorMode(); got != "socket" {
			t.Fatalf("executor mode = %q, want socket", got)
		}
	})

	t.Run("explicit local mode overrides socket endpoints", func(t *testing.T) {
		setExecutorEnv()
		t.Setenv("STREAM_EXECUTOR_MODE", "LOCAL")
		t.Setenv("STREAM_EXECUTOR_SOCKET", "/run/stream-executor/executor.sock")
		c := Config{}
		c.Normalize()
		if got := c.SourceStream.ResolvedExecutorMode(); got != "local" {
			t.Fatalf("executor mode = %q, want local", got)
		}
	})

	t.Run("launcher binary path is literal", func(t *testing.T) {
		setExecutorEnv()
		path := filepath.Join(t.TempDir(), "Tier0 $USER 客户端", "backend", "stream-executor")
		t.Setenv("STREAM_EXECUTOR_BINARY", path)
		c := Config{}
		c.Normalize()
		if c.SourceStream.ExecutorBinary != path {
			t.Fatalf("executor binary = %q, want %q", c.SourceStream.ExecutorBinary, path)
		}
	})

	t.Run("explicit socket mode retains its legacy default endpoint", func(t *testing.T) {
		setExecutorEnv()
		t.Setenv("STREAM_EXECUTOR_MODE", "socket")
		c := Config{}
		c.Normalize()
		if got := c.SourceStream.ExecutorEndpoints(); got != "/run/stream-executor/executor.sock" {
			t.Fatalf("socket endpoint = %q", got)
		}
	})

	t.Run("slot count is capped", func(t *testing.T) {
		setExecutorEnv()
		t.Setenv("STREAM_EXECUTOR_SLOTS", "128")
		c := Config{}
		c.Normalize()
		if c.SourceStream.ExecutorSlots != 64 {
			t.Fatalf("executor slots = %d, want 64", c.SourceStream.ExecutorSlots)
		}
	})

	t.Run("HTTPS service slot count is capped", func(t *testing.T) {
		setExecutorEnv()
		t.Setenv("STREAM_EXECUTOR_SERVICE_SLOTS", "128")
		c := Config{}
		c.Normalize()
		if c.SourceStream.ExecutorServiceSlots != 128 {
			t.Fatalf("executor service slots = %d, want 128", c.SourceStream.ExecutorServiceSlots)
		}
	})

	t.Run("HTTPS has its explicit deployment credentials", func(t *testing.T) {
		setExecutorEnv()
		t.Setenv("STREAM_EXECUTOR_HTTPS_URL", "https://stream-executor:8443")
		t.Setenv("STREAM_EXECUTOR_TLS_CA_FILE", "/run/executor/ca.crt")
		t.Setenv("STREAM_EXECUTOR_LOCAL_TOKEN", strings.Repeat("t", 32))
		c := Config{}
		c.Normalize()
		if c.SourceStream.ResolvedExecutorMode() != "https" || c.SourceStream.ExecutorTLSCAFile != "/run/executor/ca.crt" || c.SourceStream.ExecutorLocalToken != strings.Repeat("t", 32) {
			t.Fatal("HTTPS deployment settings were not normalized")
		}
	})
}

func TestNormalizeFleetLegacyMQTTOptIn(t *testing.T) {
	t.Setenv("LICENSE_DIR", t.TempDir())
	t.Setenv("FLEET_LEGACY_MQTT_ENABLED", "")
	var c Config
	c.Normalize()
	if c.Cluster.LegacyMQTTEnabled {
		t.Fatal("legacy Fleet MQTT must be disabled by default")
	}

	t.Setenv("FLEET_LEGACY_MQTT_ENABLED", "true")
	c.Normalize()
	if !c.Cluster.LegacyMQTTEnabled {
		t.Fatal("FLEET_LEGACY_MQTT_ENABLED=true must allow legacy Fleet MQTT")
	}

	t.Setenv("FLEET_LEGACY_MQTT_ENABLED", "false")
	c.Normalize()
	if c.Cluster.LegacyMQTTEnabled {
		t.Fatal("FLEET_LEGACY_MQTT_ENABLED=false must disable legacy Fleet MQTT")
	}
}

func TestLoad_AppGatewayPortModeDisabledAndDefaultAccessMode(t *testing.T) {
	data, err := os.ReadFile("../../etc/backend.yaml")
	if err != nil {
		t.Fatalf("read backend.yaml: %v", err)
	}
	setShippedEnv := func(t *testing.T) {
		t.Helper()
		for _, key := range backendYamlEnvVars(t, strings.Split(string(data), "\n")) {
			val := "test-value"
			if strings.Contains(key, "PORT") {
				val = "8080"
			}
			t.Setenv(key, val)
		}
		t.Setenv("LICENSE_DIR", t.TempDir())
		t.Setenv("APP_GATEWAY_ACCESS_MODE", "")
		t.Setenv("APP_GATEWAY_PORT_MODE_ENABLED", "")
	}

	t.Run("shipped backend.yaml with only APP_GATEWAY_PORT_MODE_ENABLED=false normalizes to path", func(t *testing.T) {
		setShippedEnv(t)
		t.Setenv("APP_GATEWAY_PORT_MODE_ENABLED", "false")
		var c Config
		if err := conf.Load("../../etc/backend.yaml", &c); err != nil {
			t.Fatalf("conf.Load(backend.yaml): %v", err)
		}
		c.Normalize()
		if c.AppGateway.IsPortModeEnabled() {
			t.Fatal("IsPortModeEnabled() = true, want false")
		}
		if c.AppGateway.DefaultAccessMode != "path" {
			t.Fatalf("DefaultAccessMode = %q, want path", c.AppGateway.DefaultAccessMode)
		}
		if err := ValidateAppGatewayConfig(c.AppGateway); err != nil {
			t.Fatalf("ValidateAppGatewayConfig: %v", err)
		}
	})

	t.Run("shipped backend.yaml with neither env set defaults to port", func(t *testing.T) {
		setShippedEnv(t)
		var c Config
		if err := conf.Load("../../etc/backend.yaml", &c); err != nil {
			t.Fatalf("conf.Load(backend.yaml): %v", err)
		}
		c.Normalize()
		if !c.AppGateway.IsPortModeEnabled() {
			t.Fatal("IsPortModeEnabled() = false, want true")
		}
		if c.AppGateway.DefaultAccessMode != "port" {
			t.Fatalf("DefaultAccessMode = %q, want port", c.AppGateway.DefaultAccessMode)
		}
		if err := ValidateAppGatewayConfig(c.AppGateway); err != nil {
			t.Fatalf("ValidateAppGatewayConfig: %v", err)
		}
	})

	t.Run("yaml with only portModeEnabled false and no defaultAccessMode normalizes to path", func(t *testing.T) {
		setShippedEnv(t)
		// Replace the DefaultAccessMode line with PortModeEnabled: false (omitting DefaultAccessMode).
		modified := strings.Replace(
			string(data),
			"  DefaultAccessMode: ${APP_GATEWAY_ACCESS_MODE}",
			"  PortModeEnabled: false",
			1,
		)
		yamlFile := filepath.Join(t.TempDir(), "backend-no-mode.yaml")
		if err := os.WriteFile(yamlFile, []byte(modified), 0o600); err != nil {
			t.Fatalf("write temp yaml: %v", err)
		}
		var c Config
		if err := conf.Load(yamlFile, &c); err != nil {
			t.Fatalf("conf.Load(yamlFile): %v", err)
		}
		c.Normalize()
		if c.AppGateway.IsPortModeEnabled() {
			t.Fatal("IsPortModeEnabled() = true, want false")
		}
		if c.AppGateway.DefaultAccessMode != "path" {
			t.Fatalf("DefaultAccessMode = %q, want path", c.AppGateway.DefaultAccessMode)
		}
		if err := ValidateAppGatewayConfig(c.AppGateway); err != nil {
			t.Fatalf("ValidateAppGatewayConfig: %v", err)
		}
	})

	t.Run("legacy yaml placeholder DefaultAccessMode=${APP_GATEWAY_ACCESS_MODE:-port} with portModeEnabled=false normalizes to path", func(t *testing.T) {
		setShippedEnv(t)
		t.Setenv("APP_GATEWAY_PORT_MODE_ENABLED", "false")
		legacy := strings.Replace(
			string(data),
			"  DefaultAccessMode: ${APP_GATEWAY_ACCESS_MODE}",
			"  DefaultAccessMode: ${APP_GATEWAY_ACCESS_MODE:-port}",
			1,
		)
		yamlFile := filepath.Join(t.TempDir(), "backend-legacy.yaml")
		if err := os.WriteFile(yamlFile, []byte(legacy), 0o600); err != nil {
			t.Fatalf("write legacy yaml: %v", err)
		}
		var c Config
		if err := conf.Load(yamlFile, &c); err != nil {
			t.Fatalf("conf.Load(legacy): %v", err)
		}
		c.Normalize()
		if c.AppGateway.IsPortModeEnabled() {
			t.Fatal("IsPortModeEnabled() = true, want false")
		}
		if c.AppGateway.DefaultAccessMode != "path" {
			t.Fatalf("DefaultAccessMode = %q, want path", c.AppGateway.DefaultAccessMode)
		}
		if err := ValidateAppGatewayConfig(c.AppGateway); err != nil {
			t.Fatalf("ValidateAppGatewayConfig: %v", err)
		}
	})
}

func TestNormalizeDoesNotSupplySharedSecrets(t *testing.T) {
	t.Setenv("JWT_SECRET", "")
	t.Setenv("ADMIN_INITIAL_PASSWORD", "")
	var cfg Config
	cfg.Normalize()
	if cfg.Security.JwtSecret != "" || cfg.Security.InitialAdminPassword != "" {
		t.Fatal("unexpected default credentials")
	}
}
