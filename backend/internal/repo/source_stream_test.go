package repo_test

// 验证真实 PostgreSQL 中的版本隔离、乐观锁、Source 一对多和历史保留。
import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestSourceRevisionHistoryPersistence(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	r := repo.NewSourceStreamRepo(store)
	source, err := r.CreateSource(ctx, repo.Source{Name: "history-source", Protocol: "mqtt", Document: `{"endpoint":"mqtt://private-endpoint","headers":{"Authorization":"private-header"},"timeoutMs":100}`})
	require.NoError(t, err)
	id := strconv.FormatInt(source.ID, 10)
	history := repo.NewSourceHistoryRepo(store)
	page, err := history.History(ctx, id, 0, 1, false)
	require.NoError(t, err)
	require.EqualValues(t, 1, page.Total)
	require.Equal(t, "create", page.Revisions[0].Origin)
	require.Equal(t, "verified", page.Revisions[0].Integrity)
	firstTime := page.Revisions[0].CreatedTime
	require.Positive(t, firstTime)
	require.NoError(t, r.SaveCredential(ctx, repo.SourceCredential{ID: "private-reference", SourceID: source.ID, Ciphertext: []byte("private-credential"), UpdatedAt: time.Now().UnixMilli()}))
	page, err = history.History(ctx, id, 0, 200, false)
	require.NoError(t, err)
	require.EqualValues(t, 1, page.Total, "credential-only rotation does not create a configuration revision")
	// The writable projection must capture its final connection in one SQL
	// update, rather than a new revision paired with the old document.
	require.NoError(t, store.UnsDB().Model(&repo.Source{}).Where("id=?", source.ID).Updates(map[string]any{"revision": 2, "config_revision": 2, "document": `{"endpoint":"mqtt://second-private-endpoint","timeoutMs":200}`, "updated_at": time.Now().UnixMilli()}).Error)
	var matches bool
	require.NoError(t, store.UnsDB().Raw(`SELECT h.fingerprint=public.uns_source_history_fingerprint(m.data,m.deleted_at<>0)
 FROM public.uns_source_revision h JOIN public.uns_meta m ON m.kind='source' AND m.id=h.source_id WHERE h.source_id=? AND h.revision=2`, id).Scan(&matches).Error)
	require.True(t, matches, "history records the final projection, not an intermediate configuration")
	source, err = r.ChangeSource(ctx, source.ID, 2, func(_ *gorm.DB, item *repo.Source) error { item.Name = "renamed"; return nil })
	require.NoError(t, err)
	_, err = r.ChangeSource(ctx, source.ID, 2, func(_ *gorm.DB, item *repo.Source) error { t.Fatal("stale source callback"); return nil })
	require.ErrorIs(t, err, repo.ErrConflict)
	rolledBack := errors.New("rollback fixture")
	err = store.UnsDB().Transaction(func(tx *gorm.DB) error {
		_, err := repo.NewSourceStreamRepo(tx).ChangeSource(ctx, source.ID, 3, func(_ *gorm.DB, item *repo.Source) error { item.DesiredState = "disabled"; return nil })
		require.NoError(t, err)
		_, err = repo.NewSourceStreamRepo(tx).ChangeSource(ctx, source.ID, 4, func(_ *gorm.DB, item *repo.Source) error { item.Name = "second transaction revision"; return nil })
		require.NoError(t, err)
		return rolledBack
	})
	require.ErrorIs(t, err, rolledBack)
	page, err = history.History(ctx, id, 0, 2, false)
	require.NoError(t, err)
	require.EqualValues(t, 3, page.Total)
	require.EqualValues(t, 3, page.CurrentRevision)
	require.EqualValues(t, 0, page.MissingRevisionCount)
	require.EqualValues(t, 2, page.NextBeforeRevision)
	require.EqualValues(t, 3, page.Revisions[0].Revision)
	next, err := history.History(ctx, id, page.NextBeforeRevision, 2, false)
	require.NoError(t, err)
	require.Len(t, next.Revisions, 1)
	require.Equal(t, firstTime, next.Revisions[0].CreatedTime)
	var stored string
	require.NoError(t, store.UnsDB().Raw(`SELECT string_agg(row_to_json(h)::text,'') FROM public.uns_source_revision h`).Scan(&stored).Error)
	for _, sensitive := range []string{"private-endpoint", "private-header", "private-credential", "private-reference", "renamed", "timeoutMs"} {
		require.NotContains(t, stored, sensitive)
	}
	require.Error(t, store.UnsDB().Exec("UPDATE public.uns_source_revision SET protocol='http' WHERE source_id=?", id).Error)
	require.Error(t, store.UnsDB().Exec("DELETE FROM public.uns_source_revision WHERE source_id=?", id).Error)
	require.NoError(t, store.UnsDB().Transaction(func(tx *gorm.DB) error {
		_, err := repo.NewSourceStreamRepo(tx).ChangeSource(ctx, source.ID, 3, func(_ *gorm.DB, item *repo.Source) error { item.DesiredState = "disabled"; return nil })
		if err != nil {
			return err
		}
		_, err = repo.NewSourceStreamRepo(tx).ChangeSource(ctx, source.ID, 4, func(_ *gorm.DB, item *repo.Source) error { item.Name = "second committed revision"; return nil })
		return err
	}))
	page, err = history.History(ctx, id, 0, 20, false)
	require.NoError(t, err)
	require.EqualValues(t, 5, page.Total, "two committed changes in one transaction retain both real revisions")
	require.EqualValues(t, 5, page.Revisions[0].Revision)
	require.EqualValues(t, 4, page.Revisions[1].Revision)
	// Shared metadata writers use exactly the same ledger, including tombstones.
	require.NoError(t, store.UnsDB().Exec("UPDATE public.uns_meta SET revision=revision+1,deleted_at=? WHERE kind='source' AND id=?", time.Now().UnixMilli(), id).Error)
	_, err = history.History(ctx, id, 0, 20, false)
	require.ErrorIs(t, err, repo.ErrSourceHistoryForbidden)
	page, err = history.History(ctx, id, 0, 20, true)
	require.NoError(t, err)
	require.EqualValues(t, 1, page.Deleted)
	require.EqualValues(t, 6, page.Total)
}

