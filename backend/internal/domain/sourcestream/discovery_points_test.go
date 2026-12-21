// 验证动态点位只来自当前订阅，覆盖入口、版本和权限隔离及订阅重连。
package sourcestream

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"backend/internal/repo"
	"github.com/stretchr/testify/require"
)

func TestDiscoveryPointsLifetime(t *testing.T) {
	f := newSourceEventFixture(t, "return;")
	ref := f.raw.Plans[0]
	version := strconv.FormatInt(ref.VersionID, 10)
	ctx := context.WithValue(f.ctx, discoveryKey{}, discoveryScope{f.service, []ExecutionRef{ref}})
	list := func(ctx context.Context) (DiscoveryPointPage, error) {
		return f.service.ListDiscoveryPoints(ctx, ref.StreamID, version, ref.EntryID, 2, 20, " 泵 ")
	}
	empty, err := list(ctx)
	require.NoError(t, err)
	require.False(t, empty.Available)
	require.NotNil(t, empty.List)
	old := BindDiscoveryPoints(ctx, func(context.Context, int, int, string) (DiscoveryPointPage, error) {
		t.Fatal("superseded reader called")
		return DiscoveryPointPage{}, nil
	})
	calls := 0
	closeCurrent := BindDiscoveryPoints(ctx, func(_ context.Context, page, size int, search string) (DiscoveryPointPage, error) {
		calls++
		require.Equal(t, 2, page)
		require.Equal(t, 20, size)
		require.Equal(t, "泵", search)
		return DiscoveryPointPage{Available: true, Total: 21, List: []DiscoveryPoint{{Name: "泵21"}}}, nil
	})
	old()
	result, err := list(ctx)
	require.NoError(t, err)
	require.True(t, result.Available)
	require.Equal(t, version, result.ActiveVersion)
	require.Equal(t, "泵21", result.List[0].Name)
	_, err = list(repo.WithHiddenStreams(ctx, []int64{ref.StreamID}))
	require.ErrorIs(t, err, ErrForbidden)
	_, err = f.service.ListDiscoveryPoints(ctx, ref.StreamID, version+"0", ref.EntryID, 1, 1, "")
	require.ErrorIs(t, err, repo.ErrConflict)
	unrelated, err := f.service.ListDiscoveryPoints(ctx, ref.StreamID, version, ref.EntryID+"-other", 1, 1, "")
	require.NoError(t, err)
	require.False(t, unrelated.Available)
	closeCurrent()
	disconnected, err := list(ctx)
	require.NoError(t, err)
	require.Equal(t, empty, disconnected)
	require.Equal(t, 1, calls)
}

func TestDiscoveryPointBounds(t *testing.T) {
	s := &Service{}
	for _, tc := range []struct {
		version, entry, search string
		page, size             int
	}{
		{"0", "trigger", "", 1, 20},
		{"1", "", "", 1, 20},
		{"1", "trigger", "", 0, 20},
		{"1", "trigger", "", 1, 201},
		{"1", "trigger", strings.Repeat("泵", 257), 1, 20},
	} {
		_, err := s.ListDiscoveryPoints(context.Background(), 1, tc.version, tc.entry, tc.page, tc.size, tc.search)
		require.ErrorIs(t, err, repo.ErrInvalidArgument)
	}
}
