package unsv2

// 覆盖 Fleet Stream 列表参数、共享契约隔离及完整文档的权限校验。

import (
	"context"
	"encoding/json"
	"testing"

	"backend/internal/contextx"
	"backend/internal/domain/sourcestream"

	testrequire "github.com/stretchr/testify/require"
)

// HTTP 请求只在绑定到远程中心的写授权下执行，不能借只读权限或通用管理 API 调用。
func TestFleetSourceHTTPRequestPermissions(t *testing.T) {
	nativeEdgeTestProduct(t)
	ctx := context.Background()
	s := &Service{}
	packet := FleetRuntimePacket{
		Operation: FleetSourceHTTPRequest, Actor: "1/0/",
		Data:        json.RawMessage(`{"id":"123","configRevision":1,"options":{"method":"GET"}}`),
		Permissions: []string{"uns.read", "uns.source", "uns.write"},
	}
	_, ok := FindResourceOperation(packet.Operation)
	testrequire.False(t, ok)
	_, err := PrepareFleetRuntime(ctx, FleetRuntimeRequest{Operation: packet.Operation, Data: packet.Data})
	testrequire.Error(t, err)
	expect := func(peer, code string, p FleetRuntimePacket) {
		t.Helper()
		_, err := s.ExecuteFleetRuntime(ctx, peer, FleetRuntimeTarget(p), p)
		var fault *Fault
		testrequire.ErrorAs(t, err, &fault)
		testrequire.Equal(t, code, fault.Code)
	}
	// Without a runtime only a valid request can reach the availability check.
	expect("center", "UNAVAILABLE", packet)
	expect("local", "FORBIDDEN", packet)
	for i := range packet.Permissions {
		p := packet
		p.Permissions = append(append([]string{}, packet.Permissions[:i]...), packet.Permissions[i+1:]...)
		expect("center", "FORBIDDEN", p)
	}
	p := packet
	p.ReadOnly = true
	expect("center", "FORBIDDEN", p)
	p = packet
	p.MCPRestricted = true
	p.MCPScopes = []string{"uns.source", "uns.read"}
	expect("center", "FORBIDDEN", p)
	p = packet
	p.Data = json.RawMessage(`{"id":"123","configRevision":1,"url":"https://example.invalid"}`)
	expect("center", "INVALID_REQUEST", p)
	_, err = s.ExecuteFleetRuntime(ctx, "center", FleetRuntimeTarget(packet), p)
	testrequire.Error(t, err)
}

func TestRuntimeInt64AcceptsExactDecimalStrings(t *testing.T) {
	for _, value := range []any{"9007199254740993", json.Number("9007199254740993"), int64(9007199254740993)} {
		testrequire.Equal(t, int64(9007199254740993), int64Number(value))
	}
	testrequire.Zero(t, int64Number("invalid"))
}

func TestNativeStreamDocumentSharedEnvelope(t *testing.T) {
	nativeEdgeTestProduct(t)
	op, ok := fleetNativeOperation("streamDocumentValidate")
	testrequire.True(t, ok)
	fields, err := validateResourceRequest(op, []byte(`{"document":{"name":"Shared envelope","model":"program","script":{"code":"module.exports=()=>{}","timeoutMs":1000},"entries":[],"messages":[]}}`))
	testrequire.NoError(t, err)
	_, err = nativeStreamDocument(fields["document"])
	testrequire.NoError(t, err)

	raw, err := nativeStreamDocument(json.RawMessage(`{"model":"program","entries":[],"messages":[],"sources":[{"configRevision":9007199254740993}]}`))
	testrequire.NoError(t, err)
	testrequire.Equal(t, `{"sources":[{"configRevision":9007199254740993}]}`, string(raw))
	for _, input := range []string{
		`{"model":"source"}`,
		`{"entries":null}`,
		`{"entries":[{"id":"run","kind":"request"}]}`,
		`{"messages":[{}]}`,
	} {
		_, err := nativeStreamDocument(json.RawMessage(input))
		testrequire.Error(t, err, input)
	}
}

func TestPublishedCollectionFlowSummary(t *testing.T) {
	flow := map[string][]string{"sourceIds": {"s"}, "collectionIds": {"output"}}
	view := runtimeSummary(map[string]any{"manifest": "private", "document": "script", "collectionFlow": flow})
	testrequire.Equal(t, flow, view["collectionFlow"])
	testrequire.NotContains(t, view, "manifest")
	testrequire.NotContains(t, view, "document")
}

