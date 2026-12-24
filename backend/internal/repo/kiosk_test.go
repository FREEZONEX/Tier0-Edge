package repo_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/testkit"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func kioskFixture(t *testing.T, store *repo.Store) repo.KioskGrant {
	t.Helper()
	g := repo.KioskGrant{ID: uuid.NewString(), Origin: "https://wall.example", DeviceHash: "digest-" + uuid.NewString(),
		AppID: uuid.NewString(), ReleaseID: uuid.NewString(), ViewKey: "line", ScopeHash: "approved-scope", Name: "产线看板",
		CreatedBy: 1, CreatedAt: 1800000000000}
	apps := repo.NewAppInstallationRepo(store)
	row, err := apps.Begin(t.Context(), g.AppID, "install")
	require.NoError(t, err)
	require.NoError(t, apps.Commit(t.Context(), g.AppID, "install", row.Revision, g.ReleaseID,
		json.RawMessage(`{"kiosk":{"schemaVersion":1,"views":[{"key":"line","entryPath":"/screen","readPaths":["/events"]}]}}`),
		"digest", "Monitor", "1"))
	return g
}

func TestKioskGrantMigration(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := t.Context()
	// Recreate the pre-upgrade schema with a declared view already installed.
	require.NoError(t, store.CommonDB().Exec(`
		DROP TABLE public.native_app_kiosk_grant;
		DELETE FROM public.sys_schema_migration
		WHERE scope='common' AND version='3.0.0' AND sequence=60 AND name='native_app_kiosk_grants'`).Error)
	g := kioskFixture(t, store)
	require.NoError(t, store.Migrate(ctx))
	grants := repo.NewKioskRepo(store)
	list, err := grants.List(ctx, g.AppID)
	require.NoError(t, err)
	require.Empty(t, list)
	require.NoError(t, grants.Create(ctx, g))
	require.NoError(t, store.Migrate(ctx))
	got, err := grants.Get(ctx, g.ID)
	require.NoError(t, err)
	require.Equal(t, g, got)
}

