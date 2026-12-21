package cluster

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"backend/internal/repo"
)

func TestCollectionStorageWindowClaimPrefetch(t *testing.T) {
	var p storageWindowClaimPrefetch
	now := time.Unix(1000, 0)
	large := 2 * repo.MaxCollectionStorageWindowMerge
	small := []repo.CollectionStorageWindow{{QueuedEvents: 1}}
	full := []repo.CollectionStorageWindow{{QueuedEvents: 10240}}
	require.Equal(t, 2, p.limit("center-a", now, 2, 10240))
	p.observe(now, 0, 2, 2, full)
	require.Equal(t, 2, p.limit("center-a", now, 2, 10240))
	p.observe(now, 0, 2, 2, []repo.CollectionStorageWindow{{QueuedEvents: 500}, {QueuedEvents: 600}})
	require.Equal(t, 40, p.limit("center-a", now, 2, 10240))
	p.observe(now, 0, 2, 2, small)
	require.Equal(t, 2, p.limit("center-a", now, 2, 0))
	require.Equal(t, large, p.limit("center-a", now, 2, 1024))
	p.observe(now, collectionStorageSlowClaim-time.Millisecond, 2, large, small)
	require.Equal(t, large, p.limit("center-a", now, 2, 1024))
	p.observe(now, collectionStorageSlowClaim, 2, large, small)
	require.Equal(t, 2, p.limit("center-a", now.Add(time.Second), 2, 1024))
	p.observe(now.Add(time.Second), time.Second, 2, 2, small)
	require.Equal(t, large, p.limit("center-a", now.Add(collectionStorageClaimCooldown), 2, 1024))
	now = now.Add(collectionStorageClaimCooldown)
	p.observe(now, time.Second, 2, large, small)
	require.Equal(t, 2, p.limit("center-b", now, 2, 1024))
	p.observe(now, 0, 2, 2, small)
	require.Equal(t, large, p.limit("center-b", now, 2, 1024))
	p.observe(now, 0, 2, large, []repo.CollectionStorageWindow{{Attempts: 1, QueuedEvents: 1}, {}})
	require.Equal(t, 2, p.limit("center-b", now, 2, 1024))
	p.observe(now, 0, 2, 2, small)
	p.observe(now, 0, 2, large, nil)
	require.Equal(t, 2, p.limit("center-b", now, 2, 1024))
}

func TestCollectionStorageBackfillPageSize(t *testing.T) {
	require.Equal(t, 64, collectionStorageBackfillPageSize(storageBatchLimits{Sample: 64}))
	require.Equal(t, 128, collectionStorageBackfillPageSize(storageBatchLimits{Sample: 128}))
	require.Equal(t, repo.MaxCollectionSampleBackfillRows, collectionStorageBackfillPageSize(defaultStorageBatchLimits))
}