func TestSourceRevisionHistoryUpgradeOnlyCurrent(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	// Reconstruct the pre-066 state only inside this testkit-owned database,
	// then execute the production migration unchanged.
	require.NoError(t, db.Exec(`DROP FUNCTION public.uns_source_history_capture() CASCADE;
 DROP FUNCTION public.uns_source_history_append(public.uns_meta,text);
 DROP FUNCTION public.uns_source_history_fingerprint(jsonb,boolean);
 DROP FUNCTION public.uns_source_history_safe(jsonb,text);
 DROP FUNCTION public.uns_source_history_digest(text,bigint,text,text,bigint,integer,text);
 DROP FUNCTION public.uns_source_history_protocol(text);
 DROP FUNCTION public.uns_source_history_immutable() CASCADE;
 DROP TABLE public.uns_source_revision;`).Error)
	row := repo.UnsMeta{Kind: "source", ID: "legacy-current", Revision: 7, CreatedAt: 1, UpdatedAt: 2, Data: json.RawMessage(`{"name":"legacy-current","adapter":"mqtt","configRevision":4,"config":{"connection":{"endpoint":"mqtt://old-private"},"streams":{}}}`)}
	require.NoError(t, db.Create(&row).Error)
	migration, err := os.ReadFile("migrations/versions/sink/V3.0.0_066__source_revision_history.sql")
	require.NoError(t, err)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error { return tx.Exec(string(migration)).Error }))
	page, err := repo.NewSourceHistoryRepo(store).History(context.Background(), row.ID, 0, 20, false)
	require.NoError(t, err)
	require.EqualValues(t, 1, page.Total)
	require.EqualValues(t, 6, page.MissingRevisionCount)
	require.EqualValues(t, 7, page.Revisions[0].Revision)
	require.Equal(t, "backfill_current", page.Revisions[0].Origin)
	require.Equal(t, "verified", page.Revisions[0].Integrity)
	require.NoError(t, db.Exec("SELECT public.uns_source_history_append(m,'backfill_current') FROM public.uns_meta m WHERE kind='source' AND id=?", row.ID).Error)
	page, err = repo.NewSourceHistoryRepo(store).History(context.Background(), row.ID, 0, 20, false)
	require.NoError(t, err)
	require.EqualValues(t, 1, page.Total, "current backfill is idempotent")
	// Simulate damaged storage as the trusted owner: never reflect an arbitrary
	// protocol string into the public history, even if it resembles a secret.
	require.NoError(t, db.Exec("ALTER TABLE public.uns_source_revision DISABLE TRIGGER uns_source_history_immutable").Error)
	require.NoError(t, db.Exec("UPDATE public.uns_source_revision SET protocol=? WHERE source_id=?", strings.Repeat("x", 20), row.ID).Error)
	require.NoError(t, db.Exec("ALTER TABLE public.uns_source_revision ENABLE TRIGGER uns_source_history_immutable").Error)
	page, err = repo.NewSourceHistoryRepo(store).History(context.Background(), row.ID, 0, 20, false)
	require.NoError(t, err)
	require.Equal(t, "unavailable", page.Revisions[0].Integrity)
	require.Equal(t, "unknown", page.Revisions[0].Protocol)
	require.Equal(t, "unknown", page.Revisions[0].Origin)
}

