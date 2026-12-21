package repo_test

import (
	"context"
	"strconv"
	"testing"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"backend/internal/streamexec"
	"backend/internal/testkit"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func dependencyRequestManifest() streamexec.ProgramManifest {
	return streamexec.ProgramManifest{
		Sources: []streamexec.ProgramSource{}, Topics: []streamexec.ProgramTopic{},
		Entries: []streamexec.ProgramEntry{{ID: "request", Kind: "request"}},
	}
}

func activateDependencyProgram(t *testing.T, r *repo.SourceStreamRepo, ctx context.Context, name string, manifest streamexec.ProgramManifest, snapshots []repo.StreamSourceSnapshot) (repo.Stream, repo.StreamVersion) {
	t.Helper()
	document := `{"script":"dependency fixture"}`
	stream, err := r.SaveProgramV2(ctx, repo.Stream{Name: name, Model: "program", Document: document}, 0, manifest)
	require.NoError(t, err)
	bindings, err := repo.FreezeProgramV2Bindings(ctx, manifest)
	require.NoError(t, err)
	require.NoError(t, repo.ValidateProgramV2Bindings(ctx, manifest, bindings))
	stream, version, err := r.StageProgramV2(ctx, stream.ID, stream.Revision, 0, document, manifest, snapshots, bindings)
	if err != nil {
		t.Fatalf("stage Program Stream: %T %v", err, err)
	}
	stream, err = r.ActivateStagedProgramV2(ctx, stream.ID, stream.Revision, version.ID)
	if err != nil {
		t.Fatalf("activate Program Stream: %T %v", err, err)
	}
	return stream, version
}

func TestDeletedMetadataDependencyAtomicallyStopsOnlyBoundProgramStreams(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, AuthType: "session"})
	streams := repo.NewSourceStreamRepo(store)
	metadata := unsmeta.New()
	created, err := metadata.CreateCollection(ctx, "", unsmeta.Document{Name: "Dependency collection", RecordSchema: &unsmeta.Schema{Type: "object"}})
	require.NoError(t, err)
	collection := created["collection"].(repo.UnsMeta)
	topic, err := metadata.Save(ctx, "", "topic", 0, unsmeta.Document{Name: "Dependency topic", CollectionID: collection.ID})
	require.NoError(t, err)
	manifest := dependencyRequestManifest()
	manifest.Topics = []streamexec.ProgramTopic{{TopicID: topic.ID, Access: "write"}, {CollectionID: collection.ID, Access: "read"}}
	bound, version := activateDependencyProgram(t, streams, ctx, "bound metadata", manifest, []repo.StreamSourceSnapshot{})
	unbound, _ := activateDependencyProgram(t, streams, ctx, "unbound metadata", dependencyRequestManifest(), []repo.StreamSourceSnapshot{})

	queuedID := "dependency-delete-queued"
	require.NoError(t, store.UnsDB().Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&repo.StreamRun{ID: queuedID, StreamID: bound.ID, VersionID: version.ID, EntryID: "request", Model: "program", Status: "processing", Summary: `{"requestHash":"queued"}`, CreatedAt: time.Now().UnixMilli()}).Error; err != nil {
			return err
		}
		return tx.Create(&repo.StreamTask{ID: queuedID, StreamID: bound.ID, VersionID: version.ID, Model: "program", Output: `{"outputs":[]}`, Status: "pending", ReceivedAt: time.Now().UnixMilli(), CreatedAt: time.Now().UnixMilli()}).Error
	}))
	var dependencies []repo.StreamDependency
	require.NoError(t, store.UnsDB().Where("stream_id=?", bound.ID).Find(&dependencies).Error)
	require.ElementsMatch(t, []repo.StreamDependency{
		{StreamID: bound.ID, Kind: "topic", DependencyID: topic.ID, VersionID: version.ID},
		{StreamID: bound.ID, Kind: "collection", DependencyID: collection.ID, VersionID: version.ID},
	}, dependencies)

	archived, err := metadata.State(ctx, topic.ID, topic.Revision, false, "topic")
	require.NoError(t, err)
	stopped, err := streams.Stream(ctx, bound.ID)
	require.NoError(t, err)
	require.Equal(t, "disabled", stopped.Status)
	require.Zero(t, stopped.PendingVersion)
	var queuedRun repo.StreamRun
	require.NoError(t, store.UnsDB().Where("id=?", queuedID).Take(&queuedRun).Error)
	require.Equal(t, "failed", queuedRun.Status, "unstarted persisted output is terminally failed")
	var queuedTask repo.StreamTask
	require.NoError(t, store.UnsDB().Where("id=?", queuedID).Take(&queuedTask).Error)
	require.Equal(t, "dropped", queuedTask.Status, "queued output must never retry after dependency removal")
	stillActive, err := streams.Stream(ctx, unbound.ID)
	require.NoError(t, err)
	require.Equal(t, "enabled", stillActive.Status)
	var remaining int64
	require.NoError(t, store.UnsDB().Model(&repo.StreamDependency{}).Where("stream_id=?", bound.ID).Count(&remaining).Error)
	require.Zero(t, remaining)

	_, err = metadata.State(ctx, topic.ID, archived.Revision, true, "topic")
	require.NoError(t, err)
	stillStopped, err := streams.Stream(ctx, bound.ID)
	require.NoError(t, err)
	require.Equal(t, "disabled", stillStopped.Status, "restoring metadata must not restore execution authority")
	stillActive, err = streams.Stream(ctx, unbound.ID)
	require.NoError(t, err)
	require.Equal(t, "enabled", stillActive.Status)

	// A Stream bound to a Topic also depends on the Topic's frozen Collection.
	topicManifest := dependencyRequestManifest()
	topicManifest.Topics = []streamexec.ProgramTopic{{TopicID: topic.ID, Access: "write"}}
	viaTopic, _ := activateDependencyProgram(t, streams, ctx, "topic collection dependency", topicManifest, []repo.StreamSourceSnapshot{})
	_, err = metadata.State(ctx, collection.ID, collection.Revision, false, "collection")
	require.NoError(t, err)
	viaTopicStopped, err := streams.Stream(ctx, viaTopic.ID)
	require.NoError(t, err)
	require.Equal(t, "disabled", viaTopicStopped.Status, "deleting a Collection used through a Topic must stop the Stream")
	stillActive, err = streams.Stream(ctx, unbound.ID)
	require.NoError(t, err)
	require.Equal(t, "enabled", stillActive.Status)
}

