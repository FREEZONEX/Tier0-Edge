package repo_test

// 真实 PG 对比合并读取与原有读取，覆盖所有权、历史软删除和身份错配。
import (
	"context"
	"testing"

	"backend/internal/repo"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestProgramCommitSnapshotPreservesFrozenContextAndHistory(t *testing.T) {
	store, r, owner, stream, version := recoveryFixture(t)
	ctx := context.Background()
	task := freezeRecoveryTask(t, r, owner, stream, version, "commit-snapshot-owned")
	unowned := ownerRun(stream, version, "commit-snapshot-unowned")
	created, err := r.AdmitProgramV2Run(ctx, unowned, true)
	require.NoError(t, err)
	require.True(t, created)
	check := func(id string) repo.ProgramCommitSnapshot {
		t.Helper()
		snapshot, err := r.ProgramCommitSnapshot(ctx, id, stream.ID, version.ID)
		require.NoError(t, err)
		wantRun, err := r.Run(ctx, id)
		require.NoError(t, err)
		wantVersion, err := r.Version(ctx, stream.ID, version.ID)
		require.NoError(t, err)
		lineage, owned, err := r.ProgramRunLineage(ctx, id)
		require.NoError(t, err)
		gotLineage, gotOwned, err := snapshot.RunLineage()
		require.NoError(t, err)
		require.Equal(t, wantRun, snapshot.Run)
		require.Equal(t, wantVersion, snapshot.Version)
		require.Equal(t, lineage, gotLineage)
		require.Equal(t, owned, gotOwned)
		return snapshot
	}
	first := check(task.ID)
	require.True(t, first.Owned)
	require.False(t, check(unowned.ID).Owned)
	_, err = r.ProgramCommitSnapshot(ctx, task.ID, stream.ID+1, version.ID)
	require.Error(t, err, "a caller cannot combine another Stream's version with this Run")
	require.NoError(t, store.UnsDB().Model(&repo.Stream{}).Where("id=?", stream.ID).Update("deleted_at", 1).Error)
	_, err = r.ProgramExecutionSnapshot(ctx, task.ID)
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)
	require.Equal(t, first.Version, check(task.ID).Version, "frozen completion can still reconcile a matching receipt after soft deletion")
	_, err = r.ProgramCommitSnapshot(ctx, "missing-run", stream.ID, version.ID)
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)
}

func TestProgramCommitSnapshotRejectsMalformedOwnedLineage(t *testing.T) {
	for _, document := range []string{"null", "{}", "[0]", "[-1]"} {
		snapshot := repo.ProgramCommitSnapshot{Owned: true, LineageDocument: document}
		_, owned, err := snapshot.RunLineage()
		require.True(t, owned)
		require.ErrorIs(t, err, repo.ErrInvalidArgument)
	}
	lineage, owned, err := (repo.ProgramCommitSnapshot{}).RunLineage()
	require.NoError(t, err)
	require.False(t, owned)
	require.Nil(t, lineage)
}
