package identityprovider

// 验证身份源Create的正常路径及异常边界。
import (
	"github.com/stretchr/testify/require"
	"testing"
)

func TestIdentityProviderCreate(t *testing.T) {
	c, ctx, req := providerEnv(t)
	req.Name = ""
	_, err := NewIdentityProviderCreateLogic(ctx, c).IdentityProviderCreate(req)
	require.Error(t, err)
	req.Name = "Company"
	id := createProvider(t, c, ctx, req)
	require.NotEmpty(t, id)
}
