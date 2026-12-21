package auth

// 测试 Entra common 发现、租户签发的 ID Token 和首次绑定允许的 issuer。
// 使用本地签名/JWKS，检查错误的租户、签名、受众与单租户隔离。
import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/testkit/oidctest"
	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
)

type entraTestTransport func(*http.Request) (*http.Response, error)

func (f entraTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestOIDCProtocolEntraCommon(t *testing.T) {
	const company = "95d40386-56bb-4cff-90bc-4671871ac470"
	const personal = "9188040d-6c67-4c5b-b112-36a304b66dad"
	idp := oidctest.New(t)
	otherKey := oidctest.New(t).Key
	companyIssuer := microsoftTenantIssuer(company)
	personalIssuer := microsoftTenantIssuer(personal)
	discovery := map[string]string{
		entraCommonIssuer: entraCommonIssuerTemplate,
		companyIssuer:     companyIssuer,
		personalIssuer:    personalIssuer,
	}
	ctx := oidc.ClientContext(context.Background(), &http.Client{Transport: entraTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() == idp.URL+"/keys" {
			return http.DefaultTransport.RoundTrip(r)
		}
		authority, ok := strings.CutSuffix(r.URL.String(), "/.well-known/openid-configuration")
		issuer, known := discovery[authority]
		if !ok || !known {
			t.Errorf("unexpected request to %s", r.URL)
			return nil, fmt.Errorf("unexpected discovery endpoint")
		}
		doc, err := json.Marshal(map[string]any{
			"issuer": issuer, "jwks_uri": idp.URL + "/keys",
			"authorization_endpoint": authority + "/authorize", "token_endpoint": authority + "/token",
			"response_types_supported": []string{"code"}, "token_endpoint_auth_methods_supported": []string{"client_secret_post"},
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
		require.NoError(t, err)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(doc)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
	})})
	for _, tc := range []struct {
		name, configured, issued, tenant, audience string
		wrongKey, allowed                          bool
	}{
		{"work account", entraCommonIssuer, companyIssuer, company, idp.ClientID, false, true},
		{"personal account", entraCommonIssuer, personalIssuer, personal, idp.ClientID, false, true},
		{"common mismatched tenant", entraCommonIssuer, companyIssuer, personal, idp.ClientID, false, false},
		{"common foreign issuer", entraCommonIssuer, "https://sso.example/v2.0", company, idp.ClientID, false, false},
		{"common unexpected tid format", entraCommonIssuer, companyIssuer, "invalid", idp.ClientID, false, false},
		{"common wrong audience", entraCommonIssuer, companyIssuer, company, "other-client", false, false},
		{"common wrong signature", entraCommonIssuer, companyIssuer, company, idp.ClientID, true, false},
		{"fixed tenant", companyIssuer, companyIssuer, company, idp.ClientID, false, true},
		{"fixed does not accept other tenant", companyIssuer, personalIssuer, personal, idp.ClientID, false, false},
		{"fixed requires matching signed tid", companyIssuer, companyIssuer, personal, idp.ClientID, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := repo.IdentityProvider{Issuer: tc.configured, ClientID: idp.ClientID, AuthMethod: "client_secret_post"}
			provider, err := discoverOIDCProvider(ctx, source.Issuer)
			require.NoError(t, err)
			token := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
				"iss": tc.issued, "tid": tc.tenant, "sub": "employee", "aud": tc.audience,
				"exp": time.Now().Add(time.Minute).Unix(), "iat": time.Now().Unix(),
			})
			token.Header["kid"] = "test-key"
			key := idp.Key
			if tc.wrongKey {
				key = otherKey
			}
			raw, err := token.SignedString(key)
			require.NoError(t, err)
			verified, err := verifyOIDCIDToken(ctx, source, provider, raw)
			if !tc.allowed {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.issued, verified.Issuer)
			require.True(t, oidcPendingIssuerMatches(source.Issuer, verified.Issuer))
		})
	}
	require.False(t, oidcPendingIssuerMatches(entraCommonIssuer, entraCommonIssuer))
	require.False(t, oidcPendingIssuerMatches(entraCommonIssuer, "https://sso.example/"+company+"/v2.0"))
	require.False(t, oidcPendingIssuerMatches(companyIssuer, personalIssuer))
	discovery[entraCommonIssuer] = companyIssuer
	_, err := discoverOIDCProvider(ctx, entraCommonIssuer)
	require.ErrorIs(t, err, ErrIdentityProviderInvalid)
	discovery[companyIssuer] = entraCommonIssuerTemplate
	_, err = discoverOIDCProvider(ctx, companyIssuer)
	require.Error(t, err)
}
