package appinstall

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"backend/internal/appruntime"
	"backend/internal/contextx"
	"backend/internal/domain/unsmeta"
	"backend/internal/domain/unsv2"
	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestZeroCollectionNativeAppCredentialsEnsureAndSelfHeal(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	uns := unsv2.New(unsmeta.New(), func(_ context.Context, subject contextx.Subject) (contextx.Subject, error) {
		return subject, nil
	})
	root := t.TempDir()
	if runtime.GOOS != "windows" {
		require.NoError(t, os.Chmod(root, 0o700))
	}
	creds, err := NewCredentials(root, "zero-collection-native-app-secret-key", "http://127.0.0.1", uns)
	require.NoError(t, err)

	fullManager := contextx.WithSubject(ctx, contextx.Subject{
		UserID:   1,
		AuthType: "session",
		ResourceKeys: map[string]struct{}{
			"uns.read": {}, "uns.write": {}, "uns.delete": {},
			"uns.app.manage": {}, "uns.app.credentials": {},
		},
	})
	readOnlyManager := contextx.WithSubject(ctx, contextx.Subject{
		UserID:   1,
		AuthType: "session",
		ResourceKeys: map[string]struct{}{
			"uns.read": {}, "uns.app.manage": {}, "uns.app.credentials": {},
		},
	})

	createZeroCollectionApp := func(name, releaseID, stage, status, desired string) string {
		appID := uuid.NewString()
		raw, err := json.Marshal(unsv2.AppData{
			Header:      unsv2.Header{SchemaVersion: 1, Name: name},
			Status:      "active",
			Entry:       &unsv2.AppEntry{BasePath: "/apps/" + appID, Path: "/"},
			Collections: []unsv2.Grant{},
		})
		require.NoError(t, err)
		require.NoError(t, store.UnsDB().Create(&repo.UnsMeta{Kind: "app", ID: appID, Data: raw, Revision: 1}).Error)
		require.NoError(t, store.CommonDB().Create(&repo.AppInstallation{
			AppID: appID, ReleaseID: releaseID, Manifest: json.RawMessage(`{}`),
			Stage: stage, Status: status, DesiredState: desired, CreatedAt: 1, UpdatedAt: 1,
		}).Error)
		return appID
	}

	subjectForEnv := func(env map[string]string) (context.Context, repo.APIKeyValidation) {
		detail, err := repo.NewAPIKeyRepo(ctx).ValidateAPIKeyDetail(ctx, env["TIER0_API_KEY"])
		require.NoError(t, err)
		resources := make(map[string]struct{}, len(detail.ResourceKeys))
		for _, r := range detail.ResourceKeys {
			resources[r] = struct{}{}
		}
		return contextx.WithSubject(ctx, contextx.Subject{
			UserID:          detail.OwnerID,
			AuthType:        "apiKey",
			APIKeyID:        detail.ID,
			KeyType:         detail.KeyType,
			APIKeyUsageType: detail.UsageType,
			APIKeyAppID:     detail.AppID,
			ResourceKeys:    resources,
		}), detail
	}

	// Foreign collection that must stay isolated from every native App.
	foreignID := uuid.NewString()
	schema := &unsmeta.Schema{
		Type:                 "object",
		AdditionalProperties: new(bool),
		Properties:           map[string]unsmeta.Schema{"label": {Type: "string"}},
	}
	_, err = unsmeta.New().Save(ctx, foreignID, "collection", 0, unsmeta.Document{
		SchemaVersion: 1, Name: "Foreign Table", RecordSchema: schema,
	})
	require.NoError(t, err)

	// 1. Fresh 0-collection native App via real Credentials.Ensure -> appKeyCreate -> appCollectionsEnsure -> record CRUD.
	freshAppID := createZeroCollectionApp("Fresh Zero Collection App", uuid.NewString(), "ready", "running", "running")
	require.NoError(t, creds.Ensure(fullManager, freshAppID))
	env, err := creds.Environment(fullManager, freshAppID)
	require.NoError(t, err)
	appCtx, detail := subjectForEnv(env)
	require.ElementsMatch(t, []string{"uns.read", "uns.write", "uns.delete"}, detail.ResourceKeys)

	ensurePayload, err := json.Marshal(map[string]any{
		"collections": []unsv2.AppCollectionDeclaration{{
			Alias: "notes", Name: "Notes", DirectoryPath: []string{"Runtime"}, RecordSchema: schema,
		}},
	})
	require.NoError(t, err)
	out, err := uns.Execute(appCtx, "appCollectionsEnsure", ensurePayload)
	require.NoError(t, err)
	results := out.(map[string]any)["results"].([]map[string]any)
	require.Len(t, results, 1)
	require.Equal(t, "created", results[0]["status"])
	ownedID := results[0]["collectionId"].(string)

	_, err = uns.Apply(appCtx, unsv2.Batch{
		Mode: "sync",
		Items: []unsv2.Change{{
			OpID: "create-note", Action: "record.create",
			CollectionID: unsv2.Identity{ID: ownedID}, ID: unsv2.Identity{ID: "note-1"},
			Data: json.RawMessage(`{"label":"hello"}`),
		}},
	})
	require.NoError(t, err)

	listed, err := uns.DataQuery(appCtx, "records", unsv2.DataQueries{
		Queries: []unsv2.DataQuery{{QueryID: "list", CollectionID: ownedID, Pipeline: []map[string]json.RawMessage{}}},
	})
	require.NoError(t, err)
	listedResults := listed.(map[string]any)["results"].([]map[string]any)
	require.Len(t, listedResults, 1)
	require.Len(t, listedResults[0]["items"], 1)

	// Cross-collection read and write remain strictly forbidden.
	_, err = uns.Apply(appCtx, unsv2.Batch{
		Mode: "sync",
		Items: []unsv2.Change{{
			OpID: "foreign-write", Action: "record.create",
			CollectionID: unsv2.Identity{ID: foreignID}, ID: unsv2.Identity{ID: "bad-1"},
			Data: json.RawMessage(`{"label":"nope"}`),
		}},
	})
	var fault *unsv2.Fault
	require.ErrorAs(t, err, &fault)
	require.Equal(t, "FORBIDDEN", fault.Code)

	_, err = uns.DataQuery(appCtx, "records", unsv2.DataQueries{
		Queries: []unsv2.DataQuery{{QueryID: "foreign-read", CollectionID: foreignID, Pipeline: []map[string]json.RawMessage{}}},
	})
	fault = nil
	require.ErrorAs(t, err, &fault)
	require.Equal(t, "FORBIDDEN", fault.Code)

	// 2. Pre-fix failed first install (ReleaseID == "", existing credential.enc has only uns.read)
	//    self-heals automatically on Credentials.Ensure retry by a full manager.
	failedAppID := createZeroCollectionApp("Legacy Failed Zero App", "", "failed", "stopped", "stopped")
	require.NoError(t, creds.Ensure(readOnlyManager, failedAppID))
	oldEnv, err := creds.Environment(readOnlyManager, failedAppID)
	require.NoError(t, err)
	_, oldDetail := subjectForEnv(oldEnv)
	require.Equal(t, []string{"uns.read"}, oldDetail.ResourceKeys)

	// Non-privileged caller cannot escalate during Ensure.
	require.NoError(t, creds.Ensure(readOnlyManager, failedAppID))
	stillOldEnv, err := creds.Environment(readOnlyManager, failedAppID)
	require.NoError(t, err)
	require.Equal(t, oldEnv["TIER0_API_KEY"], stillOldEnv["TIER0_API_KEY"])

	// Full manager retrying install heals credential.enc and revokes the old read-only key.
	require.NoError(t, creds.Ensure(fullManager, failedAppID))
	healedEnv, err := creds.Environment(fullManager, failedAppID)
	require.NoError(t, err)
	require.NotEqual(t, oldEnv["TIER0_API_KEY"], healedEnv["TIER0_API_KEY"])
	_, err = repo.NewAPIKeyRepo(ctx).ValidateAPIKeyDetail(ctx, oldEnv["TIER0_API_KEY"])
	require.Error(t, err, "old uns.read-only credential must be revoked after healing")
	healedCtx, healedDetail := subjectForEnv(healedEnv)
	require.ElementsMatch(t, []string{"uns.read", "uns.write", "uns.delete"}, healedDetail.ResourceKeys)
	require.NoError(t, store.CommonDB().Model(&repo.AppInstallation{}).Where("app_id=?", failedAppID).Updates(map[string]any{
		"release_id": uuid.NewString(), "stage": "ready", "status": "running", "desired_state": "running",
	}).Error)
	_, err = uns.Execute(healedCtx, "appCollectionsEnsure", ensurePayload)
	require.NoError(t, err)

	// 3. Running legacy 0-collection App with uns.read-only key:
	//    ordinary Ensure MUST NOT revoke the live running key, whereas stopping and calling
	//    HealNativeWriteScope (used by start/restart) heals it cleanly without uninstall/reinstall.
	runningAppID := createZeroCollectionApp("Legacy Running Zero App", uuid.NewString(), "ready", "running", "running")
	require.NoError(t, creds.Ensure(readOnlyManager, runningAppID))
	liveEnv, err := creds.Environment(readOnlyManager, runningAppID)
	require.NoError(t, err)
	require.NoError(t, creds.Ensure(fullManager, runningAppID))
	afterEnsureEnv, err := creds.Environment(fullManager, runningAppID)
	require.NoError(t, err)
	require.Equal(t, liveEnv["TIER0_API_KEY"], afterEnsureEnv["TIER0_API_KEY"], "Ensure must not revoke a live running App key")

	require.NoError(t, store.CommonDB().Model(&repo.AppInstallation{}).Where("app_id=?", runningAppID).Updates(map[string]any{
		"status": "stopped", "desired_state": "stopped",
	}).Error)
	require.NoError(t, creds.HealNativeWriteScope(fullManager, runningAppID))
	restartedEnv, err := creds.Environment(fullManager, runningAppID)
	require.NoError(t, err)
	require.NotEqual(t, liveEnv["TIER0_API_KEY"], restartedEnv["TIER0_API_KEY"])
	restartedCtx, restartedDetail := subjectForEnv(restartedEnv)
	require.ElementsMatch(t, []string{"uns.read", "uns.write", "uns.delete"}, restartedDetail.ResourceKeys)
	_, err = uns.Execute(restartedCtx, "appCollectionsEnsure", ensurePayload)
	require.NoError(t, err)

	activeKeys := func(appID string) int64 {
		var count int64
		require.NoError(t, store.CommonDB().Model(&repo.APIKey{}).Where("app_id=? AND deleted_time=0", appID).Count(&count).Error)
		return count
	}

	// 4. P1: starting state and concurrent in-flight auto-restart holding the
	//    per-app runtime lock MUST NOT revoke the key currently being loaded.
	startingAppID := createZeroCollectionApp("Starting Zero App", uuid.NewString(), "ready", "starting", "running")
	require.NoError(t, creds.Ensure(readOnlyManager, startingAppID))
	startingEnv, err := creds.Environment(readOnlyManager, startingAppID)
	require.NoError(t, err)
	require.NoError(t, creds.Ensure(fullManager, startingAppID))
	require.NoError(t, creds.HealNativeWriteScope(fullManager, startingAppID))
	afterStartingEnv, err := creds.Environment(fullManager, startingAppID)
	require.NoError(t, err)
	require.Equal(t, startingEnv["TIER0_API_KEY"], afterStartingEnv["TIER0_API_KEY"], "starting state must never rotate or revoke the key")
	_, err = repo.NewAPIKeyRepo(ctx).ValidateAPIKeyDetail(ctx, startingEnv["TIER0_API_KEY"])
	require.NoError(t, err)

	// Simulate an auto-restart holding per-app state.mu while a concurrent
	// StartWithPrepare(HealNativeWriteScope) arrives: StartWithPrepare must
	// serialize behind state.mu, observe the newly started process, and never
	// revoke the key that the auto-restarted process read.
	raceAppID := createZeroCollectionApp("AutoRestart Race App", uuid.NewString(), "ready", "stopped", "running")
	require.NoError(t, creds.Ensure(readOnlyManager, raceAppID))
	raceEnv, err := creds.Environment(readOnlyManager, raceAppID)
	require.NoError(t, err)
	svc, err := New(ctx, Options{
		Root:        root,
		Repository:  repo.NewAppInstallationRepo(ctx),
		Environment: creds.Environment,
		Validate: func(ctx context.Context, appID string) error {
			_, err := repo.NewUnsMetaRepo(ctx).Get(ctx, appID, false, "app")
			return err
		},
	})
	require.NoError(t, err)
	t.Cleanup(svc.Close)

	state, leave, err := svc.enter(raceAppID)
	require.NoError(t, err)
	state.mu.Lock()
	done := make(chan error, 1)
	go func() {
		done <- svc.StartWithPrepare(fullManager, raceAppID, creds.HealNativeWriteScope)
	}()
	// Give the concurrent StartWithPrepare goroutine time to block on state.mu.
	time.Sleep(50 * time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("StartWithPrepare must block on per-app runtime lock during auto-restart; got %v", err)
	default:
	}
	// Auto-restart finishes starting a live process with the old key, then unlocks.
	state.process = &appruntime.Process{}
	state.mu.Unlock()
	leave()

	require.NoError(t, <-done)
	state.mu.Lock()
	state.process = nil // Clean up synthetic process handle before svc.Close.
	state.mu.Unlock()
	afterRaceEnv, err := creds.Environment(fullManager, raceAppID)
	require.NoError(t, err)
	require.Equal(t, raceEnv["TIER0_API_KEY"], afterRaceEnv["TIER0_API_KEY"], "concurrent StartWithPrepare must not revoke the key loaded by an auto-restart")
	_, err = repo.NewAPIKeyRepo(ctx).ValidateAPIKeyDetail(ctx, raceEnv["TIER0_API_KEY"])
	require.NoError(t, err)
	require.EqualValues(t, 1, activeKeys(raceAppID))

	// 5. P2-1: Write-Rename-Then-Revoke preserves the old key when atomic rename
	//    fails, and cleans up the candidate key (zero credential loss).
	renameFailAppID := createZeroCollectionApp("Rename Failure App", uuid.NewString(), "ready", "stopped", "stopped")
	require.NoError(t, creds.Ensure(readOnlyManager, renameFailAppID))
	renameOldEnv, err := creds.Environment(readOnlyManager, renameFailAppID)
	require.NoError(t, err)
	credPath := filepath.Join(root, renameFailAppID, "credential.enc")
	backupPath := filepath.Join(root, renameFailAppID, "previous.enc")
	injected := false
	cbName := "test:zero_collection_rename_failure"
	require.NoError(t, store.CommonDB().Callback().Create().After("gorm:commit_or_rollback_transaction").Register(cbName, func(tx *gorm.DB) {
		if injected || tx.Statement.Table != "sys_api_key" || tx.Error != nil {
			return
		}
		injected = true
		require.NoError(t, os.Rename(credPath, backupPath))
		require.NoError(t, os.Mkdir(credPath, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(credPath, "blocked"), []byte("block"), 0o600))
	}))
	err = creds.HealNativeWriteScope(fullManager, renameFailAppID)
	require.NoError(t, store.CommonDB().Callback().Create().Remove(cbName))
	require.Error(t, err)
	require.True(t, injected)
	require.EqualValues(t, 1, activeKeys(renameFailAppID), "candidate key must be cleaned up while old key remains active")
	_, err = repo.NewAPIKeyRepo(ctx).ValidateAPIKeyDetail(ctx, renameOldEnv["TIER0_API_KEY"])
	require.NoError(t, err, "failed rename must never revoke the previous working key")
	// Restore file and retry: now succeeds and revokes the old key.
	require.NoError(t, os.Remove(filepath.Join(credPath, "blocked")))
	require.NoError(t, os.Remove(credPath))
	require.NoError(t, os.Rename(backupPath, credPath))
	require.NoError(t, creds.HealNativeWriteScope(fullManager, renameFailAppID))
	require.EqualValues(t, 1, activeKeys(renameFailAppID))
	_, err = repo.NewAPIKeyRepo(ctx).ValidateAPIKeyDetail(ctx, renameOldEnv["TIER0_API_KEY"])
	require.Error(t, err, "old key must be revoked once the new credential is durably renamed")

	// 6. P2-1: Missing credential.enc on a stopped native App is safely rebuilt
	//    by HealNativeWriteScope rather than silently skipped.
	missingFileAppID := createZeroCollectionApp("Missing Credential File App", uuid.NewString(), "ready", "stopped", "stopped")
	require.NoError(t, creds.HealNativeWriteScope(fullManager, missingFileAppID))
	rebuiltEnv, err := creds.Environment(fullManager, missingFileAppID)
	require.NoError(t, err)
	_, rebuiltDetail := subjectForEnv(rebuiltEnv)
	require.ElementsMatch(t, []string{"uns.read", "uns.write", "uns.delete"}, rebuiltDetail.ResourceKeys)

	// Missing credential.enc on a starting App must NOT be rebuilt while active.
	missingStartingID := createZeroCollectionApp("Missing Starting App", uuid.NewString(), "ready", "starting", "running")
	require.NoError(t, creds.HealNativeWriteScope(fullManager, missingStartingID))
	_, err = creds.Environment(fullManager, missingStartingID)
	require.Error(t, err)
	require.EqualValues(t, 0, activeKeys(missingStartingID))

	// 7. P2-2: If live refresh strips uns.write so the candidate key gains no
	//    uns.write capability, abort rotation cleanly (delete candidate, keep old key).
	unsStrippedWrite := unsv2.New(unsmeta.New(), func(_ context.Context, subject contextx.Subject) (contextx.Subject, error) {
		filtered := make(map[string]struct{}, len(subject.ResourceKeys))
		for k := range subject.ResourceKeys {
			if k == "uns.write" || k == "uns.delete" {
				continue
			}
			filtered[k] = struct{}{}
		}
		subject.ResourceKeys = filtered
		return subject, nil
	})
	credsStripped, err := NewCredentials(root, "zero-collection-native-app-secret-key", "http://127.0.0.1", unsStrippedWrite)
	require.NoError(t, err)
	noGainAppID := createZeroCollectionApp("No-Gain Refresh App", uuid.NewString(), "ready", "stopped", "stopped")
	require.NoError(t, creds.Ensure(readOnlyManager, noGainAppID))
	noGainOldEnv, err := creds.Environment(readOnlyManager, noGainAppID)
	require.NoError(t, err)
	// Caller subject claims uns.write in memory, but live refresh revokes it.
	require.NoError(t, credsStripped.HealNativeWriteScope(fullManager, noGainAppID))
	require.NoError(t, credsStripped.Ensure(fullManager, noGainAppID))
	noGainAfterEnv, err := creds.Environment(fullManager, noGainAppID)
	require.NoError(t, err)
	require.Equal(t, noGainOldEnv["TIER0_API_KEY"], noGainAfterEnv["TIER0_API_KEY"], "must not churn a read-only key when candidate lacks uns.write")
	_, err = repo.NewAPIKeyRepo(ctx).ValidateAPIKeyDetail(ctx, noGainOldEnv["TIER0_API_KEY"])
	require.NoError(t, err)
	require.EqualValues(t, 1, activeKeys(noGainAppID), "aborted candidate key must be cleaned up")
}
