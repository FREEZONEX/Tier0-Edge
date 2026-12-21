package unsv2_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/apikey"
	"backend/internal/domain/sourcestream"
	"backend/internal/domain/unsmeta"
	"backend/internal/domain/unsv2"
	corehandlers "backend/internal/handler/core/unsv2"
	handlers "backend/internal/handler/openapi/v2/unsv2"
	"backend/internal/logic/fleetv2"
	"backend/internal/repo"
	"backend/internal/streamexec"
	"backend/internal/svc"
	"backend/internal/svc/svctest"
	"backend/internal/testkit"
	"backend/internal/testkit/scripttest"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/stretchr/testify/require"
	zerohandler "github.com/zeromicro/go-zero/rest/handler"
)

type object = map[string]any

type receiptProtocolRuntime struct {
	sourcestream.ProtocolRuntime
	releases atomic.Int64
}

func (r *receiptProtocolRuntime) ReleaseSource(int64) { r.releases.Add(1) }

func TestNativeAtomicSourceTLSCreationAndReplay(t *testing.T) {
	nativeEdgeTestProduct(t)
	store, _ := testkit.NewTestDB(t)
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()
	certificate := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}))
	protocol := &receiptProtocolRuntime{}
	runtime := sourcestream.New(protocol, nil, base64.StdEncoding.EncodeToString(make([]byte, 32)))
	defer runtime.Close()
	service := unsv2.New(unsmeta.New(), nil)
	service.SetSourceRuntime(runtime)
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, ResourceKeys: map[string]struct{}{"uns.source.manage": {}, "uns.source.credentials": {}, "uns.read": {}, "uns.write": {}}})
	request := object{"document": object{"name": "Atomic TLS Source", "protocol": "http-api", "role": "client", "runtimeLocation": "local", "endpoint": server.URL, "http": object{"authentication": "none"}}, "credentials": object{"kind": "custom", "values": object{"caCertificatePem": certificate}}, "idempotencyKey": "atomic-tls-source"}
	invoke := func() (any, error) {
		raw, e := json.Marshal(request)
		require.NoError(t, e)
		return service.Execute(ctx, "sourceDocumentCreate", raw)
	}
	count := func() int64 {
		var n int64
		require.NoError(t, store.UnsDB().Model(&repo.Source{}).Count(&n).Error)
		return n
	}
	request["dryRun"] = true
	_, err := invoke()
	require.NoError(t, err)
	require.Zero(t, count(), "preview must not leave a Source or owned TLS slot")
	request["dryRun"] = false
	// A receipt failure, including a deferred failure at COMMIT, must not leave
	// either the Source or a permanently running admission record behind.
	require.NoError(t, store.UnsDB().Exec(`CREATE FUNCTION reject_runtime_receipt() RETURNS trigger LANGUAGE plpgsql AS $$
	BEGIN
	  IF NEW.kind='task' AND NEW.data->>'type'='apiRuntimeReceipt' AND NEW.data->>'status'='completed' THEN
	    RAISE EXCEPTION 'injected receipt failure';
	  END IF;
	  RETURN NEW;
	END $$`).Error)
	for _, trigger := range []string{
		`CREATE TRIGGER reject_runtime_receipt BEFORE UPDATE ON public.uns_meta FOR EACH ROW EXECUTE FUNCTION reject_runtime_receipt()`,
		`CREATE CONSTRAINT TRIGGER reject_runtime_receipt AFTER UPDATE ON public.uns_meta DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION reject_runtime_receipt()`,
	} {
		require.NoError(t, store.UnsDB().Exec(trigger).Error)
		_, err := invoke()
		require.Error(t, err)
		require.Zero(t, count(), "Source and credentials must roll back with their receipt")
		require.Zero(t, protocol.releases.Load(), "rolled-back writes must not invalidate live Source sessions")
		var receipts int64
		require.NoError(t, store.UnsDB().Model(&repo.UnsMeta{}).Where("kind='task' AND data->>'type'='apiRuntimeReceipt'").Count(&receipts).Error)
		require.Zero(t, receipts, "the same request must remain recoverable after rollback")
		require.NoError(t, store.UnsDB().Exec(`DROP TRIGGER reject_runtime_receipt ON public.uns_meta`).Error)
	}
	require.NoError(t, store.UnsDB().Exec(`DROP FUNCTION reject_runtime_receipt()`).Error)

	// Concurrent callers use the same existing task identity. Only one may create
	// the Source; the others wait for and return that transaction's frozen reply.
	requestJSON, err := json.Marshal(request)
	require.NoError(t, err)
	type reply struct {
		value any
		err   error
	}
	replies := make(chan reply, 4)
	for i := 0; i < cap(replies); i++ {
		go func() {
			value, err := service.Execute(ctx, "sourceDocumentCreate", requestJSON)
			replies <- reply{value, err}
		}()
	}
	first := <-replies
	require.NoError(t, first.err)
	created := first.value
	for i := 1; i < cap(replies); i++ {
		result := <-replies
		require.NoError(t, result.err)
		require.Equal(t, created, result.value)
	}
	require.EqualValues(t, 1, count())
	require.EqualValues(t, 1, protocol.releases.Load(), "only the committed creation refreshes Source sessions")
	again, err := invoke()
	require.NoError(t, err)
	require.Equal(t, created, again)
	require.EqualValues(t, 1, count(), "a single atomic request must replay without creating another Source")
	raw, err := json.Marshal(created)
	require.NoError(t, err)
	require.Contains(t, string(raw), "caRef")
	require.NotContains(t, string(raw), "BEGIN CERTIFICATE")
	request["idempotencyKey"] = "invalid-tls-source"
	request["document"].(object)["name"] = "Invalid TLS Source"
	request["credentials"].(object)["values"] = object{"clientCertificatePem": certificate}
	_, err = invoke()
	var fault *unsv2.Fault
	require.ErrorAs(t, err, &fault)
	require.Equal(t, "credentials.values.clientCertificatePem", fault.Path)
	require.Equal(t, "pairRequired", fault.Reason)
	require.Contains(t, fault.Message, "matching private key")
	require.NotContains(t, fault.Message, certificate)
	require.EqualValues(t, 1, count(), "invalid TLS material must roll back the new Source in the same API call")

	delete(request, "credentials")
	request["document"] = object{"name": "Invalid OPC UA certificate", "protocol": "opcua", "role": "client", "runtimeLocation": "local", "endpoint": "opc.tcp://localhost:4840", "opcua": object{"securityMode": "SignAndEncrypt", "securityPolicy": "Basic256Sha256", "serverCertificate": "malformed certificate content"}}
	_, err = invoke()
	require.ErrorAs(t, err, &fault)
	require.Equal(t, "INVALID_REQUEST", fault.Code)
	require.Equal(t, "opcua.serverCertificate", fault.Path)
	require.Equal(t, "invalid", fault.Reason)
	require.Contains(t, fault.Message, "PEM")
	require.NotContains(t, fault.Message, "malformed certificate content")
	require.EqualValues(t, 1, count())
}

type documentTestExecutor struct {
	*scripttest.TrustedScriptExecutor
}

func (documentTestExecutor) ExecuteProgram(ctx context.Context, request streamexec.ProgramRequest, host streamexec.ProgramHost) (streamexec.ProgramResult, error) {
	return streamexec.ExecuteProgram(ctx, request, host)
}

func TestFleetValidationErrorDetails(t *testing.T) {
	w := httptest.NewRecorder()
	fleetv2.WriteError(w, httptest.NewRequest("POST", "/", nil), &unsv2.Fault{
		Code: "INVALID_REQUEST", Path: "document.modbus.unitId", Reason: "required field is missing", Message: "private-password-value",
	})
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "document.modbus.unitId") || !strings.Contains(w.Body.String(), "requestValidation") || strings.Contains(w.Body.String(), "private-password-value") {
		t.Fatalf("unexpected validation envelope: %s", w.Body.String())
	}
}

func nativeEdgeTestProduct(t *testing.T) {
	t.Helper()
	// Exercise shared authorization without a host-bound Enterprise license.
	t.Setenv("TIER0_RUNTIME_MODE", "native")
}

