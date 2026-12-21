// Package oidctest 提供仅由自动化测试使用的 OIDC 身份源。
package oidctest

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/golang-jwt/jwt/v5"
)

type Provider struct {
	*httptest.Server
	Key                      *rsa.PrivateKey
	SigningKey               *rsa.PrivateKey
	ClientID, Secret, Method string
	Claims                   map[string]any
	Redirects                map[string]string
	issuerPath               string
	authorizationPath        string
	tokenPath                string
	keysPath                 string
	accessTokenIssuer        string
	scopes                   []string
	adfs                     bool
	codeLifetime             time.Duration
	mu                       sync.Mutex
	codes                    map[string]authorizationCode
	redirectURIs             map[string]struct{}
}

type authorizationCode struct {
	parameters url.Values
	expiresAt  time.Time
}

func New(t testing.TB) *Provider {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p := &Provider{Key: key, ClientID: "tier0-test", Secret: "test-client-secret", Method: "client_secret_basic", Claims: map[string]any{}, codes: map[string]authorizationCode{}, redirectURIs: map[string]struct{}{}, codeLifetime: time.Minute, authorizationPath: "/authorize", tokenPath: "/token", keysPath: "/keys", scopes: []string{"openid", "profile", "email"}}
	p.Server = httptest.NewServer(http.HandlerFunc(p.serve))
	t.Cleanup(p.Close)
	return p
}

// NewADFS 提供 AD FS 风格端点、机密客户端认证和最小声明。
// 该协议测试夹具不能替代客户真实 AD FS 环境的联调。
// 只建模已选择的 code + S256 + openid + query 策略，不代表 AD FS 不支持其他模式或资源。
func NewADFS(t testing.TB) *Provider {
	p := New(t)
	p.adfs = true
	p.issuerPath = "/adfs"
	p.authorizationPath = "/adfs/oauth2/authorize/"
	p.tokenPath = "/adfs/oauth2/token/"
	p.keysPath = "/adfs/discovery/keys"
	p.accessTokenIssuer = p.URL + "/adfs/services/trust"
	p.Method = "client_secret_post"
	p.scopes = []string{"openid"}
	p.Claims = map[string]any{"name": nil, "email": nil, "preferred_username": nil, "upn": "adfs.employee@example.com"}
	return p
}

func (p *Provider) IssuerURL() string { return p.URL + p.issuerPath }

// RegisterRedirectURI 模拟客户端注册；严格模式只接受注册字符串的精确匹配。
func (p *Provider) RegisterRedirectURI(uri string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.redirectURIs[uri] = struct{}{}
}

