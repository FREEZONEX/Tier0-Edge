package repo_test

import (
	"context"
	"sync"
	"testing"

	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestLocalBrokerSourceLifecycle(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	r := repo.NewSourceStreamRepo(store)
	ctx := context.Background()
	const document = `{"name":"Local Broker","protocol":"mqtt"}`
	regular, err := r.CreateSource(ctx, repo.Source{Name: "Local Broker", Protocol: "mqtt", Document: document})
	require.NoError(t, err)
	var wg sync.WaitGroup
	errs := make(chan error, 3)
	for range 3 {
		wg.Add(1)
		go func() { defer wg.Done(); errs <- r.ReconcileLocalBroker(ctx, document, true) }()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	list := func() []repo.Source {
		rows, _, err := r.ListSources(ctx, repo.SourceFilter{Protocol: "mqtt"})
		require.NoError(t, err)
		return rows
	}
	rows := list()
	require.Len(t, rows, 2)
	builtin := rows[0]
	require.Equal(t, repo.LocalBrokerSource, builtin.Builtin)
	require.NotEqual(t, regular.ID, builtin.ID)
	require.Equal(t, "Local Broker (2)", builtin.Name)
	_, err = r.ChangeSource(ctx, builtin.ID, builtin.Revision, func(*gorm.DB, *repo.Source) error { t.Fatal("managed Source mutated"); return nil })
	require.ErrorIs(t, err, repo.ErrInvalidArgument)
	require.NoError(t, r.ReconcileLocalBroker(ctx, document, false))
	require.Equal(t, regular.ID, list()[0].ID)
	require.Len(t, list(), 1)
	require.NoError(t, r.ReconcileLocalBroker(ctx, document, true))
	require.Equal(t, builtin.ID, list()[0].ID)
}
