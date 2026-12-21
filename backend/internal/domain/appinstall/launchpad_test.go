package appinstall

// 验证 Native Launchpad 的真实 PG 持久化、当前用户隔离、原子 revision、UUID
// 与数量校验，以及业务角色/工作区撤权、运行状态和 Permission seed 边界。
// 运行生命周期使用受控测试资源；不启动 Docker/Node 或修改业务数据库。
import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"backend/internal/appruntime"
	"backend/internal/contextx"
	"backend/internal/domain/unsmeta"
	"backend/internal/domain/unsv2"
	"backend/internal/permission"
	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type launchpadFixture struct {
	store           *repo.Store
	management      *Management
	admin, operator context.Context
}

func newLaunchpadFixture(t *testing.T) launchpadFixture {
	t.Helper()
	store, _ := testkit.NewTestDB(t)
	require.NoError(t, store.DB().Exec("INSERT INTO sys_user_info(user_id,user_name,password,status) VALUES(11,'launchpad-operator','unused-test-hash',1)").Error)
	require.NoError(t, store.DB().Exec("INSERT INTO sys_workspace_user(id,workspace_id,user_id,role_id,role_code) VALUES(101,1,11,2,'operator')").Error)
	actor := func(id int64) context.Context {
		keys, err := repo.NewIAMRepo(context.Background()).ResourceKeysForUser(context.Background(), id)
		require.NoError(t, err)
		resources := map[string]struct{}{}
		for _, key := range keys {
			resources[key] = struct{}{}
		}
		return contextx.WithSubject(context.Background(), contextx.Subject{UserID: id, AuthType: "session", ResourceKeys: resources})
	}
	runtime := &Service{ctx: context.Background(), states: map[string]*appState{}, options: Options{Repository: repo.NewAppInstallationRepo(store), Validate: func(ctx context.Context, id string) error {
		_, err := repo.NewUnsMetaRepo(ctx).Get(ctx, id, false, "app")
		return err
	}}}
	m := &Management{runtime: runtime, uns: unsv2.New(unsmeta.New(), nil), installLocks: map[string]*sync.Mutex{}}
	return launchpadFixture{store: store, management: m, admin: actor(1), operator: actor(11)}
}
func (f launchpadFixture) app(t *testing.T, name string, roleKeys ...string) string {
	t.Helper()
	id := uuid.NewString()
	require.NoError(t, f.management.provisionDefinition(f.admin, InstallRequest{AppID: id}, Bundle{Name: name}))
	if len(roleKeys) > 0 {
		roles := []unsv2.Role{}
		for _, key := range roleKeys {
			roles = append(roles, unsv2.Role{ID: key, Name: key})
		}
		data, err := json.Marshal(roles)
		require.NoError(t, err)
		require.NoError(t, f.store.UnsDB().Exec("UPDATE uns_meta SET data=jsonb_set(data,'{roles}',?::jsonb) WHERE id=?", string(data), id).Error)
	}
	installations := repo.NewAppInstallationRepo(f.store)
	row, err := installations.Begin(f.admin, id, "test-install")
	require.NoError(t, err)
	require.NoError(t, installations.Commit(f.admin, id, "test-install", row.Revision, uuid.NewString(), json.RawMessage(`{}`), "test-digest", name, "1.0.0"))
	done := make(chan struct{})
	process := appruntime.Manage(func() error { close(done); return nil }, func() error { <-done; return nil })
	t.Cleanup(func() {
		require.NoError(t, process.Stop())
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		require.NoError(t, process.Wait(ctx))
	})
	state := &appState{}
	state.route.Store(&appRoute{process: process, port: 12345})
	f.management.runtime.states[id] = state
	return id
}

