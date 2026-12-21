package identityprovider

// 验证身份源Test的正常路径及异常边界。
import (
	"backend/internal/types"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestIdentityProviderTest(t *testing.T) {
	c, ctx, req := providerEnv(t)
	id := createProvider(t, c, ctx, req)
	resp, err := NewIdentityProviderTestLogic(ctx, c).IdentityProviderTest(&types.IdentityProviderPathReq{Provider: id})
	require.NoError(t, err)
	require.Equal(t, true, resp.Data.(map[string]any)["discoveryValid"])
	_, err = NewIdentityProviderTestLogic(ctx, c).IdentityProviderTest(&types.IdentityProviderPathReq{Provider: "missing"})
	require.Error(t, err)
}
