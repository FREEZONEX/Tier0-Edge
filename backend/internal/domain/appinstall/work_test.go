package appinstall

// 首页 App 工作记录按当前用户隔离，移除最近记录和取消收藏互不影响。
import (
	"fmt"
	"testing"

	"backend/internal/contextx"
	"backend/internal/permission"
	"backend/internal/repo"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestAppWork(t *testing.T) {
	f := newLaunchpadFixture(t)
	m := f.management
	id := f.app(t, "Work App")
	require.NoError(t, m.UpdateWork(f.admin, id, "visit"))
	require.NoError(t, m.UpdateWork(f.admin, id, "favorite"))
	page, err := m.WorkList(f.admin, "recent", 1)
	require.NoError(t, err)
	require.EqualValues(t, 1, page.Total)
	first := page.Items[0]
	require.True(t, first.Favorite)
	require.Equal(t, "Work App", first.Name)
	require.NoError(t, m.UpdateWork(f.admin, id, "visit"))
	page, err = m.WorkList(f.admin, "recent", 1)
	require.NoError(t, err)
	require.Equal(t, first, page.Items[0])
	require.NoError(t, m.UpdateWork(f.admin, id, "remove"))
	page, err = m.WorkList(f.admin, "favorite", 1)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	page, err = m.WorkList(f.admin, "recent", 1)
	require.NoError(t, err)
	require.Empty(t, page.Items)
	for i := 0; i < 9; i++ {
		otherID := uuid.NewString()
		require.NoError(t, m.provisionDefinition(f.admin, InstallRequest{AppID: otherID}, Bundle{Name: fmt.Sprintf("Work %d", i)}))
		require.NoError(t, m.UpdateWork(f.admin, otherID, "visit"))
	}
	page, err = m.WorkList(f.admin, "recent", 2)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.EqualValues(t, 9, page.Total)
	require.NoError(t, m.UpdateWork(f.admin, id, "activity"))
	require.NoError(t, f.store.UnsDB().Exec("UPDATE uns_meta SET data=jsonb_set(data,'{name}','\"Renamed\"') WHERE id=?", id).Error)
	page, err = m.WorkList(f.admin, "favorite", 1)
	require.NoError(t, err)
	require.Equal(t, "Renamed", page.Items[0].Name)
	require.NoError(t, f.store.UnsDB().Exec("UPDATE uns_meta SET deleted_at=1 WHERE id=?", id).Error)
	require.ErrorIs(t, m.UpdateWork(f.admin, id, "visit"), repo.ErrNotFound)
	page, err = m.WorkList(f.admin, "favorite", 1)
	require.NoError(t, err)
	require.Empty(t, page.Items)
	require.Error(t, m.UpdateWork(f.operator, id, "remove"))
	other := contextx.WithSubject(f.operator, contextx.Subject{UserID: 11, AuthType: "session", ResourceKeys: map[string]struct{}{"uns.app.manage": {}}})
	page, err = m.WorkList(other, "recent", 1)
	require.NoError(t, err)
	require.Empty(t, page.Items)
	for _, route := range []struct{ method, path string }{{"GET", "/api/core/app-runtime/work"}, {"PUT", "/api/core/app-runtime/apps/" + id + "/work"}} {
		evaluator := permission.New(f.admin)
		for _, expected := range []bool{true, false} {
			ctx := f.admin
			if !expected {
				ctx = f.operator
			}
			actor, _ := contextx.SubjectFrom(ctx)
			allowed, _, err := evaluator.Allow(ctx, actor, "api", route.method, route.path)
			require.NoError(t, err)
			require.Equal(t, expected, allowed)
		}
	}
}
