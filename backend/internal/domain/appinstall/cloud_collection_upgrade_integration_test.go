package appinstall

// App Bundle Collection 升级回归：验证声明演进、数据保留、权限边界、预览计划与事务失败回滚。
import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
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

func commitCloudUpgradeVersion(t *testing.T, store *repo.Store, appID string, bundle Bundle, packageHash string, create bool) {
	t.Helper()
	manifest, err := json.Marshal(bundle)
	require.NoError(t, err)
	values := map[string]any{
		"release_id": uuid.NewString(), "manifest": manifest, "package_sha256": packageHash,
		"name": bundle.Name, "desired_state": "running", "status": "running", "stage": "ready", "revision": 1,
		"created_at": int64(1), "updated_at": int64(1),
	}
	if create {
		row := repo.AppInstallation{AppID: appID, ReleaseID: values["release_id"].(string), Manifest: manifest, PackageSHA256: packageHash, Name: bundle.Name, DesiredState: "running", Status: "running", Stage: "ready", Revision: 1, CreatedAt: 1, UpdatedAt: 1}
		require.NoError(t, store.CommonDB().Create(&row).Error)
		return
	}
	delete(values, "created_at")
	require.NoError(t, store.CommonDB().Model(&repo.AppInstallation{}).Where("app_id=?", appID).Updates(values).Error)
}

func upgradeCloudManifest(collections ...CloudCollection) *CloudCollections {
	manifest := &CloudCollections{AppName: "Upgrade fixture", FormatVersion: 1}
	manifest.Source.WorkspaceID = "upgrade-workspace"
	manifest.Source.AppID = "upgrade-source-app"
	manifest.Collections = collections
	return manifest
}

func upgradeCloudCollection(id, alias string, valueSchema *unsmeta.Schema, records ...cloudRecord) CloudCollection {
	collection := CloudCollection{
		CollectionID: id, Alias: alias, Name: alias, OwnerAppID: "upgrade-source-app", OwnedBySourceApp: true,
		DirectoryPath: []string{"Upgrade"}, RecordSchema: valueSchema, Records: records,
	}
	if valueSchema != nil {
		if _, exists := valueSchema.Properties["value"]; exists {
			collection.Indexes = []unsmeta.IndexSpec{{Path: "value"}}
		}
	}
	return collection
}

func upgradeCloudSchema(properties map[string]unsmeta.Schema, required ...string) *unsmeta.Schema {
	return &unsmeta.Schema{Type: "object", Properties: properties, Required: required, AdditionalProperties: new(bool)}
}

func TestCloudCollectionUpgradeLegacyClientsOmitPlanDigest(t *testing.T) {
	var request InstallRequest
	require.NoError(t, json.Unmarshal([]byte(`{"appId":"legacy-client"}`), &request))
	require.Empty(t, request.CollectionPlanDigest)
	var bundle Bundle
	require.NoError(t, json.Unmarshal([]byte(`{"name":"legacy package"}`), &bundle))
	require.Empty(t, bundle.CollectionPlanDigest)
}

func TestCloudCollectionUpgradeDeclarationValidation(t *testing.T) {
	originalCollection := upgradeCloudCollection("records", "readings", upgradeCloudSchema(map[string]unsmeta.Schema{"value": {Type: "number"}}, "value"))
	originalCollection.Permissions = []string{"record:read"}
	original := upgradeCloudManifest(originalCollection)
	added := upgradeCloudManifest(original.Collections[0], upgradeCloudCollection("alarms", "alarms", upgradeCloudSchema(map[string]unsmeta.Schema{"message": {Type: "string"}}, "message")))
	require.NoError(t, validateCloudSnapshotReplacement(original, added), "a package may add a declaration while retaining local data")
	removed := upgradeCloudManifest()
	require.NoError(t, validateCloudSnapshotReplacement(original, removed), "removing a package declaration must not require deleting its local Collection")
	differentSource := upgradeCloudManifest(original.Collections[0])
	differentSource.Source.AppID = "another-source"
	require.Error(t, validateCloudSnapshotReplacement(original, differentSource))
}

func TestCloudCollectionUpgradeSchemaDetailsIncludeObjectConstraints(t *testing.T) {
	before := upgradeCloudSchema(map[string]unsmeta.Schema{"value": {Type: "number"}}, "value")
	after := upgradeCloudSchema(map[string]unsmeta.Schema{"value": {Type: "number"}, "note": {Type: "string"}}, "value")
	details := cloudSchemaDetails(before, after, "recordSchema")
	require.Len(t, details, 1)
	require.Equal(t, "recordSchema.note", details[0].Path)
	require.Equal(t, "absent", details[0].Before)
	require.Contains(t, details[0].After, `"type":"string"`)

	relaxed := upgradeCloudSchema(map[string]unsmeta.Schema{"value": {Type: "number"}})
	details = cloudSchemaDetails(before, relaxed, "recordSchema")
	require.NotEmpty(t, details)
	require.Equal(t, "recordSchema", details[0].Path)
	require.Contains(t, details[0].Before, `"required":["value"]`)
	require.NotContains(t, details[0].After, `"required"`)

	arrayBefore := &unsmeta.Schema{Type: "array", Items: &unsmeta.Schema{Type: "object", Properties: map[string]unsmeta.Schema{"value": {Type: "number"}}}}
	arrayAfter := &unsmeta.Schema{Type: "array", Items: &unsmeta.Schema{Type: "object", Properties: map[string]unsmeta.Schema{"value": {Type: "number"}, "note": {Type: "string"}}}}
	details = cloudSchemaDetails(arrayBefore, arrayAfter, "recordSchema.items")
	require.NotEmpty(t, details)
	require.Equal(t, "recordSchema.items[].note", details[0].Path)
	require.Contains(t, details[0].After, `"type":"string"`)
}