func TestNativeDocumentDryRunDefault(t *testing.T) {
	nativeEdgeTestProduct(t)
	store, _ := testkit.NewTestDB(t)
	service := unsv2.New(unsmeta.New(), nil)
	service.SetSourceRuntime(sourcestream.New(nil, documentTestExecutor{scripttest.New(t)}, ""))
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, ResourceKeys: map[string]struct{}{"uns.source.manage": {}, "uns.stream.manage": {}, "uns.read": {}, "uns.write": {}}})
	for _, tc := range []struct {
		operation string
		document  object
		model     any
	}{
		{"sourceDocumentCreate", object{"name": "Test MQTT", "protocol": "mqtt", "endpoint": "mqtt://broker:1883", "runtimeLocation": "local", "mqtt": object{"clientId": "test"}}, &repo.Source{}},
		{"streamDocumentCreate", object{"name": "Test Stream", "script": object{"code": "module.exports=api=>api.stream.onRequest({id:'read'},ctx=>ctx.input);", "timeoutMs": 3000}}, &repo.Stream{}},
	} {
		t.Run(tc.operation, func(t *testing.T) {
			count := func() int64 {
				var n int64
				require.NoError(t, store.UnsDB().Model(tc.model).Count(&n).Error)
				return n
			}
			initial := count()
			for i, explicit := range []bool{false, true} {
				tc.document["name"] = fmt.Sprintf("Dry run %d", i)
				request := object{"document": tc.document, "idempotencyKey": fmt.Sprintf("%s-%d", tc.operation, i), "dryRun": true}
				execute := func() any {
					raw, err := json.Marshal(request)
					require.NoError(t, err)
					value, err := service.Execute(ctx, tc.operation, raw)
					require.NoError(t, err)
					return value
				}
				require.Equal(t, object{"validated": true, "sideEffects": false}, execute())
				require.Equal(t, initial+int64(i), count())
				if explicit {
					request["dryRun"] = false
				} else {
					delete(request, "dryRun")
				}
				if tc.operation == "streamDocumentCreate" && !explicit {
					require.NoError(t, store.UnsDB().Exec(`CREATE FUNCTION reject_stream_receipt() RETURNS trigger LANGUAGE plpgsql AS $$
					BEGIN
					  IF NEW.kind='task' AND NEW.data->>'type'='apiRuntimeReceipt' AND NEW.data->>'status'='completed' THEN
					    RAISE EXCEPTION 'injected Stream receipt failure';
					  END IF;
					  RETURN NEW;
					END $$`).Error)
					require.NoError(t, store.UnsDB().Exec(`CREATE TRIGGER reject_stream_receipt BEFORE UPDATE ON public.uns_meta FOR EACH ROW EXECUTE FUNCTION reject_stream_receipt()`).Error)
					raw, err := json.Marshal(request)
					require.NoError(t, err)
					_, err = service.Execute(ctx, tc.operation, raw)
					require.Error(t, err)
					require.Equal(t, initial, count(), "Stream creation must roll back with its receipt")
					require.NoError(t, store.UnsDB().Exec(`DROP TRIGGER reject_stream_receipt ON public.uns_meta`).Error)
					require.NoError(t, store.UnsDB().Exec(`DROP FUNCTION reject_stream_receipt()`).Error)
				}
				created := execute()
				require.NotEmpty(t, created.(object)["id"])
				if explicit {
					delete(request, "dryRun")
				} else {
					request["dryRun"] = false
				}
				require.Equal(t, created, execute())
				require.Equal(t, initial+int64(i)+1, count())
			}
		})
	}
}

func TestFleetNativeResourcePermissions(t *testing.T) {
	subject := contextx.Subject{UserID: 1, AuthType: "apiKey", APIKeyPermission: repo.APIKeyPermissionWrite, MCPRestricted: true,
		MCPScopes:    []string{"uns.app.read", "fleet.ssh"},
		ResourceKeys: map[string]struct{}{"uns.app.read": {}, "fleet.ssh.manage": {}},
	}
	request := unsv2.FleetRuntimeRequest{NodeID: "registered-edge", Operation: "appList", Data: json.RawMessage(`{}`)}
	packet, err := unsv2.PrepareFleetRuntime(contextx.WithSubject(context.Background(), subject), request)
	require.NoError(t, err, "native App reads must not need a Fleet resource allowlist entry")
	require.Equal(t, []string{"uns.app.read"}, packet.Permissions)
	require.Equal(t, []string{"uns.app.read"}, packet.MCPScopes)

	subject.ResourceKeys = map[string]struct{}{"uns.read": {}}
	_, err = unsv2.PrepareFleetRuntime(contextx.WithSubject(context.Background(), subject), request)
	require.Error(t, err, "UNS data reading does not grant App reading")

	subject.ResourceKeys = map[string]struct{}{"uns.app.manage": {}}
	subject.MCPScopes = []string{"uns.app.manage"}
	subject.APIKeyPermission = "read_only"
	request.Operation = "appCreate"
	_, err = unsv2.PrepareFleetRuntime(contextx.WithSubject(context.Background(), subject), request)
	require.Error(t, err, "remote writes must retain the read-only key boundary")

	request.Operation = "http://unregistered-target/admin"
	_, err = unsv2.PrepareFleetRuntime(contextx.WithSubject(context.Background(), subject), request)
	require.Error(t, err, "operation names must still exist in the native contract")

	target := unsv2.FleetRuntimeTarget(packet)
	packet.Data = json.RawMessage(`{"page":2}`)
	_, err = new(unsv2.Service).ExecuteFleetRuntime(context.Background(), "center", target, packet)
	require.Error(t, err, "a signed operation cannot be changed before execution")
}

func TestFleetRuntimeCatalog(t *testing.T) {
	nativeEdgeTestProduct(t)
	// Exercise the real Fleet execution adapter and shared catalog without a DB:
	// schema discovery must be read-only and retain the native audience filtering.
	service := new(unsv2.Service)
	request := unsv2.FleetRuntimeRequest{NodeID: "registered-edge", Operation: "catalog", Data: json.RawMessage(`{}`)}
	for _, readOnly := range []bool{false, true} {
		t.Run(fmt.Sprintf("readOnly=%t", readOnly), func(t *testing.T) {
			subject := contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{"uns.read": {}, "fleet.ssh.manage": {}}}
			if readOnly {
				subject.AuthType, subject.APIKeyPermission = "apiKey", "read_only"
				subject.MCPRestricted = true
				subject.MCPScopes = []string{"uns.read", "fleet.ssh"}
			}
			packet, err := unsv2.PrepareFleetRuntime(contextx.WithSubject(context.Background(), subject), request)
			require.NoError(t, err)
			require.Equal(t, []string{"uns.read"}, packet.Permissions)
			require.Equal(t, readOnly, packet.ReadOnly)
			if readOnly {
				require.Equal(t, []string{"uns.read"}, packet.MCPScopes)
			}
			result, err := service.ExecuteFleetRuntime(context.Background(), "center", unsv2.FleetRuntimeTarget(packet), packet)
			require.NoError(t, err)
			catalog := result.(map[string]any)
			native := unsv2.Catalog()
			require.Equal(t, native["contractVersion"], catalog["contractVersion"])
			require.Equal(t, native["schemas"], catalog["schemas"], "must serve this Edge's actual schemas")
			stream, ok := unsv2.FindResourceOperation("streamDocumentCreate")
			require.True(t, ok)
			require.Contains(t, catalog["schemas"], stream.Request)
			operations := catalog["operations"].([]any)
			require.NotEmpty(t, operations)
			for _, entry := range operations {
				op := entry.(map[string]any)
				if readOnly {
					require.NotEqual(t, true, op["coreOnly"])
					require.NotEqual(t, true, op["deprecated"])
				} else {
					require.NotEqual(t, true, op["openapiOnly"])
				}
			}
		})
	}
}

func TestFleetRuntimeCatalogRejectsInvalidAuthorization(t *testing.T) {
	nativeEdgeTestProduct(t)
	service := new(unsv2.Service)
	packet := unsv2.FleetRuntimePacket{Operation: "catalog", Data: json.RawMessage(`{}`), Actor: "1/0/", Permissions: []string{"uns.read"}, ReadOnly: true}
	target := unsv2.FleetRuntimeTarget(packet)
	for _, tc := range []struct {
		name, code string
		mutate     func(*unsv2.FleetRuntimePacket)
		keepTarget bool
	}{
		{"missing read permission", "FORBIDDEN", func(p *unsv2.FleetRuntimePacket) { p.Permissions = nil }, false},
		{"write is not read", "FORBIDDEN", func(p *unsv2.FleetRuntimePacket) { p.Permissions = []string{"uns.write"} }, false},
		{"unrelated permission", "FORBIDDEN", func(p *unsv2.FleetRuntimePacket) { p.Permissions = []string{"uns.read", "fleet.ssh.manage"} }, false},
		{"missing actor", "FORBIDDEN", func(p *unsv2.FleetRuntimePacket) { p.Actor = "" }, false},
		{"changed actor", "FORBIDDEN", func(p *unsv2.FleetRuntimePacket) { p.Actor = "2/0/" }, true},
		{"changed data", "FORBIDDEN", func(p *unsv2.FleetRuntimePacket) { p.Data = json.RawMessage(`{"url":"http://other-host/admin"}`) }, true},
		{"arbitrary HTTP", "INVALID_REQUEST", func(p *unsv2.FleetRuntimePacket) { p.Operation = "http://other-host/admin" }, false},
		{"other unlisted operation", "INVALID_REQUEST", func(p *unsv2.FleetRuntimePacket) { p.Operation = "appKeyCreate" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := packet
			tc.mutate(&candidate)
			signedTarget := target
			if !tc.keepTarget {
				signedTarget = unsv2.FleetRuntimeTarget(candidate)
			}
			_, err := service.ExecuteFleetRuntime(context.Background(), "center", signedTarget, candidate)
			var fault *unsv2.Fault
			require.ErrorAs(t, err, &fault)
			require.Equal(t, tc.code, fault.Code)
		})
	}
	_, err := service.ExecuteFleetRuntime(context.Background(), "", target, packet)
	require.Error(t, err, "authenticated peer is required")
	_, err = service.ExecuteFleetRuntime(context.Background(), "center", "other-target", packet)
	require.Error(t, err, "target binding is required")

	for _, subject := range []contextx.Subject{
		{UserID: 1, ResourceKeys: map[string]struct{}{"uns.write": {}}},
		{ResourceKeys: map[string]struct{}{"uns.read": {}}},
		{UserID: 1, APIKeyUsageType: repo.APIKeyUsageAppData, ResourceKeys: map[string]struct{}{"uns.read": {}}},
	} {
		_, err := unsv2.PrepareFleetRuntime(contextx.WithSubject(context.Background(), subject), unsv2.FleetRuntimeRequest{NodeID: "registered-edge", Operation: "catalog", Data: json.RawMessage(`{}`)})
		require.Error(t, err, "invalid callers must not receive a Fleet catalog packet")
	}
}

