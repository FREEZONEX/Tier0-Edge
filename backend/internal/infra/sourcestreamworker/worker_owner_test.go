package sourcestreamworker

// 真实 PG 验证所有权会话短暂阻塞、物理断连及调用方取消；每测试独立数据库。
import (
	"context"
	"database/sql"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestWorkerOwnerHeartbeatSurvivesBoundedPause(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	r := repo.NewSourceStreamRepo(store)
	key := "heartbeat-" + uuid.NewString()
	owner, err := r.OwnWorker(ctx, key)
	require.NoError(t, err)
	defer repo.ReleaseStreamWorker(owner, key)
	var pid int
	require.NoError(t, owner.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pid))
	paused := make(chan error, 1)
	go func() { _, err := owner.ExecContext(ctx, "SELECT pg_sleep(2.5)"); paused <- err }()
	require.Eventually(t, func() bool {
		var sleeping bool
		err := store.UnsDB().Raw("SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE pid=? AND wait_event='PgSleep')", pid).Scan(&sleeping).Error
		return err == nil && sleeping
	}, time.Second, 10*time.Millisecond)
	require.NoError(t, pingWorkerOwner(ctx, owner), "a still-held session must survive a pause longer than the old one-second heartbeat")
	require.NoError(t, <-paused)
	other, err := r.OwnWorker(ctx, key)
	if other != nil {
		repo.ReleaseStreamWorker(other, key)
	}
	require.ErrorIs(t, err, repo.ErrConflict, "the original physical session must retain its advisory lock")
}

func TestWorkerOwnerHeartbeatDetectsLostSession(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	r := repo.NewSourceStreamRepo(store)
	key := "heartbeat-" + uuid.NewString()
	owner, err := r.OwnWorker(ctx, key)
	require.NoError(t, err)
	defer repo.ReleaseStreamWorker(owner, key)
	var pid int
	require.NoError(t, owner.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pid))
	var terminated bool
	require.NoError(t, store.UnsDB().Raw("SELECT pg_terminate_backend(?)", pid).Scan(&terminated).Error)
	require.True(t, terminated)
	started := time.Now()
	require.Error(t, pingWorkerOwner(ctx, owner))
	require.Less(t, time.Since(started), 2*time.Second, "physical connection loss must not wait for the heartbeat timeout")
	// pg_terminate_backend sends the signal before the old backend has
	// necessarily released its locks. Reacquisition must await that release.
	var replacement *sql.Conn
	require.Eventually(t, func() bool {
		replacement, err = r.OwnWorker(ctx, key)
		return err == nil
	}, 2*time.Second, 10*time.Millisecond)
	defer repo.ReleaseStreamWorker(replacement, key)
}

func TestWorkerOwnerHeartbeatHonorsCancellation(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	key := "heartbeat-" + uuid.NewString()
	owner, err := repo.NewSourceStreamRepo(store).OwnWorker(context.Background(), key)
	require.NoError(t, err)
	defer repo.ReleaseStreamWorker(owner, key)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	started := time.Now()
	// database/sql may surface canceled pings as driver.ErrBadConn. Both
	// outcomes must abort promptly rather than wait for the heartbeat budget.
	require.Error(t, pingWorkerOwner(ctx, owner))
	require.Less(t, time.Since(started), time.Second)
}
