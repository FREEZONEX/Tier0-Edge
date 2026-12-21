package auth

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"backend/internal/domain/asset"
	"backend/internal/domain/common"

	"backend/internal/infra/cache"
	"backend/internal/repo"
	"github.com/coreos/go-oidc/v3/oidc"
)

var (
	ErrIdentityProviderInvalid  = errors.New("auth.identityProviderInvalid")
	ErrIdentityProviderConflict = errors.New("auth.identityProviderConflict")
)

const identityProviderURLMaxLen = 2048
const identityProviderClientIDMaxLen = 512

type IdentityProviderCommand struct {
	DefaultUserGroupID                                   int64
	ID, Name, Issuer, ClientID, ClientSecret, AuthMethod string
	Scopes                                               []string
	Enabled, AllowRegistration                           bool
	IconFileID, UserID                                   int64
	Assets                                               *asset.Service
	Revision                                             int64
}

// OIDCService manages configured identity providers and their inbound sign-in flows.
// Existing platform sessions and JWT validation remain owned by Service.
type OIDCService struct {
	auth         *Service
	cache        *cache.Client
	enabled      bool
	callbackBase string
}

func NewOIDCService(auth *Service, c *cache.Client, enabled bool, callbackBase string) *OIDCService {
	return &OIDCService{auth: auth, cache: c, enabled: enabled, callbackBase: strings.TrimRight(strings.TrimSpace(callbackBase), "/")}
}

