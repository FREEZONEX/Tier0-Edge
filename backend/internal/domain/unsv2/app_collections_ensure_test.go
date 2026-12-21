// 验证大量 App Collection 重复 ensure 不等待独占元数据锁，批量返回真实索引状态，且仍支持预览和更新。
package unsv2

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"backend/internal/contextx"
	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/google/uuid"
	testrequire "github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestAppEnsureUnchangedCollectionsBatchIndexState(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	ctx := context.Background()
	appID := uuid.NewString()
	app, err := json.Marshal(AppData{Header: Header{SchemaVersion: 1, Name: "Batch ensure"}, Status: "active",
		Entry: &AppEntry{BasePath: "/apps/" + appID, Path: "/"}, Collections: []Grant{}})
	testrequire.NoError(t, err)
	testrequire.NoError(t, db.Create(&repo.UnsMeta{Kind: "app", ID: appID, Data: app, Revision: 1}).Error)
	testrequire.NoError(t, store.CommonDB().Create(&repo.AppInstallation{AppID: appID, ReleaseID: uuid.NewString(), Manifest: json.RawMessage(`{}`),
		DesiredState: "running", Status: "running", Stage: "ready", CreatedAt: 1, UpdatedAt: 1}).Error)
	key, _, err := repo.NewAPIKeyRepo(ctx).CreateAppDataKey(ctx, "batch ensure", appID, 1, 1, []string{"uns.read", "uns.write"})
	testrequire.NoError(t, err)
	ctx = contextx.WithSubject(ctx, contextx.Subject{UserID: 1, AuthType: "apiKey", APIKeyID: key.ID, KeyType: "app",
		APIKeyUsageType: repo.APIKeyUsageAppData, APIKeyAppID: appID, ResourceKeys: map[string]struct{}{"uns.read": {}, "uns.write": {}}})
	service := New(unsmeta.New(), func(_ context.Context, subject contextx.Subject) (contextx.Subject, error) { return subject, nil })
	ensure := func(dryRun bool, declarations []AppCollectionDeclaration) ([]map[string]any, error) {
		raw, err := json.Marshal(map[string]any{"collections": declarations, "dryRun": dryRun})
		testrequire.NoError(t, err)
		value, err := service.Execute(ctx, "appCollectionsEnsure", raw)
		if err != nil {
			return nil, err
		}
		response := value.(map[string]any)
		testrequire.Equal(t, appID, response["appId"])
		return response["results"].([]map[string]any), nil
	}

	schema := &unsmeta.Schema{Type: "object", AdditionalProperties: new(bool), Properties: map[string]unsmeta.Schema{"amount": {Type: "integer"}}}
	index := unsmeta.IndexSpec{Path: "amount", Unique: true}
	declarations := make([]AppCollectionDeclaration, 75)
	for i := range declarations {
		name := fmt.Sprintf("orders-%02d", i)
		declarations[i] = AppCollectionDeclaration{Alias: name, Name: name, DirectoryPath: []string{"Orders"},
			RecordSchema: schema, Indexes: []unsmeta.IndexSpec{index}}
	}
	created, err := ensure(false, declarations)
	testrequire.NoError(t, err)
	testrequire.Len(t, created, len(declarations))
	for _, result := range created {
		testrequire.Equal(t, "created", result["status"])
	}

	for range 2 {
		testrequire.NoError(t, unsmeta.ReconcileQueryIndex(ctx))
	}
	var readyTasks []repo.UnsMeta
	testrequire.NoError(t, db.Where("kind='index_state' AND data->>'type'='queryIndexTask' AND data->>'status'='ready'").Find(&readyTasks).Error)
	readyCollections := map[string]bool{}
	for _, task := range readyTasks {
		var ready struct{ CollectionID string }
		testrequire.NoError(t, json.Unmarshal(task.Data, &ready))
		readyCollections[ready.CollectionID] = true
	}
	testrequire.Len(t, readyCollections, 2)

	var stateQueries, physicalQueries int
	countIndexQueries := func(tx *gorm.DB) {
		sql := tx.Statement.SQL.String()
		if strings.Contains(sql, "kind='index_state'") {
			stateQueries++
		}
		if strings.Contains(sql, "JOIN pg_index") {
			physicalQueries++
		}
	}
	const callback = "test:app-ensure-index-states"
	testrequire.NoError(t, db.Callback().Query().After("gorm:query").Register(callback, countIndexQueries))
	testrequire.NoError(t, db.Callback().Row().After("gorm:row").Register(callback, countIndexQueries))
	t.Cleanup(func() {
		testrequire.NoError(t, db.Callback().Row().Remove(callback))
		testrequire.NoError(t, db.Callback().Query().Remove(callback))
	})

	declarations[0].Name = "Ignored rename"
	var unchanged []map[string]any
	testrequire.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		// ensure uses a separate transaction. This lock is held until ensure returns.
		if err := tx.Exec("SELECT pg_advisory_xact_lock_shared(814206108)").Error; err != nil {
			return err
		}
		var err error
		unchanged, err = ensure(false, declarations)
		return err
	}))
	testrequire.Equal(t, 1, stateQueries, "one status query for all 75 Collections")
	testrequire.Equal(t, 1, physicalQueries, "one query for physical index validity")
	testrequire.Len(t, unchanged, len(declarations))
	for i, result := range unchanged {
		testrequire.Equal(t, declarations[i].Alias, result["alias"])
		testrequire.Equal(t, created[i]["collectionId"], result["collectionId"])
		testrequire.Equal(t, created[i]["revision"], result["revision"])
		testrequire.Equal(t, "unchanged", result["status"])
		states := result["indexStatus"].([]unsmeta.IndexState)
		testrequire.Len(t, states, 1)
		testrequire.Equal(t, index, states[0].Spec)
		expectedState := "pending"
		if readyCollections[result["collectionId"].(string)] {
			expectedState = "ready"
		}
		testrequire.Equal(t, expectedState, states[0].State, declarations[i].Alias)
	}
	testrequire.Contains(t, unchanged[0]["ignored"], map[string]any{
		"path": "name", "reason": "ANNOTATION_NOT_APPLIED", "message": "Existing Collection name is retained",
	})

	wideAlias := declarations[0]
	wideAlias.Alias = "orders-alternate"
	wideAlias.RecordSchema = &unsmeta.Schema{Type: "object", AdditionalProperties: new(bool),
		Properties: map[string]unsmeta.Schema{"amount": {Type: "integer"}, "note": {Type: "string"}}}
	newIndex := unsmeta.IndexSpec{Path: "note", Unique: true}
	wideAlias.Indexes = []unsmeta.IndexSpec{index, newIndex}
	grant, err := json.Marshal(Grant{Alias: wideAlias.Alias, CollectionID: created[0]["collectionId"].(string),
		Permissions: []string{"record:read", "record:write"}})
	testrequire.NoError(t, err)
	testrequire.NoError(t, db.Exec(`UPDATE public.uns_meta SET data=jsonb_set(data, '{collections}',
		(data->'collections') || jsonb_build_array(?::jsonb)), revision=revision+1 WHERE kind='app' AND id=?`, string(grant), appID).Error)
	duplicateAliases := []AppCollectionDeclaration{declarations[0], wideAlias}

	preview, err := ensure(true, duplicateAliases)
	testrequire.NoError(t, err)
	testrequire.Len(t, preview, 2)
	testrequire.Equal(t, unchanged[0], preview[0])
	testrequire.Equal(t, "widened", preview[1]["status"])
	testrequire.Equal(t, created[0]["revision"], preview[1]["revision"])
	testrequire.Equal(t, unchanged[0]["indexStatus"], preview[1]["indexStatus"])

	updated, err := ensure(false, duplicateAliases)
	testrequire.NoError(t, err)
	testrequire.Len(t, updated, 2)
	testrequire.Equal(t, unchanged[0], updated[0], "the first alias keeps the pre-write revision and index status")
	testrequire.Equal(t, "widened", updated[1]["status"])
	testrequire.Equal(t, created[0]["collectionId"], updated[1]["collectionId"])
	testrequire.Equal(t, created[0]["revision"].(int64)+1, updated[1]["revision"])
	states := updated[1]["indexStatus"].([]unsmeta.IndexState)
	testrequire.Len(t, states, 2)
	testrequire.Equal(t, newIndex, states[1].Spec)
	testrequire.Equal(t, "pending", states[1].State)
}