type appAPI struct {
	t                  *testing.T
	server             *httptest.Server
	svc                *svc.ServiceContext
	admin              string
	next               int
	validator          *jsonschema.Resolved
	responseOperations []appResponseOperation
}

type appResponseOperation struct {
	Name     string `json:"name"`
	Suffix   string `json:"suffix"`
	Response string `json:"response"`
}

func responseSchemaNullable(v any) {
	switch n := v.(type) {
	case map[string]any:
		for _, child := range n {
			responseSchemaNullable(child)
		}
		if n["nullable"] == true {
			delete(n, "nullable")
			inner := map[string]any{}
			for key, child := range n {
				inner[key] = child
				delete(n, key)
			}
			n["anyOf"] = []any{inner, map[string]any{"type": "null"}}
		}
	case []any:
		for _, child := range n {
			responseSchemaNullable(child)
		}
	}
}

func (a *appAPI) validateResponse(path string, envelope object) {
	a.t.Helper()
	actual := strings.Split(path, "/")
	for _, operation := range a.responseOperations {
		pattern := strings.Split(strings.TrimPrefix(operation.Suffix, "/uns/"), "/")
		if len(actual) != len(pattern) {
			continue
		}
		matched := true
		for i, part := range pattern {
			if !strings.HasPrefix(part, ":") && part != actual[i] {
				matched = false
				break
			}
		}
		if matched {
			require.NoError(a.t, a.validator.Validate(object{operation.Name: envelope}), "%s response violates generated %s", path, operation.Response)
			return
		}
	}
	a.t.Fatalf("response schema operation missing for %s", path)
}

func appResourcePath(path string) string {
	actions := map[string]string{"find": "find", "count": "count", "distinct": "distinct", "explain": "explain", "aggregate-pipeline": "aggregate", "insert-one": "", "insert-many": "insertMany", "update-one": "updateOne", "update-many": "updateMany", "replace-one": "replaceOne", "delete-one": "deleteOne", "delete-many": "deleteMany", "find-one-and-update": "findOneAndUpdate", "find-one-and-replace": "findOneAndReplace", "find-one-and-delete": "findOneAndDelete", "bulk-write": "bulkWrite"}
	if strings.HasPrefix(path, "records/") {
		if action, ok := actions[strings.TrimPrefix(path, "records/")]; ok {
			suffix := ""
			if action != "" {
				suffix = ":" + action
			}
			return "collections/:collectionId/records" + suffix
		}
	}
	switch path {
	case "samples/query-series":
		return "collections/:collectionId/samples:find"
	case "samples/aggregate":
		return "collections/:collectionId/samples:aggregate"
	case "samples/latest-values":
		return "collections/:collectionId/samples:latest"
	case "samples/delete-range":
		return "collections/:collectionId/samples:delete"
	case "samples/append":
		return "collections/:collectionId/records/:recordId/samples"
	case "records/query":
		return "collections/:collectionId/records:aggregate"
	}
	return path
}

func newAppAPI(t *testing.T) *appAPI {
	t.Helper()
	nativeEdgeTestProduct(t)
	s := svctest.NewTestServiceContext(t)
	s.App.UnsMeta = unsmeta.New()
	s.App.UnsV2 = unsv2.New(s.App.UnsMeta, s.App.Auth.RefreshSubject)
	mux := http.NewServeMux()
	for path, handler := range map[string]http.HandlerFunc{
		"metadata":            handlers.UnsV2MetadataInsertOneHandler(s),
		"metadata:find":       handlers.UnsV2MetadataFindHandler(s),
		"metadata:count":      handlers.UnsV2MetadataCountHandler(s),
		"metadata:aggregate":  handlers.UnsV2MetadataAggregateHandler(s),
		"metadata:updateOne":  handlers.UnsV2MetadataUpdateOneHandler(s),
		"metadata:updateMany": handlers.UnsV2MetadataUpdateManyHandler(s),
		"metadata:replaceOne": handlers.UnsV2MetadataReplaceOneHandler(s),
		"metadata:deleteOne":  handlers.UnsV2MetadataDeleteOneHandler(s),
		"metadata:deleteMany": handlers.UnsV2MetadataDeleteManyHandler(s),
		"metadata:restore":    handlers.UnsV2MetadataRestoreHandler(s),
		"metadata:purge":      handlers.UnsV2MetadataPurgeHandler(s),
		"metadata:bulkWrite":  handlers.UnsV2MetadataBulkWriteHandler(s),
		"metadata:transact":   handlers.UnsV2MetadataTransactHandler(s),
		"namespace:copy":      handlers.UnsV2NamespaceCopyHandler(s),
		"sources:replace":     handlers.UnsV2SourceReplaceHandler(s),
		"streams:replace":     handlers.UnsV2StreamReplaceHandler(s),
		"apps:replace":        handlers.UnsV2AppReplaceHandler(s),
		"apps/create":         handlers.UnsV2AppCreateHandler(s),

		"records/find":                                  handlers.UnsV2RecordFindHandler(s),
		"collections/:collectionId/records:get":         handlers.UnsV2RecordGetHandler(s),
		"records/count":                                 handlers.UnsV2RecordCountHandler(s),
		"records/explain":                               handlers.UnsV2RecordExplainHandler(s),
		"records/insert-one":                            handlers.UnsV2RecordInsertOneHandler(s),
		"records/update-one":                            handlers.UnsV2RecordUpdateOneHandler(s),
		"records/replace-one":                           handlers.UnsV2RecordReplaceOneHandler(s),
		"records/delete-one":                            handlers.UnsV2RecordDeleteOneHandler(s),
		"records/update-many":                           handlers.UnsV2RecordUpdateManyHandler(s),
		"records/delete-many":                           handlers.UnsV2RecordDeleteManyHandler(s),
		"records/bulk-write":                            handlers.UnsV2RecordBulkWriteHandler(s),
		"samples/query-series":                          handlers.UnsV2SampleFindHandler(s),
		"samples/aggregate":                             handlers.UnsV2SampleAggregateHandler(s),
		"samples/latest-values":                         handlers.UnsV2SampleLatestValuesHandler(s),
		"samples/delete-range":                          handlers.UnsV2SampleDeleteRangeHandler(s),
		"collections/:collectionId/records:lock":        handlers.UnsV2RecordLockHandler(s),
		"collections/:collectionId/records:renew":       handlers.UnsV2RecordRenewHandler(s),
		"collections/:collectionId/records:unlock":      handlers.UnsV2RecordUnlockHandler(s),
		"collections/:collectionId/records:restore":     handlers.UnsV2RecordRestoreHandler(s),
		"records:transact":                              handlers.UnsV2RecordTransactionExecuteHandler(s),
		"samples/append":                                handlers.UnsV2SampleAppendHandler(s),
		"sample-subscriptions":                          handlers.UnsV2SampleSubscriptionCreateHandler(s),
		"sample-subscriptions:get":                      handlers.UnsV2SampleSubscriptionGetHandler(s),
		"sample-subscriptions:register":                 handlers.UnsV2SampleSubscriptionRegisterHandler(s),
		"sample-subscriptions:unregister":               handlers.UnsV2SampleSubscriptionUnregisterHandler(s),
		"sample-subscriptions:delete":                   handlers.UnsV2SampleSubscriptionDeleteHandler(s),
		"apps/context":                                  handlers.UnsV2AppContextHandler(s),
		"apps/keys/create":                              handlers.UnsV2AppKeyCreateHandler(s),
		"apps/keys/revoke":                              handlers.UnsV2AppKeyRevokeHandler(s),
		"app-stream-policy/get":                         handlers.UnsV2AppStreamPolicyGetHandler(s),
		"app-stream-policy/update":                      handlers.UnsV2AppStreamPolicyUpdateHandler(s),
		"stream-requests/grants/get":                    handlers.UnsV2StreamRequestGrantGetHandler(s),
		"app-stream-access/list":                        handlers.UnsV2AppStreamAccessListHandler(s),
		"stream-requests/grants/set":                    handlers.UnsV2StreamRequestGrantSetHandler(s),
		"records/query":                                 handlers.UnsV2RecordAggregatePipelineHandler(s),
		"records:updateManyAtomic":                      handlers.UnsV2RecordUpdateManyAtomicHandler(s),
		"collections/:collectionId/samples:deleteExact": handlers.UnsV2SampleDeleteExactHandler(s),
		"records:queryBatch":                            handlers.UnsV2RecordQueryBatchHandler(s),
		"topics/view":                                   handlers.UnsV2TopicsHandler(s),
		"jobs/query":                                    handlers.UnsV2JobsHandler(s),
	} {
		pattern := strings.ReplaceAll(strings.ReplaceAll(appResourcePath(path), ":collectionId", "{collectionId}"), ":recordId", "{recordId}")
		mux.HandleFunc("POST /openapi/v2/uns/"+pattern, s.ApiKeyAuth(handler))
	}
	mux.HandleFunc("GET /openapi/v2/uns/samples:subscribe", s.ApiKeyAuth(handlers.UnsV2SampleSubscribeHandler(s)))
	mux.HandleFunc("POST /openapi/v1/uns/write", s.ApiKeyAuth(func(w http.ResponseWriter, r *http.Request) { t.Error("App key reached legacy handler") }))
	a := &appAPI{t: t, svc: s, server: httptest.NewServer(mux)}
	var contract struct {
		Operations []appResponseOperation `json:"operations"`
		Schemas    map[string]any         `json:"schemas"`
	}
	require.NoError(t, json.Unmarshal([]byte(unsv2.ContractJSON), &contract))
	properties := map[string]any{}
	for _, operation := range contract.Operations {
		if operation.Response != "" {
			properties[operation.Name] = object{"$ref": "#/$defs/" + operation.Response}
		} else {
			properties[operation.Name] = object{"type": "object", "properties": object{"data": object{"$ref": "#/$defs/" + unsv2.ResponseModel(operation.Name)}}}
		}
	}
	root := object{"type": "object", "additionalProperties": false, "properties": properties, "$defs": contract.Schemas}
	encoded, err := json.Marshal(root)
	require.NoError(t, err)
	var converted any
	require.NoError(t, json.Unmarshal([]byte(strings.ReplaceAll(string(encoded), "#/components/schemas/", "#/$defs/")), &converted))
	responseSchemaNullable(converted)
	encoded, err = json.Marshal(converted)
	require.NoError(t, err)
	var schema jsonschema.Schema
	require.NoError(t, json.Unmarshal(encoded, &schema))
	a.validator, err = schema.Resolve(nil)
	require.NoError(t, err)
	a.responseOperations = contract.Operations
	t.Cleanup(a.server.Close)
	_, a.admin, _ = repo.NewAPIKeyRepo(context.Background()).CreateAPIKey(context.Background(), "agent-provisioner", 1, 1, "full_access", "external", "personal", []string{"uns.read", "uns.write", "uns.delete", "uns.app.manage", "uns.app.read", "uns.app.credentials"})
	require.NotEmpty(t, a.admin)
	return a
}

