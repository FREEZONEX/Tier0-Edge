package unsv2

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"backend/internal/testkit"

	testrequire "github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestFleetRolloutBindingIsPrivateLifecycleMetadata(t *testing.T) {
	nativeEdgeTestProduct(t)
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{
		AuthType: "session", UserID: 24, ResourceKeys: map[string]struct{}{"uns.stream.manage": {}, "uns.stream.deploy": {}},
	})
	const binding = `"rolloutEvidence":{"targetId":"target","generation":"generation","sourceId":"8213","entryId":"poll","resourceRef":"opcua:ns=2;s=Temperature","collectionId":"local-fixture","targetCollectionId":"center-fixture","recordId":"device","sampleField":"temperature"}`
	payload := json.RawMessage(`{"id":"3241","expectedRevision":2,"dryRun":true,` + binding + `}`)
	op, ok := fleetNativeOperation("streamProgramDeploy")
	testrequire.True(t, ok)
	_, err := validateResourceRequest(op, payload)
	var fault *Fault
	testrequire.ErrorAs(t, err, &fault, "the ordinary lifecycle schema must reject Fleet binding metadata")
	testrequire.Equal(t, "INVALID_REQUEST", fault.Code)
	fields, err := validateFleetResourceRequest(op, payload)
	testrequire.NoError(t, err)
	testrequire.Contains(t, fields, "rolloutEvidence", "native receipt digest must retain the binding")
	_, err = PrepareFleetRuntime(ctx, FleetRuntimeRequest{NodeID: "edge", Operation: op.Name, Data: payload})
	testrequire.NoError(t, err)
	invalid := json.RawMessage(strings.ReplaceAll(string(payload), `"sourceId":"8213"`, `"sourceId":"invalid"`))
	_, err = PrepareFleetRuntime(ctx, FleetRuntimeRequest{NodeID: "edge", Operation: op.Name, Data: invalid})
	testrequire.ErrorAs(t, err, &fault)
	testrequire.Equal(t, "INVALID_REQUEST", fault.Code)
}

