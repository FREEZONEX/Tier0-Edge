package unsv2

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"testing"

	"backend/internal/contextx"
	"backend/internal/domain/sourcestream"
	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"backend/internal/testkit"
	"backend/internal/testkit/scripttest"

	testrequire "github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestFleetNativeFixedStepRecovery(t *testing.T) {
	nativeEdgeTestProduct(t)
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	db := store.UnsDB()
	registry := repo.NewSourceStreamRepo(store)
	const center, node = "recovery-fixture-center", "recovery-fixture-edge"
	const signedCenter, targetCollection = "center:" + center, "center-fixture-output"
	caller := contextx.WithSubject(ctx, contextx.Subject{
		UserID: 24, AuthType: "session", ResourceKeys: map[string]struct{}{
			"uns.read": {}, "uns.write": {}, "uns.source": {}, "uns.source.manage": {}, "uns.stream.manage": {}, "uns.stream.deploy": {},
		},
	})
	newRuntime := func() (*Service, *sourcestream.Service) {
		t.Helper()
		sourceRuntime := sourcestream.New(nil, scripttest.New(t), "")
		sourceRuntime.SetAsyncReady(func() bool { return true })
		t.Cleanup(sourceRuntime.Close)
		service := New(unsmeta.New(), nil)
		service.SetSourceRuntime(sourceRuntime)
		return service, sourceRuntime
	}
	service, _ := newRuntime()
	// A process without a Source runtime can read a durable receipt. It cannot
	// fall through and accidentally recreate a Source or Stream.
	receiptReader := New(unsmeta.New(), nil)
	callPeer := func(edge *Service, peer, operation string, body any) (any, error) {
		t.Helper()
		raw, err := json.Marshal(body)
		testrequire.NoError(t, err)
		packet, err := PrepareFleetRuntime(caller, FleetRuntimeRequest{NodeID: node, Operation: operation, Data: raw})
		testrequire.NoError(t, err)
		return edge.ExecuteFleetRuntime(ctx, peer, FleetRuntimeTarget(packet), packet)
	}
	call := func(edge *Service, operation string, body any) (any, error) {
		t.Helper()
		return callPeer(edge, signedCenter, operation, body)
	}
	assertView := func(result any, expectedID, expectedRevision int64) {
		t.Helper()
		raw, err := json.Marshal(result)
		testrequire.NoError(t, err)
		var view struct {
			ID       json.RawMessage `json:"id"`
			Revision json.RawMessage `json:"revision"`
		}
		testrequire.NoError(t, json.Unmarshal(raw, &view))
		testrequire.Equal(t, strconv.FormatInt(expectedID, 10), strings.Trim(string(view.ID), `"`))
		revision, err := strconv.ParseInt(strings.Trim(string(view.Revision), `"`), 10, 64)
		testrequire.NoError(t, err)
		testrequire.Equal(t, expectedRevision, revision)
	}
	assertFault := func(err error, expected string) {
		t.Helper()
		var fault *Fault
		testrequire.ErrorAs(t, err, &fault)
		testrequire.Equal(t, expected, fault.Code)
	}
	makeRequest := func(step string, document map[string]any) map[string]any {
		return map[string]any{"idempotencyKey": step, "document": document}
	}

	const sourceKey = "rollout:target-a:generation-one:source:create"
	const point = "mqtt:fixture/telemetry"
	sourceDocument := map[string]any{"name": "Recovery fixture Source", "protocol": "mqtt",
		"endpoint": "mqtt://recovery-fixture.invalid:1883", "runtimeLocation": "local",
		"mqtt": map[string]any{"clientId": "recovery-fixture", "topicFilters": []string{"fixture/telemetry"}}}
	_, err := call(service, "sourceDocumentCreate", makeRequest(sourceKey, sourceDocument))
	testrequire.NoError(t, err)
	var sources []repo.Source
	testrequire.NoError(t, db.Find(&sources).Error)
	testrequire.Len(t, sources, 1, "the original create committed before its response was discarded")
	source := sources[0]
	recovered, err := call(receiptReader, "sourceDocumentCreate", makeRequest(sourceKey, sourceDocument))
	testrequire.NoError(t, err)
	assertView(recovered, source.ID, source.Revision)
	sourceDocument["name"] = "Different Source under the original key"
	_, err = call(receiptReader, "sourceDocumentCreate", makeRequest(sourceKey, sourceDocument))
	assertFault(err, "IDEMPOTENCY_CONFLICT")
	testrequire.NoError(t, db.Find(&sources).Error)
	testrequire.Len(t, sources, 1)

	resource := `[{"id":"mqtt:fixture/telemetry","name":"Telemetry","models":["publish"],"metadata":{"topic":"fixture/telemetry"}}]`
	testrequire.NoError(t, registry.ObserveSource(ctx, source.ID, source.Revision, "healthy", "", &resource))
	collections := unsmeta.New()
	meta, err := collections.CreateCollection(ctx, "", unsmeta.Document{
		Name: "Recovery fixture output", RecordSchema: &unsmeta.Schema{Type: "object"}, SampleSchema: &unsmeta.Schema{Type: "object"},
	})
	testrequire.NoError(t, err)
	collection := meta["collection"].(repo.UnsMeta)
	topic, err := collections.Save(ctx, "", "topic", 0, unsmeta.Document{
		Name: "Recovery fixture output Topic", ViewMode: "records", CollectionID: collection.ID,
	})
	testrequire.NoError(t, err)
	testrequire.NoError(t, repo.SaveGlobalStorage(db, repo.GlobalStoragePolicy{
		ID: "edge", Revision: 1, Mode: "both", CenterID: center,
	}))
	testrequire.NoError(t, repo.SaveStorageSyncScope(db, repo.StorageSyncScope{
		ID: "edge", Revision: 1, Mode: "selected", CollectionIDs: []string{collection.ID},
	}))
	testrequire.NoError(t, db.Create(&repo.StorageCollectionMapping{
		CollectionID: collection.ID, CenterID: center, TargetCollectionID: targetCollection, SourceRevision: collection.Revision, TargetRevision: 1,
	}).Error)
	const streamKey = "rollout:target-a:generation-one:stream:create"
	code := fmt.Sprintf(`module.exports=api=>{
 const source=api.sources.use({id:%q,resources:[%q]});
 const output=api.uns.use({topicId:%q,access:'write'});
 api.stream.onSource({id:'telemetry',source,resourceRefs:[%q]},async ctx=>{
   await output.write({recordId:'device',record:{},sample:{temperature:ctx.input.value}});
 });
};`, strconv.FormatInt(source.ID, 10), point, topic.ID, point)
	streamDocument := map[string]any{"name": "Recovery fixture Stream", "script": map[string]any{"code": code, "timeoutMs": 1000}}
	_, err = call(service, "streamDocumentCreate", makeRequest(streamKey, streamDocument))
	testrequire.NoError(t, err)
	var streams []repo.Stream
	testrequire.NoError(t, db.Find(&streams).Error)
	testrequire.Len(t, streams, 1, "the original draft committed before its response was discarded")
	stream := streams[0]
	recovered, err = call(receiptReader, "streamDocumentCreate", makeRequest(streamKey, streamDocument))
	testrequire.NoError(t, err)
	assertView(recovered, stream.ID, stream.Revision)
	streamDocument["name"] = "Different Stream under the original key"
	_, err = call(receiptReader, "streamDocumentCreate", makeRequest(streamKey, streamDocument))
	assertFault(err, "IDEMPOTENCY_CONFLICT")
	testrequire.NoError(t, db.Find(&streams).Error)
	testrequire.Len(t, streams, 1)
	testrequire.Zero(t, stream.ActiveVersion)
	_, total, err := registry.Versions(ctx, stream.ID, 1, 10)
	testrequire.NoError(t, err)
	testrequire.Zero(t, total)
	t.Logf("B04 lost create responses recovered original Source %d and Stream %d; changed payloads reused no objects", source.ID, stream.ID)

	const deployKey = "rollout:target-a:generation-one:stream:deploy"
	const targetID, generation = "target-a", "generation-one"
	streamID := strconv.FormatInt(stream.ID, 10)
	binding := map[string]string{
		"targetId": targetID, "generation": generation, "sourceId": strconv.FormatInt(source.ID, 10),
		"entryId": "telemetry", "resourceRef": point, "collectionId": collection.ID,
		"targetCollectionId": targetCollection, "recordId": "device", "sampleField": "temperature",
	}
	deploy := map[string]any{"id": streamID, "idempotencyKey": deployKey, "expectedRevision": stream.Revision,
		"expectedActiveVersion": "0", "dryRun": false, "rolloutEvidence": binding}
	status := func(edge *Service) repo.StreamReleaseStatus {
		t.Helper()
		value, err := call(edge, StreamReleaseStatusGet, map[string]any{"id": streamID, "idempotencyKey": deployKey})
		testrequire.NoError(t, err)
		raw, err := json.Marshal(value)
		testrequire.NoError(t, err)
		var state repo.StreamReleaseStatus
		testrequire.NoError(t, json.Unmarshal(raw, &state))
		return state
	}
	testrequire.Equal(t, "unknown", status(receiptReader).State, "the step has not been admitted")
	fleetActor, _ := contextx.SubjectFrom(caller)
	fleetActor.AuthType, fleetActor.UserID = "fleetTask", 0
	fleetActor.FleetTask = &contextx.FleetTaskSubject{NodeID: signedCenter, Scope: "runtime.execute", GrantID: "24/0/"}
	directCtx := contextx.WithSubject(ctx, fleetActor)
	directIdentity, err := requestIdentity(directCtx, deployKey+":raw-center")
	testrequire.NoError(t, err)
	directCtx = repo.WithStreamReleaseIntent(directCtx, directIdentity, strings.Repeat("a", 64))
	directCtx = repo.WithStreamRolloutBinding(directCtx, repo.StreamRolloutBinding{
		CenterID: signedCenter, Actor: "24/0/", TargetID: targetID, Generation: "raw-center",
		SourceID: source.ID, EntryID: "telemetry", ResourceRef: point, CollectionID: collection.ID,
		TargetCollectionID: targetCollection, RecordID: "device", SampleField: "temperature",
	})
	_, err = service.sourceRuntime.Deploy(directCtx, stream.ID, stream.Revision, 0, 0)
	testrequire.ErrorIs(t, err, repo.ErrStorageDefinitionPending, "a raw signed principal does not match the storage installation identifier")
	deploy["dryRun"] = true
	_, err = call(service, "streamProgramDeploy", deploy)
	testrequire.NoError(t, err)
	testrequire.Equal(t, "unknown", status(receiptReader).State, "native preflight must not consume the fixed release key")
	deploy["dryRun"] = false

	// Inject the crash window after the independent Stage transaction commits.
	// The running native receipt remains durable, with no completed response.
	testrequire.NoError(t, db.Exec(`CREATE FUNCTION reject_fixture_release_receipt() RETURNS trigger LANGUAGE plpgsql AS $$
	BEGIN
		IF NEW.kind='task' AND NEW.data->>'type'='apiRuntimeReceipt' AND NEW.data->>'status'='completed' THEN
			RAISE EXCEPTION 'fixture failure saving the completed release receipt';
		END IF;
		RETURN NEW;
	END $$`).Error)
	testrequire.NoError(t, db.Exec(`CREATE TRIGGER reject_fixture_release_receipt BEFORE UPDATE ON public.uns_meta
		FOR EACH ROW EXECUTE FUNCTION reject_fixture_release_receipt()`).Error)
	_, err = call(service, "streamProgramDeploy", deploy)
	assertFault(err, "RUNTIME_RESULT_UNAVAILABLE")
	testrequire.NoError(t, db.Exec(`DROP TRIGGER reject_fixture_release_receipt ON public.uns_meta`).Error)
	pending := status(receiptReader)
	testrequire.Equal(t, "pending", pending.State)
	testrequire.Positive(t, pending.VersionID)
	testrequire.Zero(t, pending.ActivatedAt)
	testrequire.Equal(t, stream.Revision+1, pending.StagedRevision)
	_, err = call(receiptReader, "streamProgramDeploy", deploy)
	assertFault(err, "RUNTIME_RESULT_UNAVAILABLE")
	_, total, err = registry.Versions(ctx, stream.ID, 1, 10)
	testrequire.NoError(t, err)
	testrequire.EqualValues(t, 1, total)
	storedBinding, _, err := registry.StreamRolloutEvidence(ctx, center, "24/0/", targetID, generation, stream.ID)
	testrequire.NoError(t, err)
	testrequire.Equal(t, center, storedBinding.CenterID)
	testrequire.Equal(t, collection.ID, storedBinding.CollectionID)
	testrequire.Equal(t, targetCollection, storedBinding.TargetCollectionID)

	restarted, restartedRuntime := newRuntime()
	restartedRuntime.SetWatchState(func(sourcestream.WatchQuery) string { return "ready" })
	testrequire.NoError(t, restartedRuntime.ActivateReadyProgramV2(ctx))
	activated := status(restarted)
	testrequire.Equal(t, "activated", activated.State)
	testrequire.Equal(t, pending.VersionID, activated.VersionID)
	testrequire.Equal(t, pending.VersionID, activated.CurrentActiveVersion)
	testrequire.Equal(t, pending.StagedRevision+1, activated.ActivatedRevision)
	testrequire.Positive(t, activated.ActivatedAt)
	recovered, err = call(restarted, "streamProgramDeploy", deploy)
	testrequire.NoError(t, err)
	assertView(recovered, stream.ID, activated.ActivatedRevision)
	testrequire.NoError(t, restartedRuntime.ActivateReadyProgramV2(ctx))
	testrequire.Equal(t, activated, status(restarted))
	versions, total, err := registry.Versions(ctx, stream.ID, 1, 10)
	testrequire.NoError(t, err)
	testrequire.EqualValues(t, 1, total)
	testrequire.Equal(t, activated.VersionID, versions[0].ID)
	query := map[string]any{"id": streamID, "targetId": targetID, "generation": generation}
	observed, err := call(restarted, StreamRolloutEvidenceGet, query)
	testrequire.NoError(t, err)
	testrequire.Equal(t, map[string]any{"state": "waiting"}, observed)
	unrelated, err := callPeer(restarted, "center:unrelated-fixture", StreamRolloutEvidenceGet, query)
	testrequire.NoError(t, err)
	testrequire.Equal(t, map[string]any{"state": "unknown"}, unrelated)
	mismatched := maps.Clone(binding)
	mismatched["targetCollectionId"] = "wrong-center-destination"
	mismatched["generation"] = "mapping-changed"
	invalidDeploy := maps.Clone(deploy)
	invalidDeploy["rolloutEvidence"] = mismatched
	invalidDeploy["expectedRevision"] = activated.ActivatedRevision
	invalidDeploy["expectedActiveVersion"] = strconv.FormatInt(activated.VersionID, 10)
	invalidDeploy["idempotencyKey"] = deployKey + ":mapping-changed"
	_, err = call(restarted, "streamProgramDeploy", invalidDeploy)
	assertFault(err, "COLLECTION_DEFINITION_PENDING")
	testrequire.NotContains(t, err.Error(), mismatched["targetCollectionId"])
	_, total, err = registry.Versions(ctx, stream.ID, 1, 10)
	testrequire.NoError(t, err)
	testrequire.EqualValues(t, 1, total, "mismatched storage mapping must roll back the staged version")
	t.Logf("B04 missing deploy receipt reconciled staged revision %d to activated revision %d, version %d; total versions=%d",
		pending.StagedRevision, activated.ActivatedRevision, activated.VersionID, total)
	t.Log("A01 signed center fixture published using its bare installation ID for the storage binding and evidence")
}

