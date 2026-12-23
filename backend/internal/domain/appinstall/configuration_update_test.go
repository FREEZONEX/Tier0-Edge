package appinstall

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"

	"backend/internal/repo"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestUpdateConfigurationForStoppedApp(t *testing.T) {
	management, ctx, store, appID := activationTestManagement(t)
	management.installLocks = map[string]*sync.Mutex{}
	require.NoError(t, store.DB().Model(&repo.AppInstallation{}).Where("app_id=?", appID).
		Updates(map[string]any{"desired_state": "stopped", "status": "stopped"}).Error)
	secret := "new-runtime-secret"
	result, err := management.UpdateConfiguration(ctx, appID, 4, []EnvironmentVariable{
		{Key: "TOKEN", Scope: "runtime", Secret: true, Value: &secret},
	})
	require.NoError(t, err)
	require.Equal(t, false, result["restarted"])
	require.EqualValues(t, 5, result["revision"])
	row, err := repo.NewAppInstallationRepo(ctx).Get(ctx, appID)
	require.NoError(t, err)
	require.Equal(t, "stopped", row.DesiredState)
	bundle, err := management.installedBundle(row)
	require.NoError(t, err)
	require.NoError(t, management.runtime.loadConfiguration(&bundle, appID))
	require.Equal(t, secret, bundle.Configuration.EnvironmentValues("runtime")["TOKEN"])
	unchanged, err := management.UpdateConfiguration(ctx, appID, 5, []EnvironmentVariable{
		{Key: "TOKEN", Scope: "runtime", Secret: true},
	})
	require.NoError(t, err)
	require.Equal(t, false, unchanged["changed"])
	require.EqualValues(t, 5, unchanged["revision"])
	_, err = management.UpdateConfiguration(ctx, appID, 4, nil)
	require.ErrorIs(t, err, repo.ErrConflict)
}

func TestUpdateConfigurationRestartsAndRollsBack(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is required for the native App runtime test")
	}
	management, ctx, store, appID := activationTestManagement(t)
	management.installLocks = map[string]*sync.Mutex{}
	row, err := repo.NewAppInstallationRepo(ctx).Get(ctx, appID)
	require.NoError(t, err)
	oldSecret := "old-runtime-secret"
	configuration := &DeploymentConfiguration{Name: "Original", Environment: []EnvironmentVariable{
		{Key: "TOKEN", Scope: "runtime", Secret: true, Value: &oldSecret},
	}}
	ref, err := management.runtime.saveConfiguration(appID, configuration)
	require.NoError(t, err)
	manifest, err := json.Marshal(Bundle{Name: "Original", PackageName: "runtime-test", ConfigurationRef: ref, Runtime: RuntimeManifest{Entry: "server.js", SourceDir: ".", HealthPath: "/"}})
	require.NoError(t, err)
	require.NoError(t, store.DB().Model(&repo.AppInstallation{}).Where("app_id=?", appID).Update("manifest", manifest).Error)
	require.NoError(t, os.Chmod(management.root, 0700))
	runtime, err := New(context.Background(), Options{
		Root: management.root, ConfigurationKey: "task036-activation-postgresql-key",
		Repository: repo.NewAppInstallationRepo(ctx), Validate: func(context.Context, string) error { return nil },
		Tools: Tools{Node: node},
	})
	require.NoError(t, err)
	t.Cleanup(runtime.Close)
	management.runtime = runtime
	release, err := runtime.releasePath(appID, row.ReleaseID)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(release, 0700))
	require.NoError(t, os.MkdirAll(filepath.Join(management.root, appID, "logs"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(release, "server.js"), []byte(`
if (process.env.FAIL_START === '1') process.exit(1);
require('http').createServer((_req, res) => res.end(process.env.TOKEN || '')).listen(Number(process.env.PORT), process.env.HOST);
`), 0600))
	require.NoError(t, runtime.Start(ctx, appID))
	readToken := func() string {
		port, err := runtime.Resolve(appID)
		require.NoError(t, err)
		response, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/", port))
		require.NoError(t, err)
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		return string(body)
	}
	require.Equal(t, oldSecret, readToken())

	newSecret := "new-runtime-secret"
	result, err := management.UpdateConfiguration(ctx, appID, 4, []EnvironmentVariable{
		{Key: "TOKEN", Scope: "runtime", Secret: true, Value: &newSecret},
	})
	require.NoError(t, err)
	require.Equal(t, true, result["restarted"])
	require.Equal(t, newSecret, readToken())
	configurationDir := filepath.Join(management.root, appID, "configuration")
	beforeFailure, err := os.ReadDir(configurationDir)
	require.NoError(t, err)

	fail := "1"
	_, err = management.UpdateConfiguration(ctx, appID, 5, []EnvironmentVariable{
		{Key: "TOKEN", Scope: "runtime", Secret: true},
		{Key: "FAIL_START", Scope: "runtime", Value: &fail},
	})
	require.EqualError(t, err, "App configuration update failed; previous configuration restored")
	require.Equal(t, newSecret, readToken())
	afterFailure, err := os.ReadDir(configurationDir)
	require.NoError(t, err)
	require.Len(t, afterFailure, len(beforeFailure))
	row, err = repo.NewAppInstallationRepo(ctx).Get(ctx, appID)
	require.NoError(t, err)
	require.EqualValues(t, 7, row.Revision)
	require.Equal(t, "running", row.Status)

	recoveredSecret := "recovered-runtime-secret"
	result, err = management.UpdateConfiguration(ctx, appID, row.Revision, []EnvironmentVariable{
		{Key: "TOKEN", Scope: "runtime", Secret: true, Value: &recoveredSecret},
	})
	require.NoError(t, err)
	require.Equal(t, true, result["restarted"])
	require.EqualValues(t, 8, result["revision"])
	require.Equal(t, recoveredSecret, readToken())
}