func TestFleetStreamRolloutEvidenceUsesOriginalInputAndRoutedSample(t *testing.T) {
	nativeEdgeTestProduct(t)
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	const centerID = "fixture-center"
	const destinationID = "center-rollout-evidence"
	const streamID, versionID, sourceID int64 = 3241, 9482, 8213
	const entryID, pointID, recordID = "poll", "ns=2;s=Temperature", "plc-1"
	const targetID, generation, priorGeneration = "target-a", "generation-new", "generation-old"
	activatedAt := time.Now().Add(-time.Minute).UnixMilli()
	meta := unsmeta.New()
	result, err := meta.CreateCollection(ctx, "", unsmeta.Document{
		Name:         "Rollout evidence",
		RecordSchema: &unsmeta.Schema{Type: "object"},
		SampleSchema: &unsmeta.Schema{Type: "object", Properties: map[string]unsmeta.Schema{
			"temperature": {Type: "number"}, "humidity": {Type: "number"},
		}},
	})
	testrequire.NoError(t, err)
	collection := result["collection"].(repo.UnsMeta)
	db := store.UnsDB()
	testrequire.NoError(t, repo.SaveGlobalStorage(db, repo.GlobalStoragePolicy{ID: "edge", Mode: "both", Revision: 1, CenterID: centerID}))
	testrequire.NoError(t, repo.SaveStorageSyncScope(db, repo.StorageSyncScope{ID: "edge", Mode: "selected", Revision: 1, CollectionIDs: []string{collection.ID}}))
	testrequire.NoError(t, db.Create(&repo.StorageCollectionMapping{
		CollectionID: collection.ID, CenterID: centerID, TargetCollectionID: destinationID,
		SourceRevision: collection.Revision, TargetRevision: 1,
	}).Error)
	currentIdentity, previousIdentity := strings.Repeat("c", 64), strings.Repeat("p", 64)
	for index, identity := range []string{previousIdentity, currentIdentity} {
		active := index == 1
		bindingGeneration, stamp := priorGeneration, activatedAt-1000
		if active {
			bindingGeneration, stamp = generation, activatedAt
		}
		revision := int64((index+1)*2 - 1)
		testrequire.NoError(t, db.Create(&repo.StreamReleaseIntent{
			Identity: identity, Digest: strings.Repeat("d", 64), StreamID: streamID, VersionID: versionID,
			StagedRevision: revision, StagedAt: stamp - 3, ActivatedRevision: revision + 1, ActivatedAt: stamp,
		}).Error)
		testrequire.NoError(t, db.Create(&repo.StreamRolloutBinding{
			Identity: identity, CenterID: centerID, Actor: "24/0/", TargetID: targetID, Generation: bindingGeneration,
			StreamID: streamID, VersionID: versionID, StagedRevision: revision, SourceID: sourceID, EntryID: entryID,
			ResourceRef: pointID, CollectionID: collection.ID, TargetCollectionID: destinationID, RecordID: recordID,
			SampleField: "temperature", Active: active, ActivatedAt: stamp,
		}).Error)
	}

	request := streamRolloutEvidenceRequest{
		ID: "3241", TargetID: targetID, Generation: generation,
	}
	publisher := contextx.WithSubject(ctx, contextx.Subject{
		AuthType: "session", UserID: 24, ResourceKeys: map[string]struct{}{"uns.stream.manage": {}},
	})
	service := &Service{}
	packetFor := func(request streamRolloutEvidenceRequest) FleetRuntimePacket {
		t.Helper()
		raw, err := json.Marshal(request)
		testrequire.NoError(t, err)
		packet, err := PrepareFleetRuntime(publisher, FleetRuntimeRequest{NodeID: "edge", Operation: StreamRolloutEvidenceGet, Data: raw})
		testrequire.NoError(t, err)
		return packet
	}
	query := func(request streamRolloutEvidenceRequest) any {
		t.Helper()
		packet := packetFor(request)
		value, err := service.ExecuteFleetRuntime(ctx, centerID, FleetRuntimeTarget(packet), packet)
		testrequire.NoError(t, err)
		return value
	}
	waiting := map[string]any{"state": "waiting"}
	run := repo.StreamRun{
		StreamID: streamID, VersionID: versionID, SourceID: sourceID, EntryID: entryID, InputResourceRef: pointID,
		Model: "program", Status: "succeeded", CreatedAt: activatedAt + 1000, InputReceivedAt: activatedAt + 500,
		RolloutBindingIdentity: currentIdentity,
	}
	writes := func(field string) []unsmeta.ProgramWrite {
		return []unsmeta.ProgramWrite{
			{CollectionID: collection.ID, Value: unsmeta.IngestValue{RecordID: "another-record", Record: map[string]any{},
				Sample: map[string]any{"temperature": 70}}},
			{CollectionID: collection.ID, Value: unsmeta.IngestValue{RecordID: recordID, Record: map[string]any{},
				Sample: map[string]any{field: 84}}},
		}
	}
	commit := func(run repo.StreamRun, field string, completionErr ...error) repo.CollectionStorageDelivery {
		t.Helper()
		write := writes(field)
		targets := make([]map[string]any, 0, len(write))
		for ordinal, item := range write {
			targets = append(targets, map[string]any{"collectionId": item.CollectionID, "ordinal": ordinal, "status": "pendingUpload"})
		}
		summary, err := json.Marshal(map[string]any{"targets": targets})
		testrequire.NoError(t, err)
		run.Summary = string(summary)
		writeCtx, delivered := repo.CaptureCollectionDelivery(ctx)
		created, err := unsmeta.CommitProgramWithCompletion(writeCtx, unsmeta.ProgramCommit{
			RunID: run.ID, StreamID: run.StreamID, VersionID: run.VersionID, EntryID: run.EntryID,
			ReceivedAt: run.InputReceivedAt, Writes: write, RolloutInput: run.RolloutInput(),
		}, func(tx *gorm.DB) error {
			if len(completionErr) != 0 {
				return completionErr[0]
			}
			return repo.NewSourceStreamRepo(tx).CreateRun(ctx, run)
		})
		if len(completionErr) != 0 {
			testrequire.ErrorIs(t, err, completionErr[0])
			testrequire.False(t, created)
			return repo.CollectionStorageDelivery{}
		}
		testrequire.NoError(t, err)
		testrequire.True(t, created)
		testrequire.Len(t, *delivered, 2)
		return (*delivered)[1]
	}

	t.Run("local session and forwarded caller without manage cannot query", func(t *testing.T) {
		packet := packetFor(request)
		_, err := service.streamRolloutEvidence(publisher, packet.Data)
		var fault *Fault
		testrequire.ErrorAs(t, err, &fault)
		testrequire.Equal(t, "FORBIDDEN", fault.Code)
		packet.Permissions = []string{"uns.stream"}
		_, err = service.ExecuteFleetRuntime(ctx, centerID, FleetRuntimeTarget(packet), packet)
		testrequire.ErrorAs(t, err, &fault)
		testrequire.Equal(t, "FORBIDDEN", fault.Code)
	})

	old := run
	old.ID, old.InputReceivedAt = "late-old-raw", activatedAt-1
	commit(old, "temperature")
	testrequire.Equal(t, waiting, query(request), "admission time cannot refresh old input")
	old.ID, old.InputReceivedAt = "activation-clock-tick", activatedAt
	commit(old, "temperature")
	testrequire.Equal(t, waiting, query(request), "same clock tick cannot prove ordering")
	old = run
	old.ID, old.RolloutBindingIdentity = "prior-generation-same-version", previousIdentity
	prior := commit(old, "temperature")
	testrequire.Equal(t, waiting, query(request), "delayed processing cannot claim a new generation at the same version")
	previousRequest := request
	previousRequest.Generation = priorGeneration
	testrequire.Equal(t, prior.EventID, query(previousRequest).(map[string]any)["eventId"])
	wrong := run
	wrong.ID, wrong.VersionID = "previous-version", versionID-1
	commit(wrong, "temperature")
	wrong = run
	wrong.ID, wrong.InputResourceRef = "wrong-point", "ns=2;s=Humidity"
	commit(wrong, "temperature")
	wrong = run
	wrong.ID, wrong.SourceID = "wrong-source", sourceID+1
	commit(wrong, "temperature")
	wrong = run
	wrong.ID, wrong.EntryID = "wrong-entry", "another-entry"
	commit(wrong, "temperature")
	wrong = run
	wrong.ID, wrong.StreamID = "wrong-stream", streamID+1
	commit(wrong, "temperature")
	wrong = run
	wrong.ID = "wrong-sample-field"
	commit(wrong, "humidity")
	testrequire.Equal(t, waiting, query(request))

	failed := run
	failed.ID = "rolled-back-output"
	commit(failed, "temperature", repo.ErrConflict)
	testrequire.Equal(t, waiting, query(request), "proof rolls back with the same transaction as the Sample and event")

	run.ID, run.CreatedAt = "matching-run", run.CreatedAt+1
	delivery := commit(run, "temperature")
	outbox := repo.NewStorageOutboxRepo(store)
	testrequire.NoError(t, outbox.MarkOutboxDone(ctx, delivery.EventID))
	value := query(request)
	testrequire.Equal(t, map[string]any{
		"state": "produced", "streamId": request.ID, "versionId": "9482", "sourceId": "8213",
		"targetId": targetID, "generation": generation, "targetCollectionId": destinationID,
		"entryId": entryID, "resourceRef": pointID, "runId": run.ID, "ordinal": 1, "eventId": delivery.EventID,
		"collectionId": collection.ID, "recordId": recordID, "inputReceivedAt": run.InputReceivedAt, "sampleTime": run.InputReceivedAt,
	}, value)
	testrequire.Equal(t, destinationID, delivery.Policy.TargetCollectionID)
	testrequire.NoError(t, db.Table("uns_collection_storage_outbox").Where("event_id = ?", delivery.EventID).Delete(&repo.OutboxEvent{}).Error)
	testrequire.Equal(t, value, query(request), "proof survives delivered payload cleanup")
	another := run
	another.ID = "subsequent-matching-run"
	commit(another, "temperature")
	testrequire.Equal(t, value, query(request), "later samples preserve the first matching event")
	unknown := map[string]any{"state": "unknown"}
	absent := request
	absent.Generation = "unknown-generation"
	testrequire.Equal(t, unknown, query(absent))
	absent = request
	absent.TargetID = "wrong-target"
	testrequire.Equal(t, unknown, query(absent))
	packet := packetFor(request)
	wrongCenter, err := service.ExecuteFleetRuntime(ctx, "wrong-center", FleetRuntimeTarget(packet), packet)
	testrequire.NoError(t, err)
	testrequire.Equal(t, unknown, wrongCenter)
	packet.Actor = "25/0/"
	wrongActor, err := service.ExecuteFleetRuntime(ctx, centerID, FleetRuntimeTarget(packet), packet)
	testrequire.NoError(t, err)
	testrequire.Equal(t, unknown, wrongActor)
}
