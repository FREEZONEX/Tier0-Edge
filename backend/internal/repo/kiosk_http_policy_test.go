package repo_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"backend/internal/config"
	"backend/internal/repo"
	"backend/internal/testkit"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestKioskHTTPPolicyMigrationAndRelease(t *testing.T) {
	store, dsn := testkit.NewTestDB(t)
	ctx := t.Context()
	db := store.CommonDB()
	// Start with a paired HTTPS display on the preceding schema.
	require.NoError(t, db.Exec(`
		DROP TABLE public.native_app_kiosk_http_policy;
		DELETE FROM public.sys_schema_migration
		WHERE scope='common' AND version='3.0.0' AND sequence=61 AND name='native_app_kiosk_http_policy'`).Error)
	g := kioskFixture(t, store)
	r := repo.NewKioskRepo(store)
	require.NoError(t, r.Create(ctx, g))
	require.NoError(t, store.Migrate(ctx))
	check := func(app, release string, want repo.KioskHTTPPolicy) {
		t.Helper()
		got, err := r.HTTPPolicy(ctx, app, release)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	closed := repo.KioskHTTPPolicy{CIDRs: []string{}}
	check(g.AppID, g.ReleaseID, closed)
	initial, err := r.HTTPPolicy(ctx, g.AppID, g.ReleaseID)
	require.NoError(t, err)
	wire, err := json.Marshal(initial)
	require.NoError(t, err)
	require.JSONEq(t, `{"enabled":false,"cidrs":[],"revision":0}`, string(wire))
	enabled := repo.KioskHTTPPolicy{Enabled: true, CIDRs: []string{"10.20.0.0/16", "192.168.0.0/24"}}
	require.ErrorIs(t, r.SetHTTPPolicy(ctx, g.AppID, "wrong", enabled, 1, g.CreatedAt), repo.ErrConflict)
	require.NoError(t, r.SetHTTPPolicy(ctx, g.AppID, g.ReleaseID, enabled, 1, g.CreatedAt))
	enabled.Revision = 1
	reopened, err := repo.Open(ctx, config.DatabaseConf{UnsDbUrl: dsn})
	require.NoError(t, err)
	t.Cleanup(reopened.Close)
	require.NoError(t, reopened.Migrate(ctx))
	r = repo.NewKioskRepo(reopened)
	check(g.AppID, g.ReleaseID, enabled)
	other := kioskFixture(t, store)
	check(other.AppID, other.ReleaseID, closed)
	old, err := r.Get(ctx, g.ID)
	require.NoError(t, err)
	require.Equal(t, g, old)

	apps := repo.NewAppInstallationRepo(store)
	_, err = apps.Begin(ctx, g.AppID, "failed")
	require.NoError(t, err)
	require.NoError(t, apps.Fail(ctx, g.AppID, "failed", "no candidate"))
	check(g.AppID, g.ReleaseID, enabled)
	row, err := apps.Begin(ctx, g.AppID, "replace")
	require.NoError(t, err)
	next := uuid.NewString()
	require.NoError(t, apps.Commit(ctx, g.AppID, "replace", row.Revision, next, row.Manifest, "new", "Monitor", "2"))
	check(g.AppID, g.ReleaseID, closed)
	check(g.AppID, next, closed)
	require.ErrorIs(t, r.SetHTTPPolicy(ctx, g.AppID, g.ReleaseID, enabled, 1, g.CreatedAt), repo.ErrConflict)
	require.ErrorIs(t, r.SetHTTPPolicy(ctx, g.AppID, next, enabled, 1, g.CreatedAt), repo.ErrConflict)
	enabled.Revision = 0
	require.NoError(t, r.SetHTTPPolicy(ctx, g.AppID, next, enabled, 1, g.CreatedAt))
	enabled.Revision = 1
	check(g.AppID, next, enabled)
	require.NoError(t, apps.Uninstall(ctx, g.AppID))
	check(g.AppID, next, closed)
	require.ErrorIs(t, r.SetHTTPPolicy(ctx, g.AppID, next, enabled, 1, g.CreatedAt), repo.ErrConflict)
	require.NoError(t, db.Where("app_id=?", g.AppID).Delete(&repo.AppInstallation{}).Error)
	var count int64
	require.NoError(t, db.Table("native_app_kiosk_http_policy").Where("app_id=?", g.AppID).Count(&count).Error)
	require.Zero(t, count)
}

func TestKioskHTTPPolicyPairingAndAudit(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := t.Context()
	g := kioskFixture(t, store)
	g.Origin = "http://wall.example"
	r := repo.NewKioskRepo(store)
	set := func(p repo.KioskHTTPPolicy) error {
		return r.SetHTTPPolicy(ctx, g.AppID, g.ReleaseID, p, 2, g.CreatedAt+p.Revision)
	}
	require.ErrorIs(t, r.CreateWithHTTPPolicy(ctx, g, 0), repo.ErrConflict)
	require.ErrorIs(t, set(repo.KioskHTTPPolicy{Enabled: true}), repo.ErrInvalidArgument)
	p := repo.KioskHTTPPolicy{Enabled: true, CIDRs: []string{"10.20.30.0/24"}}
	require.NoError(t, set(p))
	require.ErrorIs(t, set(p), repo.ErrConflict)
	require.ErrorIs(t, r.CreateWithHTTPPolicy(ctx, g, 0), repo.ErrConflict)
	require.NoError(t, r.CreateWithHTTPPolicy(ctx, g, 1))
	require.NoError(t, set(repo.KioskHTTPPolicy{Revision: 1}))
	require.ErrorIs(t, r.TouchWithHTTPPolicy(ctx, g, 1, g.CreatedAt+2), repo.ErrConflict)
	next := g
	next.ID, next.DeviceHash = uuid.NewString(), "next-http-device"
	require.ErrorIs(t, r.CreateWithHTTPPolicy(ctx, next, 2), repo.ErrConflict)
	require.NoError(t, r.RenewalFailed(ctx, g.ID, "network_denied", g.CreatedAt+2))
	loopback := next
	loopback.ID, loopback.DeviceHash, loopback.Origin = uuid.NewString(), "loopback", "http://127.0.0.1"
	require.NoError(t, r.Create(ctx, loopback))
	p.Revision = 2
	require.NoError(t, set(p))
	require.ErrorIs(t, r.CreateWithHTTPPolicy(ctx, next, 1), repo.ErrConflict)
	require.NoError(t, r.CreateWithHTTPPolicy(ctx, next, 3))
	require.ErrorIs(t, r.TouchWithHTTPPolicy(ctx, g, 1, g.CreatedAt+3), repo.ErrConflict)
	require.NoError(t, r.TouchWithHTTPPolicy(ctx, next, 3, g.CreatedAt+3))
	original, err := r.ByDevice(ctx, g.DeviceHash)
	require.NoError(t, err)
	require.Equal(t, g, original, "changing transport policy must not revoke or mutate a grant")

	audits := repo.NewAuditRepo(store)
	rows, count, err := audits.ListAuditLogs(ctx, repo.AuditLogFilter{ResType: "App", ResID: g.AppID, BusinessTypeCode: repo.AuditBizUpdate})
	require.NoError(t, err)
	require.EqualValues(t, 3, count)
	var change struct {
		Action, ReleaseID string
		Before, After     repo.KioskHTTPPolicy
	}
	require.NoError(t, json.Unmarshal([]byte(rows[0].DetailJSON), &change))
	require.Equal(t, "kiosk.httpPolicy", change.Action)
	require.Equal(t, g.ReleaseID, change.ReleaseID)
	require.EqualValues(t, 2, rows[0].UserID)
	require.Equal(t, repo.KioskHTTPPolicy{CIDRs: []string{}, Revision: 2}, change.Before)
	p.Revision = 3
	require.Equal(t, p, change.After)
	rows, count, err = audits.ListAuditLogs(ctx, repo.AuditLogFilter{ResType: "App", ResID: g.AppID, BusinessTypeCode: repo.AuditBizValidate})
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
	require.EqualValues(t, 403, rows[0].Code)
	require.Contains(t, rows[0].DetailJSON, "network_denied")
	require.NoError(t, store.CommonDB().Exec("ALTER TABLE sys_user_oper_log ADD CHECK (res_type <> 'App') NOT VALID").Error)
	require.Error(t, set(repo.KioskHTTPPolicy{Revision: 3}))
	after, err := r.HTTPPolicy(ctx, g.AppID, g.ReleaseID)
	require.NoError(t, err)
	require.Equal(t, p, after)
}

func TestKioskHTTPPolicyConcurrentApproval(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	db, r := store.CommonDB(), repo.NewKioskRepo(store)
	g := kioskFixture(t, store)
	g.Origin = "http://wall.example"
	start, done := make(chan struct{}), make(chan error, 2)
	for _, cidr := range []string{"10.20.30.0/24", "192.168.0.0/24"} {
		go func() {
			<-start
			p := repo.KioskHTTPPolicy{Enabled: true, CIDRs: []string{cidr}}
			done <- r.SetHTTPPolicy(ctx, g.AppID, g.ReleaseID, p, 1, g.CreatedAt)
		}()
	}
	close(start)
	require.ElementsMatch(t, []error{nil, repo.ErrConflict}, []error{<-done, <-done})
	// A gateway has checked revision 1. Start its approval before the
	// administrator's disable commits, while the old policy is still visible.
	writer := db.WithContext(ctx).Begin()
	require.NoError(t, writer.Error)
	defer writer.Rollback()
	var pid int
	require.NoError(t, writer.Raw("SELECT pg_backend_pid()").Scan(&pid).Error)
	require.NoError(t, repo.NewKioskRepo(writer).SetHTTPPolicy(ctx, g.AppID, g.ReleaseID,
		repo.KioskHTTPPolicy{Revision: 1}, 1, g.CreatedAt+1))
	go func() { done <- r.CreateWithHTTPPolicy(ctx, g, 1) }()
	require.Eventually(t, func() bool {
		var blocked bool
		err := db.WithContext(ctx).Raw(`SELECT EXISTS(SELECT 1 FROM pg_stat_activity
			WHERE datname=current_database() AND ?=ANY(pg_blocking_pids(pid)))`, pid).Scan(&blocked).Error
		return err == nil && blocked
	}, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, writer.Commit().Error)
	require.ErrorIs(t, <-done, repo.ErrConflict)
	_, err := r.Get(ctx, g.ID)
	require.ErrorIs(t, err, repo.ErrNotFound)
}