func TestInstalledOwnedCollectionSkipsRetired(t *testing.T) {
	retired := upgradeCloudCollection("records", "readings", upgradeCloudSchema(map[string]unsmeta.Schema{"value": {Type: "number"}}, "value"))
	retired.Retired = true
	require.Nil(t, installedOwnedCollection("app-1", &Bundle{CloudCollections: upgradeCloudManifest(retired)}, "records"))
}

func TestCloudCollectionUpgradeGrantChangesRequireReview(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{"uns.read": {}, "uns.write": {}, "uns.delete": {}, "uns.app.manage": {}}})
	management := &Management{uns: unsv2.New(unsmeta.New(), nil)}
	for _, scenario := range []struct {
		name      string
		before    []string
		after     []string
		wantError bool
	}{
		{name: "legacy nil equals explicit inferred grant", before: nil, after: []string{"record:read", "record:write", "record:delete"}},
		{name: "permission expansion", before: []string{"record:read"}, after: []string{"record:read", "record:write"}, wantError: true},
		{name: "permission reduction", before: []string{"record:read", "record:write", "record:delete"}, after: []string{"record:read"}, wantError: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			appID := uuid.NewString()
			collection := upgradeCloudCollection("records", "readings", upgradeCloudSchema(map[string]unsmeta.Schema{"value": {Type: "number"}}, "value"))
			collection.Permissions = scenario.before
			before := upgradeCloudManifest(collection)
			bundle := Bundle{Name: "Grant fixture", CloudCollections: before}
			require.NoError(t, management.provisionDefinition(ctx, InstallRequest{AppID: appID}, bundle))
			commitCloudUpgradeVersion(t, store, appID, bundle, "permissions-v1", true)

			changedCollection := collection
			changedCollection.Permissions = scenario.after
			after := upgradeCloudManifest(changedCollection)
			err := management.provisionDefinition(ctx, InstallRequest{AppID: appID}, Bundle{Name: bundle.Name, CloudCollections: after})
			if scenario.wantError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			appRow, err := repo.NewUnsMetaRepo(ctx).Get(ctx, appID, false, "app")
			require.NoError(t, err)
			var app unsv2.AppData
			require.NoError(t, json.Unmarshal(appRow.Data, &app))
			require.Len(t, app.Collections, 1)
			require.ElementsMatch(t, collection.grantPermissions(), app.Collections[0].Permissions, "equivalent legacy declarations reuse the committed grant; real permission changes leave it untouched")
		})
	}
}

