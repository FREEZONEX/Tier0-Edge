package appinstall

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestDeploymentConfigurationSecretEdits(t *testing.T) {
	secret := "sensitive-configuration-regression-value"
	previous := &DeploymentConfiguration{
		Name:        "App",
		Environment: []EnvironmentVariable{{Key: "TOKEN", Scope: "runtime", Secret: true, Value: &secret}},
	}
	configuration, err := normalizeConfiguration(&DeploymentConfiguration{
		Name:        "Renamed",
		Environment: []EnvironmentVariable{{Key: "TOKEN", Scope: "both", Secret: true}},
	}, previous)
	require.NoError(t, err)
	require.Equal(t, secret, configuration.EnvironmentValues("runtime")["TOKEN"])
	require.Equal(t, secret, configuration.EnvironmentValues("build")["TOKEN"])
	masked := maskedConfiguration(configuration)
	require.Nil(t, masked.Environment[0].Value)
	require.True(t, masked.Environment[0].Configured)
	require.NotNil(t, configuration.Environment[0].Value)

	empty := ""
	changed, err := normalizeConfiguration(&DeploymentConfiguration{
		Name:        "App",
		Environment: []EnvironmentVariable{{Key: "TOKEN", Scope: "runtime", Secret: true, Value: &empty}},
	}, previous)
	require.NoError(t, err)
	require.NotNil(t, changed.Environment[0].Value)
	require.Empty(t, *changed.Environment[0].Value)

	deleted, err := normalizeConfiguration(&DeploymentConfiguration{Name: "App"}, previous)
	require.NoError(t, err)
	require.Empty(t, deleted.Environment)
	for _, key := range []string{"tier0_runtime_ingress_token", "NODE_ENV"} {
		_, err = normalizeConfiguration(&DeploymentConfiguration{
			Name:        "App",
			Environment: []EnvironmentVariable{{Key: key, Scope: "runtime"}},
		}, nil)
		require.Errorf(t, err, "platform variable %s must be rejected", key)
	}
}

func TestDeploymentConfigurationEncryptedIdentity(t *testing.T) {
	service := &Service{options: Options{
		Root:             t.TempDir(),
		ConfigurationKey: "task036-independent-configuration-key",
	}}
	appID := uuid.NewString()
	value := "never-plaintext-in-job-or-configuration-file"
	configuration, err := normalizeConfiguration(&DeploymentConfiguration{
		Name:        "App",
		Environment: []EnvironmentVariable{{Key: "TOKEN", Scope: "runtime", Secret: true, Value: &value}},
	}, nil)
	require.NoError(t, err)
	first, err := service.saveConfiguration(appID, configuration)
	require.NoError(t, err)
	second, err := service.saveConfiguration(appID, configuration)
	require.NoError(t, err)
	require.Equal(t, first, second)
	name, err := service.configurationPath(appID, first)
	require.NoError(t, err)
	encrypted, err := os.ReadFile(name)
	require.NoError(t, err)
	require.NotContains(t, string(encrypted), value)
	restored, err := service.configurationForRef(first, appID)
	require.NoError(t, err)
	require.Equal(t, value, restored.EnvironmentValues("runtime")["TOKEN"])
	require.Empty(t, restored.Volumes)

	configuration.Name = "A renamed App"
	changed, err := service.saveConfiguration(appID, configuration)
	require.NoError(t, err)
	require.NotEqual(t, first, changed)
	otherAppID := uuid.NewString()
	target, err := service.configurationPath(otherAppID, first)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(target), 0700))
	require.NoError(t, os.WriteFile(target, encrypted, 0600))
	_, err = service.configurationForRef(first, otherAppID)
	require.Error(t, err)
}

func TestDeploymentConfigurationStages(t *testing.T) {
	build, runtime := "at-build", "at-runtime"
	configuration, err := normalizeConfiguration(&DeploymentConfiguration{
		Name: "App",
		Environment: []EnvironmentVariable{
			{Key: "mixedCaseName", Scope: "build", Value: &build},
			{Key: "mixedCaseName", Scope: "runtime", Value: &runtime},
		},
	}, nil)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"mixedCaseName": build}, configuration.EnvironmentValues("build"))
	require.Equal(t, map[string]string{"mixedCaseName": runtime}, configuration.EnvironmentValues("runtime"))
	_, err = normalizeConfiguration(&DeploymentConfiguration{
		Name: "App",
		Environment: []EnvironmentVariable{
			{Key: "KEY", Scope: "both"},
			{Key: "KEY", Scope: "runtime"},
		},
	}, nil)
	require.Error(t, err)
}