func (a *appAPI) post(key, path string, body any, status int) object {
	path = appResourcePath(path)
	if value, ok := body.(object); ok {
		for _, field := range []string{"collectionId", "recordId"} {
			if strings.Contains(path, ":"+field) {
				path = strings.ReplaceAll(path, ":"+field, fmt.Sprint(value[field]))
			}
		}
	}
	a.t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(a.t, err)
	request, err := http.NewRequest(http.MethodPost, a.server.URL+"/openapi/v2/uns/"+path, bytes.NewReader(raw))
	require.NoError(a.t, err)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-API-Key", key)
	response, err := a.server.Client().Do(request)
	require.NoError(a.t, err)
	defer response.Body.Close()
	var envelope object
	require.NoError(a.t, json.NewDecoder(response.Body).Decode(&envelope))
	// Do not include responses containing a credential in assertion failures.
	require.Equal(a.t, status, response.StatusCode, "%s: %v", path, envelope["msg"])
	if status != http.StatusOK {
		return envelope
	}
	a.validateResponse(path, envelope)
	return envelope["data"].(map[string]any)
}

func (a *appAPI) apply(key string, status int, items ...object) object {
	a.next++
	path := "metadata:transact"
	if len(items) > 0 {
		if strings.HasPrefix(fmt.Sprint(items[0]["action"]), "record.") {
			path = "records:transact"
		} else if items[0]["action"] == "sample.append" {
			item := items[0]
			sample := object{"time": item["time"], "data": item["data"]}
			if id, ok := item["id"]; ok {
				sample["id"] = id
			}
			return a.post(key, "samples/append", object{"collectionId": item["collectionId"], "recordId": item["recordId"], "dryRun": false, "items": []object{sample}}, status)
		}
	}
	if path == "metadata:transact" {
		operations := []object{}
		for _, item := range items {
			op := object{}
			for key, value := range item {
				op[key] = value
			}
			switch item["action"] {
			case "meta.create":
				op["action"] = "insertOne"
			case "meta.replace":
				op["action"] = "replaceOne"
				op["replacement"] = op["data"]
				delete(op, "data")
			case "meta.patch":
				op["action"] = "updateOne"
				op["update"] = object{"$set": op["data"]}
				delete(op, "data")
			case "meta.archive":
				op["action"] = "deleteOne"
			case "meta.restore":
				op["action"] = "restoreOne"
			}
			operations = append(operations, op)
		}
		return a.post(key, path, object{"idempotencyKey": fmt.Sprintf("test-%d", a.next), "operations": operations}, status)
	}
	return a.post(key, path, object{"idempotencyKey": fmt.Sprintf("test-%d", a.next), "mode": "sync", "items": items}, status)
}

func (a *appAPI) query(key, path string, q object, status int) object {
	a.t.Helper()
	if path == "records/query" {
		return a.post(key, path, q, status)
	}
	q["queryId"] = "q"
	result := a.post(key, path, object{"queries": []object{q}}, status)
	if status != http.StatusOK {
		return result
	}
	return result["results"].([]any)[0].(map[string]any)
}

func appDocument(permissions []string) object {
	return object{"schemaVersion": 1, "name": "Maintenance", "roles": []any{}, "members": []any{}, "collections": []object{{"alias": "orders", "collectionId": "orders", "permissions": permissions}}, "navigation": object{"topicIds": []any{}}, "status": "active"}
}

func TestAppRegistrationCannotClaimProjectPrincipal(t *testing.T) {
	a := newAppAPI(t)
	ctx := svctest.CtxWithUser(1)
	r := repo.NewProjectRepo(a.svc.App.Store)
	project, err := r.CreateProject(ctx, repo.Project{Name: "Hosted principal", Status: "active", OwnerUserID: 1})
	require.NoError(t, err)
	app, err := r.CreateProjectApp(ctx, repo.ProjectApp{ProjectID: project.ID, AppKey: "hosted", Name: "Hosted"})
	require.NoError(t, err)
	for _, phase := range []string{"live", "retired"} {
		if phase == "retired" {
			require.NoError(t, r.DeleteProjectApp(ctx, project.ID, app.ID, 1))
		}
		a.post(a.admin, "apps/create", object{"idempotencyKey": "claim-" + phase, "dryRun": false,
			"items": []object{{"id": app.AppPrincipalID, "name": "Impersonator"}}}, 403)
		reserved, err := r.ProjectAppPrincipalReserved(ctx, app.AppPrincipalID)
		require.NoError(t, err)
		require.True(t, reserved)
		var count int64
		require.NoError(t, a.svc.App.Store.UnsDB().Model(&repo.UnsMeta{}).Where("kind='app' AND id=?", app.AppPrincipalID).Count(&count).Error)
		require.Zero(t, count)
		// Simulate stale/imported metadata outside the public write gate. It
		// must not grant runtime access or allow issuing a new external App key.
		forged := repo.UnsMeta{Kind: "app", ID: app.AppPrincipalID, Revision: 1,
			Data: json.RawMessage(`{"schemaVersion":1,"name":"Forged","status":"active","roles":[],"members":[],"collections":[],"navigation":{"topicIds":[]}}`)}
		require.NoError(t, a.svc.App.Store.UnsDB().Create(&forged).Error)
		a.post(a.admin, "apps/keys/create", object{"appId": app.AppPrincipalID, "name": "must-not-issue"}, 403)
		_, key, err := repo.NewAPIKeyRepo(a.svc.App.Store).CreateAppDataKey(ctx, "stale-key-"+phase, app.AppPrincipalID, 1, 1, []string{"uns.read"})
		require.NoError(t, err)
		a.post(key, "apps/context", object{}, 401)
		require.NoError(t, a.svc.App.Store.UnsDB().Where("kind='app' AND id=?", app.AppPrincipalID).Delete(&repo.UnsMeta{}).Error)
	}
	a.post(a.admin, "apps/create", object{"idempotencyKey": "independent-external", "dryRun": false,
		"items": []object{{"id": "independent-external", "name": "External"}}}, 403)
}

