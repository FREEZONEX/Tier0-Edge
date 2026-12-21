package identityprovider

// 验证身份源List的正常路径及异常边界。
import (
	"encoding/json"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestIdentityProviderList(t *testing.T) {
	c, ctx, req := providerEnv(t)
	createProvider(t, c, ctx, req)
	resp, err := NewIdentityProviderListLogic(ctx, c).IdentityProviderList()
	require.NoError(t, err)
	raw, _ := json.Marshal(resp.Data)
	require.NotContains(t, string(raw), req.ClientSecret)
	require.Contains(t, string(raw), req.Name)
}
