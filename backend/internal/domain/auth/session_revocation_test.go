package auth

// 注销撤销真实 JWT（含旧版无 jti），验证重启持久化、独立会话及存储故障拒绝。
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

func (s failedSessionStore) IsRevoked(context.Context, string) (bool, error) { return false, s.err }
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