func TestKioskGrantLifecycle(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := t.Context()
	grants := repo.NewKioskRepo(store)
	g := kioskFixture(t, store)
	now := g.CreatedAt
	missingScope := g
	missingScope.ScopeHash = ""
	require.ErrorIs(t, grants.Create(ctx, missingScope), repo.ErrInvalidArgument)
	require.NoError(t, grants.Create(ctx, g))
	other := kioskFixture(t, store)
	require.NoError(t, grants.Create(ctx, other))
	second := g
	second.ID, second.DeviceHash = uuid.NewString(), "another-digest"
	second.CreatedAt, second.ExpiresAt = now+1, now+100
	require.NoError(t, grants.Create(ctx, second))
	got, err := repo.NewKioskRepo(ctx).ByDevice(ctx, g.DeviceHash)
	require.NoError(t, err)
	require.Equal(t, g, got)
	list, err := grants.List(ctx, g.AppID)
	require.NoError(t, err)
	require.Equal(t, []repo.KioskGrant{second, g}, list)
	raw, err := json.Marshal(list)
	require.NoError(t, err)
	require.NotContains(t, string(raw), g.DeviceHash)
	require.NotContains(t, string(raw), g.Origin)
	require.NotContains(t, string(raw), g.ScopeHash)
	require.Contains(t, string(raw), g.ViewKey)
	require.ErrorIs(t, grants.Revoke(ctx, other.AppID, g.ID, 2, now+2), repo.ErrNotFound)
	require.ErrorIs(t, grants.Revoke(ctx, g.AppID, g.ID, 2, 0), repo.ErrInvalidArgument)
	require.NoError(t, grants.Touch(ctx, g.ID, now+4))
	require.NoError(t, grants.Touch(ctx, g.ID, now+3))
	require.NoError(t, grants.Revoke(ctx, g.AppID, g.ID, 2, now+5))
	require.ErrorIs(t, grants.Revoke(ctx, g.AppID, g.ID, 2, now+6), repo.ErrNotFound)
	require.ErrorIs(t, grants.Touch(ctx, g.ID, now+4), repo.ErrNotFound)
	require.ErrorIs(t, grants.Touch(ctx, g.ID, now+6), repo.ErrNotFound)
	got, err = grants.Get(ctx, g.ID)
	require.NoError(t, err)
	require.Equal(t, now+4, got.LastSeenAt)
	require.Equal(t, now+5, got.RevokedAt)
	require.NoError(t, grants.Touch(ctx, second.ID, second.ExpiresAt-1))
	require.ErrorIs(t, grants.Touch(ctx, second.ID, second.ExpiresAt), repo.ErrNotFound)
	got, err = grants.ByDevice(ctx, second.DeviceHash)
	require.NoError(t, err)
	require.Equal(t, second.ExpiresAt-1, got.LastSeenAt)
	require.Zero(t, got.RevokedAt)
	require.NoError(t, grants.Touch(ctx, other.ID, now+100000000))

	// Reinstalling a release under the same App identity cannot inherit a grant.
	apps := repo.NewAppInstallationRepo(store)
	stale := other
	stale.ID, stale.DeviceHash = uuid.NewString(), "fresh-digest"
	row, err := apps.Begin(ctx, other.AppID, "update")
	require.NoError(t, err)
	require.NoError(t, apps.Commit(ctx, other.AppID, "update", row.Revision, "next", json.RawMessage(`{}`), "new", "Monitor", "2"))
	require.ErrorIs(t, grants.Create(ctx, stale), repo.ErrConflict)
	require.ErrorIs(t, grants.Touch(ctx, other.ID, now+100000001), repo.ErrNotFound)
	require.NoError(t, apps.Uninstall(ctx, other.AppID))
	stale.ReleaseID = "next"
	require.ErrorIs(t, grants.Create(ctx, stale), repo.ErrConflict)
	require.NoError(t, store.CommonDB().Where("app_id=?", other.AppID).Delete(&repo.AppInstallation{}).Error)
	_, err = grants.ByDevice(ctx, other.DeviceHash)
	require.ErrorIs(t, err, repo.ErrNotFound)
}

func TestKioskGrantConcurrentPairingAndAudit(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := t.Context()
	grants := repo.NewKioskRepo(store)
	g := kioskFixture(t, store)
	now := g.CreatedAt
	start, done := make(chan struct{}), make(chan error, 2)
	for range 2 {
		candidate := g
		candidate.ID = uuid.NewString()
		go func() {
			<-start
			done <- grants.Create(ctx, candidate)
		}()
	}
	close(start)
	require.ElementsMatch(t, []error{nil, repo.ErrDuplicate}, []error{<-done, <-done})
	winner, err := grants.ByDevice(ctx, g.DeviceHash)
	require.NoError(t, err)
	require.ErrorIs(t, grants.RenewalFailed(ctx, winner.ID, "unexpected: "+g.DeviceHash, now), repo.ErrInvalidArgument)
	require.NoError(t, grants.RenewalFailed(ctx, winner.ID, "unavailable", now+1))
	require.NoError(t, repo.NewKioskRepo(ctx).RenewalFailed(ctx, winner.ID, "unavailable", now+2))
	require.NoError(t, grants.Touch(ctx, winner.ID, now+3))
	require.NoError(t, grants.RenewalFailed(ctx, winner.ID, "unavailable", now+4))
	require.NoError(t, grants.Revoke(ctx, g.AppID, winner.ID, 2, now+5))
	require.ErrorIs(t, grants.Create(ctx, g), repo.ErrDuplicate)
	require.NoError(t, grants.RenewalFailed(ctx, winner.ID, "revoked", now+6))
	require.NoError(t, grants.RenewalFailed(ctx, winner.ID, "revoked", now+7))

	rows, count, err := repo.NewAuditRepo(store).ListAuditLogs(ctx, repo.AuditLogFilter{ResType: "App", ResID: g.AppID})
	require.NoError(t, err)
	require.EqualValues(t, 5, count)
	var actions []string
	for _, row := range rows {
		require.NotContains(t, row.DetailJSON, g.DeviceHash)
		require.NotContains(t, row.DetailJSON, g.Origin)
		var detail struct{ Action, GrantID, ScopeHash, Reason string }
		require.NoError(t, json.Unmarshal([]byte(row.DetailJSON), &detail))
		require.Equal(t, winner.ID, detail.GrantID)
		require.Equal(t, winner.ScopeHash, detail.ScopeHash)
		actions = append(actions, detail.Action+"/"+detail.Reason)
		switch detail.Action {
		case "kiosk.pair":
			require.Equal(t, g.CreatedBy, row.UserID)
		case "kiosk.revoke":
			require.EqualValues(t, 2, row.UserID)
		case "kiosk.renewalFailed":
			require.Zero(t, row.UserID)
			require.Equal(t, "failed", row.Result)
			if detail.Reason == "unavailable" {
				require.EqualValues(t, 503, row.Code)
			}
		}
	}
	require.ElementsMatch(t, []string{"kiosk.pair/", "kiosk.revoke/", "kiosk.renewalFailed/unavailable",
		"kiosk.renewalFailed/unavailable", "kiosk.renewalFailed/revoked"}, actions)
}