func TestUpdateConfigurationRecoversFailedApp(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is required for the native App runtime test")
	}
	management, ctx, store, appID := activationTestManagement(t)
	management.installLocks = map[string]*sync.Mutex{}
	row, err := repo.NewAppInstallationRepo(ctx).Get(ctx, appID)
	require.NoError(t, err)
	fail := "1"
	badConfiguration := &DeploymentConfiguration{Name: "Original", Environment: []EnvironmentVariable{
		{Key: "FAIL_START", Scope: "runtime", Value: &fail},
	}}
	ref, err := management.runtime.saveConfiguration(appID, badConfiguration)
	require.NoError(t, err)
	manifest, err := json.Marshal(Bundle{Name: "Original", PackageName: "runtime-test", ConfigurationRef: ref, Runtime: RuntimeManifest{Entry: "server.js", SourceDir: ".", HealthPath: "/"}})
	require.NoError(t, err)
	require.NoError(t, store.DB().Model(&repo.AppInstallation{}).Where("app_id=?", appID).Updates(map[string]any{
		"manifest": manifest, "desired_state": "running", "status": "failed", "last_error": "native App exited before becoming healthy",
	}).Error)
	require.NoError(t, os.Chmod(management.root, 0700))
	runtime, err := New(context.Background(), Options{
		Root: management.root, ConfigurationKey: "task036-activation-postgresql-key",
		Repository: repo.NewAppInstallationRepo(ctx), Validate: func(context.Context, string) error { return nil },
		Tools: Tools{Node: node},
	})
	require.NoError(t, err)
	t.Cleanup(runtime.Close)
	management.runtime = runtime
	release, err := runtime.releasePath(appID, row.ReleaseID)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(release, 0700))
	require.NoError(t, os.MkdirAll(filepath.Join(management.root, appID, "logs"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(release, "server.js"), []byte(`
if (process.env.FAIL_START === '1') process.exit(1);
require('http').createServer((_req, res) => res.end(process.env.TOKEN || '')).listen(Number(process.env.PORT), process.env.HOST);
`), 0600))

	goodSecret := "recovered-secret"
	result, err := management.UpdateConfiguration(ctx, appID, 4, []EnvironmentVariable{
		{Key: "TOKEN", Scope: "runtime", Secret: true, Value: &goodSecret},
	})
	require.NoError(t, err)
	require.Equal(t, true, result["restarted"])
	require.EqualValues(t, 5, result["revision"])
	row, err = repo.NewAppInstallationRepo(ctx).Get(ctx, appID)
	require.NoError(t, err)
	require.Equal(t, "running", row.Status)
	require.Equal(t, "running", row.DesiredState)
	require.Empty(t, row.LastError)
	port, err := runtime.Resolve(appID)
	require.NoError(t, err)
	response, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/", port))
	require.NoError(t, err)
	body, err := io.ReadAll(response.Body)
	require.NoError(t, response.Body.Close())
	require.NoError(t, err)
	require.Equal(t, goodSecret, string(body))
}

