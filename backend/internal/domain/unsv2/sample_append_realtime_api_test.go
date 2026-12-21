package unsv2_test

import (
	"context"
	"testing"
	"time"

	"backend/internal/repo"
	"github.com/stretchr/testify/require"
)

func TestSampleAppendWithoutHistoryReportsEphemeralAcceptance(t *testing.T) {
	a := newAppAPI(t)
	collection := "sample-no-history"
	a.post(a.admin, "metadata", object{"kind": "collection", "id": collection, "data": object{
		"name": "Realtime Samples", "recordSchema": object{"type": "object"}, "sampleSchema": object{"type": "object"},
		"samplePolicy": object{"realtimeStream": object{"enabled": true}, "persistence": object{"mode": "none"}},
	}}, 200)
	a.post(a.admin, "records/insert-one", object{"collectionId": collection, "id": "point", "data": object{"name": "point"}}, 200)
	stamp := time.Now().UnixMilli()
	request := object{"collectionId": collection, "recordId": "point", "dryRun": false, "idempotencyKey": "append-transient", "items": []object{{"time": stamp, "quality": "Good", "data": object{"value": 1}}, {"time": stamp + 1, "data": object{"value": 2}}}}
	result := a.post(a.admin, "samples/append", request, 200)
	require.Equal(t, "committed", result["status"])
	items := result["results"].([]any)
	require.Len(t, items, 2)
	for _, item := range items {
		entry := item.(map[string]any)
		require.Equal(t, "acceptedWithoutHistory", entry["status"])
		delivery := entry["delivery"].(map[string]any)
		require.Equal(t, "acceptedWithoutHistory", delivery["state"])
		require.Equal(t, false, delivery["localCommitted"])
	}
	replayed := a.post(a.admin, "samples/append", request, 200)
	require.Equal(t, true, replayed["replayed"])
	var count int64
	require.NoError(t, repo.GetUnsConn(context.Background()).Model(&repo.UnsSample{}).Where("collection_id=?", collection).Count(&count).Error)
	require.Zero(t, count)
}