func TestNativeLaunchpadPersonalStateAndRevocation(t *testing.T) {
	f := newLaunchpadFixture(t)
	require.NoError(t, SaveBusinessRole(f.admin, repo.BusinessRole{Key: "planner", Name: "Planner", UserIDs: []string{"11"}}))
	require.NoError(t, SaveBusinessRole(f.admin, repo.BusinessRole{Key: "hidden", Name: "Hidden"}))
	public := f.app(t, "Public")
	restricted := f.app(t, "Restricted", "planner", "hidden")
	hidden := f.app(t, "Hidden", "hidden")
	page, err := f.management.Launchpad(f.operator)
	require.NoError(t, err)
	require.Len(t, page.Items, 2)
	require.Zero(t, page.Preferences.Revision)
	require.Equal(t, []string{}, page.Preferences.OrderedAppIDs)
	require.Equal(t, []string{}, page.Preferences.PinnedAppIDs)
	for _, item := range page.Items {
		require.False(t, item["isPinned"].(bool))
		require.NotContains(t, item, "lastOpenedAt")
		if item["appId"] == restricted {
			require.Equal(t, []unsv2.Role{{ID: "planner", Name: "Planner"}}, item["roles"])
		}
	}
	preferences, err := f.management.SaveLaunchpadPreferences(f.operator, 0, []string{restricted, public}, []string{restricted})
	require.NoError(t, err)
	require.EqualValues(t, 1, preferences.Revision)
	_, err = f.management.SaveLaunchpadPreferences(f.operator, 0, []string{public}, []string{})
	require.ErrorIs(t, err, repo.ErrConflict)
	viewed, err := f.management.RecordLaunchpadView(f.operator, restricted)
	require.NoError(t, err)
	timestamp := viewed.(map[string]any)["lastOpenedAt"].(int64)
	require.Positive(t, timestamp)
	require.NoError(t, repo.NewNativeAppLaunchpadRepo(f.store).RecordView(f.operator, 11, restricted, timestamp-100))
	page, err = f.management.Launchpad(f.operator)
	require.NoError(t, err)
	require.Equal(t, restricted, page.Items[0]["appId"])
	require.Equal(t, true, page.Items[0]["isPinned"])
	require.Equal(t, timestamp, page.Items[0]["lastOpenedAt"])
	adminPage, err := f.management.Launchpad(f.admin)
	require.NoError(t, err)
	require.Len(t, adminPage.Items, 1, "platform admin cannot bypass App business roles")
	require.Zero(t, adminPage.Preferences.Revision)
	require.NotContains(t, adminPage.Items[0], "lastOpenedAt")
	for _, id := range []string{hidden, uuid.NewString()} {
		_, err = f.management.SaveLaunchpadPreferences(f.operator, 1, []string{id}, []string{})
		require.Error(t, err)
		_, err = f.management.RecordLaunchpadView(f.operator, id)
		require.Error(t, err)
	}
	require.NoError(t, SaveBusinessRole(f.admin, repo.BusinessRole{Key: "planner", Name: "Planner", Revision: 1}))
	page, err = f.management.Launchpad(f.operator)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Equal(t, []string{public}, page.Preferences.OrderedAppIDs)
	require.Empty(t, page.Preferences.PinnedAppIDs)
	encoded, err := json.Marshal(page)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), restricted)
	require.NotContains(t, string(encoded), hidden)
	_, err = f.management.RecordLaunchpadView(f.operator, restricted)
	require.Error(t, err)
	// Trashing is independently filtered even if the runtime route still exists.
	require.NoError(t, f.store.UnsDB().Exec("UPDATE uns_meta SET deleted_at=1 WHERE id=?", public).Error)
	page, err = f.management.Launchpad(f.operator)
	require.NoError(t, err)
	require.Empty(t, page.Items)
	require.Empty(t, page.Preferences.OrderedAppIDs)
	require.NoError(t, f.store.UnsDB().Exec("UPDATE uns_meta SET deleted_at=0 WHERE id=?", public).Error)
	f.management.runtime.states[public].route.Store(nil)
	page, err = f.management.Launchpad(f.operator)
	require.NoError(t, err)
	require.Empty(t, page.Items)
	_, err = f.management.RecordLaunchpadView(f.operator, public)
	require.Error(t, err)
	// No local-write fallback may authorize a removed workspace member.
	require.NoError(t, f.store.DB().Exec("UPDATE sys_workspace_user SET deleted_time=1 WHERE user_id=11").Error)
	_, err = f.management.Launchpad(f.operator)
	require.Error(t, err)
	_, err = f.management.SaveLaunchpadPreferences(f.operator, 1, []string{}, []string{})
	require.Error(t, err)
	_, err = f.management.RecordLaunchpadView(f.operator, public)
	require.Error(t, err)
}