func TestNativeAppsRejectContainerConfiguration(t *testing.T) {
	for _, config := range []DeploymentConfiguration{
		{Name: "App", Volumes: []Volume{{HostPath: "/data/files", ContainerPath: "/app/files"}}},
		{Name: "App", NetworkAlias: "service"},
	} {
		_, err := normalizeConfiguration(&config, nil)
		require.ErrorContains(t, err, "mounts or network aliases")
	}
	capabilities := (&Service{}).configurationCapabilities()
	require.Equal(t, false, capabilities["container"])
	require.Equal(t, "APP_CONTAINER_RUNTIME_UNAVAILABLE", capabilities["reasonCode"])
}

func TestCloudEnvironmentDeploymentScopes(t *testing.T) {
	filename := filepath.Join(t.TempDir(), "app.zip")
	file, err := os.Create(filename)
	require.NoError(t, err)
	writer := zip.NewWriter(file)
	entries := map[string]string{
		"meta.json":        `{"name":"App","appId":"cloud-current"}`,
		"package.json":     `{"name":"app"}`,
		"server.mjs":       "",
		"artifact.toml":    "[[services]]\n[services.production.run]\nargs=['node','server.mjs']\n[services.production.run.env]\nPUBLIC_LABEL='default'\nHOST='0.0.0.0'\n",
		"environment.json": `{"formatVersion":1,"variables":[{"name":"PUBLIC_LABEL","scope":"all","secret":false},{"name":"TOKEN","scope":"production","secret":true},{"name":"PREVIEW_ONLY","scope":"preview","secret":false}]}`,
	}
	for name, content := range entries {
		entry, err := writer.Create(name)
		require.NoError(t, err)
		_, err = entry.Write([]byte(content))
		require.NoError(t, err)
	}
	require.NoError(t, writer.Close())
	require.NoError(t, file.Close())
	bundle, err := InspectBundle(filename)
	require.NoError(t, err)
	configuration := bundle.Configuration
	require.Equal(t, "default", configuration.EnvironmentValues("build")["PUBLIC_LABEL"])
	require.Equal(t, "default", configuration.EnvironmentValues("runtime")["PUBLIC_LABEL"])
	for _, variable := range configuration.Environment {
		require.NotEqual(t, "HOST", variable.Key)
		require.NotEqual(t, "PREVIEW_ONLY", variable.Key)
		if variable.Key == "TOKEN" {
			require.True(t, variable.Secret)
			require.Equal(t, "runtime", variable.Scope)
			require.Nil(t, variable.Value)
		}
	}
	raw, err := json.Marshal(maskedConfiguration(configuration))
	require.NoError(t, err)
	require.False(t, bytes.Contains(raw, []byte(`"HOST"`)))
}

func TestAppConfigurationAndMediaRejectAnonymous(t *testing.T) {
	management := &Management{}
	_, err := management.Configuration(context.Background(), uuid.NewString())
	require.Error(t, err)
	file, reader, _, err := management.OpenMedia(context.Background(), uuid.NewString(), "icon")
	require.Error(t, err)
	require.Zero(t, file.ID)
	require.Nil(t, reader)
}

func TestAppActivationJournalAuthenticatesAppAndHeader(t *testing.T) {
	root := t.TempDir()
	management := &Management{
		root:    root,
		runtime: &Service{options: Options{Root: root, ConfigurationKey: "task036-independent-activation-key"}},
	}
	appID := uuid.NewString()
	configuration := &DeploymentConfiguration{Name: "New name", Environment: []EnvironmentVariable{}, Volumes: []Volume{}}
	ref, err := management.runtime.saveConfiguration(appID, configuration)
	require.NoError(t, err)
	journal := configurationActivation{
		AppID:             appID,
		ActorID:           1,
		PreviousRevision:  3,
		PreviousReleaseID: uuid.NewString(),
		ConfigurationRef:  ref,
		Previous:          commonAppHeader{Name: "Old name", Description: "Old description"},
		Next:              commonAppHeader{Name: "New name", Description: "New description"},
	}
	require.NoError(t, management.writeActivation(journal))
	stored, err := management.readActivation(appID)
	require.NoError(t, err)
	require.Equal(t, journal, stored)
	filename, err := management.activationPath(appID)
	require.NoError(t, err)
	data, err := os.ReadFile(filename)
	require.NoError(t, err)
	require.NotContains(t, string(data), "Old description")
	data[len(data)-1] ^= 1
	require.NoError(t, os.WriteFile(filename, data, 0600))
	_, err = management.readActivation(appID)
	require.Error(t, err)
	require.NoError(t, management.clearActivation(appID))
	_, err = os.Stat(filename)
	require.True(t, os.IsNotExist(err))
}

