package appinstall

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sync"
	"testing"

	"backend/internal/domain/asset"
	"backend/internal/repo"
	"github.com/stretchr/testify/require"
)

func TestKioskManagementPreviewAndConfigurationUpdate(t *testing.T) {
	m, ctx, store, appID := activationTestManagement(t)
	m.installLocks = map[string]*sync.Mutex{}
	assets, err := asset.New(ctx, asset.Config{FileRoot: t.TempDir()})
	require.NoError(t, err)
	m.assets = assets
	installations := repo.NewAppInstallationRepo(ctx)
	row, err := installations.Get(ctx, appID)
	require.NoError(t, err)
	installed, err := m.installedBundle(row)
	require.NoError(t, err)
	require.Nil(t, installed.Kiosk)

	preview := func(declaration string) (Bundle, error) {
		t.Helper()
		files := map[string]string{
			"meta.json":    `{"name":"Monitor","runtime":{"entry":"server.mjs"}}`,
			"package.json": fmt.Sprintf(`{"name":%q}`, installed.PackageName),
			"server.mjs":   "",
		}
		if declaration != "" {
			files["kiosk.json"] = declaration
		}
		raw, err := os.ReadFile(writeBundleZip(t, files))
		require.NoError(t, err)
		item, err := assets.UploadContent(ctx, asset.UploadContentCommand{
			FileName: "monitor.zip", ContentType: "application/zip", Size: int64(len(raw)), UserID: 1, Reader: bytes.NewReader(raw),
		})
		require.NoError(t, err)
		return m.Preview(ctx, item["filePath"].(string))
	}

	_, err = preview(`{"schemaVersion":1,"views":[]}`)
	var invalid *requestError
	require.ErrorAs(t, err, &invalid)
	require.Equal(t, http.StatusBadRequest, invalid.HTTPStatus())
	require.ErrorContains(t, err, "kiosk.json")

	added, err := preview(`{"schemaVersion":1,"views":[
		{"key":"line","name":"产线总览","description":"实时监控","entryPath":"/display","readPaths":["/events"]}
	]}`)
	require.NoError(t, err)
	require.NotNil(t, added.ExistingApp)
	require.Equal(t, appID, added.ExistingApp.AppID)
	require.Equal(t, &BundleKiosk{SchemaVersion: 1, Views: []KioskView{
		{Key: "line", Name: "产线总览", Description: "实时监控", EntryPath: "/display", ReadPaths: []string{"/events"}},
	}}, added.Kiosk)

	// Seed a stopped release with this declaration. Subsequent previews must
	// describe the proposed package without changing the committed view.
	installed.Kiosk = added.Kiosk
	manifest, err := json.Marshal(installed)
	require.NoError(t, err)
	require.NoError(t, store.DB().Model(&repo.AppInstallation{}).Where("app_id=?", appID).Updates(map[string]any{
		"manifest": manifest, "desired_state": "stopped", "status": "stopped",
	}).Error)
	modified, err := preview(`{"schemaVersion":1,"views":[{"key":"line","entryPath":"/display","readPaths":["/next"]}]}`)
	require.NoError(t, err)
	require.NotNil(t, modified.ExistingApp)
	require.Equal(t, appID, modified.ExistingApp.AppID)
	require.Equal(t, &BundleKiosk{SchemaVersion: 1, Views: []KioskView{
		{Key: "line", EntryPath: "/display", ReadPaths: []string{"/next"}},
	}}, modified.Kiosk)
	removed, err := preview("")
	require.NoError(t, err)
	require.NotNil(t, removed.ExistingApp)
	require.Equal(t, appID, removed.ExistingApp.AppID)
	require.Nil(t, removed.Kiosk)

	value := "metric"
	result, err := m.UpdateConfiguration(ctx, appID, row.Revision, []EnvironmentVariable{
		{Key: "DISPLAY_UNITS", Scope: "runtime", Value: &value},
	})
	require.NoError(t, err)
	require.Equal(t, true, result["changed"])
	saved, err := installations.Get(ctx, appID)
	require.NoError(t, err)
	require.Equal(t, row.Revision+1, saved.Revision)
	updated, err := m.installedBundle(saved)
	require.NoError(t, err)
	require.Equal(t, added.Kiosk, updated.Kiosk)
	require.NoError(t, m.runtime.loadConfiguration(&updated, appID))
	require.Equal(t, value, updated.Configuration.EnvironmentValues("runtime")["DISPLAY_UNITS"])
}