func TestSourceStreamPersistence(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	r := repo.NewSourceStreamRepo(store)
	source, err := r.CreateSource(ctx, repo.Source{Name: "隔离连接", Protocol: "mqtt", Document: `{"endpoint":"mqtt://broker:1883","extensions":{"vendor":42}}`})
	require.NoError(t, err)
	require.EqualValues(t, 1, source.Revision)
	require.Equal(t, "unverified", source.Health)
	require.Equal(t, "enabled", source.DesiredState)
	_, err = r.ChangeSource(ctx, source.ID, 9, func(*gorm.DB, *repo.Source) error { t.Fatal("stale callback executed"); return nil })
	require.ErrorIs(t, err, repo.ErrConflict)
	source, err = r.ChangeSource(ctx, source.ID, 1, func(tx *gorm.DB, s *repo.Source) error { s.DesiredState = "enabled"; return nil })
	require.NoError(t, err)
	require.ErrorIs(t, r.ObserveSource(ctx, source.ID, 1, "healthy", "", nil), repo.ErrConflict)
	resources := `[{"id":"temperature","models":["publish"]}]`
	require.NoError(t, r.ObserveSource(ctx, source.ID, source.Revision, "healthy", "", &resources))
	sources, total, err := r.ListSources(ctx, repo.SourceFilter{Protocol: "mqtt", Health: "healthy", Search: "隔离"})
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	require.Len(t, sources, 1)
	_, err = r.Source(ctx, -1)
	require.ErrorIs(t, err, repo.ErrNotFound)
	require.True(t, repo.IsSourceStreamMissing(err))

	stream, err := r.CreateStream(ctx, repo.Stream{SourceID: source.ID, Name: "温度", Model: "publish", Document: `{"version":1}`}, []int64{101, 102})
	require.NoError(t, err)
	other, err := r.CreateStream(ctx, repo.Stream{SourceID: source.ID, Name: "压力", Model: "subscribe", Document: `{"version":1}`}, []int64{103})
	require.NoError(t, err)
	streams, total, err := r.ListStreams(ctx, repo.StreamFilter{SourceID: source.ID})
	require.NoError(t, err)
	require.EqualValues(t, 2, total)
	require.Len(t, streams, 2)
	_, _, err = r.ListStreams(ctx, repo.StreamFilter{SourceID: source.ID, TopicID: 101, Model: "publish", Status: "draft", Search: "温"})
	require.NoError(t, err)
	stream, err = r.ActivateStream(ctx, stream.ID, stream.Revision, source.ConfigRevision, 0, stream.Document, []int64{101, 102})
	require.NoError(t, err)
	firstVersion := stream.ActiveVersion
	require.Positive(t, firstVersion)
	require.Equal(t, "enabled", stream.Status)
	_, err = r.DisableStream(ctx, stream.ID, stream.Revision+1, true)
	require.ErrorIs(t, err, repo.ErrConflict)
	_, err = r.SaveStream(ctx, stream, 1, []int64{101})
	require.ErrorIs(t, err, repo.ErrConflict)
	stream.Document = `{"version":2}`
	stream, err = r.SaveStream(ctx, stream, stream.Revision, []int64{101, 102})
	require.NoError(t, err)
	version, err := r.Version(ctx, stream.ID, firstVersion)
	require.NoError(t, err)
	require.JSONEq(t, `{"version":1}`, version.Document)
	require.Equal(t, firstVersion, stream.ActiveVersion, "saving a draft must preserve active snapshot")
	_, err = r.ActivateStream(ctx, stream.ID, stream.Revision, source.ConfigRevision+1, 0, stream.Document, []int64{101})
	require.ErrorIs(t, err, repo.ErrConflict)
	stream, err = r.ActivateStream(ctx, stream.ID, stream.Revision, source.ConfigRevision, 0, stream.Document, []int64{101, 102})
	require.NoError(t, err)
	require.NotEqual(t, firstVersion, stream.ActiveVersion)
	stream, err = r.ActivateStream(ctx, stream.ID, stream.Revision, source.ConfigRevision, firstVersion, version.Document, []int64{101, 102})
	require.NoError(t, err)
	require.Equal(t, firstVersion, stream.ActiveVersion)
	versions, total, err := r.Versions(ctx, stream.ID, 1, 2000)
	require.NoError(t, err)
	require.EqualValues(t, 2, total)
	require.Len(t, versions, 2)
	_, err = r.Version(ctx, other.ID, firstVersion)
	require.ErrorIs(t, err, repo.ErrNotFound)
	_, err = r.DisableStream(ctx, stream.ID, 1, false)
	require.ErrorIs(t, err, repo.ErrConflict)
	stream, err = r.DisableStream(ctx, stream.ID, stream.Revision, true)
	require.NoError(t, err)
	require.Positive(t, stream.DeletedAt)
	_, err = r.Stream(ctx, stream.ID)
	require.ErrorIs(t, err, repo.ErrNotFound)
	_, err = r.Version(ctx, stream.ID, firstVersion)
	require.NoError(t, err, "soft delete keeps immutable versions")

	credential := repo.SourceCredential{ID: uuid.NewString(), SourceID: source.ID, Ciphertext: []byte("ciphertext"), UpdatedAt: time.Now().UnixMilli()}
	require.NoError(t, r.SaveCredential(ctx, credential))
	credential.Ciphertext = []byte("rotated")
	require.NoError(t, r.SaveCredential(ctx, credential))
	loaded, err := r.Credential(ctx, source.ID, credential.ID)
	require.NoError(t, err)
	require.Equal(t, credential.Ciphertext, loaded.Ciphertext)
	_, err = r.Credential(ctx, source.ID+1, credential.ID)
	require.ErrorIs(t, err, repo.ErrNotFound)
	run := repo.StreamRun{ID: uuid.NewString(), SourceID: source.ID, StreamID: stream.ID, VersionID: firstVersion, Model: "publish", Status: "succeeded", Summary: `{"targets":[101,102]}`, CreatedAt: time.Now().UnixMilli()}
	require.NoError(t, r.CreateRun(ctx, run))
	loadedRun, err := r.Run(ctx, run.ID)
	require.NoError(t, err)
	require.JSONEq(t, run.Summary, loadedRun.Summary)
	runs, total, err := r.Runs(ctx, repo.StreamRunFilter{SourceID: source.ID, StreamID: stream.ID, TopicID: 101, Model: "publish", Status: "succeeded"})
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	require.Len(t, runs, 1)
	run.ID = uuid.NewString()
	run.Summary = "invalid"
	require.ErrorIs(t, r.CreateRun(ctx, run), repo.ErrInvalidArgument)
}

