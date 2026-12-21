package auth

// 测试目标：独立身份源配置服务；采用 testkit 的独立 PG 与 miniredis。
// 覆盖配置生命周期、密钥加密与连接绑定、不可变字段、元数据测试和输入边界。
// 异常情况：陈旧 revision、非法端点/作用域、密文替换/损坏、全局关闭和源关闭。

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"backend/internal/domain/common"
	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/stretchr/testify/require"
)

func managedOIDCSetup(t *testing.T) (*OIDCService, context.Context, IdentityProviderCommand) {
	t.Helper()
	auth, ctx := newTestAuth(t)
	svc := NewOIDCService(auth, testkit.NewTestCache(t), true, "http://localhost:18080/")
	cmd := IdentityProviderCommand{Name: "Enterprise SSO", Issuer: "https://idp.example", ClientID: "enterprise-client", ClientSecret: "confidential-client-secret", AuthMethod: "client_secret_basic", Enabled: true}
	return svc, ctx, cmd
}

func TestIdentityProviderConfigurationLifecycle(t *testing.T) {
	svc, ctx, cmd := managedOIDCSetup(t)
	localLogin, err := svc.auth.Login(ctx, "tier0", "tier0")
	require.NoError(t, err)
	result, err := svc.SaveIdentityProvider(ctx, cmd)
	require.NoError(t, err)
	view := result["provider"].(map[string]any)
	cmd.ID, cmd.Revision = view["id"].(string), view["revision"].(int64)
	require.True(t, strings.HasPrefix(cmd.ID, "oidc_"))
	require.Equal(t, svc.CallbackURL(cmd.ID), view["redirectUri"])
	require.Equal(t, []string{"openid", "profile", "email"}, view["scopes"])
	require.Equal(t, true, view["hasSecret"])
	row, secret, err := svc.provider(ctx, cmd.ID)
	require.NoError(t, err)
	require.Equal(t, cmd.ClientSecret, secret)
	require.NotContains(t, row.ClientSecretEncrypted, secret)
	list, err := svc.ListIdentityProviders(ctx)
	require.NoError(t, err)
	require.Equal(t, true, list["enabled"])
	raw, err := json.Marshal(list)
	require.NoError(t, err)
	require.NotContains(t, string(raw), secret)
	require.NotContains(t, string(raw), row.ClientSecretEncrypted)
	public, err := svc.PublicIdentityProviders(ctx)
	require.NoError(t, err)
	require.Equal(t, []map[string]string{{"id": cmd.ID, "name": cmd.Name, "iconUrl": ""}}, public)
	cmd.ClientSecret = ""
	cmd.Name = "Renamed source"
	_, err = svc.SaveIdentityProvider(ctx, cmd)
	require.NoError(t, err)
	_, retained, err := svc.provider(ctx, cmd.ID)
	require.NoError(t, err)
	require.Equal(t, secret, retained)
	_, err = svc.SaveIdentityProvider(ctx, cmd)
	require.ErrorIs(t, err, ErrIdentityProviderConflict)
	cmd.Revision++
	for _, change := range []func(*IdentityProviderCommand){
		func(c *IdentityProviderCommand) { c.Issuer = "https://other.example" },
		func(c *IdentityProviderCommand) { c.ClientID = "other-client" },
	} {
		invalid := cmd
		change(&invalid)
		_, err := svc.SaveIdentityProvider(ctx, invalid)
		require.ErrorIs(t, err, ErrIdentityProviderInvalid)
	}
	cmd.Enabled = false
	_, err = svc.SaveIdentityProvider(ctx, cmd)
	require.NoError(t, err)
	_, _, err = svc.provider(ctx, cmd.ID)
	require.ErrorIs(t, err, ErrOIDCDisabled)
	public, err = svc.PublicIdentityProviders(ctx)
	require.NoError(t, err)
	require.Empty(t, public)
	cmd.Revision++
	cmd.Enabled = true
	cmd.AuthMethod = "none"
	result, err = svc.SaveIdentityProvider(ctx, cmd)
	require.NoError(t, err)
	require.Equal(t, false, result["provider"].(map[string]any)["hasSecret"])
	_, secret, err = svc.provider(ctx, cmd.ID)
	require.NoError(t, err)
	require.Empty(t, secret)
	cmd.Revision++
	cmd.AuthMethod = "client_secret_post"
	_, err = svc.SaveIdentityProvider(ctx, cmd)
	require.ErrorIs(t, err, ErrIdentityProviderInvalid)
	cmd.ClientSecret = "rotated-secret"
	_, err = svc.SaveIdentityProvider(ctx, cmd)
	require.NoError(t, err)
	require.NoError(t, svc.DeleteIdentityProvider(ctx, cmd.ID))
	_, _, err = svc.provider(ctx, cmd.ID)
	require.ErrorIs(t, err, ErrOIDCDisabled)
	list, err = svc.ListIdentityProviders(ctx)
	require.NoError(t, err)
	require.Empty(t, list["list"])
	_, err = svc.SaveIdentityProvider(ctx, cmd)
	require.ErrorIs(t, err, repo.ErrNotFound)
	// Identity-source administration does not rewrite or invalidate platform sessions.
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+localLogin.Token)
	_, err = svc.auth.AuthenticateRequest(req)
	require.NoError(t, err)
}