func TestConfigurationUpdateFailureReportsRollback(t *testing.T) {
	cause := errors.New("restart failed")
	require.EqualError(t, configurationUpdateFailure(cause, nil), "App configuration update failed; previous configuration restored")
	err := configurationUpdateFailure(cause, errors.New("restore failed"))
	require.EqualError(t, err, "App configuration update failed and rollback failed")
}

func TestValidateRuntimeEnvironmentUpdate(t *testing.T) {
	secret := "old-secret"
	previous := &DeploymentConfiguration{Environment: []EnvironmentVariable{
		{Key: "TOKEN", Scope: "runtime", Secret: true, Value: &secret},
	}}

	require.NoError(t, validateRuntimeEnvironmentUpdate(previous, []EnvironmentVariable{{Key: "TOKEN", Scope: "runtime", Secret: true}}))
	require.Error(t, validateRuntimeEnvironmentUpdate(previous, []EnvironmentVariable{{Key: "TOKEN", Scope: "build", Secret: true}}))
	require.Error(t, validateRuntimeEnvironmentUpdate(previous, []EnvironmentVariable{{Key: "TOKEN", Scope: "runtime", Secret: false}}))
}

func TestRuntimeUpdateRetainsBothScopeSecret(t *testing.T) {
	secret := "saved-secret"
	previous := &DeploymentConfiguration{Name: "App", Environment: []EnvironmentVariable{
		{Key: "TOKEN", Scope: "both", Secret: true, Value: &secret},
	}}
	requested := []EnvironmentVariable{{Key: "TOKEN", Scope: "runtime", Secret: true}}
	input := *previous
	input.Environment = mergeRuntimeEnvironment(previous.Environment, requested)
	updated, err := normalizeConfiguration(&input, previous)
	require.NoError(t, err)
	require.Equal(t, secret, updated.EnvironmentValues("build")["TOKEN"])
	require.Equal(t, secret, updated.EnvironmentValues("runtime")["TOKEN"])
}

func TestRuntimeUpdateRemovesBothScopeRuntimeValue(t *testing.T) {
	value := "existing"
	previous := &DeploymentConfiguration{Name: "App", Environment: []EnvironmentVariable{
		{Key: "TOKEN", Scope: "both", Value: &value},
	}}
	input := *previous
	input.Environment = mergeRuntimeEnvironment(previous.Environment, nil)
	updated, err := normalizeConfiguration(&input, previous)
	require.NoError(t, err)
	require.Equal(t, value, updated.EnvironmentValues("build")["TOKEN"])
	require.NotContains(t, updated.EnvironmentValues("runtime"), "TOKEN")
}

func TestTrackedConfigurationCleanup(t *testing.T) {
	service := &Service{options: Options{Root: t.TempDir(), ConfigurationKey: "runtime-configuration-test-key"}}
	appID := uuid.NewString()
	value := "value"
	configuration := &DeploymentConfiguration{Name: "App", Environment: []EnvironmentVariable{{Key: "TOKEN", Scope: "runtime", Secret: true, Value: &value}}}

	ref, created, err := service.saveConfigurationTracked(appID, configuration)
	require.NoError(t, err)
	require.True(t, created)
	_, created, err = service.saveConfigurationTracked(appID, configuration)
	require.NoError(t, err)
	require.False(t, created)
	require.NoError(t, service.removeConfiguration(appID, ref))
	name, err := service.configurationPath(appID, ref)
	require.NoError(t, err)
	_, err = os.Stat(name)
	require.True(t, os.IsNotExist(err))
}

func TestMergeRuntimeEnvironmentPreservesBuildValues(t *testing.T) {
	build := "build-value"
	both := "old-runtime"
	newRuntime := "new-runtime"
	merged := mergeRuntimeEnvironment([]EnvironmentVariable{
		{Key: "BUILD_ONLY", Scope: "build", Value: &build},
		{Key: "BOTH", Scope: "both", Value: &both},
		{Key: "REMOVED", Scope: "runtime", Value: &both},
	}, []EnvironmentVariable{
		{Key: "BOTH", Scope: "runtime", Value: &newRuntime},
	})

	require.Len(t, merged, 3)
	require.Equal(t, EnvironmentVariable{Key: "BUILD_ONLY", Scope: "build", Value: &build}, merged[0])
	require.Equal(t, EnvironmentVariable{Key: "BOTH", Scope: "build", Value: &both}, merged[1])
	require.Equal(t, EnvironmentVariable{Key: "BOTH", Scope: "runtime", Value: &newRuntime}, merged[2])
}