// HTTP family filtering must include OAuth before counting and paging; the old
// explicit OAuth filter and other connection protocols remain exact matches.
func TestSourceStreamHTTPFamilyPagination(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	r := repo.NewSourceStreamRepo(store)
	for _, protocol := range []string{"http-api", "oauth2", "mqtt"} {
		_, err := r.CreateSource(ctx, repo.Source{Name: "Family " + protocol, Protocol: protocol, Document: `{}`})
		require.NoError(t, err)
	}
	_, err := r.CreateSource(ctx, repo.Source{Name: "Other OAuth", Protocol: "oauth2", Document: `{}`})
	require.NoError(t, err)
	seen := map[int64]bool{}
	protocols := map[string]bool{}
	for page := 1; page <= 2; page++ {
		items, total, err := r.ListSources(ctx, repo.SourceFilter{Protocol: "http-api", Search: "Family", Page: page, Size: 1})
		require.NoError(t, err)
		require.EqualValues(t, 2, total)
		require.Len(t, items, 1)
		require.False(t, seen[items[0].ID])
		seen[items[0].ID] = true
		protocols[items[0].Protocol] = true
	}
	require.Equal(t, map[string]bool{"http-api": true, "oauth2": true}, protocols)
	for _, protocol := range []string{"oauth2", "mqtt"} {
		items, total, err := r.ListSources(ctx, repo.SourceFilter{Protocol: protocol, Search: "Family"})
		require.NoError(t, err)
		require.EqualValues(t, 1, total)
		require.Len(t, items, 1)
		require.Equal(t, protocol, items[0].Protocol)
	}
}