func TestNativeLaunchpadValidationConcurrencyAndPermission(t *testing.T) {
	f := newLaunchpadFixture(t)
	id := f.app(t, "Concurrent")
	for _, ids := range [][]string{nil, {"42"}, {"named-app"}, {strings.ReplaceAll(id, "-", "")}, {uuid.Nil.String()}, {id, id}, make([]string, MaxLaunchpadAppIDs+1)} {
		_, err := f.management.SaveLaunchpadPreferences(f.operator, 0, ids, []string{})
		require.Error(t, err)
		_, err = f.management.SaveLaunchpadPreferences(f.operator, 0, []string{}, ids)
		require.Error(t, err)
	}
	for _, revision := range []int64{-1, math.MaxInt64} {
		_, err := f.management.SaveLaunchpadPreferences(f.operator, revision, []string{}, []string{})
		require.Error(t, err)
	}
	_, err := f.management.RecordLaunchpadView(f.operator, "named-app")
	require.Error(t, err)
	// Parallel calls within one fixture are safe; tests themselves are never parallel.
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			_, err := f.management.SaveLaunchpadPreferences(f.operator, 0, []string{id}, []string{id})
			results <- err
		}()
	}
	a, b := <-results, <-results
	require.True(t, (a == nil && errors.Is(b, repo.ErrConflict)) || (b == nil && errors.Is(a, repo.ErrConflict)), "one CAS winner, got %v and %v", a, b)
	page, err := f.management.Launchpad(f.operator)
	require.NoError(t, err)
	require.EqualValues(t, 1, page.Preferences.Revision)
	_, err = f.management.SaveLaunchpadPreferences(f.operator, 1, []string{}, []string{})
	require.NoError(t, err)
	page, err = f.management.Launchpad(f.operator)
	require.NoError(t, err)
	require.Equal(t, []string{}, page.Preferences.OrderedAppIDs)
	require.False(t, page.Items[0]["isPinned"].(bool))
	actor, _ := contextx.SubjectFrom(f.operator)
	require.Equal(t, map[string]struct{}{"launchpad.view": {}}, actor.ResourceKeys)
	evaluator := permission.New(f.operator)
	for _, entry := range []struct{ method, path string }{{"GET", "/api/core/app-runtime/launchpad"}, {"PUT", "/api/core/app-runtime/launchpad/preferences"}, {"POST", "/api/core/app-runtime/launchpad/apps/" + id + "/view"}} {
		allowed, key, err := evaluator.Allow(f.operator, actor, "api", entry.method, entry.path)
		require.NoError(t, err)
		require.True(t, allowed)
		require.Equal(t, "launchpad.view", key)
		denied := actor
		denied.ResourceKeys = map[string]struct{}{}
		allowed, _, err = evaluator.Allow(f.operator, denied, "api", entry.method, entry.path)
		require.NoError(t, err)
		require.False(t, allowed)
	}
	allowed, _, err := evaluator.Allow(f.operator, actor, "api", "POST", "/api/core/app-runtime/install")
	require.NoError(t, err)
	require.False(t, allowed)
	for _, change := range []func(*contextx.Subject){func(s *contextx.Subject) { s.AuthType = "apikey" }, func(s *contextx.Subject) { s.MCPRestricted = true }, func(s *contextx.Subject) { s.ResourceKeys = nil }} {
		denied := actor
		change(&denied)
		ctx := contextx.WithSubject(context.Background(), denied)
		_, err = f.management.Launchpad(ctx)
		require.Error(t, err)
		_, err = f.management.SaveLaunchpadPreferences(ctx, 2, []string{}, []string{})
		require.Error(t, err)
		_, err = f.management.RecordLaunchpadView(ctx, id)
		require.Error(t, err)
	}
	// Disabled users are not active workspace members even with stale session keys.
	require.NoError(t, f.store.DB().Exec("UPDATE sys_user_info SET status=0 WHERE user_id=11").Error)
	_, err = f.management.Launchpad(f.operator)
	require.Error(t, err)
}
