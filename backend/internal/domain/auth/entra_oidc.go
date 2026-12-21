package auth

import (
	"context"
	"strings"

	"backend/internal/repo"
	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/google/uuid"
)

const (
	entraPublicBase           = "https://login.microsoftonline.com/"
	entraCommonIssuer         = entraPublicBase + "common/v2.0"
	entraCommonIssuerTemplate = entraPublicBase + "{tenantid}/v2.0"
)

// Entra publishes a template only at its tenant-independent discovery endpoint.
// This provider supplies OAuth endpoints; ID tokens use tenant-specific discovery.
func discoverOIDCProvider(ctx context.Context, issuer string) (*oidc.Provider, error) {
	if issuer != entraCommonIssuer {
		return oidc.NewProvider(ctx, issuer)
	}
	provider, err := oidc.NewProvider(oidc.InsecureIssuerURLContext(ctx, entraCommonIssuerTemplate), issuer)
	if err != nil {
		return nil, err
	}
	var metadata struct {
		Issuer string `json:"issuer"`
	}
	if provider.Claims(&metadata) != nil || metadata.Issuer != entraCommonIssuerTemplate {
		return nil, ErrIdentityProviderInvalid
	}
	return provider, nil
}

func entraTenantFromIssuer(issuer string) string {
	tenant, ok := strings.CutPrefix(issuer, entraPublicBase)
	if !ok {
		return ""
	}
	tenant, ok = strings.CutSuffix(tenant, "/v2.0")
	id, err := uuid.Parse(tenant)
	if !ok || err != nil || id == uuid.Nil || !strings.EqualFold(id.String(), tenant) {
		return ""
	}
	return tenant
}

func oidcPendingIssuerMatches(configured, issued string) bool {
	if configured == entraCommonIssuer {
		return entraTenantFromIssuer(issued) != ""
	}
	return configured == issued
}

func verifyOIDCIDToken(ctx context.Context, row repo.IdentityProvider, provider *oidc.Provider, raw string) (*oidc.IDToken, error) {
	expected := row.Issuer
	if expected == entraCommonIssuer {
		// An unverified GUID only selects a tenant on Microsoft's pinned host.
		tenant, err := microsoftTenantIDHint(raw)
		if err != nil {
			return nil, ErrOIDCIdentityInvalid
		}
		expected = microsoftTenantIssuer(tenant)
		provider, err = oidc.NewProvider(ctx, expected)
		if err != nil {
			return nil, err
		}
		if err := validateOIDCMetadata(provider, row.AuthMethod); err != nil {
			return nil, err
		}
	}
	token, err := provider.Verifier(&oidc.Config{ClientID: row.ClientID}).Verify(ctx, raw)
	if err != nil {
		return nil, err
	}
	if token.Issuer != expected {
		return nil, ErrOIDCIdentityInvalid
	}
	if tenant := entraTenantFromIssuer(expected); tenant != "" {
		var claims struct {
			TenantID string `json:"tid"`
		}
		if token.Claims(&claims) != nil || !strings.EqualFold(claims.TenantID, tenant) {
			return nil, ErrOIDCIdentityInvalid
		}
	}
	return token, nil
}
