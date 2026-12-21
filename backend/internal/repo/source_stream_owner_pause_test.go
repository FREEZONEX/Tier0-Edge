package repo_test

import (
	"context"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/stretchr/testify/require"
)

// A bounded database stall is shorter than the 30-second ownership lease.
// It must not rotate a live generation or invalidate its admitted work.
func TestProgramExecutionOwnerSurvivesBoundedDatabasePause(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	r := repo.NewSourceStreamRepo(store)
	owner := openOwner(t, r)
	db, err := store.UnsDB().DB()
	require.NoError(t, err)
	var pid int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT lock.pid FROM pg_locks lock JOIN public.uns_stream_execution_owner owner ON owner.id=$1::uuid JOIN pg_stat_activity activity ON activity.pid=lock.pid AND activity.datname=current_database() WHERE lock.locktype='advisory' AND lock.granted AND lock.objsubid=2 AND lock.classid::bigint=$2 AND lock.objid::bigint=(owner.lock_id::bigint & 4294967295)`, owner.ID(), int32(0x5354524d)).Scan(&pid))
	blocker, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer blocker.Rollback()
	_, err = blocker.ExecContext(ctx, `LOCK TABLE public.uns_stream_execution_owner IN ACCESS EXCLUSIVE MODE`)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- owner.Ping(ctx) }()
	require.Eventually(t, func() bool {
		var blocked bool
		err := db.QueryRowContext(ctx, `SELECT wait_event_type='Lock' FROM pg_stat_activity WHERE pid=$1`, pid).Scan(&blocked)
		return err == nil && blocked
	}, time.Second, 10*time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("live ownership failed during a bounded database pause: %v", err)
	case <-time.After(4 * time.Second):
	}
	require.NoError(t, blocker.Commit())
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("heartbeat did not recover after releasing the database pause")
	}
	require.NoError(t, owner.Ping(ctx))
	recovered, err := r.RecoverProgramExecutionOwner(ctx, owner.ID(), 10)
	require.NoError(t, err)
	require.False(t, recovered.Lost, "the live lock must continue to fence retirement")
}
