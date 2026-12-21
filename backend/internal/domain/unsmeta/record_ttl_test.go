package unsmeta

import (
	"context"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/stretchr/testify/require"
)

// The worker reaches expireRecordTTLBatch only through its discovery query, so
// this drives a whole sweep instead of calling the batch directly.
func TestRecordTTLSweepDiscoversCollections(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	service := New()
	ttl := IndexSpec{Path: "createdAt", ExpireAfterSeconds: TTLMinSeconds}
	save := func(id string, indexes ...IndexSpec) Document {
		doc := Document{SchemaVersion: 1, Name: id, RecordSchema: autoIndexTestSchema(), Indexes: indexes}
		_, err := service.Save(ctx, id, "collection", 0, doc)
		require.NoError(t, err)
		return doc
	}
	ttlDoc := save("ttl-a", ttl)
	save("ttl-b", ttl)
	save("plain", IndexSpec{Path: "createdAt"})
	save("purging")
	save("trashed", ttl)
	save("deleted", ttl)
	db := store.UnsDB()
	require.NoError(t, db.Exec("UPDATE public.uns_meta SET native_app_trash_revision=1 WHERE kind='collection' AND id='trashed'").Error)
	require.NoError(t, db.Exec("UPDATE public.uns_meta SET deleted_at=1 WHERE kind='collection' AND id='deleted'").Error)

	old := time.Now().Add(-time.Duration(TTLMinSeconds+60) * time.Second).UnixMilli()
	for collectionID, recordID := range map[string]string{"ttl-a": "expired", "purging": "left"} {
		_, err := service.SaveRecord(ctx, collectionID, recordID, 0, map[string]any{"createdAt": old})
		require.NoError(t, err)
	}
	require.NoError(t, db.Unscoped().Model(&repo.UnsRecord{}).Where("collection_id='purging' AND id='left'").
		Update("deleted_at", recordTTLExpiredAt).Error)

	ids, err := recordTTLCollections(ctx, "")
	require.NoError(t, err)
	require.Equal(t, []string{"purging", "ttl-a", "ttl-b"}, ids)
	ids, err = recordTTLCollections(ctx, "ttl-a")
	require.NoError(t, err)
	require.Equal(t, []string{"ttl-b"}, ids)

	require.Eventually(t, func() bool {
		require.NoError(t, ReconcileQueryIndex(ctx))
		states, err := QueryIndexStates(ctx, "ttl-a", ttlDoc)
		require.NoError(t, err)
		for _, state := range states {
			if state.Status == "ready" {
				return true
			}
		}
		return false
	}, 8*time.Second, 50*time.Millisecond)

	require.Equal(t, "", sweepRecordTTL(ctx, ""))
	var left int64
	require.NoError(t, db.Unscoped().Model(&repo.UnsRecord{}).Where("(collection_id,id) IN (('ttl-a','expired'),('purging','left'))").
		Count(&left).Error)
	require.Zero(t, left)
}
