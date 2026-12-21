package repo

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStreamRecentSummaryHelpers(t *testing.T) {
	require.Equal(t, "{}", formatBigIntPGArray(nil))
	require.Equal(t, "{42}", formatBigIntPGArray([]int64{42}))
	require.Equal(t, "{1,2,300}", formatBigIntPGArray([]int64{1, 2, 300}))

	require.Equal(t, "succeeded", normalizeRecentRunStatus("succeeded"))
	require.Equal(t, "failed", normalizeRecentRunStatus("failed"))
	require.Equal(t, "failed", normalizeRecentRunStatus("partial-failure"))
	require.Equal(t, "unknown", normalizeRecentRunStatus("unknown"))
	require.Equal(t, "unknown", normalizeRecentRunStatus("result-unknown"))
	require.Equal(t, "dropped", normalizeRecentRunStatus("dropped"))
	require.Equal(t, "pending", normalizeRecentRunStatus("processing"))
	require.Equal(t, "pending", normalizeRecentRunStatus("pending"))

	require.Equal(t, "failed", resolveMinuteBucketStatus(100, 1, 0, 0))
	require.Equal(t, "unknown", resolveMinuteBucketStatus(100, 0, 2, 0))
	require.Equal(t, "succeeded", resolveMinuteBucketStatus(100, 0, 0, 3))
	require.Equal(t, "dropped", resolveMinuteBucketStatus(0, 0, 0, 3))
}