func TestCloudCollectionUpgradeRetainsLocalDataAndRevocations(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	resources := map[string]struct{}{"uns.read": {}, "uns.write": {}, "uns.delete": {}, "uns.app.manage": {}}
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: resources})
	management := &Management{uns: unsv2.New(unsmeta.New(), nil)}
	appID := uuid.NewString()
	oldSchema := upgradeCloudSchema(map[string]unsmeta.Schema{"value": {Type: "number"}}, "value")
	original := upgradeCloudManifest(upgradeCloudCollection("records", "readings", oldSchema,
		cloudRecord{ID: "bundle-row", Data: json.RawMessage(`{"value":7}`)},
	))
	originalBundle := Bundle{Name: "Upgrade fixture", CloudCollections: original}
	require.NoError(t, management.provisionDefinition(ctx, InstallRequest{AppID: appID}, originalBundle))
	commitCloudUpgradeVersion(t, store, appID, originalBundle, "package-v1", true)

	collectionID := cloudResourceID(appID, "collection", "records")
	metadata := unsmeta.New()
	local, err := metadata.SaveRecord(ctx, collectionID, "local-row", 0, map[string]any{"value": 8})
	require.NoError(t, err)
	widerSchema := upgradeCloudSchema(map[string]unsmeta.Schema{"value": {Type: "number"}, "localNote": {Type: "string"}}, "value")
	definition, err := unsmeta.ReadCollectionDefinition(ctx, collectionID)
	require.NoError(t, err)
	definition.RecordSchema = widerSchema
	definition.Indexes = append(definition.Indexes, unsmeta.IndexSpec{Path: "localNote"})
	_, err = metadata.Save(ctx, collectionID, "collection", 1, definition)
	require.NoError(t, err, "local compatible schema widening should be retained by package upgrade")
	local, err = metadata.SaveRecord(ctx, collectionID, "local-row", local.Revision, map[string]any{"value": 8, "localNote": "kept"})
	require.NoError(t, err)
	// Re-provisioning the unchanged committed declaration must reuse the Collection
	// and keep the compatible local field absent from that declaration.
	require.NoError(t, management.provisionDefinition(ctx, InstallRequest{AppID: appID}, originalBundle))
	currentSchema, err := unsmeta.ReadCollectionDefinition(ctx, collectionID)
	require.NoError(t, err)
	require.Contains(t, currentSchema.RecordSchema.Properties, "localNote")
	beforeCollection, err := repo.NewUnsMetaRepo(ctx).Get(ctx, collectionID, false, "collection")
	require.NoError(t, err)

	added := upgradeCloudCollection("alarms", "alarms", upgradeCloudSchema(map[string]unsmeta.Schema{"message": {Type: "string"}}, "message"),
		cloudRecord{ID: "alarm-seed", Data: json.RawMessage(`{"message":"seed"}`)},
	)
	upgrade := upgradeCloudManifest(original.Collections[0], added)
	require.NoError(t, validateCloudSnapshotReplacement(original, upgrade))
	upgradeBundle := Bundle{Name: "Upgrade fixture", CloudCollections: upgrade}
	require.NoError(t, management.provisionDefinition(ctx, InstallRequest{AppID: appID}, upgradeBundle))
	commitCloudUpgradeVersion(t, store, appID, upgradeBundle, "package-v2", false)

	afterCollection, err := repo.NewUnsMetaRepo(ctx).Get(ctx, collectionID, false, "collection")
	require.NoError(t, err)
	require.Equal(t, beforeCollection.Data, afterCollection.Data, "existing App-owned compatible schema and collection revision remain intact")
	storedLocal, err := repo.NewUnsMetaRepo(ctx).Record(ctx, collectionID, "local-row")
	require.NoError(t, err)
	require.JSONEq(t, `{"value":8,"localNote":"kept"}`, string(storedLocal.Data))
	storedSeed, err := repo.NewUnsMetaRepo(ctx).Record(ctx, cloudResourceID(appID, "collection", "alarms"), "alarm-seed")
	require.NoError(t, err)
	require.JSONEq(t, `{"message":"seed"}`, string(storedSeed.Data))

	// Deleting a declaration from a later package keeps the local Collection and its records.
	removed := upgradeCloudManifest(added)
	require.NoError(t, validateCloudSnapshotReplacement(upgrade, removed))
	removedBundle := Bundle{Name: "Upgrade fixture", CloudCollections: removed}
	require.NoError(t, management.provisionDefinition(ctx, InstallRequest{AppID: appID}, removedBundle))
	commitCloudUpgradeVersion(t, store, appID, removedBundle, "package-v3", false)
	retained, err := repo.NewUnsMetaRepo(ctx).Get(ctx, collectionID, false, "collection")
	require.NoError(t, err)
	require.Equal(t, beforeCollection.Data, retained.Data)
	_, err = repo.NewUnsMetaRepo(ctx).Record(ctx, collectionID, "bundle-row")
	require.NoError(t, err)

	// An administrator's grant revocation stays revoked after another package upgrade.
	appRow, err := repo.NewUnsMetaRepo(ctx).Get(ctx, appID, false, "app")
	require.NoError(t, err)
	var app unsv2.AppData
	require.NoError(t, json.Unmarshal(appRow.Data, &app))
	app.Collections = nil
	encoded, err := json.Marshal(app)
	require.NoError(t, err)
	require.NoError(t, store.UnsDB().Exec("UPDATE public.uns_meta SET data=?::jsonb,revision=revision+1 WHERE kind='app' AND id=?", string(encoded), appID).Error)
	revokedPlan, err := management.previewCloudCollections(ctx, appID, removedBundle.CloudCollections)
	require.NoError(t, err)
	require.Len(t, revokedPlan, 1)
	require.Equal(t, "retain", revokedPlan[0].Action, "a revoked existing grant is retained as revoked instead of being re-granted")
	require.Empty(t, revokedPlan[0].Permissions)
	require.NoError(t, management.provisionDefinition(ctx, InstallRequest{AppID: appID}, removedBundle))
	appRow, err = repo.NewUnsMetaRepo(ctx).Get(ctx, appID, false, "app")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(appRow.Data, &app))
	require.Empty(t, app.Collections, "package upgrade must not restore an administrator-revoked grant")

	// A later package that no longer declares either Collection keeps the
	// retired lineage in the installation manifest instead of dropping it.
	nextManifest := upgradeCloudManifest()
	mergeCloudRetired(removedBundle.CloudCollections, nextManifest)
	require.Len(t, nextManifest.Collections, 1)
	require.True(t, nextManifest.Collections[0].Retired)
	nextManifestAgain := upgradeCloudManifest()
	mergeCloudRetired(nextManifest, nextManifestAgain)
	require.Len(t, nextManifestAgain.Collections, 1)
	require.True(t, nextManifestAgain.Collections[0].Retired)
	require.Equal(t, "alarms", nextManifestAgain.Collections[0].CollectionID)
}

