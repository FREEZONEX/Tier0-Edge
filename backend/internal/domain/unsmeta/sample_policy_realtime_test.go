package unsmeta

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"backend/internal/infra/samplestream"
	"backend/internal/repo"
	"backend/internal/testkit"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestRealtimeSampleObserverFollowsCommitAndPreservesAlarm(t *testing.T) {
	ctx := context.Background()
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	require.NoError(t, repo.ConfigureResourceEventPublisher(db, func(context.Context, string, string, []byte) error { return nil }))
	hub, err := samplestream.New(200, 1<<20, 64<<10, time.Minute)
	require.NoError(t, err)
	dispatcher, err := samplestream.NewDispatcher(hub, 8)
	require.NoError(t, err)
	t.Cleanup(dispatcher.Close)
	point := samplestream.Point{CollectionID: "live", RecordID: "point"}
	listener, _, err := hub.Subscribe([]samplestream.Point{point})
	require.NoError(t, err)
	t.Cleanup(listener.Close)
	var alarms int
	require.NoError(t, repo.ConfigureProgramSampleObserver(db, func(repo.CommittedProgramSample) bool { return true }, func(repo.CommittedProgramSample) { alarms++ }, func() { t.Error("alarm gap") }))
	require.NoError(t, repo.ConfigureRealtimeSampleObserver(db, func(value repo.CommittedProgramSample) bool {
		return value.RealtimeEnabled && !value.ExecutionOnly && !value.RepeatedTime
	}, func(value repo.CommittedProgramSample) {
		data, err := json.Marshal(value.Values)
		require.NoError(t, err)
		require.True(t, dispatcher.Offer(samplestream.Sample{Point: samplestream.Point{CollectionID: value.CollectionID, RecordID: value.RecordID}, Data: data, Time: value.SampleTimeMS, ReceivedAt: value.ReceivedAt, Quality: value.Quality}))
	}, func() { t.Error("realtime gap") }))
	doc := Document{Name: "Live", RecordSchema: &Schema{Type: "object"}, SampleSchema: &Schema{Type: "object"}, SamplePolicy: &SamplePolicy{RealtimeStream: SampleRealtimePolicy{Enabled: true}, Persistence: SamplePersistencePolicy{Mode: SamplePersistenceExisting}}}
	_, err = New().Save(ctx, "live", "collection", 0, doc)
	require.NoError(t, err)
	now := time.Now().UnixMilli()
	batch := func(id string, offset int64) ProgramCommit {
		return ProgramCommit{RunID: id, StreamID: 1, VersionID: 1, EntryID: "collect", ReceivedAt: now + offset, Writes: []ProgramWrite{{CollectionID: "live", ProgramWriteOptions: ProgramWriteOptions{Mode: "upsert"}, Value: IngestValue{RecordID: "point", Record: map[string]any{"name": "point"}, Sample: map[string]any{"value": 42}, Time: now + offset, Quality: "Good"}}}}
	}
	committed, err := CommitProgram(ctx, batch("committed", 1))
	require.NoError(t, err)
	require.True(t, committed)
	select {
	case <-listener.Notify():
	case <-time.After(3 * time.Second):
		t.Fatal("committed sample not delivered")
	}
	values, err := listener.Drain()
	require.NoError(t, err)
	require.Len(t, values, 1)
	require.JSONEq(t, `{"value":42}`, string(values[0].Data))
	require.Equal(t, "Good", values[0].Quality)
	require.Equal(t, 1, alarms)
	committed, err = CommitProgram(ctx, batch("committed", 1))
	require.NoError(t, err)
	require.False(t, committed)
	require.Equal(t, 1, alarms)
	rollback := errors.New("rollback")
	err = repo.MetadataEventTransaction(ctx, db, func(tx *gorm.DB) error {
		_, err := CommitProgram(repo.WithUnsTransaction(ctx, tx), batch("rollback", 2))
		require.NoError(t, err)
		return rollback
	})
	require.ErrorIs(t, err, rollback)
	require.Equal(t, 1, alarms)
	select {
	case <-listener.Notify():
		t.Fatal("rollback or replay emitted a Sample")
	case <-time.After(50 * time.Millisecond):
	}
}

