package unsmeta

import (
	"container/list"
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestSampleAdmissionCacheValidatesCurrentDefinitionForBothModes(t *testing.T) {
	ctx := context.Background()
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	require.NoError(t, ConfigureSampleAdmissionCache(db))
	require.NoError(t, repo.ConfigureResourceEventPublisher(db, func(context.Context, string, string, []byte) error { return nil }))
	metadata := New()
	trace := &sampleSQLTrace{Interface: db.Logger}
	db.Logger = trace
	cache := db.Config.Plugins[sampleAdmissionPlugin].(*sampleAdmissionCache)
	for _, mode := range []string{SamplePersistenceExisting, SamplePersistenceNone} {
		id := "cache-" + mode
		doc := Document{Name: "Cache " + mode, RecordSchema: &Schema{Type: "object"}, SampleSchema: &Schema{Type: "object", Properties: map[string]Schema{"value": {Type: "number"}}, Required: []string{"value"}}, SamplePolicy: &SamplePolicy{RealtimeStream: SampleRealtimePolicy{Enabled: true}, Persistence: SamplePersistencePolicy{Mode: mode}}}
		_, err := metadata.Save(ctx, id, "collection", 0, doc)
		require.NoError(t, err)
		_, err = metadata.SaveRecord(ctx, id, "point", 0, map[string]any{"name": "point"})
		require.NoError(t, err)
		now := time.Now().UnixMilli()
		for offset := int64(0); offset < 2; offset++ {
			if offset == 1 {
				trace.sql = nil
				trace.active = true
			}
			_, err = metadata.AppendSamples(ctx, id, []SampleInput{{RecordID: "point", Time: now + offset, Data: map[string]any{"value": 1}}})
			trace.active = false
			require.NoError(t, err)
		}
		combined := false
		for _, query := range trace.sql {
			if strings.Contains(query, "jsonb_array_elements_text") && strings.Contains(query, "uns_storage_policy") && strings.Contains(query, "uns_record") {
				combined = true
			}
			require.NotContains(t, query, `SELECT * FROM "uns_storage_policy"`)
		}
		require.True(t, combined, "parent and local storage policy must share one query")
		cached, ok := cache.get(id)
		require.True(t, ok, "the current Collection must be cached")
		require.NotEmpty(t, cached.digest)
		require.NoError(t, db.Exec(`UPDATE public.uns_meta SET data=jsonb_set(data,'{sampleSchema}', '{"type":"object","properties":{"next":{"type":"number"}},"required":["next"]}'::jsonb) WHERE kind='collection' AND id=?`, id).Error)
		_, err = metadata.AppendSamples(ctx, id, []SampleInput{{RecordID: "point", Time: now + 2, Data: map[string]any{"value": 2}}})
		require.ErrorIs(t, err, ErrData, "cached schema must not survive an out-of-band definition change")
		_, err = metadata.AppendSamples(ctx, id, []SampleInput{{RecordID: "point", Time: now + 3, Data: map[string]any{"next": 2}}})
		require.NoError(t, err)
		updated, ok := cache.get(id)
		require.True(t, ok)
		require.NotEqual(t, cached.digest, updated.digest)
		var count int64
		require.NoError(t, db.Model(&repo.UnsSample{}).Where("collection_id=?", id).Count(&count).Error)
		if mode == SamplePersistenceNone {
			require.Zero(t, count)
		} else {
			require.EqualValues(t, 3, count)
		}
	}
	perRecord := Document{Name: "Per Record", RecordSchema: &Schema{Type: "object"}, SampleSchema: typedSampleSchema(Schema{Type: "string"}), SampleSchemaMode: RecordSampleSchemaMode, SamplePolicy: &SamplePolicy{RealtimeStream: SampleRealtimePolicy{Enabled: true}, Persistence: SamplePersistencePolicy{Mode: SamplePersistenceNone}}}
	_, err := metadata.Save(ctx, "per-record", "collection", 0, perRecord)
	require.NoError(t, err)
	_, err = metadata.SaveRecord(ctx, "per-record", "point", 0, map[string]any{"sampleSchema": typedSampleSchema(Schema{Type: "boolean"})})
	require.NoError(t, err)
	_, err = metadata.AppendSamples(ctx, "per-record", []SampleInput{{RecordID: "point", Time: time.Now().UnixMilli(), Data: map[string]any{"value": true}}})
	require.NoError(t, err)
	_, err = metadata.AppendSamples(ctx, "per-record", []SampleInput{{RecordID: "point", Time: time.Now().UnixMilli() + 1, Data: map[string]any{"value": "wrong"}}})
	require.ErrorIs(t, err, ErrData)
	require.NoError(t, repo.SaveGlobalStorage(db, repo.GlobalStoragePolicy{ID: "edge", Mode: "both", Revision: 1, CenterID: "center", UpdatedAt: 1}))
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		_, _, handled, err := cachedWritableLocalSampleCollection(ctx, tx, "cache-none")
		require.NoError(t, err)
		require.False(t, handled, "nonlocal routing must use the full storage policy path")
		return nil
	}))
}

