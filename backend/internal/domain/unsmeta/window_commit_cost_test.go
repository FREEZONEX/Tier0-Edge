package unsmeta

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/testkit"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// windowCommitScenario admits one ingest window of samples either through the
// per-Sample queue (legacy) or through one staged intent (mirror window) and
// reports how long the commit takes. It is the isolated measurement behind the
// "one queue row per Sample inside the ingest transaction" finding.
func windowCommitScenario(t *testing.T, samples int, window bool) time.Duration {
	t.Helper()
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	db := store.UnsDB()
	collection, err := New().Save(ctx, "", "collection", 0, Document{Name: "Perf", RecordSchema: &Schema{Type: "object"}})
	require.NoError(t, err)
	records := make([]string, 0, 500)
	for i := 0; i < 500; i++ {
		records = append(records, fmt.Sprintf("rec-%d", i))
	}
	require.NoError(t, db.Exec(`
		INSERT INTO public.uns_record (collection_id, id, data, created_at, updated_at)
		SELECT ?, 'rec-'||g, '{}', 0, 0 FROM generate_series(0, 499) g`, collection.ID).Error)
	policy := repo.CollectionStoragePolicy{CollectionID: collection.ID, Mode: "both", Revision: 1, CenterID: "centerwin", TargetCollectionID: "targetwin"}

	rows := make([]repo.UnsSample, 0, samples)
	inputs := make([]SampleInput, 0, samples)
	base := time.Now().Add(-time.Hour).UnixMilli()
	for i := 0; i < samples; i++ {
		record := records[i%len(records)]
		at := base + int64(i)
		data := []byte(fmt.Sprintf(`{"value":%d}`, i))
		rows = append(rows, repo.UnsSample{CollectionID: collection.ID, RecordID: record, Time: time.UnixMilli(at), ReceivedAt: time.UnixMilli(at), Data: data})
		inputs = append(inputs, SampleInput{RecordID: record, Time: at, Data: map[string]any{"value": float64(i)}})
	}

	t.Setenv("SOURCE_STREAM_MIRROR_WINDOW", map[bool]string{true: "1", false: "0"}[window])
	if window {
	}
	started := time.Now()
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		if _, err := repo.InsertSamples(tx, rows); err != nil {
			return err
		}
		if err := authorizeCollectionStorageWrite(tx, policy); err != nil {
			return err
		}
		return routeCollectionSamples(ctx, tx, policy, inputs)
	}))
	return time.Since(started)
}

func TestWindowCommitCost(t *testing.T) {
	if os.Getenv("PERF_WINDOW_COMMIT") == "" {
		t.Skip("set PERF_WINDOW_COMMIT=1 to run the commit cost comparison")
	}
	const samples = 3000
	legacy := windowCommitScenario(t, samples, false)
	window := windowCommitScenario(t, samples, true)
	t.Logf("commit for %d samples: legacy=%s window=%s (%.1f%% of legacy)", samples, legacy, window, 100*float64(window)/float64(legacy))
}