func (s *OIDCService) provider(ctx context.Context, id string) (repo.IdentityProvider, string, error) {
	if s == nil || !s.enabled || s.auth == nil || s.cache == nil {
		return repo.IdentityProvider{}, "", ErrOIDCDisabled
	}
	if !validOIDCURL(s.callbackBase) {
		return repo.IdentityProvider{}, "", ErrOIDCUnavailable
	}
	row, err := repo.NewIdentityProviderRepo(ctx).Get(ctx, id)
	if errors.Is(err, repo.ErrNotFound) || (err == nil && !row.Enabled) {
		return repo.IdentityProvider{}, "", ErrOIDCDisabled
	}
	if err != nil {
		return repo.IdentityProvider{}, "", ErrOIDCUnavailable
	}
	secret := ""
	if row.ClientSecretEncrypted != "" {
		secret, err = s.decryptProviderSecret(row.ID, row.ClientSecretEncrypted)
		if err != nil {
			return repo.IdentityProvider{}, "", ErrOIDCUnavailable
		}
	}
	return row, secret, nil
}
func (s *OIDCService) ListIdentityProviders(ctx context.Context) (map[string]any, error) {
	rows, err := repo.NewIdentityProviderRepo(ctx).List(ctx)
	if err != nil {
		return nil, err
	}
	list := make([]map[string]any, 0, len(rows))
	for _, p := range rows {
		list = append(list, s.providerView(p))
	}
	enabled := s != nil && s.enabled
	return map[string]any{"list": list, "enabled": enabled}, nil
}
func (s *OIDCService) PublicIdentityProviders(ctx context.Context) ([]map[string]string, error) {
	list := []map[string]string{}
	if s == nil || !s.enabled {
		return list, nil
	}
	rows, err := repo.NewIdentityProviderRepo(ctx).List(ctx)
	if err != nil {
		return nil, err
	}
	for _, p := range rows {
		if p.Enabled {
			list = append(list, map[string]string{"id": p.ID, "name": p.Name, "iconUrl": providerIconURL(p)})
		}
	}
	return list, nil
}
func (s *OIDCService) providerView(p repo.IdentityProvider) map[string]any {
	callback := s.CallbackURL(p.ID)
	return map[string]any{"id": p.ID, "defaultUserGroupId": p.DefaultUserGroupID, "iconFileId": p.IconFileID, "name": p.Name, "issuer": p.Issuer, "clientId": p.ClientID, "authMethod": p.AuthMethod, "scopes": strings.Fields(p.Scopes), "enabled": p.Enabled, "allowRegistration": p.AllowRegistration, "revision": p.Revision, "hasSecret": p.ClientSecretEncrypted != "", "redirectUri": callback}
}
func (s *OIDCService) SaveIdentityProvider(ctx context.Context, cmd IdentityProviderCommand) (map[string]any, error) {
	cmd.Name = strings.TrimSpace(cmd.Name)
	cmd.Issuer = strings.TrimSpace(cmd.Issuer)
	cmd.ClientID = strings.TrimSpace(cmd.ClientID)
	if cmd.Name == "" || common.ExceedNameLimit(cmd.Name) || cmd.ClientID == "" || len(cmd.ClientID) > identityProviderClientIDMaxLen || !validOIDCURL(cmd.Issuer) || len(cmd.Issuer) > identityProviderURLMaxLen {
		return nil, ErrIdentityProviderInvalid
	}
	if cmd.AuthMethod != "client_secret_basic" && cmd.AuthMethod != "client_secret_post" && cmd.AuthMethod != "none" {
		return nil, ErrIdentityProviderInvalid
	}
	if len(cmd.Scopes) == 0 {
		cmd.Scopes = []string{"openid", "profile", "email"}
	}
	if len(cmd.Scopes) > 3 || !slices.Contains(cmd.Scopes, "openid") {
		return nil, ErrIdentityProviderInvalid
	}
	for _, scope := range cmd.Scopes {
		if scope != "openid" && scope != "profile" && scope != "email" {
			return nil, ErrIdentityProviderInvalid
		}
	}
	if s == nil || !validOIDCURL(s.callbackBase) {
		return nil, ErrOIDCUnavailable
	}
	r := repo.NewIdentityProviderRepo(ctx)
	var row repo.IdentityProvider
	if cmd.ID != "" {
		var err error
		row, err = r.Get(ctx, cmd.ID)
		if err != nil {
			return nil, err
		}
		if row.Revision != cmd.Revision {
			return nil, ErrIdentityProviderConflict
		}
		// issuer/client_id 变化必须创建新连接，以免旧身份绑定被接管。
		if row.Issuer != cmd.Issuer || row.ClientID != cmd.ClientID {
			return nil, ErrIdentityProviderInvalid
		}
	}
	if cmd.IconFileID < 0 {
		return nil, ErrIdentityProviderInvalid
	}
	if cmd.IconFileID != 0 && cmd.IconFileID != row.IconFileID {
		if cmd.UserID <= 0 {
			return nil, ErrIdentityProviderInvalid
		}
		if _, _, err := readProviderIcon(ctx, cmd.Assets, cmd.IconFileID, cmd.UserID); err != nil {
			return nil, ErrIdentityProviderInvalid
		}
	}
	if cmd.DefaultUserGroupID < 0 {
		return nil, ErrIdentityProviderInvalid
	}
	if cmd.DefaultUserGroupID != 0 && cmd.DefaultUserGroupID != row.DefaultUserGroupID {
		keys, err := s.auth.iam.ResourceKeysForUser(ctx, cmd.UserID)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(keys, "iam.user.view") {
			return nil, ErrIdentityProviderInvalid
		}
		if _, err := repo.NewUserGroupRepo(ctx).Get(ctx, cmd.DefaultUserGroupID); err != nil {
			return nil, ErrIdentityProviderInvalid
		}
	}
	row.DefaultUserGroupID = cmd.DefaultUserGroupID
	row.IconFileID = cmd.IconFileID
	row.Name = cmd.Name
	row.Issuer = cmd.Issuer
	row.ClientID = cmd.ClientID
	row.AuthMethod = cmd.AuthMethod
	row.Scopes = strings.Join(cmd.Scopes, " ")
	row.Enabled = cmd.Enabled
	row.AllowRegistration = cmd.AllowRegistration
	if cmd.AuthMethod == "none" {
		row.ClientSecretEncrypted = ""
	} else if cmd.ClientSecret == "" && row.ClientSecretEncrypted == "" {
		return nil, ErrIdentityProviderInvalid
	}
	// 创建时先分配稳定 ID，密文 AAD 绑定连接，避免交换密文。
	if cmd.ID == "" {
		id, err := randomURLToken(18)
		if err != nil {
			return nil, err
		}
		row.ID = "oidc_" + id
	}
	if cmd.ClientSecret != "" && cmd.AuthMethod != "none" {
		var err error
		row.ClientSecretEncrypted, err = s.encryptProviderSecret(row.ID, cmd.ClientSecret)
		if err != nil {
			return nil, err
		}
	}
	var err error
	if cmd.ID == "" {
		err = r.Create(ctx, &row)
	} else {
		err = r.Update(ctx, &row)
	}
	if errors.Is(err, repo.ErrConflict) {
		return nil, ErrIdentityProviderConflict
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"provider": s.providerView(row)}, nil
}
func (s *OIDCService) DeleteIdentityProvider(ctx context.Context, id string) error {
	return repo.NewIdentityProviderRepo(ctx).Delete(ctx, id)
}
func (s *OIDCService) TestIdentityProvider(ctx context.Context, id string) (map[string]any, error) {
	// 测试元数据，不发送管理员密码，也不宣称客户端凭据已成功登录。
	p, err := repo.NewIdentityProviderRepo(ctx).Get(ctx, id)
	if err != nil {
		return nil, err
	}
	client := newOIDCHTTPClient()
	provider, err := discoverOIDCProvider(oidc.ClientContext(ctx, client), p.Issuer)
	if err != nil {
		return nil, ErrOIDCUnavailable
	}
	if err = validateOIDCMetadata(provider, p.AuthMethod); err != nil {
		return nil, err
	}
	return map[string]any{"discoveryValid": true}, nil
}