func TestIdentityProviderValidationAndAvailability(t *testing.T) {
	svc, ctx, cmd := managedOIDCSetup(t)
	for name, change := range map[string]func(*IdentityProviderCommand){
		"emptyName":   func(c *IdentityProviderCommand) { c.Name = " " },
		"unicodeName": func(c *IdentityProviderCommand) { c.Name = strings.Repeat("名", common.NameMaxLen+1) },
		"emptyClient": func(c *IdentityProviderCommand) { c.ClientID = "" },
		"longClient":  func(c *IdentityProviderCommand) { c.ClientID = strings.Repeat("a", identityProviderClientIDMaxLen+1) },
		"longIssuer": func(c *IdentityProviderCommand) {
			c.Issuer = "https://idp.example/" + strings.Repeat("a", identityProviderURLMaxLen)
		},
		"insecureIssuer": func(c *IdentityProviderCommand) { c.Issuer = "http://idp.example" },
		"method":         func(c *IdentityProviderCommand) { c.AuthMethod = "client_secret_jwt" },
		"noOpenid":       func(c *IdentityProviderCommand) { c.Scopes = []string{"profile"} },
		"unknownScope":   func(c *IdentityProviderCommand) { c.Scopes = []string{"openid", "admin"} },
		"tooManyScopes":  func(c *IdentityProviderCommand) { c.Scopes = []string{"openid", "profile", "email", "admin"} },
		"missingSecret":  func(c *IdentityProviderCommand) { c.ClientSecret = "" },
	} {
		t.Run(name, func(t *testing.T) {
			invalid := cmd
			change(&invalid)
			_, err := svc.SaveIdentityProvider(ctx, invalid)
			require.ErrorIs(t, err, ErrIdentityProviderInvalid)
		})
	}
	cmd.Name = strings.Repeat("名", common.NameMaxLen)
	result, err := svc.SaveIdentityProvider(ctx, cmd)
	require.NoError(t, err)
	id := result["provider"].(map[string]any)["id"].(string)
	_, _, err = svc.provider(ctx, "missing")
	require.ErrorIs(t, err, ErrOIDCDisabled)
	disabled := NewOIDCService(svc.auth, svc.cache, false, svc.callbackBase)
	_, _, err = disabled.provider(ctx, id)
	require.ErrorIs(t, err, ErrOIDCDisabled)
	public, err := disabled.PublicIdentityProviders(ctx)
	require.NoError(t, err)
	require.Empty(t, public)
	noCache := NewOIDCService(svc.auth, nil, true, svc.callbackBase)
	_, _, err = noCache.provider(ctx, id)
	require.ErrorIs(t, err, ErrOIDCDisabled)
	badURL := NewOIDCService(svc.auth, svc.cache, true, "http://public.example")
	_, _, err = badURL.provider(ctx, id)
	require.ErrorIs(t, err, ErrOIDCUnavailable)
	_, err = badURL.SaveIdentityProvider(ctx, cmd)
	require.ErrorIs(t, err, ErrOIDCUnavailable)
	row, err := repo.NewIdentityProviderRepo(ctx).Get(ctx, id)
	require.NoError(t, err)
	row.ClientSecretEncrypted = "broken-ciphertext"
	require.NoError(t, repo.NewIdentityProviderRepo(ctx).Update(ctx, &row))
	_, _, err = svc.provider(ctx, id)
	require.ErrorIs(t, err, ErrOIDCUnavailable)
}

