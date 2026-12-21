package middleware_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"backend/internal/contextx"
	"backend/internal/domain/audit"
	"backend/internal/domain/sourcestream"
	handler "backend/internal/handler/core/sourcestream"
	"backend/internal/middleware"
	"backend/internal/svc/svctest"
	"github.com/stretchr/testify/require"
	"github.com/zeromicro/go-zero/rest/pathvar"
)

func TestStreamTraceRequiresStreamRead(t *testing.T) {
	service := svctest.NewTestServiceContext(t)
	service.App.SourceStream = sourcestream.New(nil, nil, "")
	gate := middleware.NewPermissionMiddleware(service.App.Permission).Handle(handler.StreamTraceReadHandler(service))
	for _, tc := range []struct {
		resource string
		status   int
	}{{"", http.StatusUnauthorized}, {"uns.source", http.StatusForbidden}, {"uns.stream", http.StatusBadRequest}} {
		// Only the authorized request may reach trace cursor validation.
		req := httptest.NewRequest(http.MethodPost, "/api/core/uns/streams/42/trace/read", strings.NewReader(`{"cursor":"!"}`))
		req = pathvar.WithVars(req, map[string]string{"streamId": "42"})
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(service.App.Audit.WithState(req.Context()))
		if tc.resource != "" {
			subject := contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{tc.resource: {}}}
			req = req.WithContext(contextx.WithSubject(req.Context(), subject))
		}
		response := httptest.NewRecorder()
		gate(response, req)
		require.Equal(t, tc.status, response.Code)
		require.Equal(t, tc.resource == "uns.stream", audit.StateFromContext(req.Context()).Suppressed)
	}
}