var oidcReservedPlatformHosts = map[string]bool{
	"backend":            true,
	"zlm":                true,
	"vision-worker":      true,
	"opcua-server":       true,
	"tsdb":               true,
	"db-bootstrap":       true,
	"redis":              true,
	"emqx":               true,
	"rustfs":             true,
	"marimo":             true,
	"uns-agent-api":      true,
	"uns-agent-worker":   true,
	"sourceflow":         true,
	"eventflow":          true,
	"nodered":            true,
	"fleet-agent":        true,
	"source-runtime":     true,
	"stream-executor":    true,
	"source-stream-nats": true,
	"headscale":          true,
	"headscale-public":   true,
	"kubernetes":         true,
}

var (
	oidcOwnK8sNamespaceOnce sync.Once
	oidcOwnK8sNamespaceVal  string
)

func oidcOwnK8sNamespace() string {
	oidcOwnK8sNamespaceOnce.Do(func() {
		for _, path := range []string{
			"/var/run/secrets/tier0-fleet-runtime/namespace",
			"/var/run/secrets/kubernetes.io/serviceaccount/namespace",
		} {
			if raw, err := os.ReadFile(path); err == nil {
				if ns := strings.ToLower(strings.TrimSpace(string(raw))); ns != "" {
					oidcOwnK8sNamespaceVal = ns
					return
				}
			}
		}
	})
	return oidcOwnK8sNamespaceVal
}

func isDisallowedOIDCHost(host string) bool {
	return isDisallowedOIDCHostWithNamespace(host, oidcOwnK8sNamespace())
}

func isDisallowedOIDCHostWithNamespace(host, ownNamespace string) bool {
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if host == "" {
		return true
	}
	if host == "metadata.google.internal" || oidcReservedPlatformHosts[host] {
		return true
	}
	parts := strings.Split(host, ".")
	switch len(parts) {
	case 2:
		if parts[0] == "kubernetes" && parts[1] == "default" {
			return true
		}
		if ownNamespace != "" && oidcReservedPlatformHosts[parts[0]] && parts[1] == strings.ToLower(strings.TrimSpace(ownNamespace)) {
			return true
		}
	case 3:
		if oidcReservedPlatformHosts[parts[0]] && parts[1] != "" && parts[2] == "svc" {
			return true
		}
	case 4:
		if parts[0] != "" && oidcReservedPlatformHosts[parts[1]] && parts[2] != "" && parts[3] == "svc" {
			return true
		}
	case 5:
		if oidcReservedPlatformHosts[parts[0]] && parts[1] != "" && parts[2] == "svc" && parts[3] == "cluster" && parts[4] == "local" {
			return true
		}
	case 6:
		if parts[0] != "" && oidcReservedPlatformHosts[parts[1]] && parts[2] != "" && parts[3] == "svc" && parts[4] == "cluster" && parts[5] == "local" {
			return true
		}
	}
	return false
}

// isDisallowedOIDCIP blocks link-local, IMDS, multicast, and unspecified IPs
// while preserving loopback (dev/httptest) and RFC1918 LAN IdPs (AD FS/Keycloak).
func isDisallowedOIDCIP(ip netip.Addr) bool {
	if !ip.IsValid() {
		return true
	}
	ip = ip.Unmap()
	if ip.IsLoopback() {
		return false
	}
	if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	if ip == netip.MustParseAddr("169.254.169.254") ||
		ip == netip.MustParseAddr("100.100.100.200") ||
		ip == netip.MustParseAddr("fd00:ec2::254") {
		return true
	}
	return false
}

