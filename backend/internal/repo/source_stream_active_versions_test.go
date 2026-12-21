package repo_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/streamexec"
	"backend/internal/testkit"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestProgramActiveVersionsLargeCatalogPreservesBothIdentities(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	r, ctx := repo.NewSourceStreamRepo(store), context.Background()
	stamp := time.Now().UnixMilli()
	rows := []repo.UnsMeta{}
	for i := 0; i < 257; i++ {
		id, versionID := int64(810000+i*2), int64(810001+i*2)
		doc := map[string]any{"script": fmt.Sprintf("catalog-%d", i)}
		parent, err := json.Marshal(map[string]any{"name": fmt.Sprintf("catalog-%d", i), "model": "program", "status": "enabled", "revision": 1, "activeVersion": versionID, "document": doc})
		require.NoError(t, err)
		version, err := json.Marshal(map[string]any{"streamId": id, "document": doc, "sourceManifest": []any{}, "programManifest": v2RequestManifest(), "activatedAt": stamp})
		require.NoError(t, err)
		rows = append(rows,
			repo.UnsMeta{ID: strconv.FormatInt(id, 10), Kind: "stream", Data: parent, Revision: 1, CreatedAt: stamp, UpdatedAt: stamp},
			repo.UnsMeta{ID: strconv.FormatInt(versionID, 10), Kind: "source_plan", Data: version, Revision: 1, CreatedAt: stamp, UpdatedAt: stamp})
	}
	// Other metadata namespaces may use UUIDs. They must never be cast as
	// program version IDs merely because they share the source_plan kind.
	rows = append(rows, repo.UnsMeta{ID: uuid.NewString(), Kind: "source_plan", Data: json.RawMessage(`{"streamId":"810000","programManifest":{},"sourceRevision":"not-a-number"}`), Revision: 1, CreatedAt: stamp, UpdatedAt: stamp})
	require.NoError(t, store.UnsDB().CreateInBatches(rows, 256).Error)
	items, err := r.ActiveExecutions(ctx)
	require.NoError(t, err)
	require.Len(t, items, 257)
	for _, item := range items {
		require.Equal(t, item.Stream.ID, item.Version.StreamID)
		require.Equal(t, item.Stream.ActiveVersion, item.Version.ID)
		index := (item.Stream.ID - 810000) / 2
		require.JSONEq(t, fmt.Sprintf(`{"script":"catalog-%d"}`, index), item.Version.Document)
	}
	require.NoError(t, store.UnsDB().Model(&repo.UnsMeta{}).Where("kind='stream' AND id='810000'").Update("data", gorm.Expr(`jsonb_set(data,'{activeVersion}',to_jsonb(?::bigint))`, int64(810003))).Error)
	_, err = r.ActiveExecutions(ctx)
	require.ErrorIs(t, err, gorm.ErrRecordNotFound, "a release owned by another Stream cannot satisfy a catalog pair")
}

func TestProgramActiveVersionsSourceReadDoesNotSurviveCatalogCall(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	r, ctx := repo.NewSourceStreamRepo(store), context.Background()
	source, err := r.CreateSource(ctx, repo.Source{Name: "shared discovery", Protocol: "mqtt", Document: `{"protocol":"mqtt","endpoint":"mqtt://localhost:1883"}`})
	require.NoError(t, err)
	catalog := `[{"id":"mqtt:factory/value","name":"Value","models":["publish","subscribe"],"metadata":{"topic":"factory/value","observed":false}}]`
	require.NoError(t, r.ObserveSource(ctx, source.ID, source.Revision, "healthy", "", &catalog))
	id := strconv.FormatInt(source.ID, 10)
	manifest := v2RequestManifest()
	manifest.Sources = []streamexec.ProgramSource{{ID: id, Resources: []string{"mqtt:factory/value"}}}
	for i := 0; i < 2; i++ {
		doc := fmt.Sprintf(`{"script":"shared-%d"}`, i)
		stream, err := r.SaveProgramV2(ctx, repo.Stream{Name: fmt.Sprintf("shared-%d", i), Model: "program", Document: doc}, 0, manifest)
		require.NoError(t, err)
		stream, version, err := r.StageProgramV2(ctx, stream.ID, stream.Revision, 0, doc, manifest,
			[]repo.StreamSourceSnapshot{{Alias: id, SourceID: source.ID, ConfigRevision: source.ConfigRevision, Resources: []string{"mqtt:factory/value"}}})
		require.NoError(t, err)
		_, err = r.ActivateStagedProgramV2(ctx, stream.ID, stream.Revision, version.ID)
		require.NoError(t, err)
	}
	items, err := r.ActiveExecutions(ctx)
	require.NoError(t, err)
	require.Len(t, items, 2)
	source, err = r.Source(ctx, source.ID)
	require.NoError(t, err)
	_, err = r.ChangeSource(ctx, source.ID, source.Revision, func(_ *gorm.DB, changed *repo.Source) error {
		changed.ConfigRevision++
		return nil
	})
	require.NoError(t, err)
	items, err = r.ActiveExecutions(ctx)
	require.NoError(t, err)
	require.Empty(t, items, "each subsequent discovery must reread Source state and reject the old frozen revision")
}
