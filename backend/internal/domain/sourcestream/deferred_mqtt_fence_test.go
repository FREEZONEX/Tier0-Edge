package sourcestream

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/streamexec"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestIndependentCollectorPartitionsShareStreamFence(t *testing.T) {
	fixture := newDeferredMQTTFixture(t)
	ref := fixture.raw.Plans[0]
	version, err := repo.NewSourceStreamRepo(fixture.store).Version(fixture.ctx, ref.StreamID, ref.VersionID)
	require.NoError(t, err)
	_, owner, release, err := fixture.service.acquireProgramExecution(fixture.ctx)
	require.NoError(t, err)
	defer release()
	claim := repo.ProgramSourceSampleClaim{OwnerID: owner, Version: version, Run: repo.StreamRun{ID: "shared-fence", Model: "program", Summary: `{}`,
		SourceID: ref.SourceID, StreamID: ref.StreamID, VersionID: ref.VersionID, EntryID: ref.EntryID}}
	first := fixture.store.UnsDB().Begin()
	require.NoError(t, first.Error)
	defer first.Rollback()
	second := fixture.store.UnsDB().Begin()
	require.NoError(t, second.Error)
	defer second.Rollback()
	require.NoError(t, second.Exec("SET LOCAL lock_timeout='500ms'").Error)
	require.NoError(t, repo.GuardProgramSourceBatch(first, claim, true))
	require.NoError(t, repo.GuardProgramSourceBatch(second, claim, true), "independent partitions must not block each other on the Stream row")
	third := fixture.store.UnsDB().Begin()
	require.NoError(t, third.Error)
	defer third.Rollback()
	require.NoError(t, third.Exec("SET LOCAL lock_timeout='100ms'").Error)
	require.Error(t, repo.GuardProgramSourceBatch(third, claim, false), "ordinary writers retain the exclusive fence")
}

func TestDeferredMQTTGroupUsesFrozenAuthority(t *testing.T) {
	fixture := newDeferredMQTTFixture(t)
	ref := fixture.raw.Plans[0]
	version, err := repo.NewSourceStreamRepo(fixture.store).Version(fixture.ctx, ref.StreamID, ref.VersionID)
	require.NoError(t, err)
	_, owner, release, err := fixture.service.acquireProgramExecution(fixture.ctx)
	require.NoError(t, err)
	defer release()
	claim := repo.ProgramSourceSampleClaim{OwnerID: owner, Version: version, Run: repo.StreamRun{ID: "group-fence", Model: "program", Summary: `{}`,
		SourceID: ref.SourceID, StreamID: ref.StreamID, VersionID: ref.VersionID, EntryID: ref.EntryID}}
	runtime := &deferredTestRuntime{sourceEventTestRuntime: fixture.runtime, delivered: make(chan string, 4)}
	service := New(runtime, nil, "")
	defer service.Close()
	first := streamexec.ProgramCall{ID: 1, Kind: "source.publish", SourceID: "8102", ResourceRef: "mqtt:factory/out", Input: json.RawMessage(`{"value":1}`)}
	second := first
	second.Input = json.RawMessage(`{"value":2}`)
	job := deferredMQTTJob{authority: fixture.ctx, streamID: ref.StreamID, versionID: ref.VersionID, inputSourceID: ref.SourceID, entryID: ref.EntryID, claim: &claim, calls: []streamexec.ProgramCall{first, second}}
	require.NoError(t, service.sendDeferredMQTT(fixture.ctx, job))
	require.Equal(t, "mqtt:factory/out", <-runtime.delivered)
	require.Equal(t, "mqtt:factory/out", <-runtime.delivered)
	job.calls[1].ResourceRef = "mqtt:other"
	require.ErrorIs(t, service.sendDeferredMQTT(fixture.ctx, job), streamexec.ErrSourceDenied)
	select {
	case <-runtime.delivered:
		t.Fatal("a rejected group cannot send its earlier calls")
	default:
	}
	job.calls[1] = second
	changed := claim
	changed.Version.SourceManifest += " "
	job.claim = &changed
	require.Error(t, service.sendDeferredMQTT(fixture.ctx, job), "a changed frozen version cannot dispatch")
	job.claim = &claim
	r := repo.NewSourceStreamRepo(fixture.store)
	stream, err := r.Stream(fixture.ctx, ref.StreamID)
	require.NoError(t, err)
	_, err = r.DisableStream(fixture.ctx, ref.StreamID, stream.Revision, false)
	require.NoError(t, err)
	require.Error(t, service.sendDeferredMQTT(fixture.ctx, job), "a disabled Stream cannot dispatch")
	select {
	case <-runtime.delivered:
		t.Fatal("stale or disabled authority must not dispatch any messages")
	default:
	}
}