func TestIdentityProviderSecretBinding(t *testing.T) {
	svc := NewOIDCService(&Service{jwtSecret: []byte("secret-one")}, nil, true, "")
	encrypted, err := svc.encryptProviderSecret("connection", "client-secret")
	require.NoError(t, err)
	plain, err := svc.decryptProviderSecret("connection", encrypted)
	require.NoError(t, err)
	require.Equal(t, "client-secret", plain)
	for _, encoded := range []string{"!", "YQ", encrypted[:len(encrypted)-3]} {
		_, err := svc.decryptProviderSecret("connection", encoded)
		require.ErrorIs(t, err, ErrOIDCUnavailable)
	}
	_, err = svc.decryptProviderSecret("other-connection", encrypted)
	require.ErrorIs(t, err, ErrOIDCUnavailable)
	other := NewOIDCService(&Service{jwtSecret: []byte("secret-two")}, nil, true, "")
	_, err = other.decryptProviderSecret("connection", encrypted)
	require.ErrorIs(t, err, ErrOIDCUnavailable)
	missing := NewOIDCService(nil, nil, true, "")
	_, err = missing.encryptProviderSecret("connection", "secret")
	require.ErrorIs(t, err, ErrOIDCUnavailable)
	_, err = missing.decryptProviderSecret("connection", encrypted)
	require.ErrorIs(t, err, ErrOIDCUnavailable)
}

func TestIdentityProviderDiscoveryValidation(t *testing.T) {
	svc, ctx, cmd := managedOIDCSetup(t)
	metadata := map[string]any{}
	nonDiscoveryRequests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/openid-configuration" {
			nonDiscoveryRequests++
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(metadata)
	}))
	defer server.Close()
	metadata["issuer"] = server.URL
	metadata["authorization_endpoint"] = server.URL + "/authorize?tenant=x"
	metadata["token_endpoint"] = server.URL + "/token"
	metadata["jwks_uri"] = server.URL + "/keys"
	metadata["response_types_supported"] = []string{"code"}
	metadata["token_endpoint_auth_methods_supported"] = []string{"client_secret_basic"}
	cmd.Issuer = server.URL
	result, err := svc.SaveIdentityProvider(ctx, cmd)
	require.NoError(t, err)
	id := result["provider"].(map[string]any)["id"].(string)
	result, err = svc.TestIdentityProvider(ctx, id)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"discoveryValid": true}, result)
	delete(metadata, "token_endpoint_auth_methods_supported")
	_, err = svc.TestIdentityProvider(ctx, id)
	require.NoError(t, err)
	row, err := repo.NewIdentityProviderRepo(ctx).Get(ctx, id)
	require.NoError(t, err)
	row.AuthMethod = "none"
	require.NoError(t, repo.NewIdentityProviderRepo(ctx).Update(ctx, &row))
	_, err = svc.TestIdentityProvider(ctx, id)
	require.ErrorIs(t, err, ErrIdentityProviderInvalid)
	row.AuthMethod = "client_secret_basic"
	require.NoError(t, repo.NewIdentityProviderRepo(ctx).Update(ctx, &row))
	metadata["token_endpoint_auth_methods_supported"] = []string{"client_secret_basic"}
	metadata["code_challenge_methods_supported"] = []string{"S256"}
	_, err = svc.TestIdentityProvider(ctx, id)
	require.NoError(t, err)
	for field, bad := range map[string]any{
		"authorization_endpoint":                "http://public.example/auth",
		"token_endpoint":                        "https://user:password@idp.example/token",
		"jwks_uri":                              "file:///etc/secret",
		"response_types_supported":              []string{"token"},
		"code_challenge_methods_supported":      []string{"plain"},
		"token_endpoint_auth_methods_supported": []string{"private_key_jwt"},
	} {
		t.Run(field, func(t *testing.T) {
			original := metadata[field]
			metadata[field] = bad
			_, err := svc.TestIdentityProvider(ctx, id)
			require.ErrorIs(t, err, ErrIdentityProviderInvalid)
			metadata[field] = original
		})
	}
	metadata["issuer"] = "https://different.example"
	_, err = svc.TestIdentityProvider(ctx, id)
	require.ErrorIs(t, err, ErrOIDCUnavailable)
	_, err = svc.TestIdentityProvider(ctx, "missing")
	require.ErrorIs(t, err, repo.ErrNotFound)
	require.Zero(t, nonDiscoveryRequests)
}

