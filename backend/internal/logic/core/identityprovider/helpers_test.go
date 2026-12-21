package identityprovider

// 覆盖管理逻辑的真实 PG/Redis 集成和配置错误的 HTTP 映射。
import (
	domainauth "backend/internal/domain/auth"
	respx "backend/internal/httpx"
	"backend/internal/svc"
	"backend/internal/svc/svctest"
	"backend/internal/testkit"
	"backend/internal/testkit/oidctest"
	"backend/internal/types"
	"context"
	"github.com/stretchr/testify/require"
	"testing"
)

func providerEnv(t *testing.T) (*svc.ServiceContext, context.Context, *types.IdentityProviderReq) {
	c := svctest.NewTestServiceContext(t)
	c.App.OIDC = domainauth.NewOIDCService(c.App.Auth, testkit.NewTestCache(t), true, "https://tier0.example")
	p := oidctest.New(t)
	return c, svctest.CtxWithUser(1), &types.IdentityProviderReq{Name: "Company", Issuer: p.URL, ClientId: p.ClientID, ClientSecret: p.Secret, AuthMethod: p.Method, Enabled: true}
}
func createProvider(t *testing.T, c *svc.ServiceContext, ctx context.Context, req *types.IdentityProviderReq) string {
	t.Helper()
	resp, err := NewIdentityProviderCreateLogic(ctx, c).IdentityProviderCreate(req)
	require.NoError(t, err)
	return resp.Data.(map[string]any)["provider"].(map[string]any)["id"].(string)
}
func TestProviderErrorMapping(t *testing.T) {
	for err, status := range map[error]int{domainauth.ErrIdentityProviderInvalid: 400, domainauth.ErrIdentityProviderConflict: 409, domainauth.ErrOIDCUnavailable: 503} {
		var out *respx.HTTPError
		require.ErrorAs(t, providerError(err), &out)
		require.Equal(t, status, out.Status)
	}
}
