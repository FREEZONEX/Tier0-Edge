package oidctest

// 测试目标：AD FS 协议夹具的客户端注册和授权码边界，不需要数据库。
// 覆盖签名/声明、两种机密客户端认证、精确回调、作用域/PKCE、请求编码、授权码过期和并发重放。
// 失败场景验证本模拟选择的 code/query/openid 策略，不代表 AD FS 产品不支持其他协议能力。

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
)

const testVerifier = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ-._~"

func authorizationParameters(p *Provider, redirectURI string) url.Values {
	sum := sha256.Sum256([]byte(testVerifier))
	return url.Values{
		"client_id": {p.ClientID}, "redirect_uri": {redirectURI}, "response_type": {"code"},
		"scope": {"openid"}, "state": {"test-state"}, "nonce": {"test-nonce"},
		"code_challenge_method": {"S256"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])},
	}
}

func authorize(t *testing.T, p *Provider, method string, parameters url.Values) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, p.URL+p.authorizationPath+"?"+parameters.Encode(), nil)
	require.NoError(t, err)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = response.Body.Close() })
	return response
}

func issueCode(t *testing.T, p *Provider, redirectURI string) string {
	t.Helper()
	response := authorize(t, p, http.MethodGet, authorizationParameters(p, redirectURI))
	require.Equal(t, http.StatusFound, response.StatusCode)
	location, err := response.Location()
	require.NoError(t, err)
	require.Equal(t, "test-state", location.Query().Get("state"))
	code := location.Query().Get("code")
	require.NotEmpty(t, code)
	return code
}

func exchangeRequest(t *testing.T, p *Provider, code, redirectURI string, change func(url.Values)) *http.Request {
	t.Helper()
	parameters := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {redirectURI}, "code_verifier": {testVerifier}}
	if p.Method == "client_secret_post" {
		parameters.Set("client_id", p.ClientID)
		parameters.Set("client_secret", p.Secret)
	}
	if change != nil {
		change(parameters)
	}
	req, err := http.NewRequest(http.MethodPost, p.URL+p.tokenPath, strings.NewReader(parameters.Encode()))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if p.Method == "client_secret_basic" {
		req.SetBasicAuth(url.QueryEscape(p.ClientID), url.QueryEscape(p.Secret))
	}
	return req
}

func doRequest(t *testing.T, req *http.Request) *http.Response {
	t.Helper()
	response, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = response.Body.Close() })
	return response
}

func assertOAuthError(t *testing.T, response *http.Response, status int, code string) {
	t.Helper()
	require.Equal(t, status, response.StatusCode)
	require.Contains(t, response.Header.Get("Content-Type"), "application/json")
	require.Empty(t, response.Header.Get("Location"), "invalid authorization must not redirect to an untrusted address")
	var result map[string]any
	require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
	require.Equal(t, map[string]any{"error": code}, result)
}

func TestADFSDiscoveryAndCodeExchange(t *testing.T) {
	for _, method := range []string{"client_secret_post", "client_secret_basic"} {
		t.Run(method, func(t *testing.T) {
			p := NewADFS(t)
			p.Method, p.Secret = method, "fixture secret+&:%/"
			redirectURI := "http://localhost:18080/callback?tenant=example"
			p.RegisterRedirectURI(redirectURI)
			discovery, err := http.Get(p.IssuerURL() + "/.well-known/openid-configuration")
			require.NoError(t, err)
			defer discovery.Body.Close()
			var metadata map[string]any
			require.NoError(t, json.NewDecoder(discovery.Body).Decode(&metadata))
			require.Equal(t, p.IssuerURL(), metadata["issuer"])
			require.Equal(t, p.URL+"/adfs/services/trust", metadata["access_token_issuer"])
			require.Equal(t, []any{"pairwise"}, metadata["subject_types_supported"])
			require.Equal(t, []any{"authorization_code"}, metadata["grant_types_supported"])
			require.ElementsMatch(t, []any{"client_secret_post", "client_secret_basic"}, metadata["token_endpoint_auth_methods_supported"])
			require.Contains(t, metadata["claims_supported"], "upn")
			require.Contains(t, metadata["claims_supported"], "unique_name")
			require.Contains(t, metadata["scopes_supported"], "profile")
			require.NotContains(t, metadata, "code_challenge_methods_supported")
			code := issueCode(t, p, redirectURI)
			response := doRequest(t, exchangeRequest(t, p, code, redirectURI, nil))
			require.Equal(t, http.StatusOK, response.StatusCode)
			require.Equal(t, "no-store", response.Header.Get("Cache-Control"))
			var tokens map[string]any
			require.NoError(t, json.NewDecoder(response.Body).Decode(&tokens))
			claims := jwt.MapClaims{}
			_, err = jwt.ParseWithClaims(tokens["id_token"].(string), claims, func(*jwt.Token) (any, error) { return &p.Key.PublicKey, nil }, jwt.WithValidMethods([]string{"RS256"}), jwt.WithIssuer(p.IssuerURL()), jwt.WithAudience(p.ClientID))
			require.NoError(t, err)
			require.Equal(t, "test-nonce", claims["nonce"])
			require.Equal(t, "adfs.employee@example.com", claims["upn"])
			for _, claim := range []string{"sub", "iat", "exp"} {
				require.Contains(t, claims, claim)
			}
			for _, claim := range []string{"name", "email", "preferred_username"} {
				require.NotContains(t, claims, claim)
			}
			assertOAuthError(t, doRequest(t, exchangeRequest(t, p, code, redirectURI, nil)), http.StatusBadRequest, "invalid_grant")
		})
	}
}