// 发布后读详情失败，按原请求和 intent 恢复，不重复发布，也不吞掉提交前的修订冲突。
func TestFleetReleaseRecoversCommittedView(t *testing.T) {
	nativeEdgeTestProduct(t)
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	registry := repo.NewSourceStreamRepo(store)
	runtime := sourcestream.New(nil, scripttest.New(t), "")
	t.Cleanup(runtime.Close)
	service := New(unsmeta.New(), nil)
	service.SetSourceRuntime(runtime)
	caller := contextx.WithSubject(ctx, contextx.Subject{UserID: 24, AuthType: "session", ResourceKeys: map[string]struct{}{
		"uns.read": {}, "uns.stream.manage": {}, "uns.stream.deploy": {},
	}})
	call := func(t *testing.T, operation string, request map[string]any) (any, error) {
		t.Helper()
		raw, err := json.Marshal(request)
		testrequire.NoError(t, err)
		packet, err := PrepareFleetRuntime(caller, FleetRuntimeRequest{Operation: operation, Data: raw})
		testrequire.NoError(t, err)
		return service.ExecuteFleetRuntime(ctx, "center:release-fixture", FleetRuntimeTarget(packet), packet)
	}
	assertFault := func(t *testing.T, err error, code string) {
		t.Helper()
		var fault *Fault
		testrequire.ErrorAs(t, err, &fault)
		testrequire.Equal(t, code, fault.Code)
	}

	var readFailures int
	queries := store.UnsDB().Callback().Query()
	const failView = "fixture:fail_release_view"
	testrequire.NoError(t, queries.After("gorm:query").Register(failView, func(tx *gorm.DB) {
		// ReleaseNumber's Count only runs after the stage/activation writes.
		sql := tx.Statement.SQL.String()
		if readFailures > 0 && strings.Contains(sql, "count(*)") && strings.Contains(sql, "program_version_projection") && strings.Contains(sql, "id<=") {
			readFailures--
			_ = tx.AddError(context.DeadlineExceeded)
		}
	}))
	t.Cleanup(func() { _ = queries.Remove(failView) })

	for _, scenario := range []struct {
		name     string
		failures int
	}{
		{"direct", 1},
		{"replay", 2},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			created, err := call(t, "streamDocumentCreate", map[string]any{"document": map[string]any{
				"name":   "release-view-" + scenario.name,
				"script": map[string]any{"code": `module.exports=api=>{api.stream.onRequest({id:"request"},()=>({ready:true}));};`, "timeoutMs": 1000},
			}})
			testrequire.NoError(t, err)
			draft := created.(map[string]any)
			id := draft["id"].(string)
			streamID, err := strconv.ParseInt(id, 10, 64)
			testrequire.NoError(t, err)
			revision := int64Number(draft["revision"])
			deploy := map[string]any{"id": id, "expectedRevision": revision, "expectedActiveVersion": "0", "idempotencyKey": "release-view-" + scenario.name}
			stale := maps.Clone(deploy)
			stale["expectedRevision"], stale["idempotencyKey"] = revision+1, "stale-"+scenario.name
			_, err = call(t, "streamProgramDeploy", stale)
			assertFault(t, err, "VERSION_CONFLICT")
			_, total, err := registry.Versions(ctx, streamID, 1, 10)
			testrequire.NoError(t, err)
			testrequire.Zero(t, total)

			readFailures = scenario.failures
			value, err := call(t, "streamProgramDeploy", deploy)
			testrequire.Zero(t, readFailures)
			if scenario.failures == 2 {
				assertFault(t, err, RuntimeResultUnavailable)
				value, err = call(t, "streamProgramDeploy", deploy)
			}
			testrequire.NoError(t, err)
			view := value.(map[string]any)
			testrequire.Equal(t, id, view["id"])
			testrequire.Equal(t, "active", view["deploymentState"])
			testrequire.Equal(t, revision+2, int64Number(view["revision"]))
			testrequire.NotEmpty(t, view["document"])
			testrequire.NotEmpty(t, view["manifest"])
			testrequire.NotEmpty(t, view["activeRelease"])
			_, total, err = registry.Versions(ctx, streamID, 1, 10)
			testrequire.NoError(t, err)
			testrequire.EqualValues(t, 1, total)
			changed := maps.Clone(deploy)
			changed["expectedRevision"] = revision + 2
			_, err = call(t, "streamProgramDeploy", changed)
			assertFault(t, err, "IDEMPOTENCY_CONFLICT")

			if scenario.failures == 2 {
				_, err := call(t, "streamDocumentDisable", map[string]any{
					"id": id, "expectedRevision": revision + 2, "expectedActiveVersion": view["activeVersion"],
					"dryRun": false, "idempotencyKey": "stop-replayed-release",
				})
				testrequire.NoError(t, err)
				_, err = call(t, "streamProgramDeploy", deploy)
				assertFault(t, err, RuntimeResultUnavailable)
				current, err := registry.Stream(ctx, streamID)
				testrequire.NoError(t, err)
				testrequire.Equal(t, "disabled", current.Status)
			}
		})
	}
}