func TestRealtimeSampleRevisionAcrossRecordRestoreInTransaction(t *testing.T) {
	ctx := context.Background()
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	require.NoError(t, repo.ConfigureResourceEventPublisher(db, func(context.Context, string, string, []byte) error { return nil }))
	var observed []repo.CommittedProgramSample
	require.NoError(t, repo.ConfigureRealtimeSampleObserver(db, func(sample repo.CommittedProgramSample) bool { return sample.RealtimeEnabled }, func(sample repo.CommittedProgramSample) { observed = append(observed, sample) }, func() { t.Error("realtime overflow") }))
	metadata := New()
	doc := Document{Name: "Live", RecordSchema: &Schema{Type: "object"}, SampleSchema: &Schema{Type: "object"}, SamplePolicy: &SamplePolicy{RealtimeStream: SampleRealtimePolicy{Enabled: true}, Persistence: SamplePersistencePolicy{Mode: SamplePersistenceNone}}}
	_, err := metadata.Save(ctx, "live", "collection", 0, doc)
	require.NoError(t, err)
	_, err = metadata.SaveRecord(ctx, "live", "point", 0, map[string]any{"name": "point"})
	require.NoError(t, err)
	now := time.Now().UnixMilli()
	require.NoError(t, repo.MetadataEventTransaction(ctx, db, func(tx *gorm.DB) error {
		bound := repo.WithUnsTransaction(ctx, tx)
		if _, err := metadata.AppendSamples(bound, "live", []SampleInput{{RecordID: "point", Time: now, Data: map[string]any{"value": 1}}}); err != nil {
			return err
		}
		if err := metadata.DeleteRecord(bound, "live", "point", 1); err != nil {
			return err
		}
		if _, err := metadata.RestoreRecord(bound, "live", "point"); err != nil {
			return err
		}
		_, err := metadata.AppendSamples(bound, "live", []SampleInput{{RecordID: "point", Time: now + 1, Data: map[string]any{"value": 2}}})
		return err
	}))
	require.Len(t, observed, 2)
	require.Zero(t, observed[0].RecordRevision)
	require.EqualValues(t, 3, observed[1].RecordRevision)
	observed = nil
	rollback := errors.New("rollback savepoint")
	require.NoError(t, repo.MetadataEventTransaction(ctx, db, func(tx *gorm.DB) error {
		bound := repo.WithUnsTransaction(ctx, tx)
		if _, err := metadata.AppendSamples(bound, "live", []SampleInput{{RecordID: "point", Time: now + 2, Data: map[string]any{"value": 3}}}); err != nil {
			return err
		}
		err := repo.MetadataEventTransaction(bound, tx, func(nested *gorm.DB) error {
			if err := metadata.DeleteRecord(repo.WithUnsTransaction(bound, nested), "live", "point", 3); err != nil {
				return err
			}
			return rollback
		})
		if !errors.Is(err, rollback) {
			return errors.New("expected savepoint rollback")
		}
		_, err = metadata.AppendSamples(bound, "live", []SampleInput{{RecordID: "point", Time: now + 3, Data: map[string]any{"value": 4}}})
		return err
	}))
	require.Len(t, observed, 1)
	require.EqualValues(t, 3, observed[0].RecordRevision)
	require.Equal(t, json.Number("4"), observed[0].Values["value"])
	observed = nil
	require.NoError(t, repo.MetadataEventTransaction(ctx, db, func(tx *gorm.DB) error {
		bound := repo.WithUnsTransaction(ctx, tx)
		if _, err := metadata.AppendSamples(bound, "live", []SampleInput{{RecordID: "point", Time: now + 4, Data: map[string]any{"value": 5}}}); err != nil {
			return err
		}
		err := repo.MetadataEventTransaction(bound, tx, func(nested *gorm.DB) error {
			if _, err := metadata.AppendSamples(repo.WithUnsTransaction(bound, nested), "live", []SampleInput{{RecordID: "point", Time: now + 5, Data: map[string]any{"value": 6}}}); err != nil {
				return err
			}
			return rollback
		})
		if !errors.Is(err, rollback) {
			return errors.New("expected sample savepoint rollback")
		}
		return nil
	}))
	require.Len(t, observed, 1)
	require.Equal(t, json.Number("5"), observed[0].Values["value"])
}

