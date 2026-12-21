package platform

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	auditdomain "backend/internal/domain/audit"
	"github.com/stretchr/testify/require"
)

func TestWhoamiLogicErrorUsesCrossEditionCore(t *testing.T) {
	for _, test := range []struct {
		status int
		code   string
	}{{401, "UNAUTHENTICATED"}, {403, "FORBIDDEN"}, {500, "INTERNAL_ERROR"}} {
		response := httptest.NewRecorder()
		request := httptest.NewRequest("POST", "/openapi/v2/auth/whoami", nil)
		WriteError(response, request, &apiError{test.status, test.code, "safe reason", ""})
		require.Equal(t, test.status, response.Code)
		var body map[string]any
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
		wire := body["error"].(map[string]any)
		require.Equal(t, test.code, wire["code"])
		require.Equal(t, "safe reason", wire["reason"])
		require.Equal(t, "notStarted", wire["execution"])
		require.Equal(t, test.status >= 500, wire["retry"].(map[string]any)["safe"])
		require.Equal(t, test.status >= 500, wire["retryable"])
	}
}

func TestPlatformAuditMeta(t *testing.T) {
	cases := []struct {
		operation string
		res       string
		biz       string
		ok        bool
	}{
		{"cloudFileUpload", auditdomain.ResTypeAsset, auditdomain.BizCreate, true},
		{"cloudMultipartComplete", auditdomain.ResTypeAsset, auditdomain.BizCreate, true},
		{"cloudFileDelete", auditdomain.ResTypeAsset, auditdomain.BizDelete, true},
		{"cloudFileDownload", auditdomain.ResTypeAsset, auditdomain.BizView, true},
		{"cloudMQTTAuthCreate", auditdomain.ResTypeMQTTAuth, auditdomain.BizCreate, true},
		{"cloudMQTTAuthDelete", auditdomain.ResTypeMQTTAuth, auditdomain.BizDelete, true},
		{"notificationSend", "", "", false},
		{"capabilitiesDiscover", "", "", false},
	}
	for _, c := range cases {
		t.Run(c.operation, func(t *testing.T) {
			res, biz, ok := platformAuditMeta(c.operation)
			require.Equal(t, c.ok, ok)
			require.Equal(t, c.res, res)
			require.Equal(t, c.biz, biz)
		})
	}
}

func TestPlatformAuditResult(t *testing.T) {
	id, name := platformAuditResult(map[string]any{"fileId": float64(12), "originalName": "a.txt"})
	require.EqualValues(t, 12, id)
	require.Equal(t, "a.txt", name)

	id, name = platformAuditResult(map[string]any{"id": json.Number("13"), "name": "asset"})
	require.EqualValues(t, 13, id)
	require.Equal(t, "asset", name)

	id, name = platformAuditResult(nil)
	require.Zero(t, id)
	require.Empty(t, name)
}
