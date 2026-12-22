package appinstall

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"os"
	"strconv"
	"testing"

	"backend/internal/contextx"
	"backend/internal/domain/asset"
	"backend/internal/domain/unsmeta"
	"backend/internal/domain/unsv2"
	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func activationTestManagement(t *testing.T) (*Management, context.Context, *repo.Store, string) {
	t.Setenv("TIER0_RUNTIME_MODE", "native")
	t.Helper()
	store, _ := testkit.NewTestDB(t)
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{
		AuthType: "session", UserID: 1,
		ResourceKeys: map[string]struct{}{"uns.app.manage": {}, "uns.read": {}, "uns.write": {}},
	})
	root := t.TempDir()
	management := &Management{
		root:    root,
		runtime: &Service{options: Options{Root: root, ConfigurationKey: "task036-activation-postgresql-key", Repository: repo.NewAppInstallationRepo(ctx)}},
		uns:     unsv2.New(unsmeta.New(), nil),
	}
	appID := uuid.NewString()
	require.NoError(t, management.provisionDefinition(ctx, InstallRequest{AppID: appID}, Bundle{Name: "Original"}))
	configuration := &DeploymentConfiguration{Name: "Original", Environment: []EnvironmentVariable{}, Volumes: []Volume{}}
	ref, err := management.runtime.saveConfiguration(appID, configuration)
	require.NoError(t, err)
	manifest, err := json.Marshal(Bundle{Name: "Original", PackageName: "task036-test-app", ConfigurationRef: ref})
	require.NoError(t, err)
	require.NoError(t, store.DB().Create(&repo.AppInstallation{
		AppID: appID, ReleaseID: uuid.NewString(), Manifest: manifest,
		Name: "Original", Revision: 4, DesiredState: "running", Status: "running", Stage: "ready",
	}).Error)
	return management, ctx, store, appID
}

func activationAppHeader(t *testing.T, ctx context.Context, appID string) commonAppHeader {
	t.Helper()
	row, err := repo.NewUnsMetaRepo(ctx).Get(ctx, appID, false, "app")
	require.NoError(t, err)
	var header commonAppHeader
	require.NoError(t, json.Unmarshal(row.Data, &header))
	return header
}

func TestAppConfigurationActivationRecovery(t *testing.T) {
	for _, scenario := range []string{"uncommitted", "committed", "later-manual-edit"} {
		t.Run(scenario, func(t *testing.T) {
			management, ctx, store, appID := activationTestManagement(t)
			configuration := &DeploymentConfiguration{Name: "Updated", Description: "Candidate metadata", Environment: []EnvironmentVariable{}, Volumes: []Volume{}}
			undo, complete, err := management.activateConfiguration(ctx, appID, configuration)
			require.NoError(t, err)
			require.NotNil(t, undo)
			require.NotNil(t, complete)
			require.Equal(t, "Updated", activationAppHeader(t, ctx, appID).Name)
			expected := "Original"
			switch scenario {
			case "committed":
				ref, err := management.runtime.saveConfiguration(appID, configuration)
				require.NoError(t, err)
				manifest, err := json.Marshal(Bundle{Name: "Original", PackageName: "task036-test-app", ConfigurationRef: ref})
				require.NoError(t, err)
				require.NoError(t, store.DB().Model(&repo.AppInstallation{}).Where("app_id=?", appID).Updates(map[string]any{
					"revision": 5, "release_id": uuid.NewString(), "manifest": manifest, "name": "Updated",
				}).Error)
				expected = "Updated"
			case "later-manual-edit":
				require.NoError(t, management.applyConfigurationDetails(ctx, appID, &DeploymentConfiguration{Name: "Manual"}))
				expected = "Manual"
			}
			// A new manager has no installer's live session, exactly as at startup.
			restarted := &Management{root: management.root, runtime: management.runtime, uns: management.uns}
			require.NoError(t, restarted.recoverActivations(context.Background()))
			require.Equal(t, expected, activationAppHeader(t, ctx, appID).Name)
			filename, err := management.activationPath(appID)
			require.NoError(t, err)
			_, err = os.Stat(filename)
			require.True(t, os.IsNotExist(err))
		})
	}
}