func TestCloudCollectionUpgradePlanActionsAndDigest(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	resources := map[string]struct{}{"uns.read": {}, "uns.write": {}, "uns.delete": {}, "uns.app.manage": {}}
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: resources})
	management := &Management{uns: unsv2.New(unsmeta.New(), nil)}
	appID := uuid.NewString()
	base := upgradeCloudManifest(upgradeCloudCollection("records", "readings", upgradeCloudSchema(map[string]unsmeta.Schema{"value": {Type: "number"}}, "value")))
	plan, err := management.previewCloudCollections(ctx, appID, base)
	require.NoError(t, err)
	require.Len(t, plan, 1)
	require.Equal(t, "create", plan[0].Action)
	require.NoError(t, management.provisionDefinition(ctx, InstallRequest{AppID: appID}, Bundle{Name: "Plan fixture", CloudCollections: base}))
	// Save the installed package provenance used to distinguish a safe update from a conflicting edit.
	commitCloudUpgradeVersion(t, store, appID, Bundle{Name: "Plan fixture", CloudCollections: base}, "package-v1", true)
	plan, err = management.previewCloudCollections(ctx, appID, base)
	require.NoError(t, err)
	require.Len(t, plan, 1)
	require.Equal(t, "reuse", plan[0].Action)

	initialDigest, err := cloudCollectionPlanDigest(ctx, appID, "package-v2", base)
	require.NoError(t, err)
	repeatedDigest, err := cloudCollectionPlanDigest(ctx, appID, "package-v2", base)
	require.NoError(t, err)
	require.Equal(t, initialDigest, repeatedDigest, "unchanged plan state has a stable digest")

	collectionID := cloudResourceID(appID, "collection", "records")
	doc, err := unsmeta.ReadCollectionDefinition(ctx, collectionID)
	require.NoError(t, err)
	doc.RecordSchema = upgradeCloudSchema(map[string]unsmeta.Schema{"value": {Type: "number"}, "legacy": {Type: "string"}}, "value")
	_, err = unsmeta.New().Save(ctx, collectionID, "collection", 1, doc)
	require.NoError(t, err)
	_, err = unsmeta.New().SaveRecord(ctx, collectionID, "legacy-row", 0, map[string]any{"value": 9, "legacy": "local"})
	require.NoError(t, err)
	// Reinstalling the identical package over a local compatible widening remains
	// a valid reuse/update plan and keeps both the local schema and row unchanged.
	samePlan, err := management.previewCloudCollections(ctx, appID, base)
	require.NoError(t, err)
	require.Contains(t, []string{"reuse", "update"}, samePlan[0].Action, "unchanged package declarations over local widening remain reusable")
	require.NoError(t, management.provisionDefinition(ctx, InstallRequest{AppID: appID}, Bundle{Name: "Plan fixture", CloudCollections: base}))
	storedLegacy, err := repo.NewUnsMetaRepo(ctx).Record(ctx, collectionID, "legacy-row")
	require.NoError(t, err)
	require.JSONEq(t, `{"value":9,"legacy":"local"}`, string(storedLegacy.Data))

	updatedManifest := upgradeCloudManifest(upgradeCloudCollection("records", "readings", upgradeCloudSchema(map[string]unsmeta.Schema{"value": {Type: "number"}, "note": {Type: "string"}}, "value")))
	// A local widening stays compatible with the committed declaration and the
	// new package may itself add the same optional field: this is a safe update.
	plan, err = management.previewCloudCollections(ctx, appID, updatedManifest)
	require.NoError(t, err)
	require.Equal(t, "update", plan[0].Action)
	require.Equal(t, []string{"schema"}, plan[0].Changes)
	require.NotEmpty(t, plan[0].ChangeDetails)
	changedDigest, err := cloudCollectionPlanDigest(ctx, appID, "package-v2", updatedManifest)
	require.NoError(t, err)
	require.NotEqual(t, initialDigest, changedDigest, "a definition revision and package change invalidate the preview digest")
	staleRequest := InstallRequest{AppID: appID, CollectionPlanDigest: initialDigest, packageDigest: "package-v2"}
	err = management.provisionDefinition(ctx, staleRequest, Bundle{Name: "Plan fixture", CloudCollections: updatedManifest})
	require.ErrorContains(t, err, "Collection plan changed after preview", "a stale preview digest cannot commit an upgrade")

	// A fresh digest computed from the current state commits the same upgrade.
	currentDigest, err := cloudCollectionPlanDigest(ctx, appID, "package-v2", updatedManifest)
	require.NoError(t, err)
	require.NoError(t, management.provisionDefinition(ctx, InstallRequest{AppID: appID, CollectionPlanDigest: currentDigest, packageDigest: "package-v2"}, Bundle{Name: "Plan fixture", CloudCollections: updatedManifest}))
	currentSchema, err := unsmeta.ReadCollectionDefinition(ctx, collectionID)
	require.NoError(t, err)
	require.Contains(t, currentSchema.RecordSchema.Properties, "legacy", "the merged update preserves locally evolved fields")
	require.Contains(t, currentSchema.RecordSchema.Properties, "note")
	storedLegacy, err = repo.NewUnsMetaRepo(ctx).Record(ctx, collectionID, "legacy-row")
	require.NoError(t, err)
	require.JSONEq(t, `{"value":9,"legacy":"local"}`, string(storedLegacy.Data))

	retainedManifest := upgradeCloudManifest()
	mergeCloudRetired(updatedManifest, retainedManifest)
	require.Len(t, retainedManifest.Collections, 1)
	require.True(t, retainedManifest.Collections[0].Retired)
	plan, err = management.previewCloudCollections(ctx, appID, retainedManifest)
	require.NoError(t, err)
	require.Equal(t, "retain", plan[0].Action, "removed package declarations remain visible for explicit local retention")

	appRow, err := repo.NewUnsMetaRepo(ctx).Get(ctx, appID, false, "app")
	require.NoError(t, err)
	_, err = unsmeta.New().State(ctx, appID, appRow.Revision, false, "app")
	require.NoError(t, err)
	_, err = management.previewCloudCollections(ctx, appID, updatedManifest)
	require.ErrorContains(t, err, recycleBinAppMessage, "an App in the recycle bin gets the restore hint before collection checks")
	_, err = cloudCollectionPlanDigest(ctx, appID, "package-v3", retainedManifest)
	require.ErrorContains(t, err, recycleBinAppMessage, "an App in the recycle bin gets an explicit restore hint")
}

