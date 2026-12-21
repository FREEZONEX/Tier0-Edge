package sourcestreamworker

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"backend/internal/domain/sourcestream"
	"backend/internal/repo"
	"backend/internal/streamexec"
	"backend/internal/testkit"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestPollingLoopsReuseActiveCatalog(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := repo.NewSourceStreamRepo(store)
	manifest := streamexec.ProgramManifest{Sources: []streamexec.ProgramSource{}, Topics: []streamexec.ProgramTopic{}, Entries: []streamexec.ProgramEntry{{ID: "unused", Kind: "request"}}}
	programFixtureActive(t, r, "catalog-loop", programWorkerDefinition(t, "catalog-loop"), manifest, []repo.StreamSourceSnapshot{})
	service := sourcestream.New(nil, durableTestExecutor{}, "")
	defer service.Close()
	var full, tokens atomic.Int64
	trace := func(tx *gorm.DB) {
		query := strings.ToLower(tx.Statement.SQL.String())
		if strings.Contains(query, "with matched as materialized") {
			full.Add(1)
		}
		if strings.Contains(query, "with identities as (") {
			tokens.Add(1)
		}
	}
	db := store.UnsDB()
	require.NoError(t, db.Callback().Row().After("gorm:row").Register("test:loop-row", trace))
	require.NoError(t, db.Callback().Query().After("gorm:query").Register("test:loop-query", trace))
	require.NoError(t, db.Callback().Raw().After("gorm:raw").Register("test:loop-raw", trace))
	defer db.Callback().Row().Remove("test:loop-row")
	defer db.Callback().Query().Remove("test:loop-query")
	defer db.Callback().Raw().Remove("test:loop-raw")
	w := &Worker{service: service}
	var workers sync.WaitGroup
	for _, loop := range []func(context.Context){w.intervalLoop, w.sourceLoop, w.acquisitionLoop} {
		workers.Add(1)
		go func() { defer workers.Done(); loop(ctx) }()
	}
	defer func() { cancel(); workers.Wait() }()
	require.Eventually(t, func() bool { return tokens.Load() >= 10 }, 10*time.Second, 50*time.Millisecond)
	cancel()
	workers.Wait()
	require.GreaterOrEqual(t, tokens.Load(), int64(10))
	require.LessOrEqual(t, full.Load(), int64(3))
}