func TestAppMediaOwnerTypePreservesFullUUID(t *testing.T) {
	first := uuid.New()
	second := first
	second[len(second)-1] ^= 1
	owner, err := appMediaOwnerType(first.String())
	require.NoError(t, err)
	require.Len(t, owner, 32)
	other, err := appMediaOwnerType(second.String())
	require.NoError(t, err)
	require.NotEqual(t, owner, other)
	decoded, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(owner, "nativeApp/"))
	require.NoError(t, err)
	require.Equal(t, first[:], decoded)
	_, err = appMediaOwnerType("invalid")
	require.Error(t, err)
}

func TestDeploymentConfigurationRemovedDeclarations(t *testing.T) {
	value := "package-default"
	declarations := &DeploymentConfiguration{
		Name:        "App",
		Environment: []EnvironmentVariable{{Key: "REMOVED", Scope: "both", Value: &value}},
	}
	// The first install uses package declarations as the previous baseline.
	removed, err := normalizeConfiguration(&DeploymentConfiguration{Name: "App"}, declarations)
	require.NoError(t, err)
	require.Empty(t, removed.Environment)
	require.Equal(t, []string{"REMOVED"}, removed.RemovedEnvironment)
	require.Empty(t, maskedConfiguration(removed).RemovedEnvironment)
	raw, err := json.Marshal(removed)
	require.NoError(t, err)
	var restored DeploymentConfiguration
	require.NoError(t, json.Unmarshal(raw, &restored))
	mergeDeclaredEnvironment(&restored, declarations)
	require.Empty(t, restored.Environment)

	// A newer package may introduce an independent variable while changing the
	// default of the removed name. Only the new variable should be surfaced.
	newDefault := "new-package-default"
	updated := &DeploymentConfiguration{
		Name: "App",
		Environment: []EnvironmentVariable{
			{Key: "REMOVED", Scope: "both", Value: &newDefault},
			{Key: "NEW_VARIABLE", Scope: "runtime", Value: &newDefault},
		},
	}
	mergeDeclaredEnvironment(&restored, updated)
	require.Len(t, restored.Environment, 1)
	require.Equal(t, "NEW_VARIABLE", restored.Environment[0].Key)
	// Deleting the newly surfaced variable also becomes an explicit removal.
	deletedAgain, err := normalizeConfiguration(&DeploymentConfiguration{Name: "App"}, &restored)
	require.NoError(t, err)
	require.Equal(t, []string{"NEW_VARIABLE", "REMOVED"}, deletedAgain.RemovedEnvironment)
	mergeDeclaredEnvironment(deletedAgain, updated)
	require.Empty(t, deletedAgain.Environment)

	readded, err := normalizeConfiguration(&DeploymentConfiguration{
		Name:        "App",
		Environment: []EnvironmentVariable{{Key: "REMOVED", Scope: "runtime", Value: &value}},
	}, deletedAgain)
	require.NoError(t, err)
	require.Equal(t, []string{"NEW_VARIABLE"}, readded.RemovedEnvironment)
	require.Equal(t, value, readded.EnvironmentValues("runtime")["REMOVED"])
}

