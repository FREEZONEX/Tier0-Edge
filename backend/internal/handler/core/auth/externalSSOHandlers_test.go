package auth

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"backend/internal/bootstrap"
	"backend/internal/config"
	domainauth "backend/internal/domain/auth"
	"backend/internal/svc"
	"github.com/stretchr/testify/require"
	"github.com/zeromicro/go-zero/rest/pathvar"
)

// The global switch gates every action. Only configured OIDC connection IDs enter the login flow.
func TestExternalSSOGatesAllEndpoints(t *testing.T) {
	c := &svc.ServiceContext{App: &bootstrap.App{Auth: &domainauth.Service{}, OIDC: domainauth.NewOIDCService(nil, nil, true, "https://portal.test")}}
	for _, tc := range []struct {
		enabled  bool
		provider string
	}{
		{false, "oidc_company"},
		{true, "microsoft"},
		{true, "unregistered"},
	} {
		c.Config.ExternalLogin = &config.ExternalLoginConf{Enabled: tc.enabled}
		for _, action := range []struct {
			method, path string
			handler      http.HandlerFunc
		}{
			{http.MethodGet, "start", ExternalSSOStartHandler(c)},
			{http.MethodGet, "callback", ExternalSSOCallbackHandler(c)},
			{http.MethodGet, "pending", ExternalSSOPendingHandler(c)},
			{http.MethodGet, "username-availability", ExternalSSOUsernameAvailabilityHandler(c)},
			{http.MethodPost, "complete", ExternalSSOCompleteHandler(c)},
			{http.MethodPost, "link", ExternalSSOLinkHandler(c)},
		} {
			r := httptest.NewRequest(action.method, "/api/core/auth/sso/"+tc.provider+"/"+action.path, nil)
			r = pathvar.WithVars(r, map[string]string{"provider": tc.provider})
			w := httptest.NewRecorder()
			action.handler(w, r)
			require.Equal(t, http.StatusNotFound, w.Code, "provider=%s action=%s enabled=%t", tc.provider, action.path, tc.enabled)
			require.Empty(t, w.Header().Get("Location"))
			require.Empty(t, w.Result().Cookies())
		}
	}
}

func TestMiniEntryOriginAndCacheHeaders(t *testing.T) {
	for _, origin := range []string{"", "http://customer.example", "https://other.example", "https://customer.example/path", "https://customer.example#fragment"} {
		request := httptest.NewRequest(http.MethodPost, "https://customer.example/api/core/auth/mini-entry-exchange", strings.NewReader(`{"ticket":"test"}`))
		request.Header.Set("Origin", origin)
		request.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		MiniEntryExchangeHandler(nil)(recorder, request)
		if recorder.Code != 403 || len(recorder.Result().Cookies()) != 0 {
			t.Fatalf("origin %q: status %d", origin, recorder.Code)
		}
	}
	request := httptest.NewRequest(http.MethodGet, "https://customer.example/api/core/auth/mini-entry", nil)
	recorder := httptest.NewRecorder()
	MiniEntryHandler(nil)(recorder, request)
	if recorder.Code != 200 || recorder.Header().Get("Cache-Control") != "no-store" || recorder.Header().Get("Referrer-Policy") != "no-referrer" || !strings.Contains(recorder.Header().Get("Content-Security-Policy"), "script-src 'nonce-") {
		t.Fatal("bridge response must not be cached or allow arbitrary script")
	}
	if !strings.Contains(recorder.Body.String(), "history.replaceState") {
		t.Fatal("bridge must clear fragment before exchange")
	}
}
