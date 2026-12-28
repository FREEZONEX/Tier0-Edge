package appinstall

import (
	"archive/zip"
	"bytes"
	"testing"

	"backend/internal/domain/asset"
	"github.com/stretchr/testify/require"
)

func TestSameSourceUpgradePreviewDefaultsToNewPackageName(t *testing.T) {
	management, ctx, _, appID := activationTestManagement(t)
	assets, err := asset.New(ctx, asset.Config{Driver: "local", FileRoot: t.TempDir()})
	require.NoError(t, err)
	management.assets = assets
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	for name, content := range map[string]string{
		"meta.json":    `{"name":"Updated Name","description":"Updated description","version":"2.0.0"}`,
		"package.json": `{"name":"task036-test-app","scripts":{"start":"node server.mjs"}}`,
		"server.mjs":   "console.log('test fixture');",
	} {
		entry, err := writer.Create(name)
		require.NoError(t, err)
		_, err = entry.Write([]byte(content))
		require.NoError(t, err)
	}
	require.NoError(t, writer.Close())
	uploaded, err := assets.UploadContent(ctx, asset.UploadContentCommand{
		FileName: "app.zip", ContentType: "application/zip", Size: int64(archive.Len()),
		Reader: bytes.NewReader(archive.Bytes()), UserID: 1,
	})
	require.NoError(t, err)
	fileID, ok := uploaded["filePath"].(string)
	require.True(t, ok)

	preview, err := management.Preview(ctx, fileID)
	require.NoError(t, err)
	require.NotNil(t, preview.ExistingApp)
	require.Equal(t, appID, preview.ExistingApp.AppID)
	require.NotNil(t, preview.PreviewConfiguration)
	require.Equal(t, "Updated Name", preview.PreviewConfiguration.Name)
	require.Equal(t, "Updated description", preview.PreviewConfiguration.Description)

	// The preview is read-only: the installed App keeps its old header until an
	// explicit import commits the new metadata.
	require.Equal(t, "Original", activationAppHeader(t, ctx, appID).Name)
	request := &InstallRequest{AppID: appID, FileID: fileID}
	require.NoError(t, management.prepareInstallConfiguration(ctx, request))
	require.NotEmpty(t, request.ConfigurationRef)
	configuration, err := management.runtime.configurationForRef(request.ConfigurationRef, appID)
	require.NoError(t, err)
	require.Equal(t, "Updated Name", configuration.Name)
	require.Equal(t, "Updated description", configuration.Description)
}