func TestSecurity_BuildSecretCannotDowngradeOrLeakAcrossScopes(t *testing.T) {
	buildSecret := "BUILD-ONLY-SECRET-VALUE"
	bothSecret := "BOTH-SCOPE-SECRET-VALUE"
	runtimeSecret := "RUNTIME-SECRET-VALUE"
	previous := &DeploymentConfiguration{
		Name:       "Demo",
		AccessMode: "path",
		Environment: []EnvironmentVariable{
			{Key: "CI_TOKEN", Scope: "build", Secret: true, Value: &buildSecret},
			{Key: "SHARED_TOKEN", Scope: "both", Secret: true, Value: &bothSecret},
			{Key: "API_SECRET", Scope: "runtime", Secret: true, Value: &runtimeSecret},
		},
	}

	// 1. Omitting value on a runtime variable with the same key as a build-only secret must NOT copy it.
	cfg, err := normalizeConfiguration(&DeploymentConfiguration{
		Name:       "Demo",
		AccessMode: "path",
		Environment: []EnvironmentVariable{
			{Key: "CI_TOKEN", Scope: "build", Secret: true, Value: nil},
			{Key: "CI_TOKEN", Scope: "runtime", Secret: false, Value: nil},
		},
	}, previous)
	require.NoError(t, err)
	for _, v := range cfg.Environment {
		if v.Key == "CI_TOKEN" && v.Scope == "runtime" {
			require.Nil(t, v.Value, "build-only secret must not leak into runtime")
		}
	}

	// 2. Downgrading an existing secret to secret=false while omitting value must be rejected.
	_, err = normalizeConfiguration(&DeploymentConfiguration{
		Name:       "Demo",
		AccessMode: "path",
		Environment: []EnvironmentVariable{
			{Key: "API_SECRET", Scope: "runtime", Secret: false, Value: nil},
		},
	}, previous)
	require.ErrorContains(t, err, "must remain secret")

	// 3. Merging both build and runtime secrets into scope=both without a new value must be rejected.
	_, err = normalizeConfiguration(&DeploymentConfiguration{
		Name:       "Demo",
		AccessMode: "path",
		Environment: []EnvironmentVariable{
			{Key: "COLLIDE", Scope: "both", Secret: true, Value: nil},
		},
	}, &DeploymentConfiguration{
		Name:       "Demo",
		AccessMode: "path",
		Environment: []EnvironmentVariable{
			{Key: "COLLIDE", Scope: "build", Secret: true, Value: &buildSecret},
			{Key: "COLLIDE", Scope: "runtime", Secret: true, Value: &runtimeSecret},
		},
	})
	require.ErrorContains(t, err, "Provide a new secret value")

	// 4. Downgrading a secret while widening scope to both must also be rejected.
	_, err = normalizeConfiguration(&DeploymentConfiguration{
		Name:       "Demo",
		AccessMode: "path",
		Environment: []EnvironmentVariable{
			{Key: "CI_TOKEN", Scope: "both", Secret: false, Value: nil},
		},
	}, previous)
	require.ErrorContains(t, err, "must remain secret")

	// 5. Retaining a both-scoped secret inside runtime while keeping secret=true remains supported.
	retained, err := normalizeConfiguration(&DeploymentConfiguration{
		Name:       "Demo",
		AccessMode: "path",
		Environment: []EnvironmentVariable{
			{Key: "SHARED_TOKEN", Scope: "runtime", Secret: true, Value: nil},
		},
	}, previous)
	require.NoError(t, err)
	require.Len(t, retained.Environment, 1)
	require.NotNil(t, retained.Environment[0].Value)
	require.Equal(t, bothSecret, *retained.Environment[0].Value)
}

func TestSecretScopeMoveRequiresNewValue(t *testing.T) {
	for _, tt := range []struct{ from, to string }{{"build", "runtime"}, {"runtime", "build"}} {
		t.Run(tt.from+"-to-"+tt.to, func(t *testing.T) {
			oldValue, newValue := "original", "replacement"
			previous := &DeploymentConfiguration{Name: "Demo", Environment: []EnvironmentVariable{
				{Key: "TOKEN", Scope: tt.from, Secret: true, Value: &oldValue},
			}}
			input := &DeploymentConfiguration{Name: "Demo", Environment: []EnvironmentVariable{
				{Key: "TOKEN", Scope: tt.to, Secret: true},
			}}
			_, err := normalizeConfiguration(input, previous)
			require.ErrorContains(t, err, "Provide a new secret value")

			input.Environment[0].Value = &newValue
			moved, err := normalizeConfiguration(input, previous)
			require.NoError(t, err)
			require.Equal(t, newValue, moved.EnvironmentValues(tt.to)["TOKEN"])
			require.NotContains(t, moved.EnvironmentValues(tt.from), "TOKEN")

			// Adding a second declaration leaves the original secret in its own stage.
			input.Environment[0].Value = nil
			input.Environment = append(input.Environment, EnvironmentVariable{Key: "TOKEN", Scope: tt.from, Secret: true})
			added, err := normalizeConfiguration(input, previous)
			require.NoError(t, err)
			require.Equal(t, oldValue, added.EnvironmentValues(tt.from)["TOKEN"])
			require.NotContains(t, added.EnvironmentValues(tt.to), "TOKEN")
		})
	}
}