func TestHostedAppStreamAuthorityUsesLiveFacts(t *testing.T) {
	nativeEdgeTestProduct(t)
	s := svctest.NewTestServiceContext(t)
	ctx := svctest.CtxWithUser(1)
	r := repo.NewProjectRepo(s.App.Store)
	project, err := r.CreateProject(ctx, repo.Project{Name: "Stream authority", Status: "active", OwnerUserID: 1})
	require.NoError(t, err)
	app, err := r.CreateProjectApp(ctx, repo.ProjectApp{ProjectID: project.ID, AppKey: "stream-authority", Name: "Stream authority", EntryURL: "/apps/fixture"})
	require.NoError(t, err)
	profile := object{"schemaVersion": 1, "name": app.AppPrincipalID, "dataProfileVersion": "cloud-hosted-app-data/v1", "status": "disabled",
		"collections": []any{}, "roles": []any{}, "members": []any{}, "navigation": object{"topicIds": []any{}},
		"streamInteraction": object{"version": "cloud-hosted-app-stream/v1", "status": "active", "platformPermissions": []string{"stream.requests.invoke", "stream.requests.write"}}}
	raw, err := json.Marshal(profile)
	require.NoError(t, err)
	require.NoError(t, s.App.Store.UnsDB().Create(&repo.UnsMeta{Kind: "app", ID: app.AppPrincipalID, Data: raw, Revision: 1}).Error)
	subject := contextx.Subject{UserID: 1, APIKeyUsageType: repo.APIKeyUsageAppData, APIKeyAppID: app.AppPrincipalID,
		ResourceKeys: map[string]struct{}{"stream.requests.invoke": {}, "stream.requests.write": {}, "control.execute": {}}}
	check := func(permission string) error {
		return unsv2.CheckAppPlatformPermission(contextx.WithSubject(ctx, subject), permission)
	}
	require.NoError(t, check("stream.requests.invoke"), "disabled data policy does not disable active Stream policy")
	require.Error(t, check("control.execute"), "new Stream grants never imply legacy Control authority")
	delete(subject.ResourceKeys, "stream.requests.write")
	require.Error(t, check("stream.requests.write"), "policy cannot expand a key's effective scopes")
	write := func() {
		raw, err := json.Marshal(profile)
		require.NoError(t, err)
		require.NoError(t, s.App.Store.UnsDB().Model(&repo.UnsMeta{}).Where("kind='app' AND id=?", app.AppPrincipalID).Update("data", raw).Error)
	}
	policy := profile["streamInteraction"].(object)
	policy["status"], policy["platformPermissions"] = "disabled", []string{}
	write()
	require.Error(t, check("stream.requests.invoke"), "revocation is effective without reissuing the key")
	policy["status"], policy["platformPermissions"] = "active", []string{"stream.requests.invoke"}
	write()
	require.NoError(t, check("stream.requests.invoke"))
	for _, permissions := range [][]string{{"stream.requests.write"}, {"stream.requests.invoke", "stream.requests.invoke"}, {"stream.requests.manage"}, {"stream.messages.publish"}} {
		policy["platformPermissions"] = permissions
		write()
		require.Error(t, check("stream.requests.invoke"), "invalid or unsupported policy must fail closed")
	}
	policy["platformPermissions"] = []string{"stream.requests.invoke"}
	profile["PlatformPermissions"] = []string{"stream.requests.invoke"}
	write()
	require.Error(t, check("stream.requests.invoke"), "case variants cannot smuggle top-level authority")
	delete(profile, "PlatformPermissions")
	write()
	for _, status := range []string{"stopped", "disabled", "deploying", "failed"} {
		require.NoError(t, r.UpdateProjectAppStatus(ctx, project.ID, app.ID, status, 1))
		require.Error(t, check("stream.requests.invoke"), status)
	}
	require.NoError(t, r.UpdateProjectAppStatus(ctx, project.ID, app.ID, "active", 1))
	require.NoError(t, r.UpdateProjectAppManifest(ctx, project.ID, app.ID, map[string]any{"deploying": true}, 1))
	require.Error(t, check("stream.requests.invoke"))
	require.NoError(t, r.UpdateProjectAppManifest(ctx, project.ID, app.ID, map[string]any{"deploying": false}, 1))
	require.NoError(t, check("stream.requests.invoke"))
	require.NoError(t, s.App.Store.CommonDB().Model(&repo.Project{}).Where("id=?", project.ID).Update("status", "disabled").Error)
	require.Error(t, check("stream.requests.invoke"), "project state is checked live")
	require.NoError(t, s.App.Store.CommonDB().Model(&repo.Project{}).Where("id=?", project.ID).Update("status", "active").Error)
	require.NoError(t, r.DeleteProjectApp(ctx, project.ID, app.ID, 1))
	require.Error(t, check("stream.requests.invoke"), "deleted identities cannot use retained policy")
	// Unbound hosted-looking rows cannot fall back to the external App path.
	subject.APIKeyAppID = "9d2f8399-02af-4280-a345-970bbdd8fd5a"
	profile["name"], profile["status"] = subject.APIKeyAppID, "active"
	profile["platformPermissions"] = []string{"stream.requests.invoke"}
	raw, err = json.Marshal(profile)
	require.NoError(t, err)
	require.NoError(t, s.App.Store.UnsDB().Create(&repo.UnsMeta{Kind: "app", ID: subject.APIKeyAppID, Data: raw, Revision: 1}).Error)
	require.Error(t, check("stream.requests.invoke"), "a profile marker never confers identity or top-level authority")
}

// Use real user credentials for data APIs. Edge rejects App keys at authentication.
func (a *appAPI) dataKey(name string, resources ...string) (string, int64) {
	a.t.Helper()
	ctx := context.Background()
	key, raw, err := repo.NewAPIKeyRepo(ctx).CreateAPIKey(ctx, name, 1, 1, "full_access", "external", "personal", resources)
	require.NoError(a.t, err)
	return raw, key.ID
}

func (a *appAPI) revokeDataKey(id int64) {
	a.t.Helper()
	ctx := context.Background()
	require.NoError(a.t, repo.NewAPIKeyRepo(ctx).DeleteAPIKey(ctx, id, 1))
}

func (a *appAPI) provision() (string, int64) {
	recordSchema := object{"type": "object", "required": []string{"title", "priority", "done"}, "additionalProperties": false, "properties": object{
		"title": object{"type": "string"}, "priority": object{"type": "number"}, "quantity": object{"type": "integer"}, "done": object{"type": "boolean"}, "note": object{"type": "string"}, "site": object{"type": "object", "properties": object{"name": object{"type": "string"}}},
	}}
	for _, id := range []string{"orders", "private"} {
		a.apply(a.admin, 200, object{"opId": id, "action": "meta.create", "kind": "collection", "id": id, "data": object{"schemaVersion": 1, "name": id, "recordSchema": recordSchema, "sampleSchema": object{"type": "object", "required": []string{"temperature"}, "properties": object{"temperature": object{"type": "number"}}}}})
	}
	return a.dataKey("data-client", "uns.read", "uns.write", "uns.delete")
}

func order(id string, priority int, done bool) object {
	return object{"opId": id, "action": "record.create", "id": id, "collectionId": "orders", "data": object{"title": "Pump " + id, "priority": priority, "done": done, "site": object{"name": "Factory A"}}}
}

func TestCloudCanonicalWriteReceipts(t *testing.T) {
	a := newAppAPI(t)
	key, _ := a.provision()
	create := object{"collectionId": "orders", "id": "receipt", "idempotencyKey": "cloud-insert", "data": object{"title": "Original", "priority": 1, "done": false}, "returnDocument": "after", "projection": object{"title": 1}}
	created := a.post(key, "records/insert-one", create, 200)
	require.Equal(t, "receipt", created["insertedId"])
	require.Equal(t, object{"title": "Original"}, created["value"].(map[string]any)["data"])
	change := object{"collectionId": "orders", "filter": object{"_id": "receipt"}, "update": object{"$set": object{"title": "Changed"}}, "returnDocument": "before", "idempotencyKey": "cloud-update"}
	updated := a.post(key, "records/update-one", change, 200)
	require.EqualValues(t, 1, updated["matchedCount"])
	require.Equal(t, "Original", updated["value"].(map[string]any)["data"].(map[string]any)["title"])
	replayed := a.post(key, "records/insert-one", create, 200)
	require.Equal(t, true, replayed["replayed"])
	require.Equal(t, created["value"], replayed["value"], "insert replay retains original projection and snapshot")
	replayed = a.post(key, "records/update-one", change, 200)
	require.Equal(t, updated["value"], replayed["value"])
	missing := a.post(key, "records/delete-one", object{"collectionId": "orders", "filter": object{"_id": "absent"}, "returnDocument": "before"}, 200)
	require.Contains(t, missing, "value")
	require.Nil(t, missing["value"])
	require.EqualValues(t, 0, missing["deletedCount"])
	a.post(key, "records/delete-one", object{"collectionId": "orders", "filter": object{"_id": "receipt"}, "returnDocument": "after"}, 422)
	a.post(key, "records/update-one", object{"collectionId": "orders", "filter": object{"_id": "receipt"}, "update": object{"$set": object{"priority": 99}}, "projection": object{"title": 1}}, 422)
	preview := a.post(key, "records/update-one", object{"collectionId": "orders", "filter": object{"_id": "receipt"}, "update": object{"$set": object{"title": "Preview"}}, "returnDocument": "after", "dryRun": true}, 200)
	require.Equal(t, "validated", preview["status"])
	require.Equal(t, "Preview", preview["value"].(map[string]any)["data"].(map[string]any)["title"])
	removed := a.post(key, "records/delete-one", object{"collectionId": "orders", "filter": object{"_id": "receipt"}, "returnDocument": "before"}, 200)
	require.Equal(t, "Changed", removed["value"].(map[string]any)["data"].(map[string]any)["title"])
	require.EqualValues(t, 1, removed["deletedCount"])
	// A write-only key must not gain read permission through write receipts.
	key, _ = a.dataKey("write-only", "uns.write")
	a.post(key, "records/insert-one", object{"collectionId": "orders", "id": "private-receipt", "data": object{"title": "Denied", "priority": 1, "done": false}, "returnDocument": "after"}, 403)
	a.post(key, "records/insert-one", object{"collectionId": "orders", "id": "private-receipt", "data": object{"title": "Allowed", "priority": 1, "done": false}}, 200)
}

