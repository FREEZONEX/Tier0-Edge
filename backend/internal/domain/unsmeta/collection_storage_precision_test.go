package unsmeta

import (
	"context"
	"encoding/json"
	"testing"

	"backend/internal/repo"
	"backend/internal/testkit"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestCollectionStorageReplayPreservesNumberPrecision(t *testing.T) {
	stored := json.RawMessage(`{"value":{"sample":{"count":9007199254740992,"decimal":1.234567890123456789}}}`)
	require.False(t, sameCollectionStoragePayload(stored, json.RawMessage(`{"value":{"sample":{"count":9007199254740993,"decimal":1.234567890123456789}}}`)))
	require.False(t, sameCollectionStoragePayload(stored, json.RawMessage(`{"value":{"sample":{"count":9007199254740992,"decimal":1.234567890123456788}}}`)))
	require.True(t, sameCollectionStoragePayload(json.RawMessage(`{"value":{"sample":{"count":1}}}`), json.RawMessage(`{"value":{"sample":{"count":1.0}}}`)))
	original := json.RawMessage(`{"value":{"sample":{"count":1,"nested":["1",true,null]}}}`)
	digest, err := repo.EdgeRetainedPayloadDigestV2(original)
	require.NoError(t, err)
	compacted, err := json.Marshal(map[string]any{repo.EdgeRetainedPayloadDigestV2Key: digest})
	require.NoError(t, err)
	require.True(t, sameCollectionStoragePayload(compacted, json.RawMessage(`{"value":{"sample":{"nested":["1",true,null],"count":1.0}}}`)))
	require.False(t, sameCollectionStoragePayload(compacted, json.RawMessage(`{"value":{"sample":{"count":1,"nested":[1,true,null]}}}`)))

	var old any
	require.NoError(t, json.Unmarshal(original, &old))
	legacyDigest, err := repo.EdgeRetainedPayloadDigest(old)
	require.NoError(t, err)
	legacy, err := json.Marshal(map[string]any{repo.EdgeRetainedPayloadDigestKey: legacyDigest})
	require.NoError(t, err)
	require.True(t, sameCollectionStoragePayload(legacy, original))
	invalid, err := json.Marshal(map[string]any{repo.EdgeRetainedPayloadDigestKey: legacyDigest, repo.EdgeRetainedPayloadDigestV2Key: nil})
	require.NoError(t, err)
	require.False(t, sameCollectionStoragePayload(invalid, original))
}

func TestRouteCollectionWriteRejectsConflictingLargeNumber(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	collection, err := New().Save(ctx, "precision-route", "collection", 0, Document{Name: "Precision route", RecordSchema: &Schema{Type: "object"}})
	require.NoError(t, err)
	db := store.UnsDB()
	require.NoError(t, repo.SaveGlobalStorage(db, repo.GlobalStoragePolicy{ID: "edge", Mode: "both", CenterID: "center", Revision: 1}))
	require.NoError(t, repo.SaveStorageSyncScope(db, repo.StorageSyncScope{ID: "edge", Mode: "all", CollectionIDs: []string{}, Revision: 1}))
	require.NoError(t, db.Create(&repo.StorageCollectionMapping{CollectionID: collection.ID, CenterID: "center", TargetCollectionID: "target", SourceRevision: collection.Revision}).Error)
	write := func(value string) error {
		return db.Transaction(func(tx *gorm.DB) error {
			_, err := RouteCollectionWrite(ctx, tx, collection.ID, "record/sensor", "create", IngestValue{RecordID: "sensor", Record: map[string]any{"count": json.Number(value)}})
			return err
		})
	}
	require.NoError(t, write("9007199254740992"))
	require.NoError(t, write("9007199254740992"))
	require.ErrorIs(t, write("9007199254740993"), repo.ErrConflict)
}

func TestCollectionStorageReplayRejectsConflictingLargeNumber(t *testing.T) {
	testkit.NewTestDB(t)
	ctx := context.Background()
	policy := repo.CollectionStoragePolicy{CollectionID: "line", Mode: "center", Revision: 1, CenterID: "center", TargetCollectionID: "target"}
	makeEvent := func(value string) repo.OutboxEvent {
		event, err := collectionStorageEvent(policy, "sample/point/1700000000000", "sample", IngestValue{RecordID: "point", Time: 1700000000000, Sample: map[string]any{"value": json.Number(value)}})
		require.NoError(t, err)
		return event
	}
	write := func(event repo.OutboxEvent) error {
		return repo.NewUnsMetaRepo(ctx).SampleWriteTransaction(ctx, func(tx *gorm.DB) error {
			return enqueueCollectionStorageEvents(ctx, tx, policy, []repo.OutboxEvent{event})
		})
	}
	original := makeEvent("9007199254740992")
	require.NoError(t, write(original))
	require.ErrorIs(t, write(makeEvent("9007199254740993")), repo.ErrConflict)
	db := repo.GetUnsConn(ctx)
	require.NoError(t, db.Table("uns_collection_storage_outbox").Where("event_id=?", original.EventID).Update("status", "done").Error)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		return repo.CompactEdgeSampleStoragePayloads(tx, []string{original.EventID})
	}))
	compacted, err := repo.NewStorageOutboxRepo(db).GetOutboxEvent(ctx, original.EventID)
	require.NoError(t, err)
	require.Contains(t, string(compacted.Payload), repo.EdgeRetainedPayloadDigestKey)
	require.Contains(t, string(compacted.Payload), repo.EdgeRetainedPayloadDigestV2Key)
	require.True(t, sameCollectionStoragePayload(compacted.Payload, original.Payload))
	require.False(t, sameCollectionStoragePayload(compacted.Payload, makeEvent("9007199254740993").Payload))
	require.ErrorIs(t, write(makeEvent("9007199254740993")), repo.ErrConflict)

	require.NoError(t, db.Exec(`UPDATE public.uns_collection_storage_outbox SET payload=payload-?::text WHERE event_id=?`, repo.EdgeRetainedPayloadDigestV2Key, original.EventID).Error)
	require.ErrorIs(t, write(original), ErrCollectionStorageReplayUnverifiable)
	require.ErrorIs(t, write(makeEvent("9007199254740993")), ErrCollectionStorageReplayUnverifiable)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_edge_sample_retention_delivery
		(event_id,collection_id,record_id,sample_time,generation,digest,admitted_at,confirmed_at,removed_at)
		VALUES (?,?,?,to_timestamp(?::double precision/1000),pg_current_xact_id(),
		 public.edge_sample_retention_digest(?::jsonb #> '{value,sample}', COALESCE(?::jsonb #>> '{value,quality}', '')),
		 now(),now(),now())`, original.EventID, policy.CollectionID, "point", int64(1700000000000), string(original.Payload), string(original.Payload)).Error)
	require.NoError(t, write(original))
	require.ErrorIs(t, write(makeEvent("9007199254740993")), repo.ErrConflict)
}