func TestSampleRealtimeReusesValidatedParentForBothStorageModes(t *testing.T) {
	ctx := context.Background()
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	trace := &sampleSQLTrace{Interface: db.Logger}
	db.Logger = trace
	require.NoError(t, repo.ConfigureResourceEventPublisher(db, func(context.Context, string, string, []byte) error { return nil }))
	var observed []repo.CommittedProgramSample
	require.NoError(t, repo.ConfigureRealtimeSampleObserver(db, func(sample repo.CommittedProgramSample) bool { return sample.RealtimeEnabled }, func(sample repo.CommittedProgramSample) { observed = append(observed, sample) }, func() { t.Error("realtime overflow") }))
	metadata := New()
	for _, mode := range []string{SamplePersistenceExisting, SamplePersistenceNone} {
		doc := Document{Name: "Live " + mode, RecordSchema: &Schema{Type: "object"}, SampleSchema: &Schema{Type: "object"}, SamplePolicy: &SamplePolicy{RealtimeStream: SampleRealtimePolicy{Enabled: true}, Persistence: SamplePersistencePolicy{Mode: mode}}}
		id := "live-" + mode
		_, err := metadata.Save(ctx, id, "collection", 0, doc)
		require.NoError(t, err)
		_, err = metadata.SaveRecord(ctx, id, "point", 0, map[string]any{"name": "point"})
		require.NoError(t, err)
		trace.sql = nil
		trace.active = true
		_, err = metadata.AppendSamples(ctx, id, []SampleInput{{RecordID: "point", Time: time.Now().UnixMilli(), Data: map[string]any{"value": 1}}})
		trace.active = false
		require.NoError(t, err)
		for _, query := range trace.sql {
			require.NotContains(t, query, "SELECT r.collection_id, r.id, r.revision, COALESCE(r.realtime_instance", "parent revision must reuse the validation read")
		}
		require.NotEmpty(t, observed)
		require.EqualValues(t, 1, observed[len(observed)-1].RecordRevision)
		require.NotEmpty(t, observed[len(observed)-1].RecordInstance)
	}
}

func TestSamplePolicyNoHistoryPreservesRecordAndRealtime(t *testing.T) {
	ctx := context.Background()
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	require.NoError(t, repo.ConfigureResourceEventPublisher(db, func(context.Context, string, string, []byte) error { return nil }))
	var observed []repo.CommittedProgramSample
	require.NoError(t, repo.ConfigureRealtimeSampleObserver(db, func(sample repo.CommittedProgramSample) bool {
		return sample.RealtimeEnabled && !sample.RepeatedTime && !sample.ExecutionOnly
	}, func(sample repo.CommittedProgramSample) { observed = append(observed, sample) }, func() { t.Error("realtime overflow") }))
	doc := Document{Name: "Live", RecordSchema: &Schema{Type: "object"}, SampleSchema: &Schema{Type: "object"}, SamplePolicy: &SamplePolicy{RealtimeStream: SampleRealtimePolicy{Enabled: true}, Persistence: SamplePersistencePolicy{Mode: SamplePersistenceNone}}}
	_, err := New().Save(ctx, "live-none", "collection", 0, doc)
	require.NoError(t, err)
	now := time.Now().UnixMilli()
	batch := ProgramCommit{RunID: "no-history", StreamID: 1, VersionID: 1, EntryID: "collect", ReceivedAt: now,
		Writes: []ProgramWrite{{CollectionID: "live-none", ProgramWriteOptions: ProgramWriteOptions{Mode: "upsert"}, Value: IngestValue{RecordID: "point", Record: map[string]any{"name": "point"}, Sample: map[string]any{"value": 42}, Time: now, Quality: "Good"}}}}
	committed, err := CommitProgram(ctx, batch)
	require.NoError(t, err)
	require.True(t, committed)
	var history int64
	require.NoError(t, db.Model(&repo.UnsSample{}).Where("collection_id = ?", "live-none").Count(&history).Error)
	require.Zero(t, history)
	require.Len(t, observed, 1)
	require.Equal(t, "Good", observed[0].Quality)
	record, err := repo.NewUnsMetaRepo(ctx).Record(ctx, "live-none", "point")
	require.NoError(t, err)
	require.JSONEq(t, `{"name":"point"}`, string(record.Data))
	committed, err = CommitProgram(ctx, batch)
	require.NoError(t, err)
	require.False(t, committed)
	require.Len(t, observed, 1)
	batch.RunID = "no-history-sample-only"
	batch.ReceivedAt++
	batch.Writes[0].Value.Record = nil
	batch.Writes[0].Mode = ""
	batch.Writes[0].Value.Time++
	committed, err = CommitSourceProgram(ctx, batch, strings.Repeat("a", 64), func(*gorm.DB) error { return nil })
	require.NoError(t, err)
	require.True(t, committed)
	require.Len(t, observed, 2)
	require.NoError(t, db.Model(&repo.UnsSample{}).Where("collection_id = ?", "live-none").Count(&history).Error)
	require.Zero(t, history)
}