func TestEdgeHTTPDataLifecycle(t *testing.T) {
	a := newAppAPI(t)
	key, keyID := a.provision()
	batch := object{"idempotencyKey": "first-orders", "mode": "sync", "items": []object{order("b", 10, false), order("a", 2, true), order("c", 0, false)}}
	a.post(key, "records:transact", batch, 200)
	require.Equal(t, true, a.post(key, "records:transact", batch, 200)["replayed"])
	find := a.post(key, "records/find", object{"collectionId": "orders", "filter": object{"priority": object{"$gte": 2}, "_meta.createdAt": object{"$gt": 0}}, "sort": []any{[]any{"priority", 1}}}, 200)
	items := find["items"].([]any)
	require.Len(t, items, 2)
	require.Equal(t, "a", items[0].(map[string]any)["id"])
	scoped := a.post(key, "collections/orders/records:find", object{"filter": object{"_id": "a"}}, 200)
	require.Len(t, scoped["items"], 1)
	a.post(key, "collections/orders/records:find", object{"collectionId": "private"}, 422)
	a.post(key, "records/find", object{"collectionId": "orders", "filter": object{"data.priority": 2}}, 422)
	projected := object{"collectionId": "orders", "projection": object{"title": 1}, "limit": 1}
	page := a.post(key, "records/find", projected, 200)
	require.NotContains(t, page["items"].([]any)[0].(map[string]any)["data"], "priority")
	projected["cursor"] = page["pageInfo"].(map[string]any)["nextCursor"]
	require.NotEmpty(t, projected["cursor"])
	a.post(key, "records/find", projected, 200)
	projected["projection"] = object{"priority": 1}
	a.post(key, "records/find", projected, 422)
	write := object{"collectionId": "orders", "filter": object{"_id": "d"}, "update": object{"$setOnInsert": object{"title": "Pump d", "priority": 3, "done": false}}, "upsert": true, "idempotencyKey": "upsert-d"}
	created := a.post(key, "records/update-one", write, 200)
	require.NotContains(t, created, "upsertedCount")
	require.Equal(t, "d", created["upsertedId"])
	require.Equal(t, true, a.post(key, "records/update-one", write, 200)["replayed"])
	delete(write, "idempotencyKey")
	unchanged := a.post(key, "records/update-one", write, 200)
	require.EqualValues(t, 1, unchanged["matchedCount"])
	require.EqualValues(t, 0, unchanged["modifiedCount"])
	edited := a.post(key, "records/update-one", object{"collectionId": "orders", "filter": object{"_id": "b"}, "update": object{"$inc": object{"priority": 1}}, "returnDocument": "after"}, 200)
	require.EqualValues(t, 11, edited["value"].(map[string]any)["data"].(map[string]any)["priority"])
	lease := a.post(key, "collections/orders/records:lock", object{"ids": []string{"b"}, "label": "claim-order"}, 200)["locks"].([]any)[0].(map[string]any)
	require.Equal(t, "b", lease["record"].(map[string]any)["id"])
	require.NotContains(t, lease["record"].(map[string]any)["lock"], "token")
	token := lease["token"].(string)
	a.post(key, "records/update-one", object{"collectionId": "orders", "filter": object{"_id": "b"}, "update": object{"$inc": object{"priority": 1}}}, 409)
	a.post(key, "collections/orders/records:renew", object{"locks": []object{{"id": "b", "token": "wrong"}}}, 409)
	a.post(key, "collections/orders/records:renew", object{"locks": []object{{"id": "b", "token": token}}, "ttlMs": 60000}, 200)
	read := a.post(key, "records:transact", object{"assertLocks": []object{{"collectionId": "orders", "id": "b", "token": token}}, "items": []object{{"opId": "read", "action": "record.read", "collectionId": "orders", "id": "b"}}}, 200)["results"].([]any)[0].(map[string]any)
	require.Equal(t, "b", read["document"].(map[string]any)["id"])
	a.post(key, "collections/orders/records:unlock", object{"ids": []string{"b"}, "force": true}, 403)
	guarded := a.post(key, "records/update-one", object{"collectionId": "orders", "filter": object{"_id": "b"}, "update": object{"$inc": object{"priority": 1}}, "lockToken": token, "release": true, "returnDocument": "after"}, 200)
	require.NotContains(t, guarded["value"].(map[string]any), "lock")
	lease = a.post(key, "collections/orders/records:lock", object{"ids": []string{"b"}}, 200)["locks"].([]any)[0].(map[string]any)
	require.EqualValues(t, 1, a.post(key, "collections/orders/records:unlock", object{"locks": []object{{"id": "b", "token": lease["token"]}}}, 200)["unlockedCount"])
	lease = a.post(key, "collections/orders/records:lock", object{"ids": []string{"b"}}, 200)["locks"].([]any)[0].(map[string]any)
	permissions := map[string]struct{}{"uns.read": {}, "uns.write": {}, "uns.app.manage": {}}
	forceRaw := []byte(`{"collectionId":"orders","ids":["b"],"force":true}`)
	_, forceErr := a.svc.App.UnsV2.Execute(contextx.WithSubject(context.Background(), contextx.Subject{UserID: 2, AuthType: "session", ResourceKeys: permissions}), "recordUnlock", forceRaw)
	require.Error(t, forceErr, "a custom permission grant must not imply administrator")
	var forceFault *unsv2.Fault
	require.ErrorAs(t, forceErr, &forceFault)
	require.Equal(t, "FORBIDDEN", forceFault.Code)
	_, forceErr = a.svc.App.UnsV2.Execute(contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: permissions}), "recordUnlock", forceRaw)
	require.NoError(t, forceErr)
	firstDistinct := a.post(key, "records/aggregate-pipeline", object{"collectionId": "orders", "pipeline": []object{{"$group": object{"_id": "$priority"}}, {"$sort": []any{[]any{"_id", 1}}}}, "page": object{"size": 1, "page": 1}}, 200)
	secondDistinct := a.post(key, "records/aggregate-pipeline", object{"collectionId": "orders", "pipeline": []object{{"$group": object{"_id": "$priority"}}, {"$sort": []any{[]any{"_id", 1}}}}, "page": object{"size": 1, "page": 2}}, 200)
	require.NotEqual(t, firstDistinct["items"], secondDistinct["items"])
	a.post(key, "records/insert-one", object{"collectionId": "orders", "id": "snapshot", "data": object{"title": "Snapshot before", "priority": 1, "done": false}}, 200)
	replaced := a.post(key, "records/replace-one", object{"collectionId": "orders", "filter": object{"_id": "snapshot"}, "replacement": object{"title": "Snapshot after", "priority": 2, "done": false}, "returnDocument": "before"}, 200)
	require.Equal(t, "Snapshot before", replaced["value"].(map[string]any)["data"].(map[string]any)["title"])
	removed := a.post(key, "records/delete-one", object{"collectionId": "orders", "filter": object{"_id": "snapshot"}, "returnDocument": "before"}, 200)
	require.Equal(t, "Snapshot after", removed["value"].(map[string]any)["data"].(map[string]any)["title"])
	upsertBefore := a.post(key, "records/update-one", object{"collectionId": "orders", "filter": object{"_id": "upsert-before"}, "upsert": true, "returnDocument": "before", "update": object{"$setOnInsert": object{"title": "Upsert before", "priority": 1, "done": false}}}, 200)
	require.Nil(t, upsertBefore["value"])
	require.Equal(t, "upsert-before", upsertBefore["upsertedId"])
	absent := a.post(key, "records/delete-one", object{"collectionId": "orders", "filter": object{"_id": "missing"}}, 200)
	require.EqualValues(t, 0, absent["deletedCount"])
	now := time.Now().UnixMilli()
	a.apply(key, 200, object{"opId": "reading", "action": "sample.append", "collectionId": "orders", "recordId": "b", "time": now, "data": object{"temperature": 24.5}})
	latest := a.post(key, "samples/latest-values", object{"collectionId": "orders", "recordIds": []string{"b", "c"}}, 200)
	series := latest["series"].([]any)
	require.NotNil(t, series[0].(map[string]any)["sample"])
	require.Nil(t, series[1].(map[string]any)["sample"])
	query := object{"collectionId": "orders", "recordIds": []string{"b"}, "from": now - 1000, "to": now + 1000}
	raw := a.post(key, "samples/query-series", query, 200)
	require.Len(t, raw["items"], 1)
	require.Equal(t, series[0].(map[string]any)["sample"], raw["items"].([]any)[0])
	a.apply(key, 200, object{"opId": "reading-c", "action": "sample.append", "collectionId": "orders", "recordId": "c", "time": now, "data": object{"temperature": 26}})
	multi := a.post(key, "samples/query-series", object{"collectionId": "orders", "recordIds": []string{"b", "c"}, "from": now - 1000, "to": now + 1000, "filter": object{"$or": []object{{"temperature": object{"$gt": 25}}, {"_meta.recordId": "b"}}}}, 200)
	require.Len(t, multi["items"], 2)
	aggregate := object{"collectionId": "orders", "recordIds": []string{"b", "c"}, "from": now - 1000, "to": now + 1000, "pipeline": []object{{"$match": object{"temperature": object{"$gt": 20}}}, {"$group": object{"_id": "$_meta.recordId", "maxTemperature": object{"$max": "$temperature"}}}}}
	buckets := a.post(key, "samples/aggregate", aggregate, 200)
	require.Len(t, buckets["items"], 2)
	a.apply(a.admin, 200, object{"opId": "unique", "action": "meta.patch", "kind": "collection", "id": "orders", "data": object{"indexes": []object{{"path": "title", "unique": true}}}})
	require.NoError(t, unsmeta.ReconcileQueryIndex(context.Background()))
	a.post(key, "records/insert-one", object{"collectionId": "orders", "id": "duplicate-title", "data": object{"title": "Pump a", "priority": 1, "done": false}}, 409)
	a.post(key, "records/update-one", object{"collectionId": "orders", "filter": object{"done": true}, "update": object{"$set": object{"priority": 2}}, "upsert": true}, 422)
	keyed := object{"collectionId": "orders", "filter": object{"title": "Unique title"}, "update": object{"$set": object{"priority": 4, "done": false}}, "upsert": true}
	require.NotEmpty(t, a.post(key, "records/update-one", keyed, 200)["upsertedId"])
	require.EqualValues(t, 1, a.post(key, "records/update-one", keyed, 200)["matchedCount"])
	concurrent := make(chan error, 4)
	for i := range 4 {
		go func(i int) {
			raw, err := json.Marshal(object{"collectionId": "orders", "filter": object{"title": "Concurrent unique title"}, "update": object{"$set": object{"priority": 4, "done": false}}, "upsert": true, "idempotencyKey": fmt.Sprintf("concurrent-unique-%d", i)})
			if err != nil {
				concurrent <- err
				return
			}
			request, err := http.NewRequest(http.MethodPost, a.server.URL+"/openapi/v2/uns/collections/orders/records:updateOne", bytes.NewReader(raw))
			if err != nil {
				concurrent <- err
				return
			}
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("X-API-Key", key)
			response, err := a.server.Client().Do(request)
			if err != nil {
				concurrent <- err
				return
			}
			defer response.Body.Close()
			if response.StatusCode != http.StatusOK {
				concurrent <- fmt.Errorf("concurrent upsert status %d", response.StatusCode)
				return
			}
			concurrent <- nil
		}(i)
	}
	for range 4 {
		require.NoError(t, <-concurrent)
	}
	require.EqualValues(t, 1, a.post(key, "records/count", object{"collectionId": "orders", "filter": object{"title": "Concurrent unique title"}}, 200)["count"])
	deleted := a.post(key, "records/delete-one", object{"collectionId": "orders", "filter": object{"_id": "b"}}, 200)
	require.EqualValues(t, 1, deleted["deletedCount"])
	count := a.post(key, "records/count", object{"collectionId": "orders", "filter": object{"_id": "b"}}, 200)
	require.EqualValues(t, 0, count["count"])
	delete(query, "bucket")
	delete(query, "fields")
	history := a.post(key, "samples/query-series", query, 200)
	require.Empty(t, history["items"])
	otherHistory := a.post(key, "samples/query-series", object{"collectionId": "orders", "recordIds": []string{"c"}, "from": now - 1000, "to": now + 1000}, 200)
	require.Len(t, otherHistory["items"], 1)
	a.post(key, "records/insert-one", object{"collectionId": "orders", "id": "e", "data": object{"title": "Pump b", "priority": 0, "done": false}}, 200)
	a.post(key, "records/insert-one", object{"collectionId": "orders", "id": "b", "data": object{"title": "Revived b", "priority": 0, "done": false}}, 409)
	a.post(key, "collections/orders/records:restore", object{"ids": []string{"b", "a"}}, 409)
	a.post(key, "records/delete-one", object{"collectionId": "orders", "filter": object{"_id": "e"}}, 200)
	restored := a.post(key, "collections/orders/records:restore", object{"ids": []string{"b", "a"}}, 200)
	require.EqualValues(t, 1, restored["restoredCount"])
	require.Empty(t, a.post(key, "samples/query-series", query, 200)["items"])
	bulk := a.post(key, "records/bulk-write", object{"collectionId": "orders", "ordered": false, "operations": []object{{"insertOne": object{"id": "a", "data": object{"title": "duplicate ID", "priority": 0, "done": false}}}, {"insertOne": object{"id": "f", "data": object{"title": "Pump f", "priority": 0, "done": false}}}}}, 200)
	require.EqualValues(t, 1, bulk["insertedCount"])
	require.Len(t, bulk["writeErrors"], 1)
	require.Equal(t, "f", bulk["insertedIds"].(map[string]any)["1"])
	bulkUpsert := object{"collectionId": "orders", "idempotencyKey": "bulk-upsert", "operations": []object{{"updateOne": object{"filter": object{"_id": "g"}, "upsert": true, "update": object{"$setOnInsert": object{"title": "Pump g", "priority": 0, "done": false}}}}}}
	upserted := a.post(key, "records/bulk-write", bulkUpsert, 200)
	require.EqualValues(t, 1, upserted["upsertedCount"])
	require.EqualValues(t, 0, upserted["insertedCount"])
	require.Equal(t, "g", upserted["upsertedIds"].(map[string]any)["0"])
	require.Equal(t, true, a.post(key, "records/bulk-write", bulkUpsert, 200)["replayed"])
	many := object{"collectionId": "orders", "filter": object{"done": false}, "update": object{"$set": object{"done": true}}, "idempotencyKey": "finish-orders"}
	changed := a.post(key, "records/update-many", many, 200)
	require.Greater(t, changed["modifiedCount"].(float64), float64(0))
	replay := a.post(key, "records/update-many", many, 200)
	require.Equal(t, changed["modifiedCount"], replay["modifiedCount"])
	require.Equal(t, true, replay["replayed"])
	deleteSamples := object{"collectionId": "orders", "recordIds": []string{"b", "c"}, "from": now - 1000, "to": now + 1000, "dryRun": true}
	require.EqualValues(t, 1, a.post(key, "samples/delete-range", deleteSamples, 200)["deletedCount"])
	deleteSamples["dryRun"] = false
	require.EqualValues(t, 1, a.post(key, "samples/delete-range", deleteSamples, 200)["deletedCount"])
	require.Empty(t, a.post(key, "samples/query-series", query, 200)["items"])
	a.revokeDataKey(keyID)
	a.post(key, "apps/context", object{}, 401)
}

