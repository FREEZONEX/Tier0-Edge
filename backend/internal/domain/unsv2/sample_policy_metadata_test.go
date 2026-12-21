package unsv2

import (
	"encoding/json"
	"testing"

	"backend/internal/domain/unsmeta"
	"backend/internal/repo"

	assert "github.com/stretchr/testify/require"
)

func TestSamplePolicyThroughMetadataAPI(t *testing.T) {
	store, service, ctx := batchReadFixture(t)
	request := []byte(`{"kind":"collection","id":"live-policy","data":{"name":"Live policy","recordSchema":{"type":"object"},"sampleSchema":{"type":"object"},"samplePolicy":{"realtimeStream":{"enabled":true},"persistence":{"mode":"none"}}}}`)
	_, err := service.Execute(ctx, "metadataInsertOne", request)
	assert.NoError(t, err)
	row, err := repo.NewUnsMetaRepo(store.UnsDB()).Get(ctx, "live-policy", false, "collection")
	assert.NoError(t, err)
	var document unsmeta.Document
	assert.NoError(t, json.Unmarshal(row.Data, &document))
	assert.NotNil(t, document.SamplePolicy)
	assert.False(t, document.SamplePolicy.StoreHistory())
	assert.True(t, document.SamplePolicy.PublishRealtime())
	_, err = service.Execute(ctx, "metadataUpdateOne", []byte(`{"kind":"collection","filter":{"_id":"live-policy"},"update":{"$set":{"samplePolicy":{"realtimeStream":{"enabled":true},"persistence":{"mode":"existing"}}}}}`))
	assert.NoError(t, err)
	row, err = repo.NewUnsMetaRepo(store.UnsDB()).Get(ctx, "live-policy", false, "collection")
	assert.NoError(t, err)
	assert.NoError(t, json.Unmarshal(row.Data, &document))
	assert.True(t, document.SamplePolicy.StoreHistory())
	_, err = service.Execute(ctx, "metadataInsertOne", []byte(`{"kind":"collection","id":"bad-policy","data":{"name":"Bad policy","recordSchema":{"type":"object"},"sampleSchema":{"type":"object"},"samplePolicy":{"persistence":{"mode":"batch"}}}}`))
	assert.Error(t, err)
	_, err = service.Execute(ctx, "metadataInsertOne", []byte(`{"kind":"collection","id":"without-sample","data":{"name":"No sample","recordSchema":{"type":"object"},"samplePolicy":{"persistence":{"mode":"none"}}}}`))
	assert.Error(t, err)
}

func TestSamplePolicyUnsupportedWriteIsExplicit(t *testing.T) {
	var fault *Fault
	assert.ErrorAs(t, classify(unsmeta.ErrSampleHistoryDisabled), &fault)
	assert.Equal(t, "UNSUPPORTED_OPERATION", fault.Code)
	assert.Contains(t, fault.Message, "history disabled")
}
