package appinstall

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"backend/internal/repo"
	"github.com/google/uuid"
	"github.com/zeromicro/go-zero/core/logx"
)

// UpdateConfiguration updates runtime environment variables for an installed
// App. Build-time configuration remains owned by package replacement.
func (m *Management) UpdateConfiguration(ctx context.Context, appID string, expectedRevision int64, requested []EnvironmentVariable) (map[string]any, error) {
	if !sessionPermission(ctx, "uns.app.manage") {
		return nil, forbiddenRequest("App management permission required")
	}
	if _, err := uuid.Parse(appID); err != nil {
		return nil, invalidRequest("invalid App identity")
	}
	lock := m.appLock("configuration/" + appID)
	lock.Lock()
	defer lock.Unlock()

	installations := repo.NewAppInstallationRepo(ctx)
	row, err := installations.Get(ctx, appID)
	if err != nil {
		return nil, err
	}
	if row.ReleaseID == "" || row.Stage == "uninstalled" {
		return nil, repo.ErrNotFound
	}
	if row.Revision != expectedRevision {
		return nil, repo.ErrConflict
	}

	bundle, err := m.installedBundle(row)
	if err != nil {
		return nil, err
	}
	if err = m.runtime.loadConfiguration(&bundle, appID); err != nil {
		return nil, err
	}
	previous := bundle.Configuration
	if previous == nil {
		return nil, errors.New("App configuration unavailable")
	}
	if err = validateRuntimeEnvironmentUpdate(previous, requested); err != nil {
		return nil, err
	}
	if sameRuntimeEnvironment(previous, requested) {
		return map[string]any{
			"appId":         appID,
			"configuration": maskedConfiguration(previous),
			"revision":      row.Revision,
			"changed":       false,
			"restarted":     false,
		}, nil
	}

	input := *previous
	input.Environment = mergeRuntimeEnvironment(previous.Environment, requested)
	configuration, err := normalizeConfiguration(&input, previous)
	if err != nil {
		return nil, err
	}
	configurationRef, created, err := m.runtime.saveConfigurationTracked(appID, configuration)
	if err != nil {
		return nil, err
	}
	if configurationRef == bundle.ConfigurationRef {
		return map[string]any{
			"appId":         appID,
			"configuration": maskedConfiguration(configuration),
			"revision":      row.Revision,
			"changed":       false,
			"restarted":     false,
		}, nil
	}

	updatedBundle := bundle
	updatedBundle.Configuration = configuration
	updatedBundle.ConfigurationRef = configurationRef
	manifest, err := json.Marshal(updatedBundle)
	if err != nil {
		if created {
			m.removeUnusedConfiguration(appID, configurationRef)
		}
		return nil, err
	}
	if err = installations.UpdateConfiguration(ctx, appID, row.Revision, manifest); err != nil {
		if created {
			m.removeUnusedConfiguration(appID, configurationRef)
		}
		return nil, err
	}
	newRevision := row.Revision + 1
	unusedRef := ""
	if created {
		unusedRef = configurationRef
	}
	wasRunning := row.DesiredState == "running"
	if wasRunning {
		if err = m.runtime.Stop(ctx, appID); err != nil {
			return nil, configurationUpdateFailure(err, rollbackConfiguration(ctx, m, installations, appID, newRevision, row.Manifest, unusedRef))
		}
		if err = m.runtime.Start(ctx, appID); err != nil {
			return nil, configurationUpdateFailure(err, rollbackConfiguration(ctx, m, installations, appID, newRevision, row.Manifest, unusedRef))
		}
	}

	return map[string]any{
		"appId":         appID,
		"configuration": maskedConfiguration(configuration),
		"revision":      newRevision,
		"changed":       true,
		"restarted":     wasRunning,
	}, nil
}

