package repo_test

import (
	"context"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestProgramOwnerFenceLocksRowBeforeProbingSession(t *testing.T) {
	for _, phase := range []string{"admission", "freeze"} {
		t.Run(phase, func(t *testing.T) {
			store, _ := testkit.NewTestDB(t)
			r := repo.NewSourceStreamRepo(store)
			stream, version := ownerProgram(t, r)
			owner := openOwner(t, r)
			run := ownerRun(stream, version, "before-loss")
			created, err := r.AdmitOwnedProgramV2Run(context.Background(), run, true, owner.ID(), nil)
			require.NoError(t, err)
			require.True(t, created)
			require.NoError(t, owner.Close())
			ownerSessionReleased(t, store, owner.ID())
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			blocker := store.UnsDB().WithContext(ctx).Begin()
			require.NoError(t, blocker.Error)
			defer blocker.Rollback()
			require.NoError(t, blocker.Exec("SELECT id FROM public.uns_stream_execution_owner WHERE id=? FOR UPDATE", owner.ID()).Error)
			finished, result := make(chan struct{}), make(chan error, 1)
			go func() {
				defer close(finished)
				if phase == "admission" {
					_, err := r.AdmitOwnedProgramV2Run(ctx, ownerRun(stream, version, "after-loss"), true, owner.ID(), nil)
					result <- err
				} else {
					_, err := r.PutProgramV2Task(ctx, repo.StreamTask{ID: run.ID, StreamID: stream.ID, VersionID: version.ID, EntryID: run.EntryID, Model: "program", Output: `{"outputs":[]}`, ReceivedAt: time.Now().UnixMilli()}, run)
					result <- err
				}
			}()
			defer func() { _ = blocker.Rollback(); cancel(); <-finished }()
			require.Eventually(t, func() bool {
				var waiting bool
				err := store.UnsDB().WithContext(ctx).Raw(`SELECT EXISTS (SELECT 1 FROM pg_stat_activity
					WHERE datname=current_database() AND wait_event_type='Lock'
					AND query ILIKE '%uns_stream_execution_owner%')`).Scan(&waiting).Error
				return err == nil && waiting
			}, 3*time.Second, 10*time.Millisecond)
			// While the guard waits for the owner row, it must not acquire the
			// departed session's lock and masquerade as a live owner to recovery.
			require.NoError(t, store.UnsDB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
				var free bool
				err := tx.Raw(`SELECT pg_try_advisory_xact_lock(?,lock_id) FROM public.uns_stream_execution_owner WHERE id=?`, int32(0x5354524d), owner.ID()).Scan(&free).Error
				if err == nil {
					require.True(t, free, "the blocked guard must not take the advisory lock first")
				}
				return err
			}))
			require.NoError(t, blocker.Rollback().Error)
			require.ErrorIs(t, <-result, repo.ErrConflict)
		})
	}
}
