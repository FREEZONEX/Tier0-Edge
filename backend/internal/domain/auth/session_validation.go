package auth

import (
	"context"
	"net/http"
	"time"

	"backend/internal/contextx"
	respx "backend/internal/httpx"
	"github.com/golang-jwt/jwt/v5"
)

// ValidateMiniEntrySession checks the browser JWT and its original expiry for shared session consumers.
func (s *Service) ValidateMiniEntrySession(ctx context.Context, token string) (contextx.Subject, time.Time, error) {
	claims := jwt.MapClaims{}
	parsed, err := jwt.ParseWithClaims(token, claims, func(_ *jwt.Token) (interface{}, error) { return s.jwtSecret, nil }, jwt.WithValidMethods([]string{"HS256"}), jwt.WithExpirationRequired())
	if err != nil || !parsed.Valid {
		return contextx.Subject{}, time.Time{}, respx.NewHTTPError(401, "invalid session")
	}
	expire, err := claims.GetExpirationTime()
	if err != nil || expire == nil {
		return contextx.Subject{}, time.Time{}, respx.NewHTTPError(401, "invalid session")
	}
	request, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://localhost/", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	subject, err := s.AuthenticateRequest(request)
	if err != nil || subject.AuthType != "session" {
		return contextx.Subject{}, time.Time{}, respx.NewHTTPError(401, "invalid session")
	}
	return subject, expire.Time, nil
}