func TestAppCredentialIsolation(t *testing.T) {
	a := newAppAPI(t)
	a.provision()
	ctx := context.Background()
	keys := repo.NewAPIKeyRepo(ctx)
	issued, raw, err := keys.CreateAppDataKey(ctx, "limited-app", "maintenance", 1, 1, []string{"uns.read"})
	require.NoError(t, err)
	a.post(raw, "apps/context", object{}, 401)
	a.post(raw, "records/find", object{"collectionId": "orders"}, 401)
	a.post(a.admin, "apps/keys/create", object{"appId": "maintenance", "name": "limited-app"}, 403)
	a.post(a.admin, "apps/keys/revoke", object{"appId": "maintenance", "keyId": fmt.Sprint(issued.ID)}, 403)

	before, err := keys.ValidateAPIKeyDetail(ctx, raw)
	require.NoError(t, err)
	_, err = apikey.New(ctx).Delete(ctx, before.ID, 1)
	require.ErrorIs(t, err, apikey.ErrNotFound)
	require.ErrorIs(t, keys.DeleteAppDataKey(ctx, before.ID, 1, "other-app"), repo.ErrNotFound)
	require.ErrorIs(t, keys.DeleteAppDataKey(ctx, before.ID, 2, "maintenance"), repo.ErrNotFound)
	require.ErrorIs(t, keys.DeleteAppDataKey(ctx, before.ID, 1, ""), repo.ErrNotFound)
	ordinary, ordinaryRaw, err := keys.CreateAPIKey(ctx, "ordinary", 1, 1, "read_only", "external", "personal", []string{"uns.read"})
	require.NoError(t, err)
	_, err = apikey.New(ctx).Delete(ctx, ordinary.ID, 1)
	require.NoError(t, err)
	_, err = keys.ValidateAPIKeyDetail(ctx, ordinaryRaw)
	require.Error(t, err)
	for _, ownerType := range []string{"", "app"} {
		listed, err := keys.ListAPIKeys(ctx, 1, ownerType, "")
		require.NoError(t, err)
		for _, key := range listed {
			require.NotEqual(t, repo.APIKeyUsageAppData, key.UsageType)
		}
	}
	for _, profile := range []string{"read_only", "data_writer", "full_access"} {
		_, err := apikey.New(ctx).Update(ctx, before.ID, 1, "must-not-change", profile)
		require.ErrorIs(t, err, apikey.ErrNotFound)
	}
	after, err := keys.ValidateAPIKeyDetail(ctx, raw)
	require.NoError(t, err)
	require.Equal(t, before.Name, after.Name)
	require.Equal(t, before.ResourceKeys, after.ResourceKeys)
	require.NoError(t, keys.DeleteAppDataKey(ctx, issued.ID, 1, "maintenance"))
	_, err = keys.ValidateAPIKeyDetail(ctx, raw)
	require.Error(t, err)
	var internalContextActions int64
	require.NoError(t, repo.GetCommonConn(ctx).Table("sys_resource_action").Where("action_value = ?", "/api/core/v2/uns/apps/context").Count(&internalContextActions).Error)
	require.Zero(t, internalContextActions)
}