func TestAppConfigurationActivationWriteFailure(t *testing.T) {
	management, ctx, store, appID := activationTestManagement(t)
	require.NoError(t, store.UnsDB().Exec(`CREATE FUNCTION task036_reject_header() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NEW.data->>'name' = 'Rejected' THEN RAISE EXCEPTION 'header rejection fixture'; END IF;
 RETURN NEW;
END $$`).Error)
	require.NoError(t, store.UnsDB().Exec(`CREATE TRIGGER task036_reject_header BEFORE UPDATE ON uns_meta FOR EACH ROW EXECUTE FUNCTION task036_reject_header()`).Error)
	_, _, err := management.activateConfiguration(ctx, appID, &DeploymentConfiguration{Name: "Rejected"})
	require.Error(t, err)
	require.Equal(t, "Original", activationAppHeader(t, ctx, appID).Name)
	current, err := repo.NewAppInstallationRepo(ctx).Get(ctx, appID)
	require.NoError(t, err)
	require.EqualValues(t, 4, current.Revision)
	filename, err := management.activationPath(appID)
	require.NoError(t, err)
	_, err = os.Stat(filename)
	require.True(t, os.IsNotExist(err))
}

func TestAppMediaAssetBindingAndRead(t *testing.T) {
	management, ctx, store, appID := activationTestManagement(t)
	assets, err := asset.New(ctx, asset.Config{Driver: "local", FileRoot: t.TempDir()})
	require.NoError(t, err)
	management.assets = assets
	var imageBytes bytes.Buffer
	require.NoError(t, png.Encode(&imageBytes, image.NewRGBA(image.Rect(0, 0, 2, 2))))
	uploaded, err := assets.UploadContent(ctx, asset.UploadContentCommand{
		// The claimed MIME is untrusted. App-scoped serving must use the bytes.
		FileName: "app-icon.png", ContentType: "text/html", Size: int64(imageBytes.Len()),
		Reader: bytes.NewReader(imageBytes.Bytes()), UserID: 1,
	})
	require.NoError(t, err)
	assetID, ok := uploaded["filePath"].(string)
	require.True(t, ok)
	configuration := &DeploymentConfiguration{Name: "Original", IconAssetID: assetID, Environment: []EnvironmentVariable{}, Volumes: []Volume{}}
	otherUser := contextx.WithSubject(ctx, contextx.Subject{AuthType: "session", UserID: 2})
	require.Error(t, management.validateConfigurationAssets(otherUser, appID, configuration, nil))
	require.NoError(t, management.validateConfigurationAssets(ctx, appID, configuration, nil))
	require.NoError(t, management.validateConfigurationAssets(ctx, appID, configuration, nil))
	numeric, err := strconv.ParseInt(assetID, 10, 64)
	require.NoError(t, err)
	ownerType, err := appMediaOwnerType(appID)
	require.NoError(t, err)
	bound, err := repo.NewAssetRepo(ctx).GetAssetFileByOwner(ctx, numeric, ownerType, 0)
	require.NoError(t, err)
	require.Equal(t, numeric, bound.ID)
	var bindings int64
	require.NoError(t, store.DB().Table("asset_binding").Where("asset_id=? AND owner_type=? AND owner_id=0 AND deleted_time=0", numeric, ownerType).Count(&bindings).Error)
	require.EqualValues(t, 1, bindings)
	ref, err := management.runtime.saveConfiguration(appID, configuration)
	require.NoError(t, err)
	manifest, err := json.Marshal(Bundle{Name: "Original", PackageName: "task036-test-app", ConfigurationRef: ref})
	require.NoError(t, err)
	require.NoError(t, store.DB().Model(&repo.AppInstallation{}).Where("app_id=?", appID).Update("manifest", manifest).Error)
	file, reader, meta, err := management.OpenMedia(ctx, appID, "icon")
	require.NoError(t, err)
	defer reader.Close()
	content, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.Equal(t, imageBytes.Bytes(), content)
	require.Equal(t, numeric, file.ID)
	require.Equal(t, "image/png", meta.ContentType)
	_, _, _, err = management.OpenMedia(ctx, appID, "arbitrary-file")
	require.Error(t, err)
}
