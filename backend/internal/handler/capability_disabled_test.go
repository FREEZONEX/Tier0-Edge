package handler_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"backend/internal/handler/core/app"
	"backend/internal/handler/core/audit"
	"backend/internal/handler/core/launchpad"
	"backend/internal/handler/core/nativeapp"
	"backend/internal/handler/core/project"
	openapi "backend/internal/handler/openapi/v1/launchpad"

	"github.com/stretchr/testify/require"
)

// These shared routes must stay closed even if called after authentication.
func TestEdgeDisabledHandlersDenyAccess(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		handler      http.HandlerFunc
	}{
		{http.MethodPost, "/api/core/audit-logs/export", audit.AuditLogExportHandler(nil)},
		{http.MethodGet, "/api/core/apps", app.ContainerAppListHandler(nil)},
		{http.MethodPost, "/api/core/projects", project.ProjectCreateHandler(nil)},
		{http.MethodGet, "/api/core/launchpad/projects", launchpad.LaunchpadProjectListHandler(nil)},
		{http.MethodGet, "/api/core/app-runtime/launchpad", nativeapp.NativeAppLaunchpadHandler(nil)},
		{http.MethodPost, "/openapi/v1/launchpad/example/getMembers", openapi.OpenapiLaunchpadGetMembersHandler(nil)},
	} {
		w := httptest.NewRecorder()
		tc.handler(w, httptest.NewRequest(tc.method, tc.path, nil))
		require.Equal(t, http.StatusForbidden, w.Code, tc.path)
		require.Contains(t, w.Body.String(), "PRODUCT_CAPABILITY_DISABLED")
	}
}