// Issue 模拟用户完成 IdP 登录，保存授权码绑定的 nonce、PKCE 与回调。
func (p *Provider) Issue(authorizationURL string) (string, string) {
	u, _ := url.Parse(authorizationURL)
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	code := base64.RawURLEncoding.EncodeToString(b)
	p.mu.Lock()
	p.codes[code] = authorizationCode{parameters: u.Query(), expiresAt: time.Now().Add(p.codeLifetime)}
	p.mu.Unlock()
	return u.Query().Get("state"), code
}
func (p *Provider) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if target := p.Redirects[r.URL.Path]; target != "" {
		http.Redirect(w, r, target, http.StatusTemporaryRedirect)
		return
	}
	switch r.URL.Path {
	case p.issuerPath + "/.well-known/openid-configuration":
		metadata := map[string]any{"issuer": p.IssuerURL(), "authorization_endpoint": p.URL + p.authorizationPath, "token_endpoint": p.URL + p.tokenPath, "jwks_uri": p.URL + p.keysPath, "response_types_supported": []string{"code"}, "subject_types_supported": []string{"public"}, "id_token_signing_alg_values_supported": []string{"RS256"}, "token_endpoint_auth_methods_supported": []string{p.Method}, "scopes_supported": p.scopes}
		if p.accessTokenIssuer != "" {
			metadata["access_token_issuer"] = p.accessTokenIssuer
		}
		if p.adfs {
			// 微软 Discovery 样例的服务器能力子集；本夹具只运行上述已选择的客户端策略。
			// https://learn.microsoft.com/en-us/windows-server/identity/ad-fs/development/ad-fs-logout-openid-connect#discovery-doc
			// 该样例未声明 code_challenge_methods_supported；实际授权仍要求 S256。
			metadata["subject_types_supported"] = []string{"pairwise"}
			metadata["response_modes_supported"] = []string{"query", "fragment", "form_post"}
			metadata["grant_types_supported"] = []string{"authorization_code"}
			metadata["scopes_supported"] = []string{"openid", "profile", "email", "allatclaims"}
			metadata["token_endpoint_auth_methods_supported"] = []string{"client_secret_post", "client_secret_basic"}
			metadata["claims_supported"] = []string{"aud", "iss", "iat", "exp", "auth_time", "nonce", "at_hash", "c_hash", "sub", "upn", "unique_name", "pwd_url", "pwd_exp", "sid"}
		}
		_ = json.NewEncoder(w).Encode(metadata)
	case p.keysPath:
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &p.Key.PublicKey, KeyID: "test-key", Algorithm: "RS256", Use: "sig"}}})
	case p.authorizationPath:
		if p.adfs {
			p.authorizeADFS(w, r)
			return
		}
		if r.URL.Query().Get("client_id") != p.ClientID || r.URL.Query().Get("code_challenge_method") != "S256" {
			http.Error(w, "invalid authorization", 400)
			return
		}
		for _, scope := range strings.Fields(r.URL.Query().Get("scope")) {
			if !slices.Contains(p.scopes, scope) {
				http.Error(w, "invalid_scope", http.StatusBadRequest)
				return
			}
		}
		state, code := p.Issue(p.URL + r.URL.RequestURI())
		target, _ := url.Parse(r.URL.Query().Get("redirect_uri"))
		q := target.Query()
		q.Set("state", state)
		q.Set("code", code)
		target.RawQuery = q.Encode()
		http.Redirect(w, r, target.String(), 302)
	case p.tokenPath:
		if p.adfs {
			p.exchangeADFS(w, r)
			return
		}
		_ = r.ParseForm()
		p.mu.Lock()
		issued, ok := p.codes[r.Form.Get("code")]
		delete(p.codes, r.Form.Get("code"))
		p.mu.Unlock()
		a := issued.parameters
		client, secret := r.Form.Get("client_id"), r.Form.Get("client_secret")
		if p.Method == "client_secret_basic" {
			client, secret, _ = r.BasicAuth()
		}
		sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
		if !ok || client != p.ClientID || (p.Method != "none" && secret != p.Secret) || a.Get("code_challenge_method") != "S256" || a.Get("code_challenge") != base64.RawURLEncoding.EncodeToString(sum[:]) || r.Form.Get("redirect_uri") != a.Get("redirect_uri") {
			http.Error(w, "invalid_grant", 400)
			return
		}
		p.writeTokens(w, a)
	default:
		http.NotFound(w, r)
	}
}