func TestFleetStreamProgramListRequest(t *testing.T) {
	nativeEdgeTestProduct(t)
	const operation = "streamProgramList"
	op, ok := fleetNativeOperation(operation)
	testrequire.True(t, ok)
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{
		AuthType: "session", UserID: 24, ResourceKeys: map[string]struct{}{"uns.stream": {}, "uns.stream.manage": {}},
	})
	for _, tc := range []struct {
		name, request, includeDocument, invalidField string
	}{
		{name: "omitted", request: `{"page":1,"size":20,"search":"fixture","sourceId":"8213"}`},
		{name: "summary", request: `{"page":1,"size":20,"search":"fixture","sourceId":"8213","includeDocument":false}`, includeDocument: "false"},
		{name: "full", request: `{"page":1,"size":20,"search":"fixture","sourceId":"8213","includeDocument":true}`, includeDocument: "true"},
		{name: "null flag", request: `{"includeDocument":null}`, invalidField: "includeDocument"},
		{name: "string flag", request: `{"includeDocument":"true"}`, invalidField: "includeDocument"},
		{name: "invalid source filter", request: `{"sourceId":"invalid","includeDocument":false}`, invalidField: "sourceId"},
		{name: "unknown field", request: `{"extra":true,"includeDocument":false}`, invalidField: "extra"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := json.RawMessage(tc.request)
			packet, err := PrepareFleetRuntime(ctx, FleetRuntimeRequest{NodeID: "edge", Operation: operation, Data: raw})
			if tc.invalidField != "" {
				var fault *Fault
				testrequire.ErrorAs(t, err, &fault)
				testrequire.Equal(t, "INVALID_REQUEST", fault.Code)
				testrequire.Equal(t, tc.invalidField, fault.Path)
				return
			}
			testrequire.NoError(t, err)
			testrequire.Equal(t, raw, packet.Data)
			fields, err := validateFleetResourceRequest(op, packet.Data)
			testrequire.NoError(t, err)
			testrequire.Equal(t, tc.includeDocument, string(fields["includeDocument"]))

			_, err = validateResourceRequest(op, raw)
			if tc.includeDocument == "" {
				testrequire.NoError(t, err)
				return
			}
			var fault *Fault
			testrequire.ErrorAs(t, err, &fault)
			testrequire.Equal(t, "INVALID_REQUEST", fault.Code)
			testrequire.Equal(t, "includeDocument", fault.Path)
		})
	}
}

func TestFleetStreamProgramListFullRequiresManagementConsent(t *testing.T) {
	nativeEdgeTestProduct(t)
	request := FleetRuntimeRequest{NodeID: "edge", Operation: "streamProgramList", Data: json.RawMessage(`{"includeDocument":true}`)}
	service := &Service{sourceRuntime: &sourcestream.Service{}}
	for _, tc := range []struct {
		name    string
		subject contextx.Subject
	}{
		{"view only", contextx.Subject{
			AuthType: "session", UserID: 24, ResourceKeys: map[string]struct{}{"uns.stream": {}},
		}},
		{"read-only API key", contextx.Subject{
			AuthType: "apiKey", UserID: 24, APIKeyID: 18, APIKeyPermission: "read_only",
			ResourceKeys: map[string]struct{}{"uns.stream": {}, "uns.stream.manage": {}},
		}},
		{"missing MCP consent", contextx.Subject{
			AuthType: "session", UserID: 24, MCPRestricted: true, MCPScopes: []string{"uns.stream"},
			ResourceKeys: map[string]struct{}{"uns.stream": {}, "uns.stream.manage": {}},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := contextx.WithSubject(context.Background(), tc.subject)
			packet, err := PrepareFleetRuntime(ctx, request)
			testrequire.NoError(t, err)
			_, err = service.ExecuteFleetRuntime(context.Background(), "center", FleetRuntimeTarget(packet), packet)
			var fault *Fault
			testrequire.ErrorAs(t, err, &fault)
			testrequire.Equal(t, "FORBIDDEN", fault.Code)
		})
	}
}

func TestFleetStreamDiagnosticReadPermission(t *testing.T) {
	nativeEdgeTestProduct(t)
	request := FleetRuntimeRequest{NodeID: "edge", Operation: "streamDiagnosticRecords", Data: json.RawMessage(`{"id":"51","versionId":"7","scope":"minute","bucket":60000,"page":1,"size":20}`)}
	for _, tc := range []struct {
		permission string
		allowed    bool
	}{{"uns.stream", true}, {"uns.source", false}} {
		subject := contextx.Subject{AuthType: "session", UserID: 42, ResourceKeys: map[string]struct{}{tc.permission: {}}}
		_, err := PrepareFleetRuntime(contextx.WithSubject(context.Background(), subject), request)
		if tc.allowed {
			testrequire.NoError(t, err)
		} else {
			testrequire.Error(t, err)
		}
	}
}
