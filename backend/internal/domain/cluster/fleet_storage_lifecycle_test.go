package cluster

import (
	"context"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"backend/internal/config"
	"backend/internal/repo"

	"github.com/stretchr/testify/require"
)

func allGoroutineStacks() string {
	buf := make([]byte, 64*1024)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			return string(buf[:n])
		}
		buf = make([]byte, len(buf)*2)
	}
}

func assertNoClusterStorageGoroutines(t *testing.T) {
	t.Helper()
	forbidden := []string{
		"(*Service).runCollectionStorageWindowExpander",
		"(*Service).runCollectionStorageBackfill",
		"(*Service).runStorageSampleAppendNotifications",
		"(*Service).runCollectionStorageWindowRetention",
		"(*Service).runFleetWorker",
		"(*Service).runFleetSharedWorker",
		"outbox.(*Worker).loop",
	}
	stacks := allGoroutineStacks()
	for _, fn := range forbidden {
		if strings.Contains(stacks, fn) {
			t.Fatalf("leaked background goroutine %q after Cluster.Close():\n%s", fn, stacks)
		}
	}
}

func TestStartCollectionStorage_CloseStopsWorkersBeforeStoreNil(t *testing.T) {
	store, _ := newTestCluster(t)
	ctx := context.Background()

	const rounds = 6
	for round := range rounds {
		repo.SetStoreForTest(store.CommonDB(), store.UnsDB())
		s := &Service{
			cfg:       config.ClusterConf{IdentityDir: t.TempDir()},
			ingestCfg: config.DataIngestConf{},
			repo:      repo.NewClusterRepo(ctx),
			fleetRepo: repo.NewFleetRepo(ctx),
			closed:    make(chan struct{}),
		}
		s.fleet = newFleetSessionRegistry(s)

		s.StartCollectionStorage()
		if round%2 == 1 {
			// Let the 50ms window expander and 100ms outbox worker actively poll.
			time.Sleep(120 * time.Millisecond)
		}

		s.Close()
		require.NotNil(t, s.storageCtx)
		require.ErrorIs(t, s.storageCtx.Err(), context.Canceled)

		// Simulate Store.Close() clearing package-level unsConn/commonConn.
		if round == rounds-1 {
			store.Close()
		}
		repo.SetStoreForTest(nil, nil)

		assertNoClusterStorageGoroutines(t)
		// Wait past multiple 50ms/100ms polling intervals while unsConn is nil.
		time.Sleep(120 * time.Millisecond)
		assertNoClusterStorageGoroutines(t)
	}
}

func TestStartCollectionStorage_IdempotentStartAndConcurrentClose(t *testing.T) {
	store, _ := newTestCluster(t)
	ctx := context.Background()

	for range 4 {
		repo.SetStoreForTest(store.CommonDB(), store.UnsDB())
		s := &Service{
			cfg:       config.ClusterConf{IdentityDir: t.TempDir()},
			ingestCfg: config.DataIngestConf{},
			repo:      repo.NewClusterRepo(ctx),
			fleetRepo: repo.NewFleetRepo(ctx),
			closed:    make(chan struct{}),
		}
		s.fleet = newFleetSessionRegistry(s)

		var startWG sync.WaitGroup
		for range 4 {
			startWG.Add(1)
			go func() {
				defer startWG.Done()
				s.StartCollectionStorage()
			}()
		}
		startWG.Wait()

		time.Sleep(60 * time.Millisecond)

		var closeWG sync.WaitGroup
		for range 4 {
			closeWG.Add(1)
			go func() {
				defer closeWG.Done()
				s.Close()
			}()
		}
		for range 2 {
			closeWG.Add(1)
			go func() {
				defer closeWG.Done()
				s.StartCollectionStorage()
			}()
		}
		closeWG.Wait()

		// Starting after Close must be a no-op and must not spawn goroutines.
		s.StartCollectionStorage()
		repo.SetStoreForTest(nil, nil)
		assertNoClusterStorageGoroutines(t)
		time.Sleep(80 * time.Millisecond)
	}

	store.Close()
	assertNoClusterStorageGoroutines(t)
}

func TestStartCollaborationWorker_CloseStopsAllWorkersBeforeStoreClose(t *testing.T) {
	store, s := newTestCluster(t)
	s.cfg.IdentityDir = t.TempDir()
	s.cfg.CollaborationEnabled = true

	// Duplicate StartCollaborationWorker must be idempotent.
	s.StartCollaborationWorker()
	s.StartCollaborationWorker()

	time.Sleep(120 * time.Millisecond)

	s.Close()
	store.Close()
	repo.SetStoreForTest(nil, nil)

	assertNoClusterStorageGoroutines(t)
	time.Sleep(120 * time.Millisecond)
	assertNoClusterStorageGoroutines(t)
}
