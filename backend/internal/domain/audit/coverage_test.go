package audit

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func auditRequest(t *testing.T, method, path string, payload map[string]any) *http.Request {
	t.Helper()
	svc := &Service{}
	r := httptest.NewRequest(method, path, nil)
	r = r.WithContext(svc.WithState(r.Context()))
	if payload != nil {
		svc.BindRequestPayload(r.Context(), payload)
	}
	return r
}

func TestShouldAutoAuditOpenAPIManagement(t *testing.T) {
	cases := []struct {
		name   string
		method string
		path   string
		want   bool
	}{
		{"v1 source create", http.MethodPost, "/openapi/v1/uns/sources/create", true},
		{"v1 source list", http.MethodPost, "/openapi/v1/uns/sources/list", false},
		{"v1 stream deploy", http.MethodPost, "/openapi/v1/uns/streams/9/deploy", true},
		{"v1 stream validate", http.MethodPost, "/openapi/v1/uns/streams/validate", false},
		{"v2 source document create", http.MethodPost, "/openapi/v2/uns/sources/documents/create", true},
		{"v2 stream publish", http.MethodPost, "/openapi/v2/uns/streams/publish", true},
		{"v2 records transact", http.MethodPost, "/openapi/v2/uns/records:transact", true},
		{"v2 records find", http.MethodPost, "/openapi/v2/uns/collections/c1/records-find", false},
		{"v2 samples append", http.MethodPost, "/openapi/v2/uns/collections/c1/records/r1/samples", false},
		{"v2 samples delete", http.MethodPost, "/openapi/v2/uns/collections/c1/samples:delete", false},
		{"v2 source preview", http.MethodPost, "/openapi/v2/uns/sources/resources/preview", false},
		{"v2 fleet rollout create", http.MethodPost, "/openapi/v2/fleet/rollouts/create", false},
		{"v2 fleet rollout list", http.MethodPost, "/openapi/v2/fleet/rollouts/list", false},
		{"v2 platform asset upload", http.MethodPost, "/openapi/v2/platform/assets/upload", true},
		{"v2 platform file download", http.MethodPost, "/openapi/v2/platform/files/downloads/create", true},
		{"v2 platform mqtt auth create", http.MethodPost, "/openapi/v2/platform/mqtt-auth/create", true},
		{"v2 stream request invoke", http.MethodPost, "/openapi/v2/stream-requests/r1/invoke", true},
		{"v2 stream request describe", http.MethodPost, "/openapi/v2/stream-requests/r1/describe", false},
		{"v2 capabilities discover", http.MethodPost, "/openapi/v2/platform/capabilities/discover", false},
		{"openapi get never audited", http.MethodGet, "/openapi/v2/uns/streams/1", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			require.Equal(t, c.want, shouldAutoAudit(auditRequest(t, c.method, c.path, nil)))
		})
	}
}

func TestAutoRecordOpenAPIClassification(t *testing.T) {
	cases := []struct {
		name      string
		path      string
		payload   map[string]any
		wantType  string
		wantBiz   string
		wantResID string
	}{
		{"source create", "/openapi/v2/uns/sources/documents/create", map[string]any{"sourceId": "src-1", "name": "PLC"}, ResTypeSource, BizCreate, "src-1"},
		{"source credential", "/openapi/v2/uns/sources/documents/credentials/update", map[string]any{"sourceId": "src-2"}, ResTypeSource, BizCredential, "src-2"},
		{"stream publish", "/openapi/v2/uns/streams/publish", map[string]any{"streamId": 42, "name": "line-1"}, ResTypeStream, BizPublish, "42"},
		{"stream deploy", "/openapi/v2/uns/streams/program/deploy", map[string]any{"streamId": 43}, ResTypeStream, BizDeploy, "43"},
		{"stream rollback", "/openapi/v2/uns/streams/program/rollback", map[string]any{"streamId": 44, "versionId": 3}, ResTypeStream, BizRollback, "44"},
		{"records transact", "/openapi/v2/uns/records:transact", map[string]any{"collectionId": "work-orders", "records": []any{}}, ResTypeUNS, BizTransact, "work-orders"},
		{"platform asset upload", "/openapi/v2/platform/assets/upload", map[string]any{"fileName": "a.txt"}, ResTypeAsset, BizCreate, ""},
		{"platform mqtt auth create", "/openapi/v2/platform/mqtt-auth/create", map[string]any{"name": "key"}, ResTypeMQTTAuth, BizCreate, ""},
		{"common api key create", "/api/core/common/api-keys", map[string]any{"name": "key"}, ResTypeAppKey, BizCreate, ""},
		{"stream request invoke", "/openapi/v2/stream-requests/req-1/invoke", map[string]any{"requestCode": "req-1"}, ResTypeStreamRequest, BizInvoke, "req-1"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := autoRecord(auditRequest(t, http.MethodPost, c.path, c.payload))
			require.NotNil(t, rec)
			require.Equal(t, c.wantType, rec.ResType)
			require.Equal(t, c.wantBiz, rec.BusinessType)
			require.Equal(t, c.wantResID, rec.ResID)
		})
	}
}