func TestRecordSubscribeHTTPStreamingAuthenticationAndResume(t *testing.T) {
	a := newAppAPI(t)
	key, keyID := a.provision()
	a.svc.App.UnsV2.SetRecordChangesCursorSecret("isolated-http-subscription-secret")
	require.NoError(t, repo.ConfigureRecordChangeNotifier(a.svc.App.Store.UnsDB(), a.svc.App.UnsV2.NotifyRecordChanges))
	login, err := a.svc.App.Auth.Login(context.Background(), "tier0", "tier0")
	require.NoError(t, err)
	var active atomic.Int64
	var shortDeadline atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/core/v2/uns/records:subscribe", a.svc.SessionAuth(a.svc.Permission(corehandlers.UnsV2RecordSubscribeHandler(a.svc))))
	mux.HandleFunc("GET /openapi/v2/uns/records:subscribe", a.svc.ApiKeyAuth(handlers.UnsV2RecordSubscribeHandler(a.svc)))
	// These are the actual go-zero wrappers used by the server. An SSE request
	// must bypass its ordinary request timeout and retain deadline/flush access.
	wrapped := zerohandler.LogHandler(zerohandler.TimeoutHandler(500 * time.Millisecond)(mux))
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		active.Add(1)
		defer active.Add(-1)
		if shortDeadline.Load() {
			ctx, cancel := context.WithTimeout(r.Context(), 3200*time.Millisecond)
			defer cancel()
			r = r.WithContext(ctx)
		}
		wrapped.ServeHTTP(w, r)
	}))
	server.Config.ReadTimeout = time.Second
	server.Config.WriteTimeout = time.Second
	server.Start()
	t.Cleanup(server.Close)
	client := server.Client()
	client.Timeout = 6 * time.Second
	type frame struct{ event, id, data string }
	readFrame := func(reader *bufio.Scanner) frame {
		t.Helper()
		out := frame{}
		for reader.Scan() {
			line := reader.Text()
			if line == "" {
				return out
			}
			if name, value, ok := strings.Cut(line, ": "); ok {
				switch name {
				case "event":
					out.event = value
				case "id":
					out.id = value
				case "data":
					out.data = value
				}
			}
		}
		require.NoError(t, reader.Err())
		t.Fatal("subscription ended before a frame")
		return out
	}
	connect := func(ctx context.Context, prefix, cursor string, headers map[string]string) *http.Response {
		t.Helper()
		r, e := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+prefix+"/uns/records:subscribe?collectionIds=orders", nil)
		require.NoError(t, e)
		r.Header.Set("Accept", "text/event-stream")
		if prefix == "/api/core/v2" {
			r.Header.Set("Authorization", "Bearer "+login.Token)
		} else {
			r.Header.Set("X-API-Key", key)
		}
		if cursor != "" {
			r.Header.Set("Last-Event-ID", cursor)
		}
		for name, value := range headers {
			r.Header.Set(name, value)
		}
		response, e := client.Do(r)
		require.NoError(t, e)
		return response
	}
	for _, prefix := range []string{"/api/core/v2", "/openapi/v2"} {
		t.Run(prefix, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			started := time.Now()
			response := connect(ctx, prefix, "", nil)
			require.Equal(t, 200, response.StatusCode)
			require.Equal(t, "text/event-stream", response.Header.Get("Content-Type"))
			scanner := bufio.NewScanner(response.Body)
			head := readFrame(scanner)
			require.Equal(t, "heartbeat", head.event)
			require.NotEmpty(t, head.id)
			require.Less(t, time.Since(started), time.Second, "initial frame must be flushed without buffering")
			// Exceed the configured HTTP network deadline, then exercise the
			// committed DB notification and a second flushed frame.
			time.Sleep(1100 * time.Millisecond)
			id := "sse-" + strings.ReplaceAll(prefix, "/", "-")
			a.apply(a.admin, 200, order(id, 1, false))
			change := readFrame(scanner)
			require.Equal(t, "change", change.event)
			require.NotEmpty(t, change.id)
			var event unsv2.RecordChangeEvent
			require.NoError(t, json.Unmarshal([]byte(change.data), &event))
			require.Equal(t, id, event.RecordID)
			require.Equal(t, event.EventID, change.id)
			require.NotContains(t, change.data, "Factory A")
			cancel()
			response.Body.Close()
			require.Eventually(t, func() bool { return active.Load() == 0 }, time.Second, 10*time.Millisecond)
			a.apply(a.admin, 200, order(id+"-later", 2, false))
			resumedCtx, stop := context.WithCancel(context.Background())
			resumed := connect(resumedCtx, prefix, change.id, nil)
			require.Equal(t, 200, resumed.StatusCode)
			read := readFrame(bufio.NewScanner(resumed.Body))
			require.Equal(t, "change", read.event)
			require.Contains(t, read.data, id+"-later")
			stop()
			resumed.Body.Close()
			require.Eventually(t, func() bool { return active.Load() == 0 }, time.Second, 10*time.Millisecond)
		})
	}
	for _, headers := range []map[string]string{{"X-Fleet-Node-Id": "remote-node"}, {"Accept": "application/json"}} {
		response := connect(context.Background(), "/openapi/v2", "", headers)
		require.NotEqual(t, 200, response.StatusCode)
		response.Body.Close()
	}
	invalid := connect(context.Background(), "/openapi/v2", "invalid-cursor", nil)
	require.NotEqual(t, 200, invalid.StatusCode)
	invalid.Body.Close()
	// The reader reserves 3 seconds at the end of the caller's budget. The
	// transport must close there rather than spin sending empty heartbeats.
	shortDeadline.Store(true)
	started := time.Now()
	bounded := connect(context.Background(), "/openapi/v2", "", nil)
	require.Equal(t, 200, bounded.StatusCode)
	body, err := io.ReadAll(bounded.Body)
	bounded.Body.Close()
	require.NoError(t, err)
	require.Less(t, time.Since(started), 2*time.Second)
	require.LessOrEqual(t, strings.Count(string(body), "event: heartbeat"), 2)
	require.Eventually(t, func() bool { return active.Load() == 0 }, time.Second, 10*time.Millisecond)
	shortDeadline.Store(false)
	// A live key scope change invalidates the cursor scope on the next poll.
	revoked := connect(context.Background(), "/openapi/v2", "", nil)
	require.Equal(t, 200, revoked.StatusCode)
	scanner := bufio.NewScanner(revoked.Body)
	require.Equal(t, "heartbeat", readFrame(scanner).event)
	_, err = repo.NewAPIKeyRepo(context.Background()).UpdateAPIKey(context.Background(), keyID, 1, "data-client", "full_access", []string{"uns.write"})
	require.NoError(t, err)
	reset := readFrame(scanner)
	require.Equal(t, "reset", reset.event)
	require.Empty(t, reset.id)
	require.Contains(t, reset.data, "SCOPE_CHANGED")
	revoked.Body.Close()
	require.Eventually(t, func() bool { return active.Load() == 0 }, time.Second, 10*time.Millisecond)
}

func TestNativeBlockedHTTPSourceAndFirstRelease(t *testing.T) {
	nativeEdgeTestProduct(t)
	testkit.NewTestDB(t)
	runtime := sourcestream.New(nil, documentTestExecutor{scripttest.New(t)}, "")
	t.Cleanup(runtime.Close)
	service := unsv2.New(unsmeta.New(), nil)
	service.SetSourceRuntime(runtime)
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{
		"uns.source": {}, "uns.source.manage": {}, "uns.stream.manage": {}, "uns.stream.deploy": {}, "uns.read": {}, "uns.write": {},
	}})
	source, err := runtime.CreateSource(ctx, object{"name": "Local queue", "protocol": "http-api", "runtimeLocation": "local", "endpoint": "http://127.0.0.1:631", "http": object{"authentication": "none"}}, 0)
	require.NoError(t, err)
	for _, mode := range []string{"connection", "data"} {
		check, err := runtime.CheckSource(ctx, source["id"].(int64), mode, 3000)
		require.NoError(t, err)
		require.Equal(t, "unhealthy", check.Health)
		require.Equal(t, "SOURCE_ADDRESS_BLOCKED", check.ErrorCode)
		require.Contains(t, check.Message, "loopback")
	}
	call := func(operation string, request object) (any, error) {
		raw, err := json.Marshal(request)
		require.NoError(t, err)
		return service.Execute(ctx, operation, raw)
	}
	sourceID := fmt.Sprint(source["id"])
	code := fmt.Sprintf(`module.exports=api=>{api.sources.use({id:%q,resources:[]});api.stream.onRequest({id:"read"},()=>1);};`, sourceID)
	draft, err := call("streamDocumentCreate", object{"document": object{"name": "Queue observations", "script": object{"code": code, "timeoutMs": 1000}}})
	require.NoError(t, err)
	view := draft.(map[string]any)
	for _, preview := range []bool{true, false} {
		_, err := call("streamProgramDeploy", object{"id": view["id"], "expectedRevision": view["revision"], "expectedActiveVersion": "0", "dryRun": preview, "idempotencyKey": fmt.Sprintf("queue-release-%t", preview)})
		var fault *unsv2.Fault
		require.ErrorAs(t, err, &fault)
		require.Equal(t, "STREAM_SOURCE_NOT_HEALTHY", fault.Code)
		require.Equal(t, sourceID, fault.ObjectID)
		require.Contains(t, fault.Message, "Local queue")
	}
}
