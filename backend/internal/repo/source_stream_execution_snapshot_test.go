package repo_test

// 真实 PG 验证联合读取保留完整冻结版本，并在每次调用时读取最新运行/Stream 状态。
import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"testing"

	"backend/internal/repo"
	"backend/internal/testkit"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestProgramExecutionSnapshotIsLiveAndPreservesFrozenVersion(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	r := repo.NewSourceStreamRepo(store)
	manifest := v2RequestManifest()
	doc := `{"script":"snapshot"}`
	stream, err := r.SaveProgramV2(ctx, repo.Stream{Name: "snapshot", Model: "program", Document: doc}, 0, manifest)
	require.NoError(t, err)
	stream, version, err := r.StageProgramV2(ctx, stream.ID, stream.Revision, 0, doc, manifest, []repo.StreamSourceSnapshot{})
	require.NoError(t, err)
	stream, err = r.ActivateStagedProgramV2(ctx, stream.ID, stream.Revision, version.ID)
	require.NoError(t, err)
	run := repo.StreamRun{ID: "snapshot-run", StreamID: stream.ID, VersionID: version.ID, EntryID: "request", Model: "program", Status: "processing", Summary: `{"requestHash":"snapshot"}`, InputReceivedAt: 12345, InputResourceRef: "fixture-input", RolloutBindingIdentity: "fixture-binding"}
	created, err := r.AdmitProgramV2Run(ctx, run, true)
	require.NoError(t, err)
	require.True(t, created)
	// Modern/noncanonical metadata must not be converted while locating a
	// numeric execution's exact immutable version, even with unrelated data.
	for _, id := range []string{"snapshot-modern-version", "0" + strconv.FormatInt(version.ID, 10)} {
		require.NoError(t, store.UnsDB().Create(&repo.UnsMeta{Kind: "source_plan", ID: id, Revision: 1,
			Data: json.RawMessage(fmt.Sprintf(`{"streamId":"%d","sourceRevision":"unrelated","programManifest":{}}`, stream.ID))}).Error)
	}
	check := func() repo.ProgramExecutionSnapshot {
		t.Helper()
		snapshot, err := r.ProgramExecutionSnapshot(ctx, run.ID)
		require.NoError(t, err)
		wantRun, err := r.Run(ctx, run.ID)
		require.NoError(t, err)
		wantStream, err := r.Stream(ctx, stream.ID)
		require.NoError(t, err)
		wantVersion, err := r.Version(ctx, stream.ID, version.ID)
		require.NoError(t, err)
		require.Equal(t, wantRun, snapshot.Run)
		require.Equal(t, wantStream, snapshot.Stream)
		require.Equal(t, wantVersion, snapshot.Version)
		return snapshot
	}
	first := check()
	stream.Name = "renamed"
	_, err = r.SaveProgramV2(ctx, stream, stream.Revision, manifest)
	require.NoError(t, err)
	require.NoError(t, r.FinishRun(ctx, run.ID, "failed", `{"phase":"execution"}`, 7))
	second := check()
	require.Equal(t, "renamed", second.Stream.Name)
	require.Equal(t, "failed", second.Run.Status)
	require.Equal(t, first.Version, second.Version)
	versionID := strconv.FormatInt(version.ID, 10)
	versionRow := store.UnsDB().Model(&repo.UnsMeta{}).Where("kind='source_plan' AND id=?", versionID)
	require.NoError(t, versionRow.Update("data", gorm.Expr(`jsonb_set(data,'{streamId}',to_jsonb(?::text))`, "0"+strconv.FormatInt(stream.ID, 10))).Error)
	_, err = r.ProgramExecutionSnapshot(ctx, run.ID)
	require.ErrorIs(t, err, gorm.ErrRecordNotFound, "a noncanonical parent reference cannot authorize this numeric run")
	require.NoError(t, versionRow.Update("data", gorm.Expr(`jsonb_set(data,'{streamId}',to_jsonb(?::text))`, strconv.FormatInt(stream.ID, 10))).Error)
	require.NoError(t, versionRow.Update("deleted_at", 1).Error)
	require.Equal(t, first.Version, check().Version, "version history remains readable while its parent Stream exists")
	_, err = r.ProgramExecutionSnapshot(ctx, "missing-run")
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)
	require.NoError(t, store.UnsDB().Model(&repo.Stream{}).Where("id=?", stream.ID).Update("deleted_at", 1).Error)
	_, err = r.ProgramExecutionSnapshot(ctx, run.ID)
	require.ErrorIs(t, err, gorm.ErrRecordNotFound, "a deleted Stream cannot authorize host calls")
}
