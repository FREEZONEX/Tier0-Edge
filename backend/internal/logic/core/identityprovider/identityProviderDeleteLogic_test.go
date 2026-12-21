package identityprovider

// 验证身份源Delete的正常路径及异常边界。
import (
	"backend/internal/types"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestIdentityProviderDelete(t *testing.T) {
	c, ctx, req := providerEnv(t)
	id := createProvider(t, c, ctx, req)
	_, err := NewIdentityProviderDeleteLogic(ctx, c).IdentityProviderDelete(&types.IdentityProviderPathReq{Provider: id})
	require.NoError(t, err)
	require.False(t, c.App.OIDC.LoginEnabled(ctx, id))
}
