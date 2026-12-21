package identityprovider

// 验证身份源Update的正常路径及异常边界。
import (
	"github.com/stretchr/testify/require"
	"testing"
)

func TestIdentityProviderUpdate(t *testing.T) {
	c, ctx, req := providerEnv(t)
	req.Provider = createProvider(t, c, ctx, req)
	req.Revision = 1
	req.Name = "Updated"
	req.ClientSecret = ""
	resp, err := NewIdentityProviderUpdateLogic(ctx, c).IdentityProviderUpdate(req)
	require.NoError(t, err)
	require.EqualValues(t, 2, resp.Data.(map[string]any)["provider"].(map[string]any)["revision"])
	_, err = NewIdentityProviderUpdateLogic(ctx, c).IdentityProviderUpdate(req)
	require.Error(t, err)
}
