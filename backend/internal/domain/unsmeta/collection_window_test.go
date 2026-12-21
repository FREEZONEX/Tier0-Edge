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

func TestStageCollectionStorageWindowKeepsSampleBodiesOut(t *testing.T) {
	testkit.NewTestDB(t)
	ctx := context.Background()
	db := repo.GetUnsConn(ctx)
	collection, err := New().Save(ctx, "", "collection", 0, Document{Name: "Window", RecordSchema: &Schema{Type: "object"}})
	require.NoError(t, err)
	policy := repo.CollectionStoragePolicy{CollectionID: collection.ID, Mode: "both", Revision: 3, CenterID: "centerwin", TargetCollectionID: "targetwin"}
	samples := []SampleInput{
		{RecordID: "record-a", Time: 1700000000000, Quality: "good", Data: map[string]any{"temperature": 1}},
		{RecordID: "record-b", Time: 1700000001000, Data: map[string]any{"temperature": 2}},
	}
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		return stageCollectionStorageWindow(ctx, tx, policy, samples)
	}))

	var staged []repo.CollectionStorageWindow
	require.NoError(t, db.Order("id").Find(&staged).Error)
	require.Len(t, staged, 1)
	require.Equal(t, "pending", staged[0].Status)
	require.Empty(t, staged[0].LockedBy)

	var window CollectionStorageWindow
	require.NoError(t, json.Unmarshal(staged[0].Payload, &window))
	require.Equal(t, policy, window.Policy)
	require.Len(t, window.Samples, 2)
	require.Equal(t, "record-a", window.Samples[0].RecordID)
	require.EqualValues(t, samples[0].Time, window.Samples[0].Time)
	require.Equal(t, "good", window.Samples[0].Quality)
	// The Sample body stays out of the intent; the expander reads the committed row.
	require.NotContains(t, string(staged[0].Payload), "temperature")
}

func TestExpandCollectionStorageWindowStagesDeliveriesIdempotently(t *testing.T) {
	testkit.NewTestDB(t)
	ctx := context.Background()
	db := repo.GetUnsConn(ctx)
	collection, err := New().Save(ctx, "", "collection", 0, Document{Name: "Window", RecordSchema: &Schema{Type: "object"}})
	require.NoError(t, err)
	policy := repo.CollectionStoragePolicy{CollectionID: collection.ID, Mode: "both", Revision: 3, CenterID: "centerwin", TargetCollectionID: "targetwin"}
	require.NoError(t, db.Exec(`
		INSERT INTO public.uns_record (collection_id, id, data, created_at, updated_at) VALUES
		 (?,'record-a','{}',0,0), (?,'record-b','{}',0,0)`,
		collection.ID, collection.ID).Error)
	require.NoError(t, db.Exec(`
		INSERT INTO public.uns_sample (collection_id, record_id, time, received_at, data, quality)
		VALUES (?,'record-a','2023-11-14T22:13:20.000Z','2023-11-14T22:13:20.000Z','{"temperature":1}','good'),
		       (?,'record-b','2023-11-14T22:13:21.000Z','2023-11-14T22:13:21.000Z','{"temperature":2}','')`,
		collection.ID, collection.ID).Error)

	window := CollectionStorageWindow{
		Policy: policy,
		Samples: []CollectionStorageWindowSample{
			{RecordID: "record-a", Time: 1700000000000, Quality: "good"},
			{RecordID: "record-b", Time: 1700000001000},
		},
	}
	require.NoError(t, ExpandCollectionStorageWindow(ctx, window))

	var rows []repo.OutboxEvent
	require.NoError(t, db.Table("uns_collection_storage_outbox").Order("id").Find(&rows).Error)
	require.Len(t, rows, 2)
	expected := []string{`{"temperature":1}`, `{"temperature":2}`}
	for i, row := range rows {
		require.Equal(t, repo.CollectionStorageEvent, row.EventType)
		var delivery repo.CollectionStorageDelivery
		require.NoError(t, json.Unmarshal(row.Payload, &delivery))
		require.Equal(t, row.EventID, delivery.EventID)
		require.Equal(t, policy, delivery.Policy)
		require.Equal(t, "sample", delivery.Kind)
		var value struct {
			RecordID string          `json:"recordId"`
			Time     int64           `json:"time"`
			Quality  string          `json:"quality"`
			Sample   json.RawMessage `json:"sample"`
		}
		require.NoError(t, json.Unmarshal(delivery.Value, &value))
		require.Equal(t, window.Samples[i].RecordID, value.RecordID)
		require.EqualValues(t, window.Samples[i].Time, value.Time)
		require.JSONEq(t, expected[i], string(value.Sample))
	}

	// A replayed intent (same window after a crash) must not duplicate deliveries.
	require.NoError(t, ExpandCollectionStorageWindow(ctx, window))
	var count int64
	require.NoError(t, db.Table("uns_collection_storage_outbox").Count(&count).Error)
	require.EqualValues(t, 2, count)
	// Old identity-only intents have no original write generation. They may
	// deliver normally, but cannot authorize deleting a recreated local Sample.
	require.NoError(t, db.Table("uns_edge_sample_retention_delivery").Count(&count).Error)
	require.Zero(t, count)
}

