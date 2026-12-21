package repo_test

import (
	"context"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/testkit"

	"github.com/stretchr/testify/require"
)

func TestFindFleetRolloutSampleRequiresMatchingCommittedEvent(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	db := store.UnsDB().WithContext(ctx)
	now := time.Now().UTC().Truncate(time.Millisecond)
	previewStartedAt := now.Add(-time.Minute).UnixMilli()
	committedAt := now.UnixMilli()
	for _, statement := range []string{
		`INSERT INTO uns_meta (kind,id,data,created_at,updated_at) VALUES ('collection','center-collection','{"name":"Rollout receipt test"}',1,1)`,
		`INSERT INTO uns_storage_inbound_collection (node_id,collection_id,target_collection_id,source_revision,target_revision,source_hash) VALUES ('edge-a','local-collection','center-collection',1,1,'test')`,
		`INSERT INTO uns_record (collection_id,id,data,created_at,updated_at) VALUES ('center-collection','record-a','{}',1,1)`,
	} {
		require.NoError(t, db.Exec(statement).Error)
	}
	require.NoError(t, db.Exec(`INSERT INTO uns_sample (collection_id,record_id,time,data,quality) VALUES (?,?,?,?::jsonb,?)`,
		"center-collection", "record-a", now, `{"temperature":42}`, "good").Error)
	require.NoError(t, db.Exec(`INSERT INTO uns_collection_storage_receipt (event_id,payload_hash,committed_at,sample_collection_id,sample_record_id,sample_time) VALUES (?,?,?,?,?,?)`,
		"edge-a/event-a", "test-hash", committedAt, "center-collection", "record-a", now).Error)
	// A receipt for a different sample must not confirm the requested event.
	require.NoError(t, db.Exec(`INSERT INTO uns_sample (collection_id,record_id,time,data,quality) VALUES (?,?,?,?::jsonb,?)`,
		"center-collection", "record-a", now.Add(time.Second), `{"temperature":43}`, "good").Error)
	require.NoError(t, db.Exec(`INSERT INTO uns_collection_storage_receipt (event_id,payload_hash,committed_at,sample_collection_id,sample_record_id,sample_time) VALUES (?,?,?,?,?,?)`,
		"edge-a/event-b", "other-hash", committedAt, "center-collection", "record-a", now.Add(time.Second)).Error)
	require.NoError(t, db.Exec(`INSERT INTO uns_collection_storage_receipt (event_id,payload_hash,committed_at) VALUES (?,?,?)`,
		"edge-a/legacy-event", "legacy-hash", committedAt).Error)

	lookup := func(node, collection, record, event, field string, startedAt int64) (repo.FleetRolloutSampleReceipt, bool, error) {
		return repo.FindFleetRolloutSample(ctx, node, collection, record, event, field, now.UnixMilli(), startedAt)
	}
	receipt, found, err := lookup("edge-a", "local-collection", "record-a", "event-a", "temperature", previewStartedAt)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "edge-a/event-a", receipt.EventID)
	require.Equal(t, "center-collection", receipt.TargetCollectionID)
	require.Equal(t, "record-a", receipt.RecordID)
	require.Equal(t, "good", receipt.Quality)
	require.Equal(t, committedAt, receipt.CommittedAt)

	for _, input := range []struct {
		node, collection, record, event, field string
		startedAt                              int64
	}{
		{"edge-b", "local-collection", "record-a", "event-a", "temperature", previewStartedAt},
		{"edge-a", "wrong-collection", "record-a", "event-a", "temperature", previewStartedAt},
		{"edge-a", "local-collection", "record-b", "event-a", "temperature", previewStartedAt},
		{"edge-a", "local-collection", "record-a", "event-b", "temperature", previewStartedAt},
		{"edge-a", "local-collection", "record-a", "legacy-event", "temperature", previewStartedAt},
		{"edge-a", "local-collection", "record-a", "event-a", "pressure", previewStartedAt},
		{"edge-a", "local-collection", "record-a", "event-a", "temperature", committedAt + 1},
	} {
		_, found, err := lookup(input.node, input.collection, input.record, input.event, input.field, input.startedAt)
		require.NoError(t, err)
		require.False(t, found)
	}
}
