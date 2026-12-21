package repo_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// A completion failure must roll back business rows, receipt, checkpoint and
// status together. Historical receipt-only commits remain recoverable.
func TestProgramBusinessCompletionAtomicRecovery(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	r := repo.NewSourceStreamRepo(store)
	ctx := context.Background()
	manifest, doc := v2RequestManifest(), `{"script":"run"}`
	stream, err := r.SaveProgramV2(ctx, repo.Stream{Name: "Atomic program", Model: "program", Document: doc}, 0, manifest)
	require.NoError(t, err)
	stream, version, err := r.StageProgramV2(ctx, stream.ID, stream.Revision, 0, doc, manifest, []repo.StreamSourceSnapshot{})
	require.NoError(t, err)
	_, err = r.ActivateStagedProgramV2(ctx, stream.ID, stream.Revision, version.ID)
	require.NoError(t, err)
	require.NoError(t, repo.ConfigureResourceEventPublisher(store.UnsDB(), func(context.Context, string, string, []byte) error { return nil }))
	schema := &unsmeta.Schema{Type: "object", Properties: map[string]unsmeta.Schema{"value": {Type: "number"}}, Required: []string{"value"}}
	created, err := unsmeta.New().CreateCollection(ctx, "", unsmeta.Document{Name: "Atomic completion", RecordSchema: schema, SampleSchema: schema})
	require.NoError(t, err)
	collection := created["collection"].(repo.UnsMeta).ID
	inject := errors.New("injected completion failure")
	for index := 0; index < 2; index++ {
		id := fmt.Sprintf("atomic-completion-%d", index)
		run := repo.StreamRun{ID: id, StreamID: stream.ID, VersionID: version.ID, EntryID: "request", Model: "program", Status: "processing", Summary: `{"requestHash":"frozen"}`}
		ok, err := r.AdmitProgramV2Run(ctx, run, true)
		require.NoError(t, err)
		require.True(t, ok)
		_, err = r.PutProgramV2Task(ctx, repo.StreamTask{ID: id, StreamID: stream.ID, VersionID: version.ID, EntryID: "request", Model: "program", Output: `{}`, ReceivedAt: time.Now().UnixMilli()}, run)
		require.NoError(t, err)
		batch := unsmeta.ProgramCommit{RunID: id, StreamID: stream.ID, VersionID: version.ID, EntryID: "request", ReceivedAt: time.Now().UnixMilli(), Writes: []unsmeta.ProgramWrite{{CollectionID: collection, Value: unsmeta.IngestValue{RecordID: id, Record: map[string]any{"value": index + 1}, Sample: map[string]any{"value": index + 1}}}}, Checkpoint: &repo.ProgramCheckpointCommit{RunID: id, StreamID: stream.ID, EntryID: "request", ExpectedRevision: int64(index), Value: json.RawMessage(fmt.Sprintf(`{"count":%d}`, index+1))}}
		complete := func(tx *gorm.DB) error {
			return repo.NewSourceStreamRepo(tx).CompleteProgramV2Task(ctx, id, "succeeded", `{"requestHash":"frozen","committed":true}`, 1)
		}
		require.ErrorIs(t, r.CompleteProgramV2Task(ctx, id, "succeeded", `{}`, 1), repo.ErrInvalidArgument, "standalone completion cannot pretend to share a transaction")
		if index == 0 {
			ok, err = unsmeta.CommitProgramWithCompletion(ctx, batch, func(tx *gorm.DB) error {
				if err := complete(tx); err != nil {
					return err
				}
				return inject
			})
			require.ErrorIs(t, err, inject)
			require.False(t, ok)
			_, err = repo.NewUnsMetaRepo(ctx).Record(ctx, collection, id)
			require.ErrorIs(t, err, repo.ErrNotFound)
			pending, err := r.Run(ctx, id)
			require.NoError(t, err)
			require.Equal(t, "processing", pending.Status)
			task, err := r.Task(ctx, id)
			require.NoError(t, err)
			require.Equal(t, "pending", task.Status)
			ok, err = unsmeta.CommitProgramWithCompletion(ctx, batch, complete)
			require.NoError(t, err)
			require.True(t, ok)
			var same bool
			require.NoError(t, store.UnsDB().Raw(`SELECT r.xmin=t.xmin AND r.xmin=s.xmin FROM public.uns_stream_run r JOIN public.uns_stream_task t ON t.id=r.id JOIN public.uns_sample s ON s.record_id=r.id WHERE r.id=?`, id).Scan(&same).Error)
			require.True(t, same, "status and Sample must share the committed transaction")
		} else {
			ok, err = unsmeta.CommitProgram(ctx, batch)
			require.NoError(t, err)
			require.True(t, ok)
			pending, err := r.Run(ctx, id)
			require.NoError(t, err)
			require.Equal(t, "processing", pending.Status)
		}
		ok, err = unsmeta.CommitProgramWithCompletion(ctx, batch, complete)
		require.NoError(t, err)
		require.False(t, ok, "matching receipt completes without repeating data or checkpoint CAS")
		finished, err := r.Run(ctx, id)
		require.NoError(t, err)
		require.Equal(t, "succeeded", finished.Status)
		task, err := r.Task(ctx, id)
		require.NoError(t, err)
		require.Equal(t, "succeeded", task.Status)
		row, err := repo.NewUnsMetaRepo(ctx).Record(ctx, collection, id)
		require.NoError(t, err)
		require.EqualValues(t, 1, row.Revision)
	}
	var count int64
	require.NoError(t, store.UnsDB().Model(&repo.UnsSample{}).Where("collection_id=?", collection).Count(&count).Error)
	require.EqualValues(t, 2, count)
	cursor, err := r.ProgramCheckpoint(ctx, stream.ID, "request")
	require.NoError(t, err)
	require.EqualValues(t, 2, cursor.Revision)
	require.JSONEq(t, `{"count":2}`, string(cursor.Value))
}

func TestProgramTaskCompletionValidatesBeforeDatabase(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// Invalid input retains its stable identity even when no DB is available.
	r := &repo.SourceStreamRepo{}
	require.ErrorIs(t, r.FinishProgramV2Task(ctx, "", "succeeded", `{}`, 0), repo.ErrInvalidArgument)
}
