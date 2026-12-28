package appinstall

import (
	"encoding/json"
	"sync"
	"testing"

	"backend/internal/repo"

	"github.com/stretchr/testify/require"
)

func TestUpdateConfigurationSharedBothVariableNoOpThenSplitOnChange(t *testing.T) {
	management, ctx, store, appID := activationTestManagement(t)
	management.installLocks = map[string]*sync.Mutex{}
	require.NoError(t, store.DB().Model(&repo.AppInstallation{}).Where("app_id=?", appID).
		Updates(map[string]any{"desired_state": "stopped", "status": "stopped"}).Error)

	both, build, runtimeValue := "M", "K", "A"
	configuration := &DeploymentConfiguration{Name: "Original", Environment: []EnvironmentVariable{
		{Key: "QA_BOTH", Scope: "both", Value: &both},
		{Key: "QA_BUILD", Scope: "build", Value: &build},
		{Key: "QA_VALUE", Scope: "runtime", Value: &runtimeValue},
	}}
	ref, err := management.runtime.saveConfiguration(appID, configuration)
	require.NoError(t, err)
	manifest, err := json.Marshal(Bundle{Name: "Original", PackageName: "task036-test-app", ConfigurationRef: ref})
	require.NoError(t, err)
	require.NoError(t, store.DB().Model(&repo.AppInstallation{}).Where("app_id=?", appID).Update("manifest", manifest).Error)

	unchanged, err := management.UpdateConfiguration(ctx, appID, 4, []EnvironmentVariable{
		{Key: "QA_BOTH", Scope: "runtime", Value: &both},
		{Key: "QA_VALUE", Scope: "runtime", Value: &runtimeValue},
	})
	require.NoError(t, err)
	require.Equal(t, false, unchanged["changed"])
	require.Equal(t, false, unchanged["restarted"])
	require.EqualValues(t, 4, unchanged["revision"])
	row, err := repo.NewAppInstallationRepo(ctx).Get(ctx, appID)
	require.NoError(t, err)
	bundle, err := management.installedBundle(row)
	require.NoError(t, err)
	require.NoError(t, management.runtime.loadConfiguration(&bundle, appID))
	require.Equal(t, both, bundle.Configuration.EnvironmentValues("build")["QA_BOTH"])
	require.Equal(t, both, bundle.Configuration.EnvironmentValues("runtime")["QA_BOTH"])
	require.Equal(t, build, bundle.Configuration.EnvironmentValues("build")["QA_BUILD"])
	require.Equal(t, runtimeValue, bundle.Configuration.EnvironmentValues("runtime")["QA_VALUE"])
	foundBoth := false
	for _, variable := range bundle.Configuration.Environment {
		if variable.Key == "QA_BOTH" {
			foundBoth = true
			require.Equal(t, "both", variable.Scope)
		}
	}
	require.True(t, foundBoth)

	next := "N"
	changed, err := management.UpdateConfiguration(ctx, appID, 4, []EnvironmentVariable{
		{Key: "QA_BOTH", Scope: "runtime", Value: &next},
		{Key: "QA_VALUE", Scope: "runtime", Value: &runtimeValue},
	})
	require.NoError(t, err)
	require.Equal(t, true, changed["changed"])
	require.EqualValues(t, 5, changed["revision"])
	row, err = repo.NewAppInstallationRepo(ctx).Get(ctx, appID)
	require.NoError(t, err)
	bundle, err = management.installedBundle(row)
	require.NoError(t, err)
	require.NoError(t, management.runtime.loadConfiguration(&bundle, appID))
	require.Equal(t, both, bundle.Configuration.EnvironmentValues("build")["QA_BOTH"])
	require.Equal(t, next, bundle.Configuration.EnvironmentValues("runtime")["QA_BOTH"])
	require.Equal(t, build, bundle.Configuration.EnvironmentValues("build")["QA_BUILD"])
	require.Equal(t, runtimeValue, bundle.Configuration.EnvironmentValues("runtime")["QA_VALUE"])
}