func TestIdentityProviderURLValidation(t *testing.T) {
	for _, raw := range []string{
		"https://idp.example/tenant",
		"https://10.0.1.50/adfs",
		"https://192.168.1.20:8443/realms/main",
		"https://keycloak.identity.svc.cluster.local/realms/main",
		"http://localhost:9000",
		"http://127.0.0.1:9000",
		"http://[::1]:9000",
	} {
		require.True(t, validOIDCURL(raw), raw)
	}
	require.False(t, validOIDCURL("https://idp.example?tenant=x"))
	require.True(t, validOIDCEndpointURL("https://idp.example/authorize?tenant=x"))
	for _, raw := range []string{
		"http://idp.example",
		"https://user:pass@idp.example",
		"file:///tmp/key",
		"https://idp.example/#fragment",
		"://broken",
		"https://metadata.google.internal/computeMetadata/v1",
		"https://169.254.169.254/latest/meta-data",
		"https://100.100.100.200/latest/meta-data",
		"https://[fd00:ec2::254]/latest",
		"https://[fe80::1]/idp",
		"https://backend/api",
		"https://headscale/api",
		"https://kubernetes.default.svc/api",
		"https://redis.tier0.svc.cluster.local/idp",
	} {
		require.False(t, validOIDCEndpointURL(raw), raw)
	}
}

func TestOIDCHTTPClientTLSAndSSRFGuard(t *testing.T) {
	client := newOIDCHTTPClient()
	tr, ok := client.Transport.(*http.Transport)
	require.True(t, ok)
	require.NotNil(t, tr.TLSClientConfig)
	require.GreaterOrEqual(t, tr.TLSClientConfig.MinVersion, uint16(tls.VersionTLS12))
	require.NotNil(t, tr.Proxy)

	// Blocks IMDS, link-local, multicast, unspecified, and reserved platform hosts at dial time.
	for _, tc := range []struct {
		name string
		url  string
		ips  []string
	}{
		{"imds_ipv4", "https://evil-idp.example/token", []string{"169.254.169.254"}},
		{"link_local_ipv4", "https://evil-idp.example/token", []string{"169.254.10.1"}},
		{"link_local_ipv6", "https://evil-idp.example/token", []string{"fe80::1"}},
		{"alibaba_imds", "https://evil-idp.example/token", []string{"100.100.100.200"}},
		{"aws_ipv6_imds", "https://evil-idp.example/token", []string{"fd00:ec2::254"}},
		{"multicast", "https://evil-idp.example/token", []string{"224.0.0.1"}},
		{"unspecified", "https://evil-idp.example/token", []string{"0.0.0.0"}},
		{"mixed_imds", "https://evil-idp.example/token", []string{"10.0.0.10", "169.254.169.254"}},
		{"gcp_metadata_host", "https://metadata.google.internal/token", []string{"10.0.0.10"}},
		{"k8s_service_host", "https://kubernetes.default.svc.cluster.local/token", []string{"10.43.0.1"}},
		{"headscale_host", "https://headscale.tier0.svc/token", []string{"10.43.0.2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dialed := false
			c := newOIDCHTTPClientWithHooks(
				func(context.Context, string) ([]netip.Addr, error) {
					out := make([]netip.Addr, 0, len(tc.ips))
					for _, s := range tc.ips {
						out = append(out, netip.MustParseAddr(s))
					}
					return out, nil
				},
				func(context.Context, string, string) (net.Conn, error) {
					dialed = true
					return nil, ErrOIDCUnavailable
				},
			)
			_, err := c.Get(tc.url)
			require.Error(t, err)
			require.False(t, dialed, "blocked target must never be dialed")
		})
	}

	// Allows loopback (httptest) and RFC1918 LAN IdP and pins the vetted IP.
	var dialedAddr string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	lanClient := newOIDCHTTPClientWithHooks(
		func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("10.10.20.30")}, nil
		},
		func(ctx context.Context, network, addr string) (net.Conn, error) {
			dialedAddr = addr
			return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
		},
	)
	resp, err := lanClient.Get("http://adfs.corp.local/token")
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, "10.10.20.30:80", dialedAddr)

	// Loopback httptest works with the real default client directly.
	resp, err = client.Get(srv.URL)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
}
