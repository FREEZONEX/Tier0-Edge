package unsv2

// 对公开 API 验证安全错误投影，未知文本不能伪装成结构化错误码。
import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"

	"backend/internal/contextx"
	"backend/internal/domain/sourcestream"
	"backend/internal/domain/unsmeta"
	"backend/internal/infra/edgesql"
	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	assert "github.com/stretchr/testify/require"
)

func TestCollectionStorageReplayUnverifiableFault(t *testing.T) {
	fault, ok := classify(fmt.Errorf("context: %w", unsmeta.ErrCollectionStorageReplayUnverifiable)).(*Fault)
	assert.True(t, ok)
	assert.Equal(t, "CONDITION_FAILED", fault.Code)
	assert.Equal(t, "COLLECTION_STORAGE_REPLAY_UNVERIFIABLE", fault.Reason)
	assert.False(t, fault.Retryable)
	assert.NotEmpty(t, fault.Repair)
}

func TestSourceHistorySharedLifecycleAndAuthority(t *testing.T) {
	nativeEdgeTestProduct(t)
	testkit.NewTestDB(t)
	service := New(unsmeta.New(), nil)
	manager := graphContext("uns.source.manage", "uns.delete")
	id := "98181"
	document := func(name string) json.RawMessage {
		return json.RawMessage(`{"schemaVersion":1,"name":"` + name + `","adapter":"mqtt","config":{"connection":{"endpoint":"mqtt://127.0.0.1:1883","runtimeLocation":"local"},"streams":{}}}`)
	}
	change := func(action string, revision int64, data json.RawMessage) {
		_, err := service.Apply(manager, Batch{Mode: "sync", Items: []Change{{OpID: "source", Action: action, Kind: "source", ID: Identity{ID: id}, ExpectedRevision: revision, Data: data}}})
		assert.NoError(t, err)
	}
	change("meta.create", 0, document("shared-history"))
	change("meta.replace", 1, document("shared-history-renamed"))
	reader := contextx.Subject{AuthType: "apiKey", UserID: 1, APIKeyID: 9, KeyType: "personal", APIKeyPermission: "read_only", ResourceKeys: map[string]struct{}{"uns.source": {}}}
	readCtx := contextx.WithSubject(context.Background(), reader)
	value, err := service.SourceHistory(readCtx, []byte(`{"id":"98181","size":1}`))
	assert.NoError(t, err)
	page := value.(*repo.SourceHistoryPage)
	assert.EqualValues(t, 2, page.Total)
	assert.EqualValues(t, 2, page.NextBeforeRevision)
	assert.EqualValues(t, 2, page.Revisions[0].Revision)
	assert.Equal(t, "verified", page.Revisions[0].Integrity)
	wire, err := json.Marshal(page)
	assert.NoError(t, err)
	var fields map[string]any
	assert.NoError(t, json.Unmarshal(wire, &fields))
	assert.Equal(t, id, fields["sourceID"])
	assert.Len(t, fields, 7)
	assert.Len(t, fields["revisions"].([]any)[0].(map[string]any), 5)
	for _, raw := range []string{`{"id":"098181"}`, `{"id":"arbitrary-source"}`, `{"id":"4C897871-383A-4AD5-9348-C9139B000EAB"}`, `{"id":"98181","size":0}`, `{"id":"98181","size":201}`, `{"id":"98181","beforeRevision":-1}`, `{"id":"98181","size":null}`, `{"id":"98181","manage":true}`, `null`} {
		_, err := service.SourceHistory(readCtx, []byte(raw))
		var fault *Fault
		assert.ErrorAs(t, err, &fault)
		assert.Equal(t, "INVALID_REQUEST", fault.Code)
	}
	for _, edit := range []func(*contextx.Subject){
		func(s *contextx.Subject) { s.ResourceKeys = map[string]struct{}{"uns.read": {}} },
		func(s *contextx.Subject) {
			s.APIKeyAppID, s.KeyType, s.APIKeyUsageType = "app", "app", repo.APIKeyUsageAppData
		},
		func(s *contextx.Subject) { s.MCPRestricted = true },
	} {
		actor := reader
		edit(&actor)
		_, err := service.SourceHistory(contextx.WithSubject(context.Background(), actor), []byte(`{"id":"98181"}`))
		var fault *Fault
		assert.ErrorAs(t, err, &fault)
		assert.Equal(t, "FORBIDDEN", fault.Code)
	}
	reader.MCPRestricted, reader.MCPScopes = true, []string{"uns.source"}
	_, err = service.SourceHistory(contextx.WithSubject(context.Background(), reader), []byte(`{"id":"98181"}`))
	assert.NoError(t, err)
	change("meta.archive", 2, nil)
	_, err = service.SourceHistory(readCtx, []byte(`{"id":"98181"}`))
	var fault *Fault
	assert.ErrorAs(t, err, &fault)
	assert.Equal(t, "FORBIDDEN", fault.Code)
	value, err = service.SourceHistory(manager, []byte(`{"id":"98181"}`))
	assert.NoError(t, err)
	assert.EqualValues(t, 1, value.(*repo.SourceHistoryPage).Deleted)
	change("meta.restore", 3, nil)
	value, err = service.SourceHistory(readCtx, []byte(`{"id":"98181"}`))
	assert.NoError(t, err)
	assert.EqualValues(t, 4, value.(*repo.SourceHistoryPage).Total)
	assert.EqualValues(t, 2, value.(*repo.SourceHistoryPage).Deleted)
	// Locally created shared metadata uses UUIDs; keep that identity intact
	// while retaining the Cloud runtime's exact positive-decimal spelling.
	id = uuid.NewString()
	query, err := json.Marshal(map[string]string{"id": id})
	assert.NoError(t, err)
	change("meta.create", 0, document("shared-uuid-history"))
	change("meta.replace", 1, document("shared-uuid-history-renamed"))
	change("meta.archive", 2, nil)
	_, err = service.SourceHistory(readCtx, query)
	assert.ErrorAs(t, err, &fault)
	assert.Equal(t, "FORBIDDEN", fault.Code)
	value, err = service.SourceHistory(manager, query)
	assert.NoError(t, err)
	assert.Equal(t, id, value.(*repo.SourceHistoryPage).SourceID)
	assert.EqualValues(t, 1, value.(*repo.SourceHistoryPage).Deleted)
	change("meta.restore", 3, nil)
	value, err = service.SourceHistory(readCtx, query)
	assert.NoError(t, err)
	assert.EqualValues(t, 4, value.(*repo.SourceHistoryPage).Total)
	assert.EqualValues(t, 0, value.(*repo.SourceHistoryPage).MissingRevisionCount)
}

func TestSourceReadFaultSQLAndDeviceDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code string
	}{
		{edgesql.SafeError(context.Background(), &pgconn.PgError{Code: "42703", Message: "secret SQL"}), "SOURCE_SQL_OBJECT_NOT_FOUND"},
		{context.DeadlineExceeded, "SOURCE_READ_TIMEOUT"},
		{sourcestream.ErrDeviceSession, "SOURCE_DEVICE_SESSION_FAILED"},
		{edgesql.SafeError(context.Background(), edgesql.ErrResultLimit), "SOURCE_RESOURCE_LIMIT"},
		{edgesql.SafeError(context.Background(), &net.DNSError{Name: "secret hostname"}), "SOURCE_DNS_FAILED"},
		{edgesql.SafeError(context.Background(), &tls.CertificateVerificationError{Err: errors.New("secret certificate")}), "SOURCE_TLS_FAILED"},
	} {
		fault := sourceReadFault(tc.err)
		assert.NotNil(t, fault)
		assert.Equal(t, tc.code, fault.Code)
		assert.Equal(t, sourcestream.NativeErrorInfo(tc.err), fault.Diagnostic)
		assert.Equal(t, tc.err.Error(), fault.Message)
		assert.Empty(t, fault.Path)
		assert.Empty(t, fault.Reason)
	}
	assert.Nil(t, sourceReadFault(errors.New("SOURCE_SQL_AUTH_FAILED secret")))
}

func TestSourceReadFaultUnknownNativeCode(t *testing.T) {
	detail := &sourcestream.NativeErrorDetail{Code: "FutureVendorCode47", Message: strings.Repeat("设备错误 SELECT 工单;\n", 600)}
	fault := sourceReadFault(sourcestream.WithNativeError(errors.New("driver failed"), detail))
	assert.NotNil(t, fault)
	assert.Equal(t, "SOURCE_ERROR", fault.Code)
	assert.Equal(t, detail.Message, fault.Message)
	assert.Equal(t, detail, fault.Diagnostic)
}
