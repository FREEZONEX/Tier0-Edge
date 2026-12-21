package unsmeta_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"backend/internal/testkit"

	"github.com/stretchr/testify/require"
)

func TestReplicatedCollectorCleansReadingFieldsInAfterImage(t *testing.T) {
	for _, mode := range []string{"center", "both"} {
		t.Run(mode, func(t *testing.T) {
			store, _ := testkit.NewTestDB(t)
			ctx, db := context.Background(), store.UnsDB()
			schema := &unsmeta.Schema{Type: "object"}
			created, err := unsmeta.New().CreateCollection(ctx, "", unsmeta.Document{Name: "Collector", RecordSchema: schema, SampleSchema: schema})
			require.NoError(t, err)
			collection := created["collection"].(repo.UnsMeta)
			_, err = unsmeta.New().SaveRecord(ctx, collection.ID, "r", 0, map[string]any{"current": 12, "quality": "old", "owner": "plant"})
			require.NoError(t, err)
			require.NoError(t, repo.SaveGlobalStorage(db, repo.GlobalStoragePolicy{ID: "edge", Mode: mode, Revision: 1, CenterID: "test-center"}))
			require.NoError(t, repo.SaveStorageSyncScope(db, repo.StorageSyncScope{ID: "edge", Mode: "selected", CollectionIDs: []string{collection.ID}, Revision: 1}))
			require.NoError(t, db.Create(&repo.StorageCollectionMapping{CollectionID: collection.ID, CenterID: "test-center", TargetCollectionID: "target", SourceRevision: collection.Revision, TargetRevision: 1}).Error)
			now := time.Now().UnixMilli()
			write := unsmeta.ProgramWrite{CollectionID: collection.ID, ProgramWriteOptions: unsmeta.ProgramWriteOptions{Mode: "upsert", Unset: []string{"current", "quality"}},
				Value: unsmeta.IngestValue{RecordID: "r", Record: map[string]any{"name": "pressure", "nodeId": "i=1", "namespaceUri": "urn:plant", "unit": "bar", "sampleSchema": map[string]any{"type": "object"}},
					Sample: map[string]any{"value": 13}, Time: now, Quality: "Good"}}
			require.Error(t, unsmeta.ValidateCloudProgramWrite(write, now), "the explicit cloud protocol has no field removal")
			commit := func(id string, w unsmeta.ProgramWrite) error {
				_, err := unsmeta.CommitProgram(ctx, unsmeta.ProgramCommit{RunID: id, StreamID: 1, VersionID: 1, EntryID: "collect", ReceivedAt: now, Writes: []unsmeta.ProgramWrite{w}})
				return err
			}
			require.NoError(t, commit("collected", write))
			require.NoError(t, commit("collected", write))
			var events []repo.OutboxEvent
			require.NoError(t, db.Table("uns_collection_storage_outbox").Find(&events).Error)
			require.Len(t, events, 1)
			var delivered repo.CollectionStorageDelivery
			require.NoError(t, json.Unmarshal(events[0].Payload, &delivered))
			var after unsmeta.IngestValue
			require.NoError(t, json.Unmarshal(delivered.Value, &after))
			require.NotContains(t, after.Record, "current")
			require.NotContains(t, after.Record, "quality")
			require.Equal(t, "plant", after.Record["owner"])
			require.Equal(t, "Good", after.Quality)
			require.Equal(t, float64(13), after.Sample["value"])
			row, err := repo.NewUnsMetaRepo(ctx).Record(ctx, collection.ID, "r")
			require.NoError(t, err)
			encoded, err := json.Marshal(after.Record)
			require.NoError(t, err)
			require.JSONEq(t, string(encoded), string(row.Data))

			invalid := write
			invalid.Unset = []string{"owner"}
			require.ErrorIs(t, commit("arbitrary-field", invalid), repo.ErrStorageOperation)
			invalid = write
			invalid.Value.Record = map[string]any{"name": "pressure"}
			require.ErrorIs(t, commit("generic-patch", invalid), repo.ErrStorageOperation)
			invalid = write
			revision := row.Revision
			invalid.ExpectedRevision = &revision
			require.ErrorIs(t, commit("conditional-patch", invalid), repo.ErrStorageOperation)

			// The fixed scalar point and protocol tag generators have different
			// static metadata and still produce the same remote Sample contract.
			write.Value.RecordID = "scalar"
			write.Value.Record = map[string]any{"name": "flag", "nodeId": "i=2", "namespaceUri": "urn:plant", "unit": ""}
			write.Value.Sample, write.Unset = map[string]any{"booleanValue": true}, []string{"current"}
			require.NoError(t, commit("scalar", write))
			write.Value.RecordID = "legacy-scalar"
			write.Value.Record = map[string]any{"name": "", "nodeId": "i=3"}
			write.Value.Quality = ""
			require.NoError(t, commit("legacy-scalar", write))
			write.Value.RecordID = "tag"
			write.Value.Record = map[string]any{"name": "tag", "nodeId": "mqtt:tag", "unit": "", "writable": false, "dataType": "boolean", "sampleSchema": map[string]any{"type": "object"}}
			write.Value.Sample, write.Unset = map[string]any{"value": true}, []string{"current", "quality"}
			require.NoError(t, commit("tag", write))
		})
	}
}