func validateRuntimeEnvironmentUpdate(previous *DeploymentConfiguration, requested []EnvironmentVariable) error {
	old := map[string]EnvironmentVariable{}
	for _, variable := range previous.Environment {
		if variable.Scope == "runtime" || variable.Scope == "both" {
			old[variable.Key] = variable
		}
	}
	for _, variable := range requested {
		if variable.Scope != "runtime" {
			return invalidRequest("Only runtime environment variables can be updated here")
		}
		if existing, ok := old[variable.Key]; ok && existing.Secret && !variable.Secret {
			return invalidRequest("Secret environment variables must remain secret")
		}
	}
	return nil
}

// sameRuntimeEnvironment reports whether the requested runtime update leaves
// every effective runtime value unchanged. Shared build+runtime variables are
// sent as runtime-only edits by the UI, so comparing structure would split the
// shared scope and restart the App even when nothing changed.
func sameRuntimeEnvironment(previous *DeploymentConfiguration, requested []EnvironmentVariable) bool {
	old := map[string]EnvironmentVariable{}
	for _, variable := range previous.Environment {
		if variable.Scope == "runtime" || variable.Scope == "both" {
			old[variable.Key] = variable
		}
	}
	if len(old) != len(requested) {
		return false
	}
	seen := map[string]bool{}
	for _, variable := range requested {
		if seen[variable.Key] {
			return false
		}
		seen[variable.Key] = true
		existing, ok := old[variable.Key]
		if !ok || existing.Secret != variable.Secret {
			return false
		}
		// A nil Value means retain the existing secret/value.
		if variable.Value != nil && (existing.Value == nil || *existing.Value != *variable.Value) {
			return false
		}
	}
	return true
}

func mergeRuntimeEnvironment(previous, requested []EnvironmentVariable) []EnvironmentVariable {
	merged := make([]EnvironmentVariable, 0, len(previous)+len(requested))
	for _, variable := range previous {
		if variable.Scope == "runtime" {
			continue
		}
		if variable.Scope == "both" {
			variable.Scope = "build"
		}
		merged = append(merged, variable)
	}
	return append(merged, requested...)
}

type configurationUpdateError struct{}

type configurationRollbackError struct{}

func (configurationUpdateError) Error() string {
	return "App configuration update failed; previous configuration restored"
}
func (configurationUpdateError) HTTPStatus() int { return http.StatusInternalServerError }
func (configurationRollbackError) Error() string {
	return "App configuration update failed and rollback failed"
}
func (configurationRollbackError) HTTPStatus() int { return http.StatusInternalServerError }

func configurationUpdateFailure(cause, rollbackErr error) error {
	if rollbackErr != nil {
		logx.Errorf("App configuration update failed: %v; rollback failed: %v", cause, rollbackErr)
		return configurationRollbackError{}
	}
	logx.Errorf("App configuration update failed; previous configuration restored: %v", cause)
	return configurationUpdateError{}
}

func (m *Management) removeUnusedConfiguration(appID, ref string) {
	if ref == "" {
		return
	}
	if err := m.runtime.removeConfiguration(appID, ref); err != nil {
		logx.Errorf("App %s unused configuration cleanup failed: %v", appID, err)
	}
}

func rollbackConfiguration(ctx context.Context, m *Management, installations *repo.AppInstallationRepo, appID string, revision int64, manifest json.RawMessage, unusedRef string) error {
	rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Minute)
	defer cancel()
	current, err := installations.Get(rollbackCtx, appID)
	if err != nil {
		return fmt.Errorf("read App configuration for rollback: %w", err)
	}
	if current.Revision != revision {
		return errors.New("App configuration changed before rollback")
	}
	if err = installations.UpdateConfiguration(rollbackCtx, appID, revision, manifest); err != nil {
		return fmt.Errorf("restore previous App configuration: %w", err)
	}
	m.removeUnusedConfiguration(appID, unusedRef)

	stopErr := m.runtime.Stop(rollbackCtx, appID)
	startErr := m.runtime.Start(rollbackCtx, appID)
	if stopErr != nil || startErr != nil {
		stateErr := installations.SetState(rollbackCtx, appID, "", "failed", "App configuration rollback failed")
		return errors.Join(stopErr, startErr, stateErr)
	}
	return nil
}
