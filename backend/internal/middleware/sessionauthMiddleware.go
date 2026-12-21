// Code scaffolded by goctl. Safe to edit.
// goctl 1.9.2-1

package middleware

import (
	"net/http"

	"backend/internal/contextx"
	"backend/internal/domain/audit"
	authdomain "backend/internal/domain/auth"
	respx "backend/internal/httpx"
)

type SessionAuthMiddleware struct {
	auth  *authdomain.Service
	audit *audit.Service
}

func NewSessionAuthMiddleware(auth *authdomain.Service, auditSvc *audit.Service) *SessionAuthMiddleware {
	return &SessionAuthMiddleware{auth: auth, audit: auditSvc}
}

func (m *SessionAuthMiddleware) Handle(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := respx.CheckBrowserSessionOrigin(r); err != nil {
			respx.WriteError(w, err)
			return
		}
		subject, err := m.auth.AuthenticateRequest(r)
		if err != nil {
			if respx.IsBrowserLogout(r) && authdomain.IsUnauthorized(err) {
				if originErr := respx.CheckBrowserOrigin(r); originErr != nil {
					respx.WriteError(w, originErr)
					return
				}
				// Invalid/expired sessions must still reach server-owned cookie
				// cleanup. The handler only revokes verifiable credentials.
				next(w, r)
				return
			}
			if !authdomain.IsUnauthorized(err) {
				respx.WriteError(w, respx.NewHTTPError(http.StatusServiceUnavailable, "session validation is unavailable"))
				return
			}
			if respx.WriteStreamRequestAuthError(w, r, "UNAUTHENTICATED") || respx.WriteUnsV2AuthError(w, r, "UNAUTHENTICATED") {
				return
			}
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		ctx := r.Context()
		if subject.AuthType == "session" && !respx.IsBrowserLogout(r) {
			watched, cancel, err := m.auth.WatchBrowserSession(r)
			if err != nil {
				status := http.StatusServiceUnavailable
				if authdomain.IsUnauthorized(err) {
					status = http.StatusUnauthorized
				}
				respx.WriteError(w, respx.NewHTTPError(status, "session is unavailable"))
				return
			}
			defer cancel()
			ctx = watched
		}
		ctx = contextx.WithSubject(ctx, subject)
		if m.audit != nil {
			m.audit.BindSubject(ctx, subject)
		}
		next(w, r.WithContext(ctx))
	}
}
