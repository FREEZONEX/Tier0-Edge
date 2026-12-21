package auth

// 验证登录图标只公开管理员选择的真实图片。
import (
	"backend/internal/domain/asset"
	"bytes"
	"context"
	"github.com/stretchr/testify/require"
	"image"
	"image/png"
	"testing"
)

func TestIdentityProviderIcon(t *testing.T) {
	svc, ctx, cmd := managedOIDCSetup(t)
	files, err := asset.New(context.Background(), asset.Config{FileRoot: t.TempDir()})
	require.NoError(t, err)
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 32, 32))))
	upload := func(data []byte, user int64) int64 {
		result, err := files.UploadContent(ctx, asset.UploadContentCommand{FileName: "icon.png", ContentType: "image/png", Size: int64(len(data)), Reader: bytes.NewReader(data), UserID: user})
		require.NoError(t, err)
		return result["fileId"].(int64)
	}
	cmd.Assets, cmd.UserID = files, 1
	cmd.IconFileID = upload([]byte("<svg onload='alert(1)'></svg>"), 1)
	_, err = svc.SaveIdentityProvider(ctx, cmd)
	require.ErrorIs(t, err, ErrIdentityProviderInvalid)
	cmd.IconFileID = upload(buf.Bytes(), 2)
	_, err = svc.SaveIdentityProvider(ctx, cmd)
	require.ErrorIs(t, err, ErrIdentityProviderInvalid)
	cmd.IconFileID = upload(buf.Bytes(), 1)
	result, err := svc.SaveIdentityProvider(ctx, cmd)
	require.NoError(t, err)
	cmd.ID = result["provider"].(map[string]any)["id"].(string)
	data, mime, err := svc.PublicProviderIcon(ctx, cmd.ID, files)
	require.NoError(t, err)
	require.Equal(t, "image/png", mime)
	require.Equal(t, buf.Bytes(), data)
	cmd.Revision, cmd.Enabled = 1, false
	_, err = svc.SaveIdentityProvider(ctx, cmd)
	require.NoError(t, err)
	_, _, err = svc.PublicProviderIcon(ctx, cmd.ID, files)
	require.Error(t, err)
}
