package httpx

import (
	"net"
	"net/http"
	"net/url"
	"strings"
)

// CheckBrowserSessionOrigin protects ambient browser credentials. SameSite
// alone does not isolate an App on another port or sibling hostname.
// Explicit bearer clients do not rely on ambient cookies. Legacy nonbrowser
// clients with neither Origin nor Fetch Metadata keep their existing contract.
func CheckBrowserSessionOrigin(r *http.Request) error {
	fields := strings.Fields(r.Header.Get("Authorization"))
	if len(fields) == 2 && strings.EqualFold(fields[0], "Bearer") {
		return nil
	}
	return CheckBrowserOrigin(r)
}

// Cookie-issuing and unauthenticated cleanup handlers cannot use the Bearer
// exemption: an unverified Authorization header must not grant that privilege.
func CheckBrowserOrigin(r *http.Request) error {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return nil
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		site := r.Header.Get("Sec-Fetch-Site")
		if site == "" || site == "same-origin" {
			return nil
		}
		return NewHTTPError(http.StatusForbidden, "cross-origin browser request is forbidden")
	}
	scheme, host, ok := AuthorityFrom(r.Context())
	if !ok {
		scheme, host = ForwardedProto(r, false), r.Host
	}
	want, validWant := canonicalBrowserOrigin(scheme + "://" + host)
	got, validGot := canonicalBrowserOrigin(origin)
	if !validWant || !validGot || want != got {
		return NewHTTPError(http.StatusForbidden, "cross-origin browser request is forbidden")
	}
	return nil
}

func canonicalBrowserOrigin(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Hostname() == "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "https" && u.Scheme != "http") {
		return "", false
	}
	port := u.Port()
	if port == "" {
		if u.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	return u.Scheme + "://" + net.JoinHostPort(strings.ToLower(u.Hostname()), port), true
}

// This exception only permits idempotent local cleanup. It never grants an
// identity or access to another protected route; origin checks still apply.
func IsBrowserLogout(r *http.Request) bool {
	return r.Method == http.MethodPost && r.URL.Path == "/api/core/auth/logout"
}