func TestKioskGrantAuditFailureRollsBack(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := t.Context()
	grants := repo.NewKioskRepo(store)
	g, second := kioskFixture(t, store), kioskFixture(t, store)
	require.NoError(t, grants.Create(ctx, g))
	// Simulate a failed audit write in this test's isolated database.
	require.NoError(t, store.CommonDB().Exec("ALTER TABLE sys_user_oper_log ADD CHECK (res_type <> 'App') NOT VALID").Error)
	require.Error(t, grants.Create(ctx, second))
	_, err := grants.Get(ctx, second.ID)
	require.ErrorIs(t, err, repo.ErrNotFound)
	require.Error(t, grants.Revoke(ctx, g.AppID, g.ID, 2, g.CreatedAt+1))
	current, err := grants.Get(ctx, g.ID)
	require.NoError(t, err)
	require.Zero(t, current.RevokedAt)
}

// Both requests start while their old rows are still visible. Prove they
// actually wait on the writer before committing its changes.
func TestKioskGrantConcurrentRevocationAndUninstall(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	db, grants := store.CommonDB(), repo.NewKioskRepo(store)
	paired, pending := kioskFixture(t, store), kioskFixture(t, store)
	require.NoError(t, grants.Create(ctx, paired))
	writer := db.WithContext(ctx).Begin()
	require.NoError(t, writer.Error)
	defer writer.Rollback()
	var pid int
	require.NoError(t, writer.Raw("SELECT pg_backend_pid()").Scan(&pid).Error)
	require.NoError(t, repo.NewKioskRepo(writer).Revoke(ctx, paired.AppID, paired.ID, 2, paired.CreatedAt+1))
	require.NoError(t, repo.NewAppInstallationRepo(writer).Uninstall(ctx, pending.AppID))

	renew, claim := make(chan error, 1), make(chan error, 1)
	go func() { renew <- grants.Touch(ctx, paired.ID, paired.CreatedAt+2) }()
	go func() { claim <- grants.Create(ctx, pending) }()
	require.Eventually(t, func() bool {
		var blocked int
		err := db.WithContext(ctx).Raw(`SELECT count(*) FROM pg_stat_activity
			WHERE datname=current_database() AND ?=ANY(pg_blocking_pids(pid))`, pid).Scan(&blocked).Error
		return err == nil && blocked == 2
	}, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, writer.Commit().Error)
	require.ErrorIs(t, <-renew, repo.ErrNotFound)
	require.ErrorIs(t, <-claim, repo.ErrConflict)
	current, err := grants.Get(ctx, paired.ID)
	require.NoError(t, err)
	require.Zero(t, current.LastSeenAt)
	_, err = grants.Get(ctx, pending.ID)
	require.ErrorIs(t, err, repo.ErrNotFound)
}