func TestSamplePolicyMixedRecordSampleBatch(t *testing.T) {
	ctx := context.Background()
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	require.NoError(t, repo.ConfigureResourceEventPublisher(db, func(context.Context, string, string, []byte) error { return nil }))
	var observed []repo.CommittedProgramSample
	require.NoError(t, repo.ConfigureRealtimeSampleObserver(db, func(sample repo.CommittedProgramSample) bool { return sample.RealtimeEnabled }, func(sample repo.CommittedProgramSample) { observed = append(observed, sample) }, func() { t.Error("realtime overflow") }))
	live := Document{Name: "Live", RecordSchema: &Schema{Type: "object"}, SampleSchema: &Schema{Type: "object"}, SamplePolicy: &SamplePolicy{RealtimeStream: SampleRealtimePolicy{Enabled: true}, Persistence: SamplePersistencePolicy{Mode: SamplePersistenceNone}}}
	stored := Document{Name: "Stored", RecordSchema: &Schema{Type: "object"}, SampleSchema: &Schema{Type: "object"}}
	for id, doc := range map[string]Document{"live": live, "stored": stored} {
		_, err := New().Save(ctx, id, "collection", 0, doc)
		require.NoError(t, err)
		_, err = New().SaveRecord(ctx, id, "point", 0, map[string]any{"name": "point"})
		require.NoError(t, err)
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	rows := []repo.UnsSample{
		{CollectionID: "live", RecordID: "point", Time: now, ReceivedAt: now, Data: json.RawMessage(`{"value":1}`), Quality: "Good"},
		{CollectionID: "stored", RecordID: "point", Time: now, ReceivedAt: now, Data: json.RawMessage(`{"value":2}`), Quality: "Good"},
	}
	events := []repo.MetadataResourceEvent{
		{MessageID: "live-event", CollectionID: "live", RecordID: "point", ReceivedAt: now.UnixMilli(), Data: IngestValue{RecordID: "point", Sample: map[string]any{"value": 1}, Time: now.UnixMilli(), Quality: "Good"}},
		{MessageID: "stored-event", CollectionID: "stored", RecordID: "point", ReceivedAt: now.UnixMilli(), Data: IngestValue{RecordID: "point", Sample: map[string]any{"value": 2}, Time: now.UnixMilli(), Quality: "Good"}},
	}
	err := repo.MetadataEventTransaction(ctx, db, func(tx *gorm.DB) error {
		if err := repo.PrepareUnsSampleWrites(tx, now); err != nil {
			return err
		}
		return appendSourceRecordSamples(ctx, tx, map[string]Document{"live": live, "stored": stored}, rows, events, nil)
	})
	require.NoError(t, err)
	var liveCount, storedCount int64
	require.NoError(t, db.Model(&repo.UnsSample{}).Where("collection_id = ?", "live").Count(&liveCount).Error)
	require.NoError(t, db.Model(&repo.UnsSample{}).Where("collection_id = ?", "stored").Count(&storedCount).Error)
	require.Zero(t, liveCount)
	require.EqualValues(t, 1, storedCount)
	require.Len(t, observed, 1)
	require.Equal(t, "live", observed[0].CollectionID)
}

func TestSamplePolicyFastSampleOnlyBatch(t *testing.T) {
	ctx := context.Background()
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	require.NoError(t, ConfigureSampleAdmissionCache(db))
	require.NoError(t, repo.ConfigureResourceEventPublisher(db, func(context.Context, string, string, []byte) error { return nil }))
	var observed []repo.CommittedProgramSample
	require.NoError(t, repo.ConfigureRealtimeSampleObserver(db, func(sample repo.CommittedProgramSample) bool { return sample.RealtimeEnabled }, func(sample repo.CommittedProgramSample) { observed = append(observed, sample) }, func() { t.Error("realtime overflow") }))
	doc := Document{Name: "Live", RecordSchema: &Schema{Type: "object"}, SampleSchema: &Schema{Type: "object"}, SamplePolicy: &SamplePolicy{RealtimeStream: SampleRealtimePolicy{Enabled: true}, Persistence: SamplePersistencePolicy{Mode: SamplePersistenceNone}}}
	_, err := New().Save(ctx, "live-fast", "collection", 0, doc)
	require.NoError(t, err)
	_, err = New().SaveRecord(ctx, "live-fast", "point", 0, map[string]any{"name": "point"})
	require.NoError(t, err)
	now := time.Now().UnixMilli()
	write := ProgramWrite{CollectionID: "live-fast", Value: IngestValue{RecordID: "point", Sample: map[string]any{"value": 3}, Time: now, Quality: "Good"}}
	batch := ProgramCommit{RunID: "fast", StreamID: 1, VersionID: 1, EntryID: "collect", ReceivedAt: now, Writes: []ProgramWrite{write}}
	row := programSampleRow(batch, write)
	err = repo.MetadataEventTransaction(ctx, db, func(tx *gorm.DB) error {
		policies, docs, err := sourceSampleBatchPolicies(ctx, tx, []ProgramCommit{batch}, []int{0}, make([]repo.ProgramSourceReceipt, 1), false, true)
		if err != nil {
			return err
		}
		return writeSourceSampleBatches(ctx, tx, []ProgramCommit{batch}, []int{0}, []repo.ProgramSourceSampleClaim{{}}, nil, []repo.UnsSample{row}, policies, docs, false, nil, true)
	})
	require.NoError(t, err)
	var count int64
	require.NoError(t, db.Model(&repo.UnsSample{}).Where("collection_id = ?", "live-fast").Count(&count).Error)
	require.Zero(t, count)
	require.Len(t, observed, 1)
	require.Equal(t, "live-fast", observed[0].CollectionID)
	cache := db.Config.Plugins[sampleAdmissionPlugin].(*sampleAdmissionCache)
	_, cached := cache.get("live-fast")
	require.True(t, cached)
	trace := &sampleSQLTrace{Interface: db.Logger, active: true}
	db.Logger = trace
	write.Value.Time++
	batch.ReceivedAt++
	batch.Writes[0] = write
	row = programSampleRow(batch, write)
	err = repo.MetadataEventTransaction(ctx, db, func(tx *gorm.DB) error {
		policies, docs, err := sourceSampleBatchPolicies(ctx, tx, []ProgramCommit{batch}, []int{0}, make([]repo.ProgramSourceReceipt, 1), false, true)
		if err != nil {
			return err
		}
		return writeSourceSampleBatches(ctx, tx, []ProgramCommit{batch}, []int{0}, []repo.ProgramSourceSampleClaim{{}}, nil, []repo.UnsSample{row}, policies, docs, false, nil, true)
	})
	trace.active = false
	require.NoError(t, err)
	for _, query := range trace.sql {
		require.NotContains(t, query, `SELECT * FROM "uns_storage_policy"`, "cached local admission must reuse the policy check")
	}
	require.Len(t, observed, 2)
}

func TestSamplePolicyMappedWriterDoesNotPersist(t *testing.T) {
	ctx := context.Background()
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	require.NoError(t, repo.ConfigureResourceEventPublisher(db, func(context.Context, string, string, []byte) error { return nil }))
	var observed []repo.CommittedProgramSample
	require.NoError(t, repo.ConfigureRealtimeSampleObserver(db, func(sample repo.CommittedProgramSample) bool { return sample.RealtimeEnabled }, func(sample repo.CommittedProgramSample) { observed = append(observed, sample) }, func() { t.Error("realtime overflow") }))
	doc := Document{Name: "No history", RecordSchema: &Schema{Type: "object"}, SampleSchema: &Schema{Type: "object"}, SamplePolicy: &SamplePolicy{RealtimeStream: SampleRealtimePolicy{Enabled: true}, Persistence: SamplePersistencePolicy{Mode: SamplePersistenceNone}}}
	_, err := New().Save(ctx, "no-history", "collection", 0, doc)
	require.NoError(t, err)
	_, err = New().SaveRecord(ctx, "no-history", "point", 0, map[string]any{"name": "point"})
	require.NoError(t, err)
	now := time.Now().UnixMilli()
	result, err := New().AppendSamples(ctx, "no-history", []SampleInput{{RecordID: "point", Time: now, Data: map[string]any{"value": 1}}})
	require.NoError(t, err)
	require.Equal(t, false, result["historyStored"])
	require.Equal(t, 1, result["accepted"])
	require.Zero(t, result["inserted"])
	require.Len(t, observed, 1)
	rollback := errors.New("rollback direct Sample")
	err = repo.MetadataEventTransaction(ctx, db, func(tx *gorm.DB) error {
		_, err := New().AppendSamples(repo.WithUnsTransaction(ctx, tx), "no-history", []SampleInput{{RecordID: "point", Time: now + 10, Data: map[string]any{"value": 10}}})
		require.NoError(t, err)
		require.Len(t, observed, 1)
		return rollback
	})
	require.ErrorIs(t, err, rollback)
	require.Len(t, observed, 1)
	mapping := Mapping{CollectionID: "no-history", RecordID: "point", SampleEnabled: true}
	err = CommitMapped(ctx, "mapped-no-history", mapping, map[string]any{"value": 1}, now)
	require.NoError(t, err)
	require.Len(t, observed, 2)
	require.NoError(t, CommitMapped(ctx, "mapped-no-history", mapping, map[string]any{"value": 1}, now))
	require.Len(t, observed, 2)
	var count int64
	require.NoError(t, db.Model(&repo.UnsSample{}).Where("collection_id=?", "no-history").Count(&count).Error)
	require.Zero(t, count)
	doc.Name = "Persisted"
	doc.SamplePolicy.Persistence.Mode = SamplePersistenceExisting
	_, err = New().Save(ctx, "persisted-mapped", "collection", 0, doc)
	require.NoError(t, err)
	mapping.CollectionID = "persisted-mapped"
	require.NoError(t, CommitMapped(ctx, "mapped-persisted", mapping, map[string]any{"value": 2}, now))
	require.Len(t, observed, 3)
	require.NoError(t, CommitMapped(ctx, "mapped-persisted", mapping, map[string]any{"value": 2}, now))
	require.Len(t, observed, 3)
	require.NoError(t, db.Model(&repo.UnsSample{}).Where("collection_id=?", "persisted-mapped").Count(&count).Error)
	require.EqualValues(t, 1, count)
	mapping.CollectionID, mapping.RecordID = "no-history", "shared-point"
	require.NoError(t, db.Create(&repo.UnsMeta{ID: "8888", Kind: "source", Revision: 1, Data: json.RawMessage(`{"name":"owner"}`)}).Error)
	require.NoError(t, CommitSharedMapped(ctx, "8888", "stream-1", "binding-1", "release-1", "shared-event", 1, mapping, map[string]any{"value": 3}, now+1))
	require.Len(t, observed, 4)
	require.Equal(t, "8888", observed[3].SampleSourceID)
	require.Equal(t, "stream-1", observed[3].SampleStreamID)
	require.Equal(t, "binding-1", observed[3].SampleBindingID)
}