func TestSampleAdmissionCacheBounds(t *testing.T) {
	cache := &sampleAdmissionCache{entries: make(map[string]*list.Element)}
	for i := 0; i < sampleAdmissionMaxEntries+1; i++ {
		cache.put(cachedSampleCollection{id: strconv.Itoa(i), digest: "digest", bytes: 1})
	}
	_, first := cache.get("0")
	_, last := cache.get(strconv.Itoa(sampleAdmissionMaxEntries))
	require.False(t, first)
	require.True(t, last)
	require.Equal(t, sampleAdmissionMaxEntries, len(cache.entries))
	cache.put(cachedSampleCollection{id: "too-large", bytes: sampleAdmissionMaxEntryBytes + 1})
	_, found := cache.get("too-large")
	require.False(t, found)
}

func TestSampleAdmissionCacheReducesQueriesForBothModes(t *testing.T) {
	for _, mode := range []string{SamplePersistenceExisting, SamplePersistenceNone} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			store, _ := testkit.NewTestDB(t)
			db := store.UnsDB()
			require.NoError(t, repo.ConfigureResourceEventPublisher(db, func(context.Context, string, string, []byte) error { return nil }))
			metadata := New()
			doc := Document{Name: "Query comparison", RecordSchema: &Schema{Type: "object"}, SampleSchema: &Schema{Type: "object"}, SamplePolicy: &SamplePolicy{RealtimeStream: SampleRealtimePolicy{Enabled: true}, Persistence: SamplePersistencePolicy{Mode: mode}}}
			_, err := metadata.Save(ctx, "query-comparison", "collection", 0, doc)
			require.NoError(t, err)
			_, err = metadata.SaveRecord(ctx, "query-comparison", "point", 0, map[string]any{"name": "point"})
			require.NoError(t, err)
			trace := &sampleSQLTrace{Interface: db.Logger}
			db.Logger = trace
			now := time.Now().UnixMilli()
			appendAt := func(offset int64) {
				_, err := metadata.AppendSamples(ctx, "query-comparison", []SampleInput{{RecordID: "point", Time: now + offset, Data: map[string]any{"value": 1}}})
				require.NoError(t, err)
			}
			appendAt(0)
			trace.sql, trace.active = nil, true
			appendAt(1)
			trace.active = false
			baseline := len(trace.sql)
			require.NoError(t, ConfigureSampleAdmissionCache(db))
			appendAt(2)
			trace.sql, trace.active = nil, true
			appendAt(3)
			trace.active = false
			cached := len(trace.sql)
			t.Logf("mode=%s baseline_sql=%d cached_sql=%d", mode, baseline, cached)
			require.Less(t, cached, baseline)
		})
	}
}

func TestSourceSampleAdmissionCacheReducesQueriesForBothModes(t *testing.T) {
	for _, mode := range []string{SamplePersistenceExisting, SamplePersistenceNone} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			store, _ := testkit.NewTestDB(t)
			db := store.UnsDB()
			require.NoError(t, repo.ConfigureResourceEventPublisher(db, func(context.Context, string, string, []byte) error { return nil }))
			metadata := New()
			doc := Document{Name: "Source comparison", RecordSchema: &Schema{Type: "object"}, SampleSchema: &Schema{Type: "object"}, SamplePolicy: &SamplePolicy{RealtimeStream: SampleRealtimePolicy{Enabled: true}, Persistence: SamplePersistencePolicy{Mode: mode}}}
			_, err := metadata.Save(ctx, "source-comparison", "collection", 0, doc)
			require.NoError(t, err)
			_, err = metadata.SaveRecord(ctx, "source-comparison", "point", 0, map[string]any{"name": "point"})
			require.NoError(t, err)
			trace := &sampleSQLTrace{Interface: db.Logger}
			db.Logger = trace
			now := time.Now().UnixMilli()
			appendAt := func(offset int64) {
				write := ProgramWrite{CollectionID: "source-comparison", Value: IngestValue{RecordID: "point", Sample: map[string]any{"value": 1}, Time: now + offset, Quality: "Good"}}
				batch := ProgramCommit{RunID: "query", StreamID: 1, VersionID: 1, EntryID: "collect", ReceivedAt: now + offset, Writes: []ProgramWrite{write}}
				row := programSampleRow(batch, write)
				err := repo.MetadataEventTransaction(ctx, db, func(tx *gorm.DB) error {
					policies, docs, err := sourceSampleBatchPolicies(ctx, tx, []ProgramCommit{batch}, []int{0}, make([]repo.ProgramSourceReceipt, 1), false, true)
					if err != nil {
						return err
					}
					return writeSourceSampleBatches(ctx, tx, []ProgramCommit{batch}, []int{0}, []repo.ProgramSourceSampleClaim{{}}, nil, []repo.UnsSample{row}, policies, docs, false, nil, true)
				})
				require.NoError(t, err)
			}
			appendAt(0)
			trace.sql, trace.active = nil, true
			appendAt(1)
			trace.active = false
			baseline := len(trace.sql)
			require.NoError(t, ConfigureSampleAdmissionCache(db))
			appendAt(2)
			trace.sql, trace.active = nil, true
			appendAt(3)
			trace.active = false
			cached := len(trace.sql)
			t.Logf("source_mode=%s baseline_sql=%d cached_sql=%d", mode, baseline, cached)
			require.Less(t, cached, baseline)
		})
	}
}