func TestZeroCollectionNativeAppKeyCreateAndRuntimeEnsureEndToEnd(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	ctx := context.Background()

	newNativeApp := func(name string) string {
		appID := uuid.NewString()
		raw, err := json.Marshal(AppData{
			Header:      Header{SchemaVersion: 1, Name: name},
			Status:      "active",
			Entry:       &AppEntry{BasePath: "/apps/" + appID, Path: "/"},
			Collections: []Grant{},
		})
		testrequire.NoError(t, err)
		testrequire.NoError(t, db.Create(&repo.UnsMeta{Kind: "app", ID: appID, Data: raw, Revision: 1}).Error)
		testrequire.NoError(t, store.CommonDB().Create(&repo.AppInstallation{
			AppID: appID, ReleaseID: uuid.NewString(), Manifest: json.RawMessage(`{}`),
			DesiredState: "running", Status: "running", Stage: "ready", CreatedAt: 1, UpdatedAt: 1,
		}).Error)
		return appID
	}

	subjectFromRawKey := func(rawKey string) context.Context {
		t.Helper()
		detail, err := repo.NewAPIKeyRepo(ctx).ValidateAPIKeyDetail(ctx, rawKey)
		testrequire.NoError(t, err)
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
		})
	}

	service := New(unsmeta.New(), func(_ context.Context, subject contextx.Subject) (contextx.Subject, error) { return subject, nil })

	// Create a foreign business Collection that the zero-collection native App has no grant for.
	foreignCollectionID := uuid.NewString()
	foreignSchema := &unsmeta.Schema{
		Type:                 "object",
		AdditionalProperties: new(bool),
		Properties:           map[string]unsmeta.Schema{"title": {Type: "string"}},
	}
	_, err := unsmeta.New().Save(ctx, foreignCollectionID, "collection", 0, unsmeta.Document{
		SchemaVersion: 1, Name: "Foreign Collection", RecordSchema: foreignSchema,
	})
	testrequire.NoError(t, err)
	otherAppID := newNativeApp("Other Native App")
	testrequire.NoError(t, db.Exec("UPDATE public.uns_meta SET native_owner_app=? WHERE kind='collection' AND id=?", otherAppID, foreignCollectionID).Error)

	// 1. Issuer with full data permissions issues a real key via appKeyCreate for a 0-collection native App.
	appID := newNativeApp("Zero Collection Native App")
	fullIssuer := contextx.WithSubject(ctx, contextx.Subject{
		UserID:   1,
		AuthType: "session",
		ResourceKeys: map[string]struct{}{
			"uns.read": {}, "uns.write": {}, "uns.delete": {},
			"uns.app.manage": {}, "uns.app.credentials": {},
		},
	})
	createReq, err := json.Marshal(AppKeyRequest{AppID: appID, Name: "zero-collection-key"})
	testrequire.NoError(t, err)
	createdRaw, err := service.Execute(fullIssuer, "appKeyCreate", createReq)
	testrequire.NoError(t, err)
	created := createdRaw.(AppKeyCreated)
	testrequire.ElementsMatch(t, []string{"uns.read", "uns.write", "uns.delete"}, created.ResourceKeys)

	appCtx := subjectFromRawKey(created.APIKey)

	// 2. Runtime appCollectionsEnsure succeeds on the initially empty App.
	recordSchema := &unsmeta.Schema{
		Type:                 "object",
		AdditionalProperties: new(bool),
		Properties:           map[string]unsmeta.Schema{"title": {Type: "string"}},
	}
	ensureReq, err := json.Marshal(map[string]any{
		"collections": []AppCollectionDeclaration{{
			Alias: "tasks", Name: "Tasks", DirectoryPath: []string{"Runtime"}, RecordSchema: recordSchema,
		}},
	})
	testrequire.NoError(t, err)
	ensuredRaw, err := service.Execute(appCtx, "appCollectionsEnsure", ensureReq)
	testrequire.NoError(t, err)
	results := ensuredRaw.(map[string]any)["results"].([]map[string]any)
	testrequire.Len(t, results, 1)
	testrequire.Equal(t, "created", results[0]["status"])
	ownedCollectionID := results[0]["collectionId"].(string)

	// 3. record.create, records query (list), and record.delete succeed on the App's own collection.
	_, err = service.Apply(appCtx, Batch{
		Mode: "sync",
		Items: []Change{{
			OpID:         "create-task",
			Action:       "record.create",
			CollectionID: Identity{ID: ownedCollectionID},
			ID:           Identity{ID: "task-1"},
			Data:         json.RawMessage(`{"title":"bootstrapped"}`),
		}},
	})
	testrequire.NoError(t, err)

	listResp, err := service.DataQuery(appCtx, "records", DataQueries{
		Queries: []DataQuery{{QueryID: "list", CollectionID: ownedCollectionID, Pipeline: []map[string]json.RawMessage{}}},
	})
	testrequire.NoError(t, err)
	listResults := listResp.(map[string]any)["results"].([]map[string]any)
	testrequire.Len(t, listResults, 1)
	testrequire.Len(t, listResults[0]["items"], 1)

	_, err = service.Apply(appCtx, Batch{
		Mode: "sync",
		Items: []Change{{
			OpID:             "delete-task",
			Action:           "record.delete",
			CollectionID:     Identity{ID: ownedCollectionID},
			ID:               Identity{ID: "task-1"},
			ExpectedRevision: 1,
		}},
	})
	testrequire.NoError(t, err)

	// 4. Cross-App / unauthorized collection read, write, delete, and metadata mutation remain strictly 403.
	_, err = service.Apply(appCtx, Batch{
		Mode: "sync",
		Items: []Change{{
			OpID:         "foreign-write",
			Action:       "record.create",
			CollectionID: Identity{ID: foreignCollectionID},
			ID:           Identity{ID: "intrusion-1"},
			Data:         json.RawMessage(`{"title":"blocked"}`),
		}},
	})
	var fault *Fault
	testrequire.ErrorAs(t, err, &fault)
	testrequire.Equal(t, "FORBIDDEN", fault.Code)

	_, err = service.DataQuery(appCtx, "records", DataQueries{
		Queries: []DataQuery{{QueryID: "foreign-read", CollectionID: foreignCollectionID, Pipeline: []map[string]json.RawMessage{}}},
	})
	fault = nil
	testrequire.ErrorAs(t, err, &fault)
	testrequire.Equal(t, "FORBIDDEN", fault.Code)

	_, err = service.Apply(appCtx, Batch{
		Mode: "sync",
		Items: []Change{{
			OpID:   "meta-escape",
			Action: "meta.create",
			Kind:   "collection",
			ID:     Identity{ID: uuid.NewString()},
			Data:   json.RawMessage(`{"schemaVersion":1,"name":"Escaped"}`),
		}},
	})
	fault = nil
	testrequire.ErrorAs(t, err, &fault)
	testrequire.Equal(t, "FORBIDDEN", fault.Code)

	// 5. Issuer without uns.write MUST NOT escalate: key gets only uns.read and appCollectionsEnsure is rejected with 403.
	readOnlyAppID := newNativeApp("Read-Only Issuer Native App")
	readOnlyIssuer := contextx.WithSubject(ctx, contextx.Subject{
		UserID:   1,
		AuthType: "session",
		ResourceKeys: map[string]struct{}{
			"uns.read": {}, "uns.app.manage": {}, "uns.app.credentials": {},
		},
	})
	roReq, err := json.Marshal(AppKeyRequest{AppID: readOnlyAppID, Name: "readonly-issuer-key"})
	testrequire.NoError(t, err)
	roCreatedRaw, err := service.Execute(readOnlyIssuer, "appKeyCreate", roReq)
	testrequire.NoError(t, err)
	roCreated := roCreatedRaw.(AppKeyCreated)
	testrequire.Equal(t, []string{"uns.read"}, roCreated.ResourceKeys)

	roAppCtx := subjectFromRawKey(roCreated.APIKey)
	_, err = service.Execute(roAppCtx, "appCollectionsEnsure", ensureReq)
	fault = nil
	testrequire.ErrorAs(t, err, &fault)
	testrequire.Equal(t, "FORBIDDEN", fault.Code)

	// 6. Issuer with uns.write but without uns.delete gets uns.write only (never escalates to uns.delete).
	writeNoDeleteAppID := newNativeApp("Write-No-Delete Issuer Native App")
	writeOnlyIssuer := contextx.WithSubject(ctx, contextx.Subject{
		UserID:   1,
		AuthType: "session",
		ResourceKeys: map[string]struct{}{
			"uns.read": {}, "uns.write": {}, "uns.app.manage": {}, "uns.app.credentials": {},
		},
	})
	woReq, err := json.Marshal(AppKeyRequest{AppID: writeNoDeleteAppID, Name: "write-no-delete-key"})
	testrequire.NoError(t, err)
	woCreatedRaw, err := service.Execute(writeOnlyIssuer, "appKeyCreate", woReq)
	testrequire.NoError(t, err)
	woCreated := woCreatedRaw.(AppKeyCreated)
	testrequire.ElementsMatch(t, []string{"uns.read", "uns.write"}, woCreated.ResourceKeys)
	testrequire.NotContains(t, woCreated.ResourceKeys, "uns.delete")

	woAppCtx := subjectFromRawKey(woCreated.APIKey)
	woEnsuredRaw, err := service.Execute(woAppCtx, "appCollectionsEnsure", ensureReq)
	testrequire.NoError(t, err)
	woCollectionID := woEnsuredRaw.(map[string]any)["results"].([]map[string]any)[0]["collectionId"].(string)
	_, err = service.Apply(woAppCtx, Batch{
		Mode: "sync",
		Items: []Change{{
			OpID:         "create-wo",
			Action:       "record.create",
			CollectionID: Identity{ID: woCollectionID},
			ID:           Identity{ID: "item-1"},
			Data:         json.RawMessage(`{"title":"ok"}`),
		}},
	})
	testrequire.NoError(t, err)
	_, err = service.Apply(woAppCtx, Batch{
		Mode: "sync",
		Items: []Change{{
			OpID:             "delete-wo-blocked",
			Action:           "record.delete",
			CollectionID:     Identity{ID: woCollectionID},
			ID:               Identity{ID: "item-1"},
			ExpectedRevision: 1,
		}},
	})
	fault = nil
	testrequire.ErrorAs(t, err, &fault)
	testrequire.Equal(t, "FORBIDDEN", fault.Code)
}