func TestADFSRejectsInvalidAuthorization(t *testing.T) {
	p := NewADFS(t)
	redirectURI := "http://localhost:18080/callback"
	p.RegisterRedirectURI(redirectURI)
	for _, tc := range []struct {
		name, field, value, errorCode string
	}{
		{"wrongClient", "client_id", "other", "unauthorized_client"},
		{"missingRedirect", "redirect_uri", "", "invalid_request"},
		{"unregisteredRedirect", "redirect_uri", "https://unregistered.example/callback", "invalid_request"},
		{"differentPath", "redirect_uri", redirectURI + "/", "invalid_request"},
		{"differentQuery", "redirect_uri", redirectURI + "?extra=value", "invalid_request"},
		{"responseType", "response_type", "id_token", "unsupported_response_type"},
		{"missingResponseType", "response_type", "", "invalid_request"},
		{"missingOpenid", "scope", "", "invalid_scope"},
		{"scopeNotGrantedToClient", "scope", "openid profile", "invalid_scope"},
		{"unknownScope", "scope", "openid unknown", "invalid_scope"},
		{"plainPKCE", "code_challenge_method", "plain", "invalid_request"},
		{"missingChallenge", "code_challenge", "", "invalid_request"},
		{"invalidChallenge", "code_challenge", "not-a-sha256-challenge", "invalid_request"},
		{"nonQueryPolicy", "response_mode", "form_post", "invalid_request"},
		{"unmodeledResource", "resource", "urn:example:resource", "invalid_resource"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := authorizationParameters(p, redirectURI)
			q.Set(tc.field, tc.value)
			response := authorize(t, p, http.MethodGet, q)
			if tc.field == "client_id" || tc.field == "redirect_uri" {
				assertOAuthError(t, response, http.StatusBadRequest, tc.errorCode)
				return
			}
			// 已注册回调上的授权错误必须返回原 state，供客户端拒绝登录并关联原请求。
			require.Equal(t, http.StatusFound, response.StatusCode)
			location, err := response.Location()
			require.NoError(t, err)
			require.Equal(t, tc.errorCode, location.Query().Get("error"))
			require.Equal(t, "test-state", location.Query().Get("state"))
			require.Empty(t, location.Query().Get("code"))
			location.RawQuery = ""
			require.Equal(t, redirectURI, location.String())
		})
	}
	q := authorizationParameters(p, redirectURI)
	assertOAuthError(t, authorize(t, p, http.MethodPost, q), http.StatusMethodNotAllowed, "invalid_request")
	q.Add("client_id", p.ClientID)
	assertOAuthError(t, authorize(t, p, http.MethodGet, q), http.StatusBadRequest, "invalid_request")
	// state/nonce 属于调用方安全策略；不把它们误建模为 AD FS 授权码端点的必填字段。
	q = authorizationParameters(p, redirectURI)
	q.Del("state")
	q.Del("nonce")
	q.Set("response_mode", "query")
	require.Equal(t, http.StatusFound, authorize(t, p, http.MethodGet, q).StatusCode)
}