func TestCloudCollectionUpgradeRejectsConflictsAndNarrowing(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{"uns.read": {}, "uns.write": {}, "uns.delete": {}, "uns.app.manage": {}}})
	management := &Management{uns: unsv2.New(unsmeta.New(), nil)}
	appID := uuid.NewString()
	original := upgradeCloudManifest(upgradeCloudCollection("records", "readings", upgradeCloudSchema(map[string]unsmeta.Schema{"value": {Type: "number"}, "note": {Type: "string"}}, "value"),
		cloudRecord{ID: "bundle-row", Data: json.RawMessage(`{"value":7,"note":"package"}`)},
	))
	originalBundle := Bundle{Name: "Conflict fixture", CloudCollections: original}
	require.NoError(t, management.provisionDefinition(ctx, InstallRequest{AppID: appID}, originalBundle))
	commitCloudUpgradeVersion(t, store, appID, originalBundle, "conflict-package-v1", true)
	collectionID := cloudResourceID(appID, "collection", "records")

	// Identity, ownership, and unsafe definition changes are rejected through provisioning.
	sameAliasDifferentID := upgradeCloudManifest(upgradeCloudCollection("other-records", "readings", original.Collections[0].RecordSchema))
	require.Error(t, management.provisionDefinition(ctx, InstallRequest{AppID: appID}, Bundle{Name: "Conflict fixture", CloudCollections: sameAliasDifferentID}))
	ownershipChanged := upgradeCloudManifest(original.Collections[0])
	ownershipChanged.Collections[0].OwnedBySourceApp = false
	ownershipChanged.Collections[0].OwnerAppID = ""
	require.Error(t, management.provisionDefinition(ctx, InstallRequest{AppID: appID}, Bundle{Name: "Conflict fixture", CloudCollections: ownershipChanged}))
	ownerTransferred := upgradeCloudManifest(original.Collections[0])
	ownerTransferred.Collections[0].OwnerAppID = "different-source-owner"
	require.Error(t, management.provisionDefinition(ctx, InstallRequest{AppID: appID}, Bundle{Name: "Conflict fixture", CloudCollections: ownerTransferred}))
	definitionChanged := upgradeCloudManifest(original.Collections[0])
	definitionChanged.Collections[0].SampleSchema = &unsmeta.Schema{Type: "object"}
	require.Error(t, management.provisionDefinition(ctx, InstallRequest{AppID: appID}, Bundle{Name: "Conflict fixture", CloudCollections: definitionChanged}))

	// A different source cannot adopt the existing local identity, even when the alias matches.
	foreign := upgradeCloudManifest(original.Collections[0])
	foreign.Source.AppID = "foreign-source"
	foreign.Collections[0].OwnerAppID = "foreign-source"
	foreign.Collections[0].CollectionID = "foreign-records"
	foreign.Collections[0].Permissions = []string{"record:read"}
	foreign.Collections[0].OwnedBySourceApp = false
	require.Error(t, management.provisionDefinition(ctx, InstallRequest{AppID: appID}, Bundle{Name: "Conflict fixture", CloudCollections: foreign}))

	// A package declaration may not transfer the metadata row's native owner.
	require.NoError(t, store.UnsDB().Exec("UPDATE public.uns_meta SET native_owner_app=? WHERE kind='collection' AND id=?", uuid.NewString(), collectionID).Error)
	require.Error(t, management.provisionDefinition(ctx, InstallRequest{AppID: appID}, Bundle{Name: "Conflict fixture", CloudCollections: original}))

	// The new package genuinely removes an optional field from the committed
	// declaration. A local row still uses that field, so this is a real narrowing.
	_, err := unsmeta.New().SaveRecord(ctx, collectionID, "wide-row", 0, map[string]any{"value": 9, "note": "local"})
	require.NoError(t, err)
	// Restore the expected owner for the schema compatibility path.
	require.NoError(t, store.UnsDB().Exec("UPDATE public.uns_meta SET native_owner_app=? WHERE kind='collection' AND id=?", appID, collectionID).Error)
	narrow := upgradeCloudManifest(upgradeCloudCollection("records", "readings", upgradeCloudSchema(map[string]unsmeta.Schema{"value": {Type: "number"}}, "value"),
		cloudRecord{ID: "bundle-row", Data: json.RawMessage(`{"value":7}`)},
	))
	require.Error(t, management.provisionDefinition(ctx, InstallRequest{AppID: appID}, Bundle{Name: "Conflict fixture", CloudCollections: narrow}), "a new package cannot narrow its committed declaration or remove locally used fields")
}

