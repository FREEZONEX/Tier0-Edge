package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

type browserSessionStore interface {
	IsRevoked(context.Context, string) (bool, error)
	Revoke(context.Context, string, time.Time) error
}

func sessionDigest(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func (s *Service) sessionRevoked(ctx context.Context, raw string) (bool, error) {
	if s.sessions == nil {
		return false, fmt.Errorf("browser session store is unavailable")
	}
	return s.sessions.IsRevoked(ctx, sessionDigest(raw))
}

// RevokeBrowserSession revokes this credential, including pre-upgrade JWTs.
// Missing, expired or malformed credentials still permit local cookie cleanup.
// A persistence failure must not be reported as a successful logout.
func (s *Service) RevokeBrowserSession(r *http.Request) error {
	raw := requestSessionToken(r)
	claims := jwt.MapClaims{}
	token, err := jwt.ParseWithClaims(raw, claims, func(_ *jwt.Token) (interface{}, error) {
		return s.jwtSecret, nil
	}, jwt.WithValidMethods([]string{"HS256"}), jwt.WithExpirationRequired())
	if err != nil || !token.Valid {
		return nil
	}
	expires, err := claims.GetExpirationTime()
	if err != nil || expires == nil {
		return nil
	}
	if s.sessions == nil {
		return fmt.Errorf("browser session store is unavailable")
	}
	hash := sessionDigest(raw)
	if err := s.sessions.Revoke(r.Context(), hash, expires.Time); err != nil {
		return err
	}
	s.watchMu.Lock()
	for _, cancel := range s.watches[hash] {
		cancel()
	}
	s.watchMu.Unlock()
	return nil
}

// WatchBrowserSession binds in-flight requests and upgraded App connections to
// the credential. Local logout cancels immediately; persistent checks also
// periodically observe revocation committed by another Backend process.
func (s *Service) WatchBrowserSession(r *http.Request) (context.Context, context.CancelFunc, error) {
	raw, expires, ok := s.BrowserSession(r)
	if !ok {
		return nil, nil, errUnauthorized
	}
	hash := sessionDigest(raw)
	ctx, cancel := context.WithCancel(r.Context())
	s.watchMu.Lock()
	if s.watches == nil {
		s.watches = make(map[string]map[uint64]context.CancelFunc)
	}
	if s.watches[hash] == nil {
		s.watches[hash] = make(map[uint64]context.CancelFunc)
	}
	s.nextWatch++
	id := s.nextWatch
	s.watches[hash][id] = cancel
	s.watchMu.Unlock()
	cleanup := func() {
		cancel()
		s.watchMu.Lock()
		delete(s.watches[hash], id)
		if len(s.watches[hash]) == 0 {
			delete(s.watches, hash)
		}
		s.watchMu.Unlock()
	}
	// Register before checking to close the validation/registration race.
	if revoked, err := s.sessionRevoked(ctx, raw); err != nil || revoked {
		cleanup()
		if err != nil {
			return nil, nil, err
		}
		return nil, nil, errUnauthorized
	}
	go func() {
		defer cleanup()
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		expiry := time.NewTimer(time.Until(expires))
		defer expiry.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-expiry.C:
				return
			case <-ticker.C:
				checkCtx, stopCheck := context.WithTimeout(ctx, 2*time.Second)
				revoked, err := s.sessionRevoked(checkCtx, raw)
				stopCheck()
				if err != nil || revoked {
					return
				}
			}
		}
	}()
	return ctx, cleanup, nil
}