func TestCollectionStorageWindowPagePreservesPrefixAndGeneration(t *testing.T) {
	testkit.NewTestDB(t)
	ctx := context.Background()
	db := repo.GetUnsConn(ctx)
	collection, err := New().Save(ctx, "", "collection", 0, Document{Name: "Window page", RecordSchema: &Schema{Type: "object"}})
	require.NoError(t, err)
	require.NoError(t, db.Exec(`
		INSERT INTO public.uns_record (collection_id, id, data, created_at, updated_at) VALUES
		 (?,'point','{}',0,0)`, collection.ID).Error)
	require.NoError(t, db.Exec(`
		INSERT INTO public.uns_sample (collection_id, record_id, time, data, edge_retention_generation)
		VALUES (?,'point','2023-11-14T22:13:20.000Z','{"v":9007199254740993}',pg_current_xact_id()),
		       (?,'point','2023-11-14T22:13:21.000Z','{"v":2}',pg_current_xact_id()),
		       (?,'point','2023-11-14T22:13:22.000Z',jsonb_build_object('v', repeat('a',131072)),pg_current_xact_id()),
		       (?,'point','2023-11-14T22:13:23.000Z',jsonb_build_object('v', repeat('b',524288)),pg_current_xact_id())`,
		collection.ID, collection.ID, collection.ID, collection.ID).Error)
	var generation string
	require.NoError(t, db.Raw(`SELECT edge_retention_generation::text FROM public.uns_sample WHERE collection_id=? LIMIT 1`, collection.ID).Scan(&generation).Error)
	require.NotEmpty(t, generation)
	point := func(n int64) CollectionStorageWindowSample {
		return CollectionStorageWindowSample{RecordID: "point", Time: 1700000000000 + n*1000}
	}
	w := CollectionStorageWindow{
		Policy:     repo.CollectionStoragePolicy{CollectionID: collection.ID, Mode: "both", Revision: 1, CenterID: "center", TargetCollectionID: "target"},
		Samples:    []CollectionStorageWindowSample{point(1), point(0), point(1), point(4), point(0)},
		Generation: generation,
	}
	page, err := CollectionStorageWindowPage(ctx, w, 0, 5)
	require.NoError(t, err)
	require.Len(t, page, 3)
	require.JSONEq(t, `{"v":2}`, string(page[0]))
	require.Contains(t, string(page[1]), "9007199254740993")
	require.Equal(t, page[0], page[2])
	_, err = CollectionStorageWindowPage(ctx, w, 3, 2)
	require.ErrorIs(t, err, ErrCollectionStorageWindowSampleMissing)
	w.Generation = "different"
	w.Samples[0].Generation = generation
	page, err = CollectionStorageWindowPage(ctx, w, 0, 2)
	require.NoError(t, err)
	require.Len(t, page, 1, "a per-sample generation overrides the window default")
	_, err = CollectionStorageWindowPage(ctx, w, 1, 1)
	require.ErrorIs(t, err, ErrCollectionStorageWindowSampleMissing)

	// Legacy identities lack a generation. JSON overhead puts the 64th
	// 128 KiB value beyond the 8 MiB page budget.
	w.Generation = ""
	w.Samples = make([]CollectionStorageWindowSample, 65)
	for i := range w.Samples {
		w.Samples[i] = point(2)
	}
	w.Samples[64] = point(3)
	page, err = CollectionStorageWindowPage(ctx, w, 0, 65)
	require.NoError(t, err)
	require.Len(t, page, 63)
	page, err = CollectionStorageWindowPage(ctx, w, 63, 2)
	require.NoError(t, err)
	require.Len(t, page, 1)
	_, err = CollectionStorageWindowPage(ctx, w, 64, 1)
	require.ErrorIs(t, err, ErrData)
}