func TestAutoRecordCoreV2FleetIsExplicitOnly(t *testing.T) {
	// Fleet v2 由 fleetapi 显式记录真实动作/目标，自动审计必须跳过，避免重复。
	for _, path := range []string{
		"/api/core/v2/fleet/control-intents/confirm",
		"/api/core/v2/fleet/storage/save",
		"/openapi/v2/fleet/rollouts/create",
	} {
		require.False(t, shouldAutoAudit(auditRequest(t, http.MethodPost, path, nil)), path)
		require.Nil(t, autoRecord(auditRequest(t, http.MethodPost, path, nil)), path)
	}
}

func TestShouldAutoAuditMQTTAuthClients(t *testing.T) {
	require.True(t, shouldAutoAudit(auditRequest(t, http.MethodPost, "/api/core/mqtt/auth-clients/12/enable", nil)))
	require.True(t, shouldAutoAudit(auditRequest(t, http.MethodDelete, "/api/core/mqtt/auth-clients/12", nil)))
	require.False(t, shouldAutoAudit(auditRequest(t, http.MethodPost, "/api/core/mqtt/auth", nil)))
	require.False(t, shouldAutoAudit(auditRequest(t, http.MethodPost, "/api/core/mqtt/acl", nil)))
}

func TestAutoRecordCoreV2SourceAndStream(t *testing.T) {
	source := autoRecord(auditRequest(t, http.MethodPost, "/api/core/v2/sources", map[string]any{"name": "PLC"}))
	require.NotNil(t, source)
	require.Equal(t, ResTypeSource, source.ResType)
	require.Equal(t, BizCreate, source.BusinessType)

	stream := autoRecord(auditRequest(t, http.MethodPost, "/api/core/v2/streams/12/update", map[string]any{"name": "line"}))
	require.NotNil(t, stream)
	require.Equal(t, ResTypeStream, stream.ResType)
	require.Equal(t, BizUpdate, stream.BusinessType)
	require.Equal(t, "12", stream.ResID)

	rollback := autoRecord(auditRequest(t, http.MethodPost, "/api/core/uns/streams/12/versions/3/activate", nil))
	require.NotNil(t, rollback)
	require.Equal(t, ResTypeStream, rollback.ResType)
	require.Equal(t, BizRollback, rollback.BusinessType)
	require.Equal(t, "12", rollback.ResID)
}

func TestResponseResourceExtraction(t *testing.T) {
	require.Equal(t, "381594274476880", responseResourceID([]byte(`{"code":200,"data":{"id":381594274476880,"name":"Source A"}}`)))
	require.Equal(t, "Source A", responseResourceName([]byte(`{"code":200,"data":{"id":381594274476880,"name":"Source A"}}`)))
	require.Equal(t, "s-1", responseResourceID([]byte(`{"data":{"sourceId":"s-1"}}`)))
	require.Equal(t, "a.txt", responseResourceName([]byte(`{"data":{"originalName":"a.txt"}}`)))
	require.Equal(t, "1", responseResourceID([]byte(`{"data":{"group":{"groupId":1,"groupName":"QA"}}}`)))
	require.Equal(t, "QA", responseResourceName([]byte(`{"data":{"group":{"groupId":1,"groupName":"QA"}}}`)))
	require.Empty(t, responseResourceID([]byte(`<html>not json</html>`)))
	require.Empty(t, responseResourceID(nil))
}

func TestAutoRecordEditActionMapping(t *testing.T) {
	cases := []struct {
		path    string
		payload map[string]any
		biz     string
		id      string
	}{
		{"/api/core/uns/streams/12/mark", nil, BizMark, "12"},
		{"/api/core/uns/streams/12/unmark", nil, BizUnmark, "12"},
		{"/api/core/vision/tasks/7/start", nil, BizStart, "7"},
		{"/api/core/vision/tasks/7/stop", nil, BizStop, "7"},
		{"/api/core/apps/9/trash", nil, BizMoveToRecycleBin, "9"},
		{"/api/core/projects/1/apps/2/status", map[string]any{"status": "start"}, BizStart, "2"},
	}
	for _, c := range cases {
		t.Run(c.path, func(t *testing.T) {
			rec := autoRecord(auditRequest(t, http.MethodPost, c.path, c.payload))
			require.NotNil(t, rec)
			require.Equal(t, c.biz, rec.BusinessType)
			require.Equal(t, c.id, rec.ResID)
		})
	}
}
