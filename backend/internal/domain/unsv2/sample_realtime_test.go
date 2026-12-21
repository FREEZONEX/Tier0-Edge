package unsv2

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"backend/internal/domain/unsmeta"
	"backend/internal/infra/samplestream"
	"backend/internal/repo"
	"backend/internal/testkit"

	assert "github.com/stretchr/testify/require"
)

func TestSampleRealtimePrelockedHistoryBatch(t *testing.T) {
	store, service, ctx := batchReadFixture(t)
	assert.NoError(t, service.ConfigureSampleRealtime(store.UnsDB()))
	t.Cleanup(service.Close)
	doc := unsmeta.Document{Name: "Live batch", RecordSchema: &unsmeta.Schema{Type: "object"}, SampleSchema: &unsmeta.Schema{Type: "object"}, SamplePolicy: &unsmeta.SamplePolicy{RealtimeStream: unsmeta.SampleRealtimePolicy{Enabled: true}}}
	_, err := service.metadata.Save(ctx, "live-batch", "collection", 0, doc)
	assert.NoError(t, err)
	_, err = service.metadata.SaveRecord(ctx, "live-batch", "point", 0, map[string]any{"name": "point"})
	assert.NoError(t, err)
	point := samplestream.Point{CollectionID: "live-batch", RecordID: "point"}
	sub, _, err := service.sampleHub.Subscribe([]samplestream.Point{point})
	assert.NoError(t, err)
	t.Cleanup(sub.Close)
	now := time.Now().UnixMilli()
	request, err := json.Marshal(map[string]any{"collectionId": "live-batch", "recordId": "point", "dryRun": false, "items": []any{map[string]any{"time": now, "quality": "Good", "data": map[string]any{"value": 1}}, map[string]any{"time": now + 1, "quality": "Good", "data": map[string]any{"value": 2}}}})
	assert.NoError(t, err)
	_, err = service.Execute(ctx, "sampleAppend", request)
	assert.NoError(t, err)
	var count int64
	assert.NoError(t, store.UnsDB().Model(&repo.UnsSample{}).Where("collection_id=?", "live-batch").Count(&count).Error)
	assert.EqualValues(t, 2, count)
	assert.Eventually(t, func() bool {
		values, err := sub.Drain()
		return err == nil && len(values) == 1 && string(values[0].Data) == `{"value":2}`
	}, 5*time.Second, 20*time.Millisecond)
}

func TestConfiguredRealtimeObserverPublishesCommittedSample(t *testing.T) {
	ctx := context.Background()
	store, _ := testkit.NewTestDB(t)
	assert.NoError(t, repo.ConfigureResourceEventPublisher(store.UnsDB(), func(context.Context, string, string, []byte) error { return nil }))
	metadata := unsmeta.New()
	service := New(metadata, nil)
	assert.NoError(t, service.ConfigureSampleRealtime(store.UnsDB()))
	t.Cleanup(service.Close)
	point := samplestream.Point{CollectionID: "live", RecordID: "point"}
	sub, _, err := service.sampleHub.Subscribe([]samplestream.Point{point})
	assert.NoError(t, err)
	t.Cleanup(sub.Close)
	doc := unsmeta.Document{Name: "Live", RecordSchema: &unsmeta.Schema{Type: "object"}, SampleSchema: &unsmeta.Schema{Type: "object"}, SamplePolicy: &unsmeta.SamplePolicy{RealtimeStream: unsmeta.SampleRealtimePolicy{Enabled: true}, Persistence: unsmeta.SamplePersistencePolicy{Mode: unsmeta.SamplePersistenceExisting}}}
	_, err = metadata.Save(ctx, "live", "collection", 0, doc)
	assert.NoError(t, err)
	now := time.Now().UnixMilli()
	batch := unsmeta.ProgramCommit{RunID: "stream-1", StreamID: 1, VersionID: 1, EntryID: "collect", ReceivedAt: now,
		Writes: []unsmeta.ProgramWrite{{CollectionID: "live", ProgramWriteOptions: unsmeta.ProgramWriteOptions{Mode: "upsert"}, Value: unsmeta.IngestValue{RecordID: "point", Record: map[string]any{"name": "point"}, Sample: map[string]any{"value": 10}, Time: now, Quality: "BadSensorFailure"}}}}
	committed, err := unsmeta.CommitProgram(ctx, batch)
	assert.NoError(t, err)
	assert.True(t, committed)
	select {
	case <-sub.Notify():
	case <-time.After(3 * time.Second):
		t.Fatal("committed Sample did not reach the UNS realtime hub")
	}
	values, err := sub.Drain()
	assert.NoError(t, err)
	assert.Len(t, values, 1)
	assert.JSONEq(t, `{"value":10}`, string(values[0].Data))
	assert.Equal(t, "BadSensorFailure", values[0].Quality)
}
