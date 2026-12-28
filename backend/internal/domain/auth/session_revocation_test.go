package auth

// 验证注销与改密对真实 JWT（含旧版无 jti）和长连接的影响、重启持久化及存储故障拒绝。
import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"backend/internal/repo"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
)

func TestSessionRevocationPersistsAndIsolatesCredentials(t *testing.T) {
	s, ctx := newTestAuth(t)
	first, err := s.Login(ctx, "tier0", "tier0")
	require.NoError(t, err)
	second, err := s.Login(ctx, "tier0", "tier0")
	require.NoError(t, err)
	require.NotEqual(t, first.Token, second.Token)
	request := func(raw string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "https://portal.test/api/core/auth/me", nil)
		r.Header.Set("Authorization", "Bearer "+raw)
		return r
	}
	_, err = s.AuthenticateRequest(request(first.Token))
	require.NoError(t, err)
	require.NoError(t, s.RevokeBrowserSession(request(first.Token)))
	require.NoError(t, s.RevokeBrowserSession(request(first.Token)), "logout is idempotent")
	_, err = s.AuthenticateRequest(request(first.Token))
	require.True(t, IsUnauthorized(err))
	for _, transport := range []string{"cookie", "query"} {
		r := request(first.Token)
		r.Header.Del("Authorization")
		if transport == "cookie" {
			r.AddCookie(&http.Cookie{Name: "edge_session", Value: first.Token})
		} else {
			query := r.URL.Query()
			query.Set("token", first.Token)
			r.URL.RawQuery = query.Encode()
		}
		_, err = s.AuthenticateRequest(r)
		require.True(t, IsUnauthorized(err), transport+" must not bypass revocation")
	}
	_, _, err = s.ValidateMiniEntrySession(ctx, first.Token)
	require.Error(t, err, "an App bridge must reject the revoked credential")
	_, err = s.AuthenticateRequest(request(second.Token))
	require.NoError(t, err, "another login remains usable")

	// Existing issued JWTs have no jti; digest-based revocation covers them too.
	legacy, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"uid": 1, "exp": time.Now().Add(time.Hour).Unix(),
	}).SignedString(s.jwtSecret)
	require.NoError(t, err)
	_, err = s.AuthenticateRequest(request(legacy))
	require.NoError(t, err)
	require.NoError(t, s.RevokeBrowserSession(request(legacy)))
	restarted := New(ctx, "test-jwt-secret")
	_, err = restarted.AuthenticateRequest(request(legacy))
	require.True(t, IsUnauthorized(err), "a new service instance must read durable revocation")
	var rows []repo.BrowserSessionRevocation
	require.NoError(t, repo.GetCommonConn(ctx).Find(&rows).Error)
	require.Len(t, rows, 2)
	for _, row := range rows {
		require.Len(t, row.TokenHash, 64)
		require.NotContains(t, row.TokenHash, ".", "raw JWTs are never stored")
	}

	_, key, err := s.apiKeys.CreateAPIKey(ctx, "logout-independent-key", 1, 1, "read_only", "external", "personal", []string{"uns.read"})
	require.NoError(t, err)
	_, err = restarted.AuthenticateAPIKey(ctx, key)
	require.NoError(t, err, "browser logout does not revoke API keys")
}

type failedSessionStore struct{ err error }

func (s failedSessionStore) IsRevoked(context.Context, string, int64, int64) (bool, error) {
	return false, s.err
}
func (s failedSessionStore) Revoke(context.Context, string, time.Time) error { return s.err }