func TestMirroredWindowRetentionUsesOriginalGeneration(t *testing.T) {
	t.Setenv("SOURCE_STREAM_MIRROR_WINDOW", "1")
	testkit.NewTestDB(t)
	ctx, service := context.Background(), New()
	db := repo.GetUnsConn(ctx)
	schema := &Schema{Type: "object", Properties: map[string]Schema{"value": {Type: "number"}}}
	collection, err := service.Save(ctx, "", "collection", 0, Document{Name: "Window receipt", RecordSchema: schema, SampleSchema: schema})
	require.NoError(t, err)
	_, err = service.SaveRecord(ctx, collection.ID, "point", 0, map[string]any{"value": 0})
	require.NoError(t, err)
	require.NoError(t, repo.SaveGlobalStorage(db, repo.GlobalStoragePolicy{ID: "edge", Mode: "both", Revision: 1, CenterID: "center"}))
	require.NoError(t, repo.SaveStorageSyncScope(db, repo.StorageSyncScope{ID: "edge", Mode: "selected", CollectionIDs: []string{collection.ID}, Revision: 1}))
	require.NoError(t, db.Create(&repo.StorageCollectionMapping{CollectionID: collection.ID, CenterID: "center", TargetCollectionID: "target", SourceRevision: collection.Revision}).Error)
	_, err = service.AppendSamples(ctx, collection.ID, []SampleInput{{RecordID: "point", Time: 1700000000000, Data: map[string]any{"value": 1}}})
	require.NoError(t, err)
	var intent repo.CollectionStorageWindow
	require.NoError(t, db.Take(&intent).Error)
	var window CollectionStorageWindow
	require.NoError(t, json.Unmarshal(intent.Payload, &window))
	require.NotEmpty(t, window.Generation)
	require.NoError(t, ExpandCollectionStorageWindow(ctx, window))
	var generation string
	require.NoError(t, db.Raw(`SELECT generation::text FROM uns_edge_sample_retention_delivery`).Scan(&generation).Error)
	require.Equal(t, window.Generation, generation)
	// An unrelated existing receipt association must never be overwritten by
	// expansion replay, even when the Sample body happens to be equal.
	require.NoError(t, db.Exec(`UPDATE uns_edge_sample_retention_delivery SET generation=pg_current_xact_id()`).Error)
	var conflict string
	require.NoError(t, db.Raw(`SELECT generation::text FROM uns_edge_sample_retention_delivery`).Scan(&conflict).Error)
	require.NotEqual(t, generation, conflict)
	require.NoError(t, ExpandCollectionStorageWindow(ctx, window))
	require.NoError(t, db.Raw(`SELECT generation::text FROM uns_edge_sample_retention_delivery`).Scan(&generation).Error)
	require.Equal(t, conflict, generation)
}

