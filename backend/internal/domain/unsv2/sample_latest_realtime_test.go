package unsv2

import (
	"encoding/json"
	"strconv"
	"testing"
	"time"

	"backend/internal/domain/unsmeta"
	"backend/internal/infra/samplestream"
	"backend/internal/repo"
	assert "github.com/stretchr/testify/require"
)

func TestSampleLatestWithoutHistoryUsesValidatedRealtimeCache(t *testing.T) {
	store, service, ctx := batchReadFixture(t)
	assert.NoError(t, service.ConfigureSampleRealtime(store.UnsDB()))
	t.Cleanup(service.Close)
	doc := unsmeta.Document{Name: "Realtime latest", RecordSchema: &unsmeta.Schema{Type: "object"}, SampleSchema: &unsmeta.Schema{Type: "object"}, SamplePolicy: &unsmeta.SamplePolicy{RealtimeStream: unsmeta.SampleRealtimePolicy{Enabled: true}, Persistence: unsmeta.SamplePersistencePolicy{Mode: unsmeta.SamplePersistenceNone}}}
	_, err := service.metadata.Save(ctx, "latest-live", "collection", 0, doc)
	assert.NoError(t, err)
	record, err := service.metadata.SaveRecord(ctx, "latest-live", "point", 0, map[string]any{"name": "point"})
	assert.NoError(t, err)
	now := time.Now().UnixMilli()
	_, err = service.metadata.AppendSamples(ctx, "latest-live", []unsmeta.SampleInput{{RecordID: "point", Time: now, Quality: "BadSensorFailure", Data: map[string]any{"value": 3}}})
	assert.NoError(t, err)
	read := func() any {
		result, err := service.Execute(ctx, "sampleLatestValues", []byte(`{"collectionId":"latest-live","recordIds":["point"]}`))
		assert.NoError(t, err)
		return result.(map[string]any)["series"].([]map[string]any)[0]["sample"]
	}
	assert.Eventually(t, func() bool { return read() != nil }, 5*time.Second, 20*time.Millisecond)
	latest := read().(SampleDocument)
	assert.Equal(t, strconv.FormatInt(now, 10), latest.ID)
	assert.Equal(t, "BadSensorFailure", latest.Quality)
	assert.JSONEq(t, `{"value":3}`, string(latest.Data))
	var instance string
	assert.NoError(t, store.UnsDB().Raw(`SELECT COALESCE(realtime_instance::text,'legacy') FROM public.uns_record WHERE collection_id=? AND id=?`, "latest-live", "point").Scan(&instance).Error)
	assert.NoError(t, service.sampleHub.Publish(samplestream.Sample{
		Point: samplestream.Point{CollectionID: "latest-live", RecordID: "point"}, Data: json.RawMessage(`{"value":5}`),
		Time: now + 1, ReceivedAt: now + 1, Quality: "Good", SourceID: "source-1", StreamID: "stream-1", BindingID: "binding-1",
		RecordRevision: record.Revision, RecordInstance: instance,
	}))
	latest = read().(SampleDocument)
	assert.NotNil(t, latest.SourceID)
	assert.Equal(t, "source-1", *latest.SourceID)
	assert.Equal(t, "stream-1", latest.StreamID)
	assert.Equal(t, "binding-1", latest.BindingID)
	var count int64
	assert.NoError(t, store.UnsDB().Model(&repo.UnsSample{}).Where("collection_id=?", "latest-live").Count(&count).Error)
	assert.Zero(t, count)
	assert.NoError(t, service.metadata.DeleteRecord(ctx, "latest-live", "point", record.Revision))
	assert.Nil(t, read())
	_, err = service.metadata.RestoreRecord(ctx, "latest-live", "point")
	assert.NoError(t, err)
	assert.Nil(t, read())
	_, err = service.metadata.AppendSamples(ctx, "latest-live", []unsmeta.SampleInput{{RecordID: "point", Time: now + 1, Quality: "Good", Data: map[string]any{"value": 4}}})
	assert.NoError(t, err)
	assert.Eventually(t, func() bool {
		value := read()
		return value != nil && value.(SampleDocument).Time == now+1
	}, 5*time.Second, 20*time.Millisecond)
	encoded, err := json.Marshal(read())
	assert.NoError(t, err)
	assert.Contains(t, string(encoded), `"quality":"Good"`)

	assert.NoError(t, store.UnsDB().Create(&repo.UnsMeta{ID: "8888", Kind: "source", Revision: 1, Data: json.RawMessage(`{"name":"owner"}`)}).Error)
	mapping := unsmeta.Mapping{CollectionID: "latest-live", RecordID: "shared", SampleEnabled: true}
	assert.NoError(t, unsmeta.CommitSharedMapped(ctx, "8888", "stream-1", "binding-1", "release-1", "shared-event", 1, mapping, map[string]any{"value": 7}, now+2))
	assert.Eventually(t, func() bool {
		result, err := service.Execute(ctx, "sampleLatestValues", []byte(`{"collectionId":"latest-live","recordIds":["shared"]}`))
		if err != nil {
			return false
		}
		value := result.(map[string]any)["series"].([]map[string]any)[0]["sample"]
		if value == nil {
			return false
		}
		sample := value.(SampleDocument)
		return sample.SourceID != nil && *sample.SourceID == "8888" && sample.StreamID == "stream-1" && sample.BindingID == "binding-1"
	}, 5*time.Second, 20*time.Millisecond)
}
