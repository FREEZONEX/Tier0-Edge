package unsmeta

import (
	"context"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/testkit"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// TestWindowCommitThroughput admits whole ingest windows from several workers at
// once and reports rows per second for both queue paths. It answers "how much
// ingest capacity does this commit shape have", not "how fast is MQTT".
func TestWindowCommitThroughput(t *testing.T) {
	if os.Getenv("PERF_WINDOW_THROUGHPUT") == "" {
		t.Skip("set PERF_WINDOW_THROUGHPUT=1 to run the concurrent commit throughput")
	}
	const (
		workers   = 4
		windows   = 5
		perWindow = 3000
	)
	for _, window := range []bool{false, true} {
		t.Setenv("SOURCE_STREAM_MIRROR_WINDOW", map[bool]string{true: "1", false: "0"}[window])
		store, _ := testkit.NewTestDB(t)
		db := store.UnsDB()
		ctx := context.Background()
		collection, err := New().Save(ctx, "", "collection", 0, Document{Name: "Perf", RecordSchema: &Schema{Type: "object"}})
		require.NoError(t, err)
		require.NoError(t, db.Exec(`
			INSERT INTO public.uns_record (collection_id, id, data, created_at, updated_at)
			SELECT ?, 'rec-'||g, '{}', 0, 0 FROM generate_series(0, 499) g`, collection.ID).Error)
		policy := repo.CollectionStoragePolicy{CollectionID: collection.ID, Mode: "both", Revision: 1, CenterID: "centerwin", TargetCollectionID: "targetwin"}

		base := time.Now().Add(-time.Hour).UnixMilli()
		started := time.Now()
		var inserted atomic.Int64
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func(worker int) {
				defer wg.Done()
				for n := 0; n < windows; n++ {
					rows := make([]repo.UnsSample, 0, perWindow)
					inputs := make([]SampleInput, 0, perWindow)
					for i := 0; i < perWindow; i++ {
						at := base + int64(worker*windows*perWindow+n*perWindow+i)
						record := fmt.Sprintf("rec-%d", i%500)
						rows = append(rows, repo.UnsSample{CollectionID: collection.ID, RecordID: record, Time: time.UnixMilli(at), ReceivedAt: time.UnixMilli(at), Data: []byte(fmt.Sprintf(`{"value":%d}`, i))})
						inputs = append(inputs, SampleInput{RecordID: record, Time: at, Data: map[string]any{"value": float64(i)}})
					}
					var err error
					err = db.Transaction(func(tx *gorm.DB) error {
						if _, e := repo.InsertSamples(tx, rows); e != nil {
							return e
						}
						if e := authorizeCollectionStorageWrite(tx, policy); e != nil {
							return e
						}
						return routeCollectionSamples(ctx, tx, policy, inputs)
					})
					if err != nil && testing.Verbose() {
						t.Logf("worker %d window %d: %v", worker, n, err)
					}
					inserted.Add(perWindow)
				}
			}(w)
		}
		wg.Wait()
		elapsed := time.Since(started)
		rate := float64(inserted.Load()) / elapsed.Seconds()
		t.Logf("mirror_window=%t workers=%d windows=%d: %d rows in %s -> %.0f rows/s",
			window, workers, windows*windows, inserted.Load(), elapsed.Round(time.Millisecond), rate)
	}
}