// After a provisioned v15 upgrade whose runtime activation failed, an
// administrator revokes the new grant. The stored common manifest may still be
// v14, so only the UNS-persisted native_app_alias lineage proves the grant
// existed. A retry must never resurrect it while keeping data and definition.
func TestCloudCollectionUpgradeNeverResurrectsRevokedGrantAfterFailedManifestCommit(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{"uns.read": {}, "uns.write": {}, "uns.delete": {}, "uns.app.manage": {}}})
	management := &Management{uns: unsv2.New(unsmeta.New(), nil)}
	appID := uuid.NewString()
	v14 := upgradeCloudManifest(upgradeCloudCollection("records", "readings", upgradeCloudSchema(map[string]unsmeta.Schema{"value": {Type: "number"}}, "value")))
	v14Bundle := Bundle{Name: "Lineage fixture", CloudCollections: v14}
	require.NoError(t, management.provisionDefinition(ctx, InstallRequest{AppID: appID}, v14Bundle))
	commitCloudUpgradeVersion(t, store, appID, v14Bundle, "package-v14", true)

	added := upgradeCloudCollection("alarms", "alarms", upgradeCloudSchema(map[string]unsmeta.Schema{"message": {Type: "string"}}, "message"),
		cloudRecord{ID: "alarm-seed", Data: json.RawMessage(`{"message":"seed"}`)},
	)
	v15 := upgradeCloudManifest(v14.Collections[0], added)
	v15Bundle := Bundle{Name: "Lineage fixture", CloudCollections: v15}
	require.NoError(t, management.provisionDefinition(ctx, InstallRequest{AppID: appID}, v15Bundle))
	alarmID := cloudResourceID(appID, "collection", "alarms")
	alarmRow, err := repo.NewUnsMetaRepo(ctx).Get(ctx, alarmID, true, "collection")
	require.NoError(t, err)
	require.NotEmpty(t, alarmRow.NativeAppAlias, "the new Collection carries persistent runtime lineage")

	// The runtime failed, so the common manifest commit still holds v14 while
	// the UNS namespace already holds the v15 Collection and grant.
	require.NoError(t, store.UnsDB().Exec("UPDATE public.uns_meta SET data=jsonb_set(data,'{collections}','[]'::jsonb),revision=revision+1 WHERE kind='app' AND id=?", appID).Error)
	require.NoError(t, management.provisionDefinition(ctx, InstallRequest{AppID: appID}, v15Bundle))
	appRow, err := repo.NewUnsMetaRepo(ctx).Get(ctx, appID, false, "app")
	require.NoError(t, err)
	var app unsv2.AppData
	require.NoError(t, json.Unmarshal(appRow.Data, &app))
	require.Empty(t, app.Collections, "the revoked alarm grant must stay revoked on retry")
	retained, err := repo.NewUnsMetaRepo(ctx).Get(ctx, alarmID, false, "collection")
	require.NoError(t, err)
	require.Equal(t, alarmRow.Data, retained.Data, "definition and records survive the failed activation")
	var records int64
	require.NoError(t, store.UnsDB().Table("uns_record").Where("collection_id=?", alarmID).Count(&records).Error)
	require.EqualValues(t, 1, records)
}