func TestDeferredDispatchFenceSerializesSourceChanges(t *testing.T) {
	fixture := newDeferredMQTTFixture(t)
	ref := fixture.raw.Plans[0]
	r := repo.NewSourceStreamRepo(fixture.store)
	version, err := r.Version(fixture.ctx, ref.StreamID, ref.VersionID)
	require.NoError(t, err)
	ctx, owner, release, err := fixture.service.acquireProgramExecution(fixture.ctx)
	require.NoError(t, err)
	defer release()
	claim := repo.ProgramSourceSampleClaim{OwnerID: owner, Version: version, Run: repo.StreamRun{ID: "dispatch-fence", Model: "program", Summary: `{}`,
		SourceID: ref.SourceID, StreamID: ref.StreamID, VersionID: ref.VersionID, EntryID: ref.EntryID}}
	entered, proceed := make(chan struct{}), make(chan struct{})
	fenceDone := make(chan error, 1)
	go func() {
		fenceDone <- repo.WithProgramSourceDispatchFence(ctx, claim, func(context.Context) error {
			close(entered)
			<-proceed
			return nil
		})
	}()
	select {
	case <-entered:
	case err := <-fenceDone:
		t.Fatalf("fence failed: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("fence did not acquire locks")
	}
	source, err := r.Source(fixture.ctx, 8102)
	require.NoError(t, err)
	changed := make(chan error, 1)
	go func() {
		_, err := r.ChangeSource(fixture.ctx, source.ID, source.Revision, func(_ *gorm.DB, item *repo.Source) error {
			var def SourceDefinition
			if err := json.Unmarshal([]byte(item.Document), &def); err != nil {
				return err
			}
			def.Endpoint = "mqtt://updated:1883"
			doc, err := json.Marshal(def)
			item.Document, item.ConfigRevision = string(doc), item.ConfigRevision+1
			return err
		})
		changed <- err
	}()
	select {
	case err := <-changed:
		close(proceed)
		t.Fatalf("source change passed the active fence: %v", err)
	case <-time.After(250 * time.Millisecond):
	}
	close(proceed)
	require.NoError(t, <-fenceDone)
	require.NoError(t, <-changed)
	called := false
	err = repo.WithProgramSourceDispatchFence(ctx, claim, func(context.Context) error { called = true; return nil })
	require.Error(t, err)
	require.False(t, called, "stale revisions cannot dispatch")
}

func TestCollectorGroupOwnerLossRollsBackEarlierWrites(t *testing.T) {
	fixture := newDeferredMQTTFixture(t)
	ref := fixture.raw.Plans[0]
	version, err := repo.NewSourceStreamRepo(fixture.store).Version(fixture.ctx, ref.StreamID, ref.VersionID)
	require.NoError(t, err)
	ctx, owner, release, err := fixture.service.acquireProgramExecution(fixture.ctx)
	require.NoError(t, err)
	defer release()
	epoch, ok := ctx.Value(programExecutionEpochKey{}).(*programExecutionEpoch)
	require.True(t, ok)
	claim := repo.ProgramSourceSampleClaim{OwnerID: owner, Version: version, Run: repo.StreamRun{ID: "owner-loss-first", Model: "program", Summary: `{}`,
		SourceID: ref.SourceID, StreamID: ref.StreamID, VersionID: ref.VersionID, EntryID: ref.EntryID}}
	second := claim
	second.Run.ID = "owner-loss-second"
	marker := "owner-loss-marker"
	err = fixture.store.UnsDB().Transaction(func(tx *gorm.DB) error {
		if err := repo.GuardProgramSourceBatch(tx, claim, true); err != nil {
			return err
		}
		if err := tx.Create(&repo.UnsRecord{CollectionID: fixture.collection, ID: marker, Data: []byte(`{}`), Revision: 1, CreatedAt: 1, UpdatedAt: 1}).Error; err != nil {
			return err
		}
		if err := epoch.owner.Close(); err != nil {
			return err
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if err := repo.RecheckProgramSourceBatchOwner(tx, claim, second); err != nil {
				return err
			}
			time.Sleep(20 * time.Millisecond)
		}
		return errors.New("owner session lock was not released")
	})
	require.ErrorIs(t, err, repo.ErrConflict)
	var count int64
	require.NoError(t, fixture.store.UnsDB().Model(&repo.UnsRecord{}).Where("collection_id=? AND id=?", fixture.collection, marker).Count(&count).Error)
	require.Zero(t, count, "owner loss must roll back earlier writes in the transaction")
}

func TestCollectorGroupRechecksVersionBetweenEnvelopes(t *testing.T) {
	fixture := newDeferredMQTTFixture(t)
	ref := fixture.raw.Plans[0]
	version, err := repo.NewSourceStreamRepo(fixture.store).Version(fixture.ctx, ref.StreamID, ref.VersionID)
	require.NoError(t, err)
	_, owner, release, err := fixture.service.acquireProgramExecution(fixture.ctx)
	require.NoError(t, err)
	defer release()
	claim := repo.ProgramSourceSampleClaim{OwnerID: owner, Version: version, Run: repo.StreamRun{ID: "version-before", Model: "program", Summary: `{}`,
		SourceID: ref.SourceID, StreamID: ref.StreamID, VersionID: ref.VersionID, EntryID: ref.EntryID}}
	second := claim
	second.Run.ID = "version-after"
	marker := "version-change-marker"
	err = fixture.store.UnsDB().Transaction(func(tx *gorm.DB) error {
		if err := repo.GuardProgramSourceBatch(tx, claim, true); err != nil {
			return err
		}
		if err := tx.Create(&repo.UnsRecord{CollectionID: fixture.collection, ID: marker, Data: []byte(`{}`), Revision: 1, CreatedAt: 1, UpdatedAt: 1}).Error; err != nil {
			return err
		}
		if err := fixture.store.UnsDB().Exec(`UPDATE public.uns_meta SET data=jsonb_set(data, '{activatedAt}', '1'::jsonb) WHERE kind='source_plan' AND id=?`, strconv.FormatInt(ref.VersionID, 10)).Error; err != nil {
			return err
		}
		return repo.RecheckProgramSourceBatchOwner(tx, claim, second)
	})
	require.ErrorIs(t, err, repo.ErrConflict)
	var count int64
	require.NoError(t, fixture.store.UnsDB().Model(&repo.UnsRecord{}).Where("collection_id=? AND id=?", fixture.collection, marker).Count(&count).Error)
	require.Zero(t, count, "a changed version must roll back earlier writes in the transaction")
}