func newOIDCDialContext(
	resolve func(context.Context, string) ([]netip.Addr, error),
	dial func(context.Context, string, string) (net.Conn, error),
) func(context.Context, string, string) (net.Conn, error) {
	if resolve == nil {
		resolve = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}
	}
	if dial == nil {
		dial = (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, ErrOIDCUnavailable
		}
		if isDisallowedOIDCHost(host) {
			return nil, ErrOIDCUnavailable
		}
		var ips []netip.Addr
		if ip, parseErr := netip.ParseAddr(strings.TrimSpace(host)); parseErr == nil {
			ips = []netip.Addr{ip}
		} else {
			ips, err = resolve(ctx, host)
			if err != nil {
				return nil, err
			}
			if len(ips) == 0 || len(ips) > 64 {
				return nil, ErrOIDCUnavailable
			}
		}
		allowed := make([]netip.Addr, 0, len(ips))
		for _, ip := range ips {
			if isDisallowedOIDCIP(ip) {
				return nil, ErrOIDCUnavailable
			}
			allowed = append(allowed, ip.Unmap())
		}
		var lastErr error
		for _, ip := range allowed {
			conn, dialErr := dial(ctx, network, net.JoinHostPort(ip.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
		}
		return nil, lastErr
	}
}

// 后端只请求配置/发现文档中声明的端点，避免重定向转发授权码与客户端凭据。
// 浏览器到身份平台的授权跳转不经过此客户端。
func newOIDCHTTPClient() *http.Client {
	return newOIDCHTTPClientWithHooks(nil, nil)
}

func newOIDCHTTPClientWithHooks(
	resolve func(context.Context, string) ([]netip.Addr, error),
	dial func(context.Context, string, string) (net.Conn, error),
) *http.Client {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok || base == nil {
		base = &http.Transport{}
	}
	transport := base.Clone()
	transport.Proxy = http.ProxyFromEnvironment
	if transport.TLSClientConfig == nil {
		transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	} else {
		tlsCfg := transport.TLSClientConfig.Clone()
		if tlsCfg.MinVersion < tls.VersionTLS12 {
			tlsCfg.MinVersion = tls.VersionTLS12
		}
		transport.TLSClientConfig = tlsCfg
	}
	transport.DialContext = newOIDCDialContext(resolve, dial)
	return &http.Client{
		Timeout:   15 * time.Second,
		Transport: transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func validOIDCURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	host := u.Hostname()
	if isDisallowedOIDCHost(host) {
		return false
	}
	if ip, parseErr := netip.ParseAddr(host); parseErr == nil && isDisallowedOIDCIP(ip) {
		return false
	}
	return u.Scheme == "https" || (u.Scheme == "http" && (host == "localhost" || host == "127.0.0.1" || host == "::1"))
}
func validOIDCEndpointURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	u.RawQuery = ""
	return validOIDCURL(u.String())
}

func validateOIDCMetadata(p *oidc.Provider, method string) error {
	ep := p.Endpoint()
	if !validOIDCEndpointURL(ep.AuthURL) || !validOIDCEndpointURL(ep.TokenURL) {
		return ErrIdentityProviderInvalid
	}
	var metadata struct {
		JWKS          string   `json:"jwks_uri"`
		Methods       []string `json:"token_endpoint_auth_methods_supported"`
		ResponseTypes []string `json:"response_types_supported"`
		PKCEMethods   []string `json:"code_challenge_methods_supported"`
	}
	if err := p.Claims(&metadata); err != nil {
		return ErrIdentityProviderInvalid
	}
	if !validOIDCEndpointURL(metadata.JWKS) || !slices.Contains(metadata.ResponseTypes, "code") {
		return ErrIdentityProviderInvalid
	}
	// 部分身份平台不公布 PKCE 能力；公布时必须包含本应用使用的 S256。
	if metadata.PKCEMethods != nil && !slices.Contains(metadata.PKCEMethods, "S256") {
		return ErrIdentityProviderInvalid
	}
	// OIDC Discovery defaults an omitted authentication-method list to Basic.
	if len(metadata.Methods) == 0 {
		metadata.Methods = []string{"client_secret_basic"}
	}
	if !slices.Contains(metadata.Methods, method) {
		return ErrIdentityProviderInvalid
	}
	return nil
}
func (s *OIDCService) providerCipher() (cipher.AEAD, error) {
	if s == nil || s.auth == nil || len(s.auth.jwtSecret) == 0 {
		return nil, ErrOIDCUnavailable
	}
	// 既有部署主密钥派生独立用途密钥；不保存明文客户端凭据。
	sum := sha256.Sum256(append([]byte("tier0:identity-provider:v1:"), s.auth.jwtSecret...))
	block, err := aes.NewCipher(sum[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}
func (s *OIDCService) encryptProviderSecret(id, plain string) (string, error) {
	a, err := s.providerCipher()
	if err != nil {
		return "", err
	}
	nonce := make([]byte, a.NonceSize())
	if _, err = rand.Read(nonce); err != nil {
		return "", err
	}
	return base64.RawStdEncoding.EncodeToString(a.Seal(nonce, nonce, []byte(plain), []byte(id))), nil
}
func (s *OIDCService) decryptProviderSecret(id, encoded string) (string, error) {
	a, err := s.providerCipher()
	if err != nil {
		return "", err
	}
	raw, err := base64.RawStdEncoding.DecodeString(encoded)
	if err != nil || len(raw) < a.NonceSize() {
		return "", ErrOIDCUnavailable
	}
	plain, err := a.Open(nil, raw[:a.NonceSize()], raw[a.NonceSize():], []byte(id))
	if err != nil {
		return "", ErrOIDCUnavailable
	}
	return string(plain), nil
}
