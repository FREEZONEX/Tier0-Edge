package permission_test

import (
	"net/http"
	"testing"

	"backend/internal/contextx"
	"backend/internal/permission"
	"backend/internal/testkit"
	"github.com/stretchr/testify/require"
)

func TestNotificationDirectoryAccess(t *testing.T) {
	t.Setenv("TIER0_RUNTIME_MODE", "native")
	testkit.NewTestDB(t)
	evaluator := permission.New(t.Context())
	const directory = "/api/core/notify/recipient-options"
	for _, tc := range []struct {
		path, auth, resource string
		restricted, want     bool
	}{
		{directory, "session", "uns.stream.manage", false, true},
		{directory, "session", "uns.stream", false, false},
		{directory, "session", "uns.stream.manage", true, false},
		{directory, "apikey", "uns.stream.manage", false, false},
		{"/api/core/notify/notification/list", "session", "uns.stream.manage", false, false},
	} {
		subject := contextx.Subject{UserID: 1, AuthType: tc.auth, ResourceKeys: map[string]struct{}{tc.resource: {}}, MCPRestricted: tc.restricted}
		ok, _, err := evaluator.Allow(t.Context(), subject, "api", http.MethodGet, tc.path)
		require.NoError(t, err)
		require.Equal(t, tc.want, ok, "%+v", tc)
	}
}