func TestSessionRevocationStorageFailuresFailClosed(t *testing.T) {
	storageErr := errors.New("revocation storage unavailable")
	s := &Service{jwtSecret: []byte("test-secret"), sessions: failedSessionStore{storageErr}}
	raw, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"uid": 1, "exp": time.Now().Add(time.Hour).Unix(),
	}).SignedString(s.jwtSecret)
	require.NoError(t, err)
	r := httptest.NewRequest(http.MethodPost, "https://portal.test/api/core/auth/logout", nil)
	r.Header.Set("Authorization", "Bearer "+raw)
	_, err = s.AuthenticateRequest(r)
	require.ErrorIs(t, err, storageErr)
	require.ErrorIs(t, s.RevokeBrowserSession(r), storageErr)
	r.Header.Del("Authorization")
	r.AddCookie(&http.Cookie{Name: "edge_session", Value: "invalid"})
	require.NoError(t, s.RevokeBrowserSession(r), "invalid credentials need only local cleanup")
}

func TestSessionWatchObservesLocalAndPersistentRevocation(t *testing.T) {
	s, ctx := newTestAuth(t)
	first, err := s.Login(ctx, "tier0", "tier0")
	require.NoError(t, err)
	other, err := s.Login(ctx, "tier0", "tier0")
	require.NoError(t, err)
	request := func(raw string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "https://portal.test/events", nil)
		r.Header.Set("Authorization", "Bearer "+raw)
		return r
	}
	firstCtx, closeFirst, err := s.WatchBrowserSession(request(first.Token))
	require.NoError(t, err)
	defer closeFirst()
	otherCtx, closeOther, err := s.WatchBrowserSession(request(other.Token))
	require.NoError(t, err)
	defer closeOther()
	require.NoError(t, s.RevokeBrowserSession(request(first.Token)))
	select {
	case <-firstCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("local logout did not cancel the request")
	}
	require.NoError(t, otherCtx.Err())
	_, _, err = s.WatchBrowserSession(request(first.Token))
	require.True(t, IsUnauthorized(err), "registration after revocation cannot reopen a stream")
	// A separate service instance represents another process sharing the DB.
	peer := New(ctx, "test-jwt-secret")
	require.NoError(t, peer.RevokeBrowserSession(request(other.Token)))
	select {
	case <-otherCtx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("persistent revocation was not observed")
	}
}

