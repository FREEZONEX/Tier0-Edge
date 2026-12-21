package repo_test

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"

	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestGuardVersionCacheRechecksRowsAndRollback(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	r := repo.NewSourceStreamRepo(store)
	document := `{"script":"run","extensions":{"padding":"` + strings.Repeat("x", 70000) + `"}}`
	manifest := v2RequestManifest()
	stream, err := r.SaveProgramV2(ctx, repo.Stream{Name: "guard-cache", Model: "program", Document: document}, 0, manifest)
	require.NoError(t, err)
	stream, version, err := r.StageProgramV2(ctx, stream.ID, stream.Revision, 0, document, manifest, []repo.StreamSourceSnapshot{})
	require.NoError(t, err)
	_, err = r.ActivateStagedProgramV2(ctx, stream.ID, stream.Revision, version.ID)
	require.NoError(t, err)
	original, err := repo.GuardStandaloneProgramVersionForTest(ctx, db, stream.ID, version.ID)
	require.NoError(t, err)
	require.True(t, repo.GuardVersionCachedForTest(db, stream.ID, version.ID))
	collectorVersion, err := r.CollectorVersion(ctx, stream.ID, version.ID)
	require.NoError(t, err)
	require.Equal(t, original, collectorVersion)
	again, err := repo.GuardStandaloneProgramVersionForTest(ctx, db, stream.ID, version.ID)
	require.NoError(t, err)
	require.Equal(t, original, again)
	var workers sync.WaitGroup
	for range 16 {
		workers.Go(func() {
			got, err := repo.GuardStandaloneProgramVersionForTest(ctx, db, stream.ID, version.ID)
			if err != nil || got != original {
				t.Errorf("concurrent cache lookup: version mismatch or error: %v", err)
			}
		})
	}
	workers.Wait()

	rollback := errors.New("rollback")
	err = db.Transaction(func(tx *gorm.DB) error {
		require.NoError(t, tx.Exec(`UPDATE public.uns_meta SET data=jsonb_set(data, '{activatedAt}', '1'::jsonb) WHERE kind='source_plan' AND id=?`, strconv.FormatInt(version.ID, 10)).Error)
		changed, err := repo.GuardStandaloneProgramVersionForTest(ctx, tx, stream.ID, version.ID)
		require.NoError(t, err)
		require.EqualValues(t, 1, changed.ActivatedAt)
		collectorChanged, err := repo.NewSourceStreamRepo(tx).CollectorVersion(ctx, stream.ID, version.ID)
		require.NoError(t, err)
		require.Equal(t, changed, collectorChanged)
		return rollback
	})
	require.ErrorIs(t, err, rollback)
	again, err = repo.GuardStandaloneProgramVersionForTest(ctx, db, stream.ID, version.ID)
	require.NoError(t, err)
	require.Equal(t, original, again)
	collectorVersion, err = r.CollectorVersion(ctx, stream.ID, version.ID)
	require.NoError(t, err)
	require.Equal(t, original, collectorVersion)

	err = db.Transaction(func(tx *gorm.DB) error {
		require.NoError(t, tx.Exec(`UPDATE public.uns_meta SET data=jsonb_set(data, '{revision}', '"invalid"'::jsonb) WHERE kind='stream' AND id=?`, strconv.FormatInt(stream.ID, 10)).Error)
		_, err := repo.GuardStandaloneProgramVersionForTest(ctx, tx, stream.ID, version.ID)
		require.Error(t, err)
		return rollback
	})
	require.ErrorIs(t, err, rollback)
	again, err = repo.GuardStandaloneProgramVersionForTest(ctx, db, stream.ID, version.ID)
	require.NoError(t, err)
	require.Equal(t, original, again)

	err = db.Transaction(func(tx *gorm.DB) error {
		require.NoError(t, tx.Exec(`DELETE FROM public.uns_meta WHERE kind='source_plan' AND id=?`, strconv.FormatInt(version.ID, 10)).Error)
		_, err := repo.GuardStandaloneProgramVersionForTest(ctx, tx, stream.ID, version.ID)
		require.ErrorIs(t, err, gorm.ErrRecordNotFound)
		return rollback
	})
	require.ErrorIs(t, err, rollback)

	type metadataRow struct {
		ID, Kind, Data                            string
		Revision, CreatedAt, UpdatedAt, DeletedAt int64
	}
	var rows []metadataRow
	require.NoError(t, db.Raw(`SELECT id,kind,data::text,revision,created_at,updated_at,deleted_at FROM public.uns_meta WHERE (kind='stream' AND id=?) OR (kind='source_plan' AND id=?)`, strconv.FormatInt(stream.ID, 10), strconv.FormatInt(version.ID, 10)).Scan(&rows).Error)
	require.Len(t, rows, 2)
	otherStore, _ := testkit.NewTestDB(t)
	otherDB := otherStore.UnsDB()
	for _, row := range rows {
		require.NoError(t, otherDB.Exec(`INSERT INTO public.uns_meta(id,kind,data,revision,created_at,updated_at,deleted_at) VALUES(?,?,?::jsonb,?,?,?,?)`, row.ID, row.Kind, row.Data, row.Revision, row.CreatedAt, row.UpdatedAt, row.DeletedAt).Error)
	}
	require.NoError(t, otherDB.Exec(`UPDATE public.uns_meta SET data=jsonb_set(data, '{activatedAt}', '2'::jsonb) WHERE kind='source_plan' AND id=?`, strconv.FormatInt(version.ID, 10)).Error)
	otherVersion, err := repo.GuardStandaloneProgramVersionForTest(ctx, otherDB, stream.ID, version.ID)
	require.NoError(t, err)
	require.EqualValues(t, 2, otherVersion.ActivatedAt)
	again, err = repo.GuardStandaloneProgramVersionForTest(ctx, db, stream.ID, version.ID)
	require.NoError(t, err)
	require.Equal(t, original, again)
}
