package repo_test

import (
	"context"
	"os"
	"testing"

	"backend/internal/domain/unsmeta"
	"backend/internal/testkit"
	"github.com/stretchr/testify/require"
)

func TestRecordRealtimeInstanceMigrationPreservesExistingRows(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	ctx := context.Background()
	metadata := unsmeta.New()
	_, err := metadata.Save(ctx, "migration-test", "collection", 0, unsmeta.Document{Name: "Migration", RecordSchema: &unsmeta.Schema{Type: "object"}})
	require.NoError(t, err)
	require.NoError(t, db.Exec("ALTER TABLE public.uns_record DROP COLUMN realtime_instance").Error)
	_, err = metadata.SaveRecord(ctx, "migration-test", "old", 0, map[string]any{"value": 1})
	require.NoError(t, err)
	var beforeNode, afterNode uint32
	var beforeXID, afterXID string
	require.NoError(t, db.Raw("SELECT pg_relation_filenode('public.uns_record')").Scan(&beforeNode).Error)
	require.NoError(t, db.Raw("SELECT xmin::text FROM public.uns_record WHERE collection_id=? AND id=?", "migration-test", "old").Scan(&beforeXID).Error)
	migration, err := os.ReadFile("migrations/versions/sink/V3.0.0_098__record_realtime_instance.sql")
	require.NoError(t, err)
	require.NoError(t, db.Exec(string(migration)).Error)
	require.NoError(t, db.Exec(string(migration)).Error)
	require.NoError(t, db.Raw("SELECT pg_relation_filenode('public.uns_record')").Scan(&afterNode).Error)
	require.NoError(t, db.Raw("SELECT xmin::text FROM public.uns_record WHERE collection_id=? AND id=?", "migration-test", "old").Scan(&afterXID).Error)
	require.Equal(t, beforeNode, afterNode)
	require.Equal(t, beforeXID, afterXID)
	var legacy bool
	require.NoError(t, db.Raw("SELECT realtime_instance IS NULL FROM public.uns_record WHERE collection_id=? AND id=?", "migration-test", "old").Scan(&legacy).Error)
	require.True(t, legacy)
	for _, id := range []string{"new-a", "new-b"} {
		require.NoError(t, db.Exec("INSERT INTO public.uns_record(collection_id,id,data,created_at,updated_at) VALUES (?,?,?::jsonb,1,1)", "migration-test", id, `{"value":2}`).Error)
	}
	var instances []string
	require.NoError(t, db.Raw("SELECT realtime_instance::text FROM public.uns_record WHERE collection_id=? AND id IN ? ORDER BY id", "migration-test", []string{"new-a", "new-b"}).Scan(&instances).Error)
	require.Len(t, instances, 2)
	require.NotEmpty(t, instances[0])
	require.NotEqual(t, instances[0], instances[1])
}