func (p *Provider) authorizeADFS(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		oauthError(w, http.StatusMethodNotAllowed, "invalid_request")
		return
	}
	q := r.URL.Query()
	if duplicateParameters(q) {
		oauthError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if q.Get("client_id") != p.ClientID {
		oauthError(w, http.StatusBadRequest, "unauthorized_client")
		return
	}
	p.mu.Lock()
	_, registered := p.redirectURIs[q.Get("redirect_uri")]
	p.mu.Unlock()
	target, err := url.Parse(q.Get("redirect_uri"))
	if !registered || err != nil || target.Host == "" || (target.Scheme != "https" && target.Scheme != "http") || target.Fragment != "" || target.User != nil {
		// 永远不向未注册回调重定向，包括错误响应。
		oauthError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	// 已识别客户端和精确回调后，授权错误按 RFC 6749 4.1.2.1 返回回调并保留 state。
	reject := func(code string) {
		query := target.Query()
		query.Set("error", code)
		if state := q.Get("state"); state != "" {
			query.Set("state", state)
		}
		target.RawQuery = query.Encode()
		http.Redirect(w, r, target.String(), http.StatusFound)
	}
	if q.Get("response_type") == "" {
		reject("invalid_request")
		return
	}
	if q.Get("response_type") != "code" {
		reject("unsupported_response_type")
		return
	}
	if q.Has("resource") {
		reject("invalid_resource")
		return
	}
	if q.Has("response_mode") && q.Get("response_mode") != "query" {
		reject("invalid_request")
		return
	}
	scopes := strings.Fields(q.Get("scope"))
	if !slices.Contains(scopes, "openid") {
		reject("invalid_scope")
		return
	}
	for _, scope := range scopes {
		if !slices.Contains(p.scopes, scope) {
			reject("invalid_scope")
			return
		}
	}
	challenge := q.Get("code_challenge")
	decoded, err := base64.RawURLEncoding.DecodeString(challenge)
	if q.Get("code_challenge_method") != "S256" || err != nil || len(decoded) != sha256.Size || base64.RawURLEncoding.EncodeToString(decoded) != challenge {
		reject("invalid_request")
		return
	}
	state, code := p.Issue(p.URL + r.URL.RequestURI())
	query := target.Query()
	if state != "" {
		query.Set("state", state)
	}
	query.Set("code", code)
	target.RawQuery = query.Encode()
	http.Redirect(w, r, target.String(), http.StatusFound)
}

func (p *Provider) exchangeADFS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		oauthError(w, http.StatusMethodNotAllowed, "invalid_request")
		return
	}
	contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || contentType != "application/x-www-form-urlencoded" || r.URL.RawQuery != "" || r.ParseForm() != nil || duplicateParameters(r.PostForm) {
		oauthError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	form := r.PostForm // OAuth 参数只读 POST body，绝不采用 URL query 中的凭据。
	client, secret := form.Get("client_id"), form.Get("client_secret")
	authenticated := false
	switch p.Method {
	case "client_secret_post":
		authenticated = r.Header.Get("Authorization") == "" && client == p.ClientID && secret == p.Secret
	case "client_secret_basic":
		client, secret, authenticated = r.BasicAuth()
		// RFC 6749: Basic 客户端标识和密码先以表单编码，再用冒号连接。
		var clientErr, secretErr error
		client, clientErr = url.QueryUnescape(client)
		secret, secretErr = url.QueryUnescape(secret)
		authenticated = authenticated && clientErr == nil && secretErr == nil && !form.Has("client_id") && !form.Has("client_secret") && client == p.ClientID && secret == p.Secret
	}
	if !authenticated {
		if p.Method == "client_secret_basic" {
			w.Header().Set("WWW-Authenticate", `Basic realm="adfs"`)
		}
		oauthError(w, http.StatusUnauthorized, "invalid_client")
		return
	}
	if form.Get("grant_type") == "" || form.Get("code") == "" || form.Get("redirect_uri") == "" {
		oauthError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if form.Get("grant_type") != "authorization_code" {
		oauthError(w, http.StatusBadRequest, "unsupported_grant_type")
		return
	}
	p.mu.Lock()
	issued, ok := p.codes[form.Get("code")]
	delete(p.codes, form.Get("code")) // 授权码在认证客户端的一次换码尝试后即失效。
	p.mu.Unlock()
	a := issued.parameters
	verifier := form.Get("code_verifier")
	sum := sha256.Sum256([]byte(verifier))
	if !ok || !time.Now().Before(issued.expiresAt) || a.Get("client_id") != client || a.Get("redirect_uri") != form.Get("redirect_uri") || a.Get("code_challenge_method") != "S256" || !validVerifier(verifier) || a.Get("code_challenge") != base64.RawURLEncoding.EncodeToString(sum[:]) {
		oauthError(w, http.StatusBadRequest, "invalid_grant")
		return
	}
	p.writeTokens(w, a)
}

func duplicateParameters(values url.Values) bool {
	for _, entries := range values {
		if len(entries) != 1 {
			return true
		}
	}
	return false
}

func validVerifier(value string) bool {
	if len(value) < 43 || len(value) > 128 {
		return false
	}
	for _, c := range value {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("-._~", c)) {
			return false
		}
	}
	return true
}

func oauthError(w http.ResponseWriter, status int, code string) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code})
}

func (p *Provider) writeTokens(w http.ResponseWriter, a url.Values) {
	claims := jwt.MapClaims{"iss": p.IssuerURL(), "sub": "employee-123", "aud": p.ClientID, "iat": time.Now().Unix(), "exp": time.Now().Add(time.Minute).Unix(), "nonce": a.Get("nonce"), "name": "SSO Employee", "preferred_username": "employee", "email": "same@example.com"}
	for k, v := range p.Claims {
		if v == nil {
			delete(claims, k)
		} else {
			claims[k] = v
		}
	}
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	token.Header["kid"] = "test-key"
	signingKey := p.Key
	if p.SigningKey != nil {
		signingKey = p.SigningKey
	}
	raw, _ := token.SignedString(signingKey)
	_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "external-access-token", "token_type": "Bearer", "expires_in": 60, "id_token": raw})
}
