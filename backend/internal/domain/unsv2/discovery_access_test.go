package unsv2_test

// 当前App grant撤销/身份校验；使用真实App定义和真实Key/User有效交集。
import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"

	"backend/internal/contextx"
	"backend/internal/domain/sourcestream"
	"backend/internal/domain/unsmeta"
	"backend/internal/domain/unsv2"
	"backend/internal/repo"
	"backend/internal/testkit"

	"github.com/stretchr/testify/require"
)

type opcuaEndpointRuntime struct {
	sourcestream.ProtocolRuntime
	err error
}

func (r *opcuaEndpointRuntime) OPCUAEndpoints(context.Context, string) (sourcestream.OPCUAEndpointSecurity, error) {
	return sourcestream.OPCUAEndpointSecurity{}, r.err
}

func TestOPCUAEndpointDiscoveryDiagnostics(t *testing.T) {
	nativeEdgeTestProduct(t)
	protocol := &opcuaEndpointRuntime{}
	runtime := sourcestream.New(protocol, nil, "")
	defer runtime.Close()
	service := unsv2.New(unsmeta.New(), nil)
	service.SetSourceRuntime(runtime)
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, ResourceKeys: map[string]struct{}{"uns.source.manage": {}}})
	for _, tc := range []struct {
		name, code string
		err        error
	}{
		{"adapter", "SOURCE_RUNTIME_UNAVAILABLE", sourcestream.ErrUnavailable},
		{"device refused", "SOURCE_CONNECTION_REFUSED", sourcestream.WithNativeError(sourcestream.ErrDeviceConnect, &sourcestream.NativeErrorDetail{Code: "ECONNREFUSED", Message: "private transport details"})},
		{"unsupported profile", "UNSUPPORTED_CAPABILITY", &sourcestream.ValidationError{Field: "opcua.securityMode", Code: "unsupportedCapability"}},
		{"unknown driver failure", "RUNTIME_OPERATION_FAILED", sourcestream.WithNativeError(errors.New("protocol failed"), &sourcestream.NativeErrorDetail{Code: "Error", Message: "private endpoint details"})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			protocol.err = tc.err
			_, err := service.Execute(ctx, "sourceOpcuaEndpoints", []byte(`{"endpoint":"opc.tcp://fixture:4840"}`))
			var fault *unsv2.Fault
			require.ErrorAs(t, err, &fault)
			require.Equal(t, tc.code, fault.Code)
			require.NotContains(t, fault.Message, "private")
			require.Nil(t, fault.Diagnostic)
		})
	}
	_, err := service.Execute(ctx, "sourceOpcuaEndpoints", []byte(`{"endpoint":"http://fixture:4840"}`))
	var fault *unsv2.Fault
	require.ErrorAs(t, err, &fault)
	require.Equal(t, "INVALID_REQUEST", fault.Code)
}

func TestOPCUAEndpointDiscoveryRequiresSourceManage(t *testing.T) {
	nativeEdgeTestProduct(t)
	for _, operation := range []string{"sourceOpcuaEndpoints", "sourceOpcuaPointsDiscover"} {
		op, exists := unsv2.FindResourceOperation(operation)
		require.True(t, exists)
		require.False(t, unsv2.ResourceAllowed(context.Background(), op))
		ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, ResourceKeys: map[string]struct{}{"uns.source": {}}})
		require.False(t, unsv2.ResourceAllowed(ctx, op), "viewing Sources does not allow endpoint connections")
		subject := contextx.Subject{UserID: 1, ResourceKeys: map[string]struct{}{"uns.source.manage": {}}}
		require.True(t, unsv2.ResourceAllowed(contextx.WithSubject(context.Background(), subject), op))
		subject.APIKeyUsageType = repo.APIKeyUsageAppData
		require.False(t, unsv2.ResourceAllowed(contextx.WithSubject(context.Background(), subject), op), "App data keys cannot discover device endpoints")
	}
}

func TestOPCUAExplicitDiscoveryNodeIDByteBoundary(t *testing.T) {
	nativeEdgeTestProduct(t)
	testkit.NewTestDB(t)
	runtime := sourcestream.New(nil, nil, "")
	defer runtime.Close()
	service := unsv2.New(unsmeta.New(), nil)
	service.SetSourceRuntime(runtime)
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, ResourceKeys: map[string]struct{}{"uns.source.manage": {}, "uns.read": {}, "uns.write": {}}})
	created, err := runtime.CreateSource(ctx, sourcestream.SourceDefinition{
		Name: "NodeId boundary", Protocol: sourcestream.OPCUA, RuntimeLocation: "local", Endpoint: "opc.tcp://fixture:4840",
		OPCUA: &sourcestream.OPCUAOptions{SecurityMode: "None", SecurityPolicy: "None"},
	}, 0)
	require.NoError(t, err)
	for _, node := range []string{"s=" + strings.Repeat("a", 1021), "ns=1;s=" + strings.Repeat("测", 338) + "ab"} {
		require.Len(t, node, sourcestream.MaxOPCUANodeIDBytes)
		for _, suffix := range []string{"", "x"} {
			raw, err := json.Marshal(map[string]any{
				"id": strconv.FormatInt(created["id"].(int64), 10), "expectedRevision": created["revision"], "dryRun": true,
				"resourceRefs": []string{"opcua:" + node + suffix},
			})
			require.NoError(t, err)
			_, err = service.Execute(ctx, "sourceOpcuaPointsDiscover", raw)
			if suffix == "" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		}
	}
}

func TestDiscoveryAccessAppCurrentGrant(t *testing.T) {
	a := newAppAPI(t)
	key, _ := a.provision()
	subject, err := a.svc.App.Auth.AuthenticateAPIKey(context.Background(), key)
	require.NoError(t, err)
	ctx := contextx.WithSubject(context.Background(), subject)
	namespace, app, err := unsv2.DiscoveryAccess(ctx)
	require.NoError(t, err)
	require.True(t, namespace)
	require.True(t, app)
	a.apply(a.admin, 200, object{"opId": "restrict", "action": "meta.replace", "kind": "app", "id": "maintenance", "expectedRevision": 1, "data": appDocument([]string{"record:write"})})
	namespace, app, err = unsv2.DiscoveryAccess(ctx)
	require.NoError(t, err)
	require.False(t, namespace)
	require.True(t, app)
	doc := appDocument([]string{"record:read"})
	doc["status"] = "disabled"
	a.apply(a.admin, 200, object{"opId": "disable", "action": "meta.replace", "kind": "app", "id": "maintenance", "expectedRevision": 2, "data": doc})
	_, _, err = unsv2.DiscoveryAccess(ctx)
	require.Error(t, err)
	subject.APIKeyUsageType = repo.APIKeyUsageAppData
	subject.APIKeyAppID = ""
	_, _, err = unsv2.DiscoveryAccess(contextx.WithSubject(context.Background(), subject))
	require.Error(t, err)
}