func TestADFSRejectsInvalidTokenRequests(t *testing.T) {
	p := NewADFS(t)
	redirectURI := "http://localhost:18080/callback"
	p.RegisterRedirectURI(redirectURI)
	for _, tc := range []struct {
		name, field, value, errorCode string
		status                        int
	}{
		{"wrongClient", "client_id", "other", "invalid_client", http.StatusUnauthorized},
		{"wrongSecret", "client_secret", "wrong", "invalid_client", http.StatusUnauthorized},
		{"missingSecret", "client_secret", "", "invalid_client", http.StatusUnauthorized},
		{"wrongGrant", "grant_type", "refresh_token", "unsupported_grant_type", http.StatusBadRequest},
		{"missingGrant", "grant_type", "", "invalid_request", http.StatusBadRequest},
		{"unknownCode", "code", "unknown", "invalid_grant", http.StatusBadRequest},
		{"missingCode", "code", "", "invalid_request", http.StatusBadRequest},
		{"differentRedirect", "redirect_uri", redirectURI + "/", "invalid_grant", http.StatusBadRequest},
		{"missingRedirect", "redirect_uri", "", "invalid_request", http.StatusBadRequest},
		{"wrongVerifier", "code_verifier", strings.Repeat("x", 64), "invalid_grant", http.StatusBadRequest},
		{"shortVerifier", "code_verifier", "short", "invalid_grant", http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code := issueCode(t, p, redirectURI)
			request := exchangeRequest(t, p, code, redirectURI, func(v url.Values) { v.Set(tc.field, tc.value) })
			assertOAuthError(t, doRequest(t, request), tc.status, tc.errorCode)
		})
	}
	for _, tc := range []struct {
		name    string
		change  func(*http.Request)
		status  int
		errCode string
	}{
		{"GET", func(r *http.Request) { r.Method = http.MethodGet }, http.StatusMethodNotAllowed, "invalid_request"},
		{"JSONBody", func(r *http.Request) { r.Header.Set("Content-Type", "application/json") }, http.StatusBadRequest, "invalid_request"},
		{"queryCredentials", func(r *http.Request) {
			r.URL.RawQuery = url.Values{"client_id": {p.ClientID}, "client_secret": {p.Secret}}.Encode()
		}, http.StatusBadRequest, "invalid_request"},
		{"bothAuthMethods", func(r *http.Request) { r.SetBasicAuth(p.ClientID, p.Secret) }, http.StatusUnauthorized, "invalid_client"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := exchangeRequest(t, p, issueCode(t, p, redirectURI), redirectURI, nil)
			tc.change(request)
			assertOAuthError(t, doRequest(t, request), tc.status, tc.errCode)
		})
	}
	code := issueCode(t, p, redirectURI)
	request := exchangeRequest(t, p, code, redirectURI, func(v url.Values) { v.Add("client_id", p.ClientID) })
	assertOAuthError(t, doRequest(t, request), http.StatusBadRequest, "invalid_request")
	// 换码必须使用当前客户端自己的授权码，不能只验证 token 请求的 client_id。
	q := authorizationParameters(p, redirectURI)
	q.Set("client_id", "another-client")
	_, code = p.Issue(p.URL + p.authorizationPath + "?" + q.Encode())
	assertOAuthError(t, doRequest(t, exchangeRequest(t, p, code, redirectURI, nil)), http.StatusBadRequest, "invalid_grant")
	p.codeLifetime = -time.Minute
	code = issueCode(t, p, redirectURI)
	assertOAuthError(t, doRequest(t, exchangeRequest(t, p, code, redirectURI, nil)), http.StatusBadRequest, "invalid_grant")
}

func TestADFSBasicAuthenticationMatchesRegisteredMethod(t *testing.T) {
	p := NewADFS(t)
	p.Method = "client_secret_basic"
	redirectURI := "http://localhost:18080/callback"
	p.RegisterRedirectURI(redirectURI)
	for _, tc := range []struct {
		name   string
		change func(*http.Request)
	}{
		{"wrongPassword", func(r *http.Request) { r.SetBasicAuth(p.ClientID, "wrong") }},
		{"missingAuthentication", func(r *http.Request) { r.Header.Del("Authorization") }},
		{"invalidEscaping", func(r *http.Request) { r.SetBasicAuth(p.ClientID, "%invalid") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := exchangeRequest(t, p, issueCode(t, p, redirectURI), redirectURI, nil)
			tc.change(r)
			response := doRequest(t, r)
			require.NotEmpty(t, response.Header.Get("WWW-Authenticate"))
			assertOAuthError(t, response, http.StatusUnauthorized, "invalid_client")
		})
	}
	r := exchangeRequest(t, p, issueCode(t, p, redirectURI), redirectURI, func(v url.Values) { v.Set("client_secret", p.Secret) })
	assertOAuthError(t, doRequest(t, r), http.StatusUnauthorized, "invalid_client")
}

func TestADFSConcurrentRegistrationAndCodeReplay(t *testing.T) {
	p := NewADFS(t)
	redirectURI := "http://localhost:18080/callback"
	p.RegisterRedirectURI(redirectURI)
	var registrations sync.WaitGroup
	registrations.Add(1)
	go func() {
		defer registrations.Done()
		for i := range 50 {
			p.RegisterRedirectURI(fmt.Sprintf("http://localhost:18080/callback/%d", i))
		}
	}()
	code := issueCode(t, p, redirectURI)
	registrations.Wait()
	requests := []*http.Request{exchangeRequest(t, p, code, redirectURI, nil), exchangeRequest(t, p, code, redirectURI, nil)}
	statuses := make(chan int, len(requests))
	start := make(chan struct{})
	for _, request := range requests {
		go func(request *http.Request) {
			<-start
			response, err := http.DefaultClient.Do(request)
			if err != nil {
				statuses <- 0
				return
			}
			_, _ = io.Copy(io.Discard, response.Body)
			_ = response.Body.Close()
			statuses <- response.StatusCode
		}(request)
	}
	close(start)
	require.ElementsMatch(t, []int{http.StatusOK, http.StatusBadRequest}, []int{<-statuses, <-statuses})
}
