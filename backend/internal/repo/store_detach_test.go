package repo_test

import (
	"context"
	"testing"

	"backend/internal/repo"
	"backend/internal/testkit"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestDetachUnsBindsPoolsAndDropsTransactions(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	type requestKey struct{}
	request, cancel := context.WithCancel(context.WithValue(context.Background(), requestKey{}, "request"))
	cancel()
	ping := func(ctx context.Context) error { return repo.GetUnsConn(ctx).Exec("SELECT 1").Error }

	detached := repo.DetachUns(request)
	require.NoError(t, detached.Err())
	require.Nil(t, detached.Value(requestKey{}))
	var fromTransaction context.Context
	require.NoError(t, store.UnsDB().Transaction(func(tx *gorm.DB) error {
		fromTransaction = repo.DetachUns(repo.WithUnsTransaction(request, tx))
		return nil
	}))

	// Detached work keeps the pool it was given after the package pool goes away.
	repo.SetStoreForTest(nil, nil)
	t.Cleanup(func() { repo.SetStoreForTest(store.CommonDB(), store.UnsDB()) })
	require.NoError(t, ping(detached))
	require.NoError(t, ping(fromTransaction), "the committed transaction must not be reused")
	require.NoError(t, ping(repo.DetachUns(repo.WithUnsTransaction(request, store.UnsDB()))))
	require.Nil(t, repo.GetUnsConn(repo.DetachUns(request)))
}