func TestStaleDependencyProjectionCannotDisableNewActiveVersion(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	metadata := unsmeta.New()
	collection, err := metadata.Save(ctx, "stale-dependency-collection", "collection", 0, unsmeta.Document{Name: "Stale dependency", RecordSchema: &unsmeta.Schema{Type: "object"}})
	require.NoError(t, err)
	r := repo.NewSourceStreamRepo(store)
	boundManifest := dependencyRequestManifest()
	boundManifest.Topics = []streamexec.ProgramTopic{{CollectionID: collection.ID, Access: "read"}}
	stream, oldVersion := activateDependencyProgram(t, r, ctx, "stale dependency fence", boundManifest, []repo.StreamSourceSnapshot{})

	document := `{"script":"replacement without metadata"}`
	unboundManifest := dependencyRequestManifest()
	stream, err = r.SaveProgramV2(ctx, repo.Stream{ID: stream.ID, Name: stream.Name, Model: "program", Document: document}, stream.Revision, unboundManifest)
	require.NoError(t, err)
	bindings, err := repo.FreezeProgramV2Bindings(ctx, unboundManifest)
	require.NoError(t, err)
	stream, replacement, err := r.StageProgramV2(ctx, stream.ID, stream.Revision, 0, document, unboundManifest, []repo.StreamSourceSnapshot{}, bindings)
	require.NoError(t, err)
	stream, err = r.ActivateStagedProgramV2(ctx, stream.ID, stream.Revision, replacement.ID)
	require.NoError(t, err)
	require.NotEqual(t, oldVersion.ID, stream.ActiveVersion)
	// Model a stale row left by an interrupted/older projection writer. Version
	// fencing must keep it from retiring a newly activated version.
	require.NoError(t, store.UnsDB().Create(&repo.StreamDependency{StreamID: stream.ID, Kind: "collection", DependencyID: collection.ID, VersionID: oldVersion.ID}).Error)
	_, err = metadata.State(ctx, collection.ID, collection.Revision, false, "collection")
	require.NoError(t, err)
	stillActive, err := r.Stream(ctx, stream.ID)
	require.NoError(t, err)
	require.Equal(t, "enabled", stillActive.Status)
	require.Equal(t, replacement.ID, stillActive.ActiveVersion)
}