func TestMirroredWindowReplayChecksLegacyProofAndConflict(t *testing.T) {
	t.Setenv("SOURCE_STREAM_MIRROR_WINDOW", "1")
	store, _ := testkit.NewTestDB(t)
	ctx, service := context.Background(), New()
	db := store.UnsDB()
	schema := &Schema{Type: "object", Properties: map[string]Schema{"largeInteger": {Type: "number"}}}
	collection, err := service.Save(ctx, "", "collection", 0, Document{Name: "Window replay", RecordSchema: schema, SampleSchema: schema})
	require.NoError(t, err)
	_, err = service.SaveRecord(ctx, collection.ID, "point", 0, map[string]any{"largeInteger": 0})
	require.NoError(t, err)
	require.NoError(t, repo.SaveGlobalStorage(db, repo.GlobalStoragePolicy{ID: "edge", Mode: "both", Revision: 1, CenterID: "center"}))
	require.NoError(t, repo.SaveStorageSyncScope(db, repo.StorageSyncScope{ID: "edge", Mode: "selected", CollectionIDs: []string{collection.ID}, Revision: 1}))
	require.NoError(t, db.Create(&repo.StorageCollectionMapping{CollectionID: collection.ID, CenterID: "center", TargetCollectionID: "target", SourceRevision: collection.Revision}).Error)
	policy, err := repo.CollectionStorage(db, collection.ID)
	require.NoError(t, err)

	const sampleTime int64 = 1700000000000
	sample := func(value string) SampleInput {
		return SampleInput{RecordID: "point", Time: sampleTime, Quality: "good", Data: map[string]any{"largeInteger": json.Number(value)}}
	}
	original := sample("9007199254740992")
	event, err := collectionStorageEvent(policy, "sample/point/1700000000000", "sample",
		IngestValue{RecordID: "point", Time: sampleTime, Quality: "good", Sample: map[string]any{"largeInteger": json.Number("9007199254740992")}})
	require.NoError(t, err)
	var legacy any
	require.NoError(t, json.Unmarshal(event.Payload, &legacy))
	legacyDigest, err := repo.EdgeRetainedPayloadDigest(legacy)
	require.NoError(t, err)
	compacted, err := json.Marshal(map[string]any{repo.EdgeRetainedPayloadDigestKey: legacyDigest})
	require.NoError(t, err)
	require.NoError(t, db.Exec(`INSERT INTO public.uns_collection_storage_outbox
		(event_id,event_type,aggregate_type,aggregate_id,payload,status,attempts,next_retry_time,release_at_ms,upload_policy_revision,created_time,updated_time)
		VALUES (?,?,?,?,?,'done',1,0,0,?,now(),now())`,
		event.EventID, repo.CollectionStorageEvent, "collection", "aggregate", compacted, policy.Revision).Error)

	count := func(table string) int64 {
		var total int64
		require.NoError(t, db.Table(table).Where("collection_id=?", collection.ID).Count(&total).Error)
		return total
	}
	_, err = service.AppendSamples(ctx, collection.ID, []SampleInput{original})
	require.ErrorIs(t, err, ErrCollectionStorageReplayUnverifiable)
	_, err = service.AppendSamples(ctx, collection.ID, []SampleInput{sample("9007199254740993")})
	require.ErrorIs(t, err, ErrCollectionStorageReplayUnverifiable)
	require.Zero(t, count("uns_sample"))
	require.Zero(t, count("uns_collection_storage_window"))

	require.NoError(t, db.Exec(`INSERT INTO public.uns_edge_sample_retention_delivery
		(event_id,collection_id,record_id,sample_time,generation,digest,admitted_at,confirmed_at,removed_at)
		VALUES (?,?,?,to_timestamp(?::double precision/1000),pg_current_xact_id(),
		 public.edge_sample_retention_digest(?::jsonb,'good'),now(),now(),now())`,
		event.EventID, collection.ID, "point", sampleTime, `{"largeInteger":9007199254740992}`).Error)
	_, err = service.AppendSamples(ctx, collection.ID, []SampleInput{sample("9007199254740993")})
	require.ErrorIs(t, err, repo.ErrConflict)
	require.Zero(t, count("uns_sample"))
	require.Zero(t, count("uns_collection_storage_window"))

	_, err = service.AppendSamples(ctx, collection.ID, []SampleInput{original})
	require.NoError(t, err)
	// The retention tombstone intentionally suppresses recreating the removed
	// local row; the original proof still makes the replay a successful no-op.
	require.Zero(t, count("uns_sample"))
	require.Zero(t, count("uns_collection_storage_window"))
}

func TestExpandCollectionStorageWindowRejectsUnstoredSample(t *testing.T) {
	testkit.NewTestDB(t)
	ctx := context.Background()
	window := CollectionStorageWindow{
		Policy:  repo.CollectionStoragePolicy{CollectionID: "colwin", Mode: "both", Revision: 3, CenterID: "centerwin", TargetCollectionID: "targetwin"},
		Samples: []CollectionStorageWindowSample{{RecordID: "missing", Time: 1700000000000}},
	}
	require.ErrorIs(t, ExpandCollectionStorageWindow(ctx, window), errWindowSampleMissing)
}
