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

func TestMiniEntryUnavailableOnEdge(t *testing.T) {
	for _, entry := range []struct {
		method, path string
		handler      http.HandlerFunc
	}{
		{http.MethodGet, "mini-entry", MiniEntryHandler(nil)},
		{http.MethodPost, "mini-entry-ticket", MiniEntryTicketHandler(nil)},
		{http.MethodPost, "mini-entry-exchange", MiniEntryExchangeHandler(nil)},
	} {
		request := httptest.NewRequest(entry.method, "https://customer.example/api/core/auth/"+entry.path, strings.NewReader(`{"ticket":"test"}`))
		request.Header.Set("Origin", "https://customer.example")
		request.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		entry.handler(recorder, request)
		require.Equal(t, http.StatusForbidden, recorder.Code)
		require.Empty(t, recorder.Result().Cookies())
		require.Empty(t, recorder.Header().Get("Location"))
		require.Contains(t, recorder.Body.String(), "PRODUCT_CAPABILITY_DISABLED")
	}
}