func TestPasswordChangeRevokesPriorSessionsAndAppTokens(t *testing.T) {
	s, ctx := newTestAuth(t)
	admin, err := s.LoginNativeAdmin(ctx)
	require.NoError(t, err)
	legacy, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"uid": admin.User.ID, "exp": time.Now().Add(time.Hour).Unix(),
	}).SignedString(s.jwtSecret)
	require.NoError(t, err)
	request := func(raw string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/apps/test/", nil)
		r.AddCookie(&http.Cookie{Name: "edge_session", Value: raw})
		return r
	}
	hash := func(value string) string {
		raw, err := bcrypt.GenerateFromPassword([]byte(value), bcrypt.MinCost)
		require.NoError(t, err)
		return string(raw)
	}
	_, err = s.iam.CreateUser(ctx, repo.UserCreate{
		UserName: "other", Password: hash("other-password"), UserID: admin.User.ID, RoleID: 2, Status: 1,
	})
	require.NoError(t, err)
	other, err := s.Login(ctx, "other", "other-password")
	require.NoError(t, err)
	_, key, err := s.apiKeys.CreateAPIKey(ctx, "independent-key", 1, 1, "read_only", "external", "personal", []string{"uns.read"})
	require.NoError(t, err)
	oauth, _, err := s.oauth.CreateOAuthAccessToken(ctx, "oc_test", admin.User.ID, "openid", 3600)
	require.NoError(t, err)

	peer := New(ctx, "test-jwt-secret")
	subject, err := peer.AuthenticateRequest(request(oauth))
	require.NoError(t, err)
	require.Equal(t, "oauth", subject.AuthType)
	_, err = peer.AuthenticateRequest(request(legacy))
	require.NoError(t, err, "a restart alone must not revoke a legacy login")
	stream, closeStream, err := peer.WatchBrowserSession(request(admin.Token))
	require.NoError(t, err)
	defer closeStream()
	otherStream, closeOther, err := peer.WatchBrowserSession(request(other.Token))
	require.NoError(t, err)
	defer closeOther()

	require.NoError(t, s.iam.ChangeUserPassword(ctx, admin.User, hash("new-password")))
	_, err = s.loginUser(ctx, admin.User, false)
	require.True(t, IsUnauthorized(err), "an in-flight login with a stale user must not obtain the new version")
	fresh, err := s.Login(ctx, admin.User.UserName, "new-password")
	require.NoError(t, err)
	restarted := New(ctx, "test-jwt-secret")
	for _, raw := range []string{legacy, admin.Token} {
		_, err := restarted.AuthenticateRequest(request(raw))
		require.True(t, IsUnauthorized(err))
		_, _, err = restarted.ValidateMiniEntrySession(ctx, raw)
		require.Error(t, err)
		_, _, err = restarted.WatchBrowserSession(request(raw))
		require.True(t, IsUnauthorized(err))
	}
	_, err = restarted.AuthenticateRequest(request(fresh.Token))
	require.NoError(t, err, "immediate login after reset must survive restart")
	_, err = restarted.AuthenticateRequest(request(other.Token))
	require.NoError(t, err)
	_, err = restarted.AuthenticateAPIKey(ctx, key)
	require.NoError(t, err)
	_, err = restarted.AuthenticateRequest(request(oauth))
	require.True(t, IsUnauthorized(err), "App OAuth access must not survive a password change")
	select {
	case <-stream.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the existing App connection survived the password change")
	}
	require.NoError(t, otherStream.Err())

	require.ErrorIs(t, s.iam.ChangeUserPassword(ctx, admin.User, hash("stale-change")), repo.ErrNotFound)
	require.NoError(t, s.iam.ChangeUserPassword(ctx, fresh.User, hash("next-password")))
	_, err = restarted.AuthenticateRequest(request(fresh.Token))
	require.True(t, IsUnauthorized(err), "a second reset must replace the password version")
	fresh, err = restarted.LoginNativeAdmin(ctx)
	require.NoError(t, err)
	_, err = s.AuthenticateRequest(request(fresh.Token))
	require.NoError(t, err)

	// A reset through user management invalidates only the target account.
	require.NoError(t, s.iam.ResetUserPassword(ctx, other.User.ID, hash("other-reset"), admin.User.ID))
	_, err = restarted.AuthenticateRequest(request(other.Token))
	require.True(t, IsUnauthorized(err))
	_, err = restarted.Login(ctx, "other", "other-reset")
	require.NoError(t, err)
	_, err = restarted.AuthenticateRequest(request(fresh.Token))
	require.NoError(t, err)
	require.ErrorIs(t, s.iam.ResetUserPassword(ctx, admin.User.ID, hash("blocked-reset"), admin.User.ID), repo.ErrSystemReadonly)
}

func TestPasswordChangeRollsBackWhenRevocationFails(t *testing.T) {
	s, ctx := newTestAuth(t)
	login, err := s.LoginNativeAdmin(ctx)
	require.NoError(t, err)
	db := repo.GetCommonConn(ctx)
	access, _, err := s.oauth.CreateOAuthAccessToken(ctx, "oc_test", login.User.ID, "openid", 3600)
	require.NoError(t, err)
	require.NoError(t, db.Exec("ALTER TABLE sys_browser_session_revocation ADD CONSTRAINT reject_writes CHECK (FALSE) NOT VALID").Error)
	hash, err := bcrypt.GenerateFromPassword([]byte("uncommitted-password"), bcrypt.MinCost)
	require.NoError(t, err)
	require.Error(t, s.iam.ChangeUserPassword(ctx, login.User, string(hash)))
	current, err := s.iam.GetUserByID(ctx, login.User.ID)
	require.NoError(t, err)
	require.True(t, current.Password == login.User.Password, "the password must roll back with the failed revocation")
	_, _, err = s.ValidateMiniEntrySession(ctx, login.Token)
	require.NoError(t, err)
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.Header.Set("Authorization", "Bearer "+access)
	_, err = s.AuthenticateRequest(request)
	require.NoError(t, err, "a rolled-back password change must not revoke App OAuth")
}
