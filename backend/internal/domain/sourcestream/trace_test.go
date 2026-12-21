package sourcestream

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/streamexec"
	"backend/internal/testkit"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestStreamTraceReadsOnlyNewEvidenceAcrossConcurrentCommits(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	r := repo.NewSourceStreamRepo(store)
	s := &Service{}
	manifest := streamexec.ProgramManifest{Entries: []streamexec.ProgramEntry{{ID: "collect", Kind: "request"}}, Sources: []streamexec.ProgramSource{}, Topics: []streamexec.ProgramTopic{}}
	doc := `{"script":"run"}`
	stream, err := r.SaveProgramV2(ctx, repo.Stream{Name: "trace", Model: "program", Document: doc}, 0, manifest)
	require.NoError(t, err)
	initial, err := s.ReadTrace(ctx, stream.ID, "")
	require.NoError(t, err)
	require.Equal(t, "notDeployed", initial.StopReason)
	stream, version, err := r.StageProgramV2(ctx, stream.ID, stream.Revision, 0, doc, manifest, []repo.StreamSourceSnapshot{})
	require.NoError(t, err)
	_, err = r.ActivateStagedProgramV2(ctx, stream.ID, stream.Revision, version.ID)
	require.NoError(t, err)
	start, err := s.ReadTrace(ctx, stream.ID, "")
	require.NoError(t, err)
	require.NotEmpty(t, start.Cursor)
	_, err = s.ReadTrace(ctx, stream.ID+1, start.Cursor)
	require.ErrorIs(t, err, repo.ErrInvalidArgument)
	at := start.ServerTime
	run := repo.StreamRun{ID: "z", StreamID: stream.ID, VersionID: version.ID, EntryID: "collect",
		Model: "program", Status: "succeeded", Summary: `{"phase":"uns-commit","targets":[],"input":"PRIVATE-TEST"}`, CreatedAt: at}
	require.NoError(t, r.CreateRun(ctx, run))
	late := store.UnsDB().Begin()
	t.Cleanup(func() { late.Rollback() })
	require.NoError(t, late.Error)
	run.ID = "a"
	require.NoError(t, late.Create(&run).Error)
	run.ID, run.CreatedAt = "old", at-1
	require.NoError(t, r.CreateRun(ctx, run))
	run.ID, run.CreatedAt, run.VersionID = "other-version", at, version.ID+1
	require.NoError(t, r.CreateRun(ctx, run))
	page, err := s.ReadTrace(ctx, stream.ID, start.Cursor)
	require.NoError(t, err)
	require.Len(t, page.Samples, 1)
	require.Equal(t, "z", page.Samples[0].ID)
	require.Equal(t, 0, *page.Samples[0].CommittedWrites)
	raw, err := json.Marshal(page)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "PRIVATE-TEST")
	require.NoError(t, late.Commit().Error)
	require.NoError(t, store.UnsDB().Transaction(func(tx *gorm.DB) error {
		details := repo.ProgramSourceCommitDetails{StreamID: stream.ID, VersionID: version.ID, EntryID: "collect", WriteCount: 4}
		for i := 0; i < 3; i++ {
			details.LocalAcceptance, details.VisibleRun = i == 1, i == 2
			_, err := repo.ReserveProgramSourceCommit(tx, fmt.Sprint(i), strings.Repeat("a", 64), details)
			if err != nil {
				return err
			}
		}
		return nil
	}))
	page, err = s.ReadTrace(ctx, stream.ID, page.Cursor)
	require.NoError(t, err)
	require.Len(t, page.Samples, 3)
	require.Equal(t, "a", page.Samples[0].ID, "late commit in an already-read millisecond must appear")
	require.Equal(t, "receipt", page.Samples[1].Kind)
	require.Equal(t, 4, *page.Samples[1].CommittedWrites)
	require.Equal(t, "localAccepted", page.Samples[2].Status)
	require.Nil(t, page.Samples[2].CommittedWrites)
	next, err := s.ReadTrace(ctx, stream.ID, page.Cursor)
	require.NoError(t, err)
	require.Empty(t, next.Samples)
	require.NoError(t, store.UnsDB().Exec(`INSERT INTO public.uns_stream_run (id,stream_id,version_id,model,status,created_at)
  SELECT 'trace-' || i,?,?,'program', CASE WHEN i=1 THEN 'canceled' WHEN i=2 THEN 'rejected' ELSE 'succeeded' END,
  ? FROM generate_series(1,?) i`, stream.ID, version.ID, at, traceSampleLimit+1).Error)
	delivered := 4
	outcomes := map[string]bool{}
	for next.Cursor != "" {
		next, err = s.ReadTrace(ctx, stream.ID, next.Cursor)
		require.NoError(t, err)
		require.NotEmpty(t, next.Samples)
		require.LessOrEqual(t, len(next.Samples), repo.StreamTracePageSize)
		delivered += len(next.Samples)
		for _, sample := range next.Samples {
			outcomes[sample.Status] = true
		}
	}
	require.Contains(t, outcomes, "canceled")
	require.Contains(t, outcomes, "rejected")
	require.Equal(t, traceSampleLimit, delivered)
	require.Equal(t, "limit", next.StopReason)
	stale, err := json.Marshal(traceCursor{StreamID: stream.ID, VersionID: version.ID, Start: time.Now().Add(-time.Hour).UnixMilli()})
	require.NoError(t, err)
	expired, err := s.ReadTrace(ctx, stream.ID, base64.RawURLEncoding.EncodeToString(stale))
	require.NoError(t, err)
	require.Equal(t, "expired", expired.StopReason)
	require.Empty(t, expired.Samples)
}
