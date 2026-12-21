package cluster

// A03: the Edge must merge a new Collection into the existing scope only when
// both the scope revision and the local Collection revision still match.

import (
	"context"
	"encoding/json"
	"testing"

	"backend/internal/repo"

	"github.com/stretchr/testify/require"
)

func TestRolloutCollectionScopeMergeGuardsLocalRevisionInTransaction(t *testing.T) {
	store, service := newTestCluster(t)
	ctx := context.Background()
	for _, id := range []string{"already-selected", "new-local"} {
		require.NoError(t, store.UnsDB().Create(&repo.UnsMeta{
			ID: id, Kind: "collection", Revision: 1,
			Data: json.RawMessage(`{"name":"` + id + `","sampleSchema":{"type":"object","properties":{"value":{"type":"number"}}}}`),
		}).Error)
	}
	previous, err := service.SaveCollectionSyncScope(ctx, FleetCollectionScopeRequest{
		ExpectedRevision: 0, Mode: "selected", CollectionIDs: []string{"already-selected"},
	})
	require.NoError(t, err)
	require.EqualValues(t, 1, previous.Revision)

	// A metadata edit after preview must not let the rollout alter selection.
	require.NoError(t, store.UnsDB().Model(&repo.UnsMeta{}).Where("id=?", "new-local").
		Update("revision", 2).Error)
	staleRevision := int64(1)
	_, err = service.SaveCollectionSyncScope(ctx, FleetCollectionScopeRequest{
		ExpectedRevision: previous.Revision, ExpectedCollectionID: "new-local", ExpectedCollectionRevision: &staleRevision,
		Mode: "selected", CollectionIDs: []string{"already-selected", "new-local"},
	})
	require.ErrorIs(t, err, ErrFleetCollectionRevisionChanged)
	unchanged, err := repo.CollectionSyncScope(ctx)
	require.NoError(t, err)
	require.Equal(t, previous, unchanged)

	currentRevision := int64(2)
	merged, err := service.SaveCollectionSyncScope(ctx, FleetCollectionScopeRequest{
		ExpectedRevision: previous.Revision, ExpectedCollectionID: "new-local", ExpectedCollectionRevision: &currentRevision,
		Mode: "selected", CollectionIDs: []string{"already-selected", "new-local"},
	})
	require.NoError(t, err)
	require.EqualValues(t, 2, merged.Revision)
	require.Equal(t, []string{"already-selected", "new-local"}, merged.CollectionIDs)
	_, err = service.SaveCollectionSyncScope(ctx, FleetCollectionScopeRequest{
		ExpectedRevision: previous.Revision, ExpectedCollectionID: "new-local", ExpectedCollectionRevision: &currentRevision,
		Mode: "selected", CollectionIDs: []string{"new-local"},
	})
	var conflict *FleetRevisionConflict
	require.ErrorAs(t, err, &conflict)
	final, err := repo.CollectionSyncScope(ctx)
	require.NoError(t, err)
	require.Equal(t, merged, final)
}