func TestProgramDependencyMigrationBackfillsActiveStreamIdempotently(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	metadata := unsmeta.New()
	collection, err := metadata.Save(ctx, "migration-collection", "collection", 0, unsmeta.Document{Name: "Migration collection", RecordSchema: &unsmeta.Schema{Type: "object"}})
	require.NoError(t, err)
	manifest := dependencyRequestManifest()
	manifest.Topics = []streamexec.ProgramTopic{{CollectionID: collection.ID, Access: "read"}}
	r := repo.NewSourceStreamRepo(store)
	stream, _ := activateDependencyProgram(t, r, ctx, "migration backfill", manifest, []repo.StreamSourceSnapshot{})

	require.NoError(t, store.UnsDB().Exec("DELETE FROM public.uns_stream_dependency").Error)
	require.NoError(t, store.UnsDB().Exec(`DELETE FROM public.sys_schema_migration WHERE scope='sink' AND version='3.0.0' AND sequence=116`).Error)
	require.NoError(t, store.Migrate(ctx))
	var first int64
	require.NoError(t, store.UnsDB().Model(&repo.StreamDependency{}).Where("stream_id=?", stream.ID).Count(&first).Error)
	require.EqualValues(t, 1, first)
	require.NoError(t, store.Migrate(ctx))
	var second int64
	require.NoError(t, store.UnsDB().Model(&repo.StreamDependency{}).Where("stream_id=?", stream.ID).Count(&second).Error)
	require.Equal(t, first, second)

	// Upgrading with a retained deleted dependency must seed the projection
	// from immutable releases and retire the stale active Stream.
	require.NoError(t, store.UnsDB().Exec("DELETE FROM public.uns_stream_dependency").Error)
	require.NoError(t, store.UnsDB().Exec(`UPDATE public.uns_meta SET deleted_at=1234,revision=revision+1 WHERE kind='collection' AND id=?`, collection.ID).Error)
	require.NoError(t, store.UnsDB().Exec(`DELETE FROM public.sys_schema_migration WHERE scope='sink' AND version='3.0.0' AND sequence=116`).Error)
	require.NoError(t, store.Migrate(ctx))
	stopped, err := r.Stream(ctx, stream.ID)
	require.NoError(t, err)
	require.Equal(t, "disabled", stopped.Status)
	var remaining int64
	require.NoError(t, store.UnsDB().Model(&repo.StreamDependency{}).Where("stream_id=?", stream.ID).Count(&remaining).Error)
	require.Zero(t, remaining)
}

func TestProgramDependencyProjectionTracksSourceAndDirectoryCascade(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	r := repo.NewSourceStreamRepo(store)
	metadata := unsmeta.New()

	source, err := r.CreateSource(ctx, repo.Source{Name: "dependency source", Protocol: "mqtt", Document: `{}`})
	require.NoError(t, err)
	source, err = r.ChangeSource(ctx, source.ID, source.Revision, func(_ *gorm.DB, item *repo.Source) error {
		item.Health = "healthy"
		item.Resources = `["mqtt:factory"]`
		return nil
	})
	require.NoError(t, err)
	manifest := dependencyRequestManifest()
	sourceID := strconv.FormatInt(source.ID, 10)
	manifest.Sources = []streamexec.ProgramSource{{ID: sourceID, Resources: []string{"mqtt:factory"}}}
	boundSource, version := activateDependencyProgram(t, r, ctx, "bound source", manifest, []repo.StreamSourceSnapshot{{Alias: sourceID, SourceID: source.ID, ConfigRevision: source.ConfigRevision, Resources: []string{"mqtt:factory"}}})
	other, _ := activateDependencyProgram(t, r, ctx, "unbound source", dependencyRequestManifest(), []repo.StreamSourceSnapshot{})
	var sourceDependency repo.StreamDependency
	require.NoError(t, store.UnsDB().Where("stream_id=? AND kind='source'", boundSource.ID).Take(&sourceDependency).Error)
	require.Equal(t, sourceID, sourceDependency.DependencyID)

	_, err = r.ChangeSource(ctx, source.ID, source.Revision, func(_ *gorm.DB, item *repo.Source) error {
		item.DeletedAt = time.Now().UnixMilli()
		return nil
	})
	require.NoError(t, err)
	stopped, err := r.Stream(ctx, boundSource.ID)
	require.NoError(t, err)
	require.Equal(t, "disabled", stopped.Status)
	stillActive, err := r.Stream(ctx, other.ID)
	require.NoError(t, err)
	require.Equal(t, "enabled", stillActive.Status)
	var count int64
	require.NoError(t, store.UnsDB().Model(&repo.StreamDependency{}).Where("stream_id=? AND version_id=?", boundSource.ID, version.ID).Count(&count).Error)
	require.Zero(t, count)

	folder, err := metadata.Save(ctx, "dependency-directory", "folder", 0, unsmeta.Document{Name: "Dependency directory"})
	require.NoError(t, err)
	collection, err := metadata.Save(ctx, "directory-collection", "collection", 0, unsmeta.Document{Name: "Directory collection", ParentID: folder.ID, RecordSchema: &unsmeta.Schema{Type: "object"}})
	require.NoError(t, err)
	collectionManifest := dependencyRequestManifest()
	collectionManifest.Topics = []streamexec.ProgramTopic{{CollectionID: collection.ID, Access: "read"}}
	boundDirectory, _ := activateDependencyProgram(t, r, ctx, "bound directory", collectionManifest, []repo.StreamSourceSnapshot{})
	folder, err = metadata.State(ctx, folder.ID, folder.Revision, false, "directory")
	require.NoError(t, err)
	stopped, err = r.Stream(ctx, boundDirectory.ID)
	require.NoError(t, err)
	require.Equal(t, "disabled", stopped.Status, "directory cascade must retire bound Collection Streams")
	stillActive, err = r.Stream(ctx, other.ID)
	require.NoError(t, err)
	require.Equal(t, "enabled", stillActive.Status)
}
