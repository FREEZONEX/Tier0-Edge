package sourcestream

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"backend/internal/repo"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestActivePlanCatalogReuseAndInvalidation(t *testing.T) {
	f := newSourceEventFixture(t, "return;")
	db := f.store.UnsDB()
	var reads atomic.Int64
	trace := func(tx *gorm.DB) {
		if strings.Contains(strings.ToLower(tx.Statement.SQL.String()), "with matched as materialized") {
			reads.Add(1)
		}
	}
	require.NoError(t, db.Callback().Row().After("gorm:row").Register("test:catalog-row", trace))
	require.NoError(t, db.Callback().Query().After("gorm:query").Register("test:catalog-query", trace))
	require.NoError(t, db.Callback().Raw().After("gorm:raw").Register("test:catalog-raw", trace))
	defer db.Callback().Row().Remove("test:catalog-row")
	defer db.Callback().Query().Remove("test:catalog-query")
	defer db.Callback().Raw().Remove("test:catalog-raw")

	catalog := f.service.NewActivePlanCatalog()
	first, err := catalog.Plans(f.ctx)
	require.NoError(t, err)
	require.Len(t, first, 1)
	entry := first[0].Entry
	first[0] = ExecutionPlan{}
	for range 4 {
		plans, err := catalog.Plans(f.ctx)
		require.NoError(t, err)
		require.Len(t, plans, 1)
		require.Same(t, entry, plans[0].Entry)
	}
	require.EqualValues(t, 1, reads.Load())

	r := repo.NewSourceStreamRepo(f.ctx)
	stream, err := r.Stream(f.ctx, f.raw.Plans[0].StreamID)
	require.NoError(t, err)
	_, err = r.DisableStream(f.ctx, stream.ID, stream.Revision, false)
	require.NoError(t, err)
	plans, err := catalog.Plans(f.ctx)
	require.NoError(t, err)
	require.Empty(t, plans)
	cancelled, cancel := context.WithCancel(f.ctx)
	cancel()
	_, err = catalog.Plans(cancelled)
	require.ErrorIs(t, err, context.Canceled)
}

func TestActivePlanCatalogSeesSourceRevisionChange(t *testing.T) {
	f := newSourceEventFixture(t, "return;")
	catalog := f.service.NewActivePlanCatalog()
	plans, err := catalog.Plans(f.ctx)
	require.NoError(t, err)
	require.Len(t, plans, 1)
	r := repo.NewSourceStreamRepo(f.ctx)
	source, err := r.Source(f.ctx, f.raw.SourceID)
	require.NoError(t, err)
	_, err = r.ChangeSource(f.ctx, source.ID, source.Revision, func(_ *gorm.DB, source *repo.Source) error {
		source.ConfigRevision++
		return nil
	})
	require.NoError(t, err)
	plans, err = catalog.Plans(f.ctx)
	require.NoError(t, err)
	require.Empty(t, plans)
}