// Shared Collections have no owned alias column. The deterministic UNS row
// itself must still prove a prior grant when the common manifest commit failed,
// so a revoked shared grant cannot be resurrected on retry.
func TestCloudCollectionUpgradeNeverResurrectsRevokedSharedGrantAfterFailedManifestCommit(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{"uns.read": {}, "uns.write": {}, "uns.delete": {}, "uns.app.manage": {}}})
	management := &Management{uns: unsv2.New(unsmeta.New(), nil)}
	appID := uuid.NewString()
	shared := upgradeCloudCollection("shared", "shared", upgradeCloudSchema(map[string]unsmeta.Schema{"value": {Type: "number"}}, "value"))
	shared.OwnedBySourceApp = false
	shared.OwnerAppID = ""
	shared.DirectoryPath = nil
	shared.Indexes = []unsmeta.IndexSpec{} // Cloud exports an empty array. UNS omits it.
	bundle := Bundle{Name: "Shared lineage fixture", CloudCollections: upgradeCloudManifest(shared)}
	require.NoError(t, management.provisionDefinition(ctx, InstallRequest{AppID: appID}, bundle))
	sharedID := cloudResourceID(appID, "collection", "shared")
	sharedRow, err := repo.NewUnsMetaRepo(ctx).Get(ctx, sharedID, true, "collection")
	require.NoError(t, err)
	require.Empty(t, sharedRow.NativeOwnerApp, "shared Collection is not owned by the App")
	plan, err := management.previewCloudCollections(ctx, appID, bundle.CloudCollections)
	require.NoError(t, err)
	require.Len(t, plan, 1)
	require.Equal(t, "reuse", plan[0].Action)
	require.Empty(t, plan[0].ChangeDetails)
	require.NoError(t, store.UnsDB().Exec("UPDATE public.uns_meta SET data=jsonb_set(data,'{collections}','[]'::jsonb),revision=revision+1 WHERE kind='app' AND id=?", appID).Error)
	plan, err = management.previewCloudCollections(ctx, appID, bundle.CloudCollections)
	require.NoError(t, err)
	require.Len(t, plan, 1)
	require.Equal(t, "retain", plan[0].Action)
	require.Empty(t, plan[0].Permissions)
	require.NoError(t, management.provisionDefinition(ctx, InstallRequest{AppID: appID}, bundle))
	appRow, err := repo.NewUnsMetaRepo(ctx).Get(ctx, appID, false, "app")
	require.NoError(t, err)
	var app unsv2.AppData
	require.NoError(t, json.Unmarshal(appRow.Data, &app))
	require.Empty(t, app.Collections, "the revoked shared grant must stay revoked on retry")
}

func TestCloudCollectionUpgradeRecycleBinRejectsQueuedInstall(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{"uns.app.manage": {}}})
	appID := uuid.NewString()
	require.NoError(t, store.UnsDB().Create(&repo.UnsMeta{
		Kind: "app", ID: appID, Revision: 1, DeletedAt: 5000,
		Data: json.RawMessage(`{"name":"Trashed App","collections":[],"roles":[],"members":[],"status":"active"}`),
	}).Error)
	assets, err := asset.New(ctx, asset.Config{Driver: "local", FileRoot: t.TempDir()})
	require.NoError(t, err)
	runCtx, cancel := context.WithCancel(context.Background())
	management := &Management{assets: assets, runtime: &Service{}, root: t.TempDir(), installLocks: map[string]*sync.Mutex{}, ctx: runCtx, cancel: cancel}
	t.Cleanup(management.Close)
	path := writeBundleZip(t, map[string]string{
		"meta.json":    `{"name":"Trashed update","appId":"trashed-source","runtime":{"entry":"server.mjs"}}`,
		"package.json": `{"name":"trashed-update","scripts":{"build":"vite build"}}`,
		"server.mjs":   "console.log('trashed');",
	})
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	upload, err := assets.UploadContent(ctx, asset.UploadContentCommand{
		FileName: "trashed-update.zip", ContentType: "application/zip", Size: int64(len(data)), Reader: bytes.NewReader(data), UserID: 1,
	})
	require.NoError(t, err)
	_, err = management.Install(ctx, InstallRequest{AppID: appID, FileID: upload["filePath"].(string), IdempotencyKey: "trashed-update"})
	require.ErrorContains(t, err, recycleBinAppMessage)
	require.False(t, errors.Is(err, repo.ErrConflict), "the queued install guard must return the fixed recycle-bin message")
	var jobs int64
	require.NoError(t, store.CommonDB().Table("sys_async_job").Count(&jobs).Error)
	require.Zero(t, jobs, "a recycle-bin rejection must not create an installation job")
}

