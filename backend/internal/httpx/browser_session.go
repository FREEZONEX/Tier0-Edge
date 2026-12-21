package httpx

import (
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
)

const BrowserSessionCookie = "edge_session"

// BrowserSessionHint is a UI hint, never an authentication credential. The
// random value also scopes client-side reminders to one login session.
const BrowserSessionHint = "edge_session_hint"

func BrowserSessionSecure(r *http.Request, publicScheme string) bool {
	if strings.EqualFold(strings.TrimSpace(publicScheme), "https") {
		return true
	}
	if r == nil {
		return false
	}
	if r.TLS != nil {
		return true
	}
	scheme, _, ok := AuthorityFrom(r.Context())
	return ok && scheme == "https"
}

func SetBrowserSession(w http.ResponseWriter, token string, expires time.Time, secure bool) {
	writeBrowserSession(w, token, expires, secure, uuid.NewString())
}

// RefreshBrowserSession upgrades legacy readable cookies after the caller has
// validated the session. Preserve the hint so refresh does not reset UI state.
func RefreshBrowserSession(w http.ResponseWriter, r *http.Request, token string, expires time.Time, secure bool) {
	hint := uuid.NewString()
	if cookie, err := r.Cookie(BrowserSessionHint); err == nil {
		if _, err := uuid.Parse(cookie.Value); err == nil {
			hint = cookie.Value
		}
	}
	writeBrowserSession(w, token, expires, secure, hint)
}

func writeBrowserSession(w http.ResponseWriter, token string, expires time.Time, secure bool, hint string) {
	w.Header().Set("Cache-Control", "no-store")
	http.SetCookie(w, &http.Cookie{
		Name: BrowserSessionCookie, Value: token, Path: "/", Expires: expires,
		HttpOnly: true, Secure: secure, SameSite: http.SameSiteLaxMode,
	})
	http.SetCookie(w, &http.Cookie{
		Name: BrowserSessionHint, Value: hint, Path: "/", Expires: expires,
		Secure: secure, SameSite: http.SameSiteLaxMode,
	})
	// Retire the old readable credential rather than leaving it on HTTP requests.
	http.SetCookie(w, &http.Cookie{
		Name: "sys_community_token", Path: "/", Expires: time.Unix(1, 0), MaxAge: -1,
		HttpOnly: true, Secure: secure, SameSite: http.SameSiteLaxMode,
	})
}

func ClearBrowserSession(w http.ResponseWriter, secure bool) {
	w.Header().Set("Cache-Control", "no-store")
	for _, name := range []string{BrowserSessionCookie, BrowserSessionHint, "sys_community_token"} {
		http.SetCookie(w, &http.Cookie{
			Name: name, Path: "/", Expires: time.Unix(1, 0), MaxAge: -1,
			HttpOnly: name != BrowserSessionHint, Secure: secure, SameSite: http.SameSiteLaxMode,
		})
	}
}