func TestCloudCollectionUpgradeFailureRollsBack(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{"uns.read": {}, "uns.write": {}, "uns.delete": {}, "uns.app.manage": {}}})
	management := &Management{uns: unsv2.New(unsmeta.New(), nil)}
	appID := uuid.NewString()
	initial := upgradeCloudManifest(upgradeCloudCollection("records", "readings", upgradeCloudSchema(map[string]unsmeta.Schema{"value": {Type: "number"}}, "value"),
		cloudRecord{ID: "bundle-row", Data: json.RawMessage(`{"value":7}`)},
	))
	require.NoError(t, management.provisionDefinition(ctx, InstallRequest{AppID: appID}, Bundle{Name: "Atomic upgrade fixture", CloudCollections: initial}))
	appRowBefore, err := repo.NewUnsMetaRepo(ctx).Get(ctx, appID, false, "app")
	require.NoError(t, err)
	bad := upgradeCloudManifest(initial.Collections[0], upgradeCloudCollection("invalid", "invalid", upgradeCloudSchema(map[string]unsmeta.Schema{"value": {Type: "number"}}, "value"),
		cloudRecord{ID: "bad-row", Data: json.RawMessage(`{"value":"wrong type"}`)},
	))
	require.Error(t, management.provisionDefinition(ctx, InstallRequest{AppID: appID}, Bundle{Name: "Atomic upgrade fixture", CloudCollections: bad}))
	_, err = repo.NewUnsMetaRepo(ctx).Get(ctx, cloudResourceID(appID, "collection", "invalid"), true, "collection")
	require.ErrorIs(t, err, repo.ErrNotFound, "failed initialization must roll back the new collection")
	appRowAfter, err := repo.NewUnsMetaRepo(ctx).Get(ctx, appID, false, "app")
	require.NoError(t, err)
	require.Equal(t, appRowBefore.Data, appRowAfter.Data, "failed initialization must roll back grants")
	var rows int64
	require.NoError(t, store.UnsDB().Table("uns_record").Where("collection_id=?", cloudResourceID(appID, "collection", "invalid")).Count(&rows).Error)
	require.Zero(t, rows)
}

func TestCloudCollectionUpgradePersistsRetiredDeclaration(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js is required")
	}
	store, _ := testkit.NewTestDB(t)
	ctx := t.Context()
	id := uuid.NewString()
	repository := repo.NewAppInstallationRepo(store)
	service, err := New(ctx, Options{
		Root: filepath.Join(t.TempDir(), "apps"), Tools: Tools{Node: node}, Repository: repository,
		Validate: func(context.Context, string) error { return nil },
	})
	require.NoError(t, err)
	defer service.Close()
	files := map[string]string{
		"meta.json":    `{"appId":"upgrade-source-app","name":"Lineage","runtime":{"entry":"server.mjs","healthPath":"/healthz"}}`,
		"package.json": `{"name":"lineage"}`,
		"server.mjs":   `import http from "node:http";http.createServer((req,res)=>res.end("ok")).listen(Number(process.env.PORT),process.env.HOST)`,
	}
	initial := upgradeCloudCollection("records", "readings", upgradeCloudSchema(map[string]unsmeta.Schema{"value": {Type: "number"}}))
	for _, manifest := range []*CloudCollections{upgradeCloudManifest(initial), upgradeCloudManifest()} {
		raw, err := json.Marshal(manifest)
		require.NoError(t, err)
		files["tier0-collections/manifest.json"] = string(raw)
		_, err = service.Install(ctx, id, writeCloudTestZip(t, files))
		require.NoError(t, err)
	}
	row, err := repository.Get(ctx, id)
	require.NoError(t, err)
	var installed Bundle
	require.NoError(t, json.Unmarshal(row.Manifest, &installed))
	require.NotNil(t, installed.CloudCollections)
	require.Len(t, installed.CloudCollections.Collections, 1)
	require.True(t, installed.CloudCollections.Collections[0].Retired)
	initial.Alias = "rebound"
	require.Error(t, validateCloudGrantEvolution(&installed, id, upgradeCloudManifest(initial)))
}

func TestCloudCollectionUpgradePreservesRetention(t *testing.T) {
	schema := upgradeCloudSchema(map[string]unsmeta.Schema{"time": {Type: "integer"}})
	index := func(seconds int) unsmeta.IndexSpec {
		return unsmeta.IndexSpec{Path: "time", ExpireAfterSeconds: seconds}
	}
	for _, tc := range []struct {
		name    string
		old     []unsmeta.IndexSpec
		seconds int
		allow   bool
	}{
		{"add normal index", nil, 0, true},
		{"add expiry", nil, 120, false},
		{"convert permanent index", []unsmeta.IndexSpec{index(0)}, 120, false},
		{"shorten lifetime", []unsmeta.IndexSpec{index(120)}, 60, false},
		{"extend lifetime", []unsmeta.IndexSpec{index(120)}, 240, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := unsmeta.Document{SchemaVersion: 1, Name: "Readings", RecordSchema: schema, Indexes: tc.old}
			next := old
			next.Indexes = []unsmeta.IndexSpec{index(tc.seconds)}
			prev := &CloudCollection{RecordSchema: schema, Indexes: tc.old}
			_, merged := cloudOwnedUpgradeDecision(repo.UnsMeta{NativeOwnerApp: "app"}, old, next, prev, "app")
			require.Equal(t, tc.allow, merged != nil)
		})
	}
}
