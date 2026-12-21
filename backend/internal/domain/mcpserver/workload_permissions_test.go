package mcpserver

// 验证 Code Mode 按当前平台 Key 展示管理入口，并保留 OAuth 与 App 运行时边界。
import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/fleetapi"
	"backend/internal/domain/sourcestream"
	"backend/internal/domain/unsv2"
	"backend/internal/repo"
	"github.com/dop251/goja"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

func TestCodeModeAppManagementUsesCurrentPrincipal(t *testing.T) {
	// Test shared authorization independently of host-bound license activation.
	t.Setenv("TIER0_RUNTIME_MODE", "native")
	base := contextx.Subject{AuthType: "apiKey", APIKeyID: 91, KeyType: "service", APIKeyUsageType: "internal", APIKeyPermission: repo.APIKeyPermissionFull,
		ResourceKeys: map[string]struct{}{"uns.read": {}, "uns.write": {}, "stream.requests.manage": {}}}
	for _, tc := range []struct {
		name string
		edit func(*contextx.Subject)
		want bool
	}{
		{"platform service", func(*contextx.Subject) {}, true},
		{"personal", func(s *contextx.Subject) { s.UserID, s.KeyType = 7, "personal" }, true},
		{"OAuth", func(s *contextx.Subject) {
			s.UserID, s.MCPRestricted, s.MCPScopes = 7, true, []string{"uns.app.manage", "uns.write"}
		}, false},
		{"App runtime", func(s *contextx.Subject) {
			s.KeyType, s.APIKeyUsageType, s.APIKeyAppID = "app", repo.APIKeyUsageAppData, "runtime-app"
		}, false},
		{"read only", func(s *contextx.Subject) { s.APIKeyPermission = repo.APIKeyPermissionRead }, false},
		{"missing write", func(s *contextx.Subject) {
			s.ResourceKeys = map[string]struct{}{"uns.read": {}, "stream.requests.manage": {}}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			subject := base
			tc.edit(&subject)
			routes := (&Service{}).codeRoutes(contextx.WithSubject(context.Background(), subject))
			available := map[string]bool{}
			for _, route := range routes {
				available[route.operation.Name] = true
				if route.operation.Name == "streamRequestGrantSet" {
					operation, found := unsv2.FindResourceOperation(route.operation.Name)
					require.True(t, found)
					require.NotEmpty(t, operation.Mutation, "grant changes must not be advertised as reads")
				}
			}
			for _, name := range []string{"appStreamPolicyGet", "appStreamPolicyUpdate", "streamRequestGrantGet", "streamRequestGrantSet", "appStreamAccessList"} {
				require.Equal(t, tc.want, available[name], name)
			}
		})
	}
}

func TestStreamObservationUsesExecutionNodeAndActualOutputNode(t *testing.T) {
	for _, mode := range []string{"local", "edge-cloud", "failed-readback", "diagnose-constraint", "diagnose-source-receipt", "request-flat"} {
		t.Run(mode, func(t *testing.T) {
			vm := goja.New()
			var calls []apiRequest
			require.NoError(t, vm.Set("__observationPause", func() { t.Fatal("terminal evidence should not poll") }))
			require.NoError(t, vm.Set("__tier0Host", func(raw string) map[string]any {
				var req apiRequest
				require.NoError(t, json.Unmarshal([]byte(raw), &req))
				calls = append(calls, req)
				var value any
				status, rawJSON := 200, false
				switch req.Path {
				case "/openapi/v2/uns/streams/documents/get":
					value = map[string]any{"id": "42", "activeRelease": 2, "activeVersion": "1002"}
				case "/openapi/v2/uns/streams/runs/list":
					run := map[string]any{"id": "run-1", "release": 2, "entryId": "collect", "status": "succeeded", "createdAt": 2000,
						"summary": map[string]any{"committed": true, "targets": []any{map[string]any{"collectionId": "output", "location": "local", "status": "succeeded"}}}}
					if mode == "edge-cloud" {
						run["summary"] = map[string]any{"committed": true, "targets": []any{map[string]any{"collectionId": "output", "location": "cloud", "status": "succeeded", "centerCommitted": true}}}
					}
					if mode == "failed-readback" || mode == "diagnose-constraint" {
						run["status"] = "partial-failure"
						run["summary"] = map[string]any{"committed": false}
						run["error"] = map[string]any{"code": "COMPUTED_CONSTRAINT_FAILED", "stage": "uns_commit", "path": "/outputs/0/recordId", "reason": "invalid record ID", "repair": "Fix the generating expression"}
					}
					value = map[string]any{"list": []any{run}, "checkedAt": 2001}
					if mode == "diagnose-source-receipt" {
						value = map[string]any{"list": []any{}, "checkedAt": 2001}
					}
				case "/openapi/v2/uns/streams/observation/get":
					value = map[string]any{"activeRelease": 2, "diagnostics": map[string]any{
						"release": "1002", "state": "writeCommitted", "latestRun": nil,
						"evidence": map[string]any{"commitEvidenceRuns": 1, "committedWrites": 1},
					}}
				case "/openapi/v2/uns/collections/output/records:find":
					value = map[string]any{"items": []any{map[string]any{"id": "record-1", "updatedAt": 2000, "revision": 1, "data": map[string]any{"secret": "not returned by observation"}}}}
					if mode == "failed-readback" {
						status = 503
						value = nil
					}
				case "/openapi/v2/stream-requests/site.read/describe":
					value, rawJSON = map[string]any{"code": "site.read", "contractVersion": "1"}, true
				default:
					t.Fatalf("unexpected helper route: %s", req.Path)
				}
				body := value
				if !rawJSON {
					body = map[string]any{"code": status, "data": value, "requestId": "observed-request"}
				}
				if status != 200 {
					body = map[string]any{"code": status, "error": map[string]any{"code": "TEMPORARILY_UNAVAILABLE"}}
				}
				encoded, err := json.Marshal(body)
				require.NoError(t, err)
				return map[string]any{"status": status, "contentType": "application/json", "body": string(encoded), "rawJSON": rawJSON}
			}))
			_, err := vm.RunString(executePrelude)
			require.NoError(t, err)
			code := `tier0.observeStream({streamId:"42",release:2,entryId:"collect",collectionId:"output",since:1000,filter:{_id:"record-1"}})`
			if mode == "edge-cloud" {
				code = `tier0.observeStream({streamId:"42",release:2,entryId:"collect",collectionId:"output",since:1000,filter:{_id:"record-1"},fleetNodeId:"edge-1",collectionLocation:"cloud"})`
			}
			if mode == "diagnose-constraint" || mode == "diagnose-source-receipt" {
				code = `tier0.diagnoseStream({streamId:"42"})`
			}
			if mode == "request-flat" {
				code = `tier0.request({method:"POST",path:"/openapi/v2/stream-requests/site.read/describe",body:{}})`
			}
			out, err := vm.RunString(code)
			require.NoError(t, err)
			promise := out.Export().(*goja.Promise)
			require.Equal(t, goja.PromiseStateFulfilled, promise.State(), promise.Result())
			view := promise.Result().Export().(map[string]any)
			switch mode {
			case "local", "edge-cloud":
				require.Equal(t, "runAndRecordsObserved", view["state"])
			case "failed-readback":
				require.Equal(t, "runFailed", view["state"])
				require.Equal(t, "unavailable", view["readback"])
				require.NotEmpty(t, view["evidenceErrors"])
				require.Contains(t, view["runs"].([]any)[0].(map[string]any)["error"], "path")
			case "diagnose-constraint":
				require.Equal(t, "STREAM_DIAG_COMMIT_FAILED", view["diagnostics"].(map[string]any)["code"])
			case "diagnose-source-receipt":
				diagnostics := view["diagnostics"].(map[string]any)
				require.Equal(t, "STREAM_DIAG_WRITE_COMMITTED", diagnostics["code"])
				require.EqualValues(t, 1, diagnostics["evidence"].(map[string]any)["committedWrites"])
			case "request-flat":
				require.Equal(t, "site.read", view["data"].(map[string]any)["code"])
			}
			for _, call := range calls {
				if mode == "edge-cloud" && call.Path != "/openapi/v2/uns/collections/output/records:find" {
					require.Equal(t, "edge-1", call.FleetNodeID)
				} else {
					require.Empty(t, call.FleetNodeID)
				}
			}
		})
	}
}

func TestPublishedRequestMCPDiscoveryUsesItsOwnPermissions(t *testing.T) {
	base := contextx.Subject{AuthType: "apiKey", APIKeyID: 91, KeyType: "service", APIKeyPermission: repo.APIKeyPermissionFull, ResourceKeys: map[string]struct{}{"uns.read": {}, "stream.requests.invoke": {}}}
	service := &Service{fleet: &fleetapi.Service{SourceStream: sourcestream.New(nil, nil, "")}}
	for _, oauth := range []bool{false, true} {
		subject := base
		if oauth {
			subject.AuthType = "mcpOAuth"
			subject.UserID = 7
			subject.MCPGrantID = "grant-1"
			subject.MCPRestricted = true
			subject.MCPScopes = []string{"uns.read", "stream.requests.invoke"}
		}
		ctx := contextx.WithSubject(context.Background(), subject)
		routes := map[string]codeRoute{}
		for _, route := range service.codeRoutes(ctx) {
			routes[route.operation.Name] = route
		}
		require.Contains(t, routes, "streamRequestInvoke")
		require.NotContains(t, routes, "streamRequestDiscover", "invocation does not grant Request discovery")
		route, args, err := service.resolveCodeRequest(ctx, apiRequest{Method: "POST", Path: "/openapi/v2/stream-requests/site.read/invoke", Body: json.RawMessage(`{"input":null,"idempotencyKey":"same-intent"}`)})
		require.NoError(t, err)
		require.Equal(t, "stream_request_invoke", route.tool)
		require.Equal(t, "site.read", args["requestCode"])
		if oauth {
			subject.MCPScopes = []string{"uns.read"}
			require.False(t, streamRequestAllowed(contextx.WithSubject(context.Background(), subject), "streamRequestInvoke"))
		}
	}
}

func TestRecordTransactionMCPAllowsRawDataWriterWithoutOAuthConsent(t *testing.T) {
	t.Setenv("TIER0_RUNTIME_MODE", "native")
	base := contextx.Subject{AuthType: "apiKey", UserID: 7, APIKeyID: 92, KeyType: "personal", APIKeyPermission: repo.APIKeyPermissionWrite,
		ResourceKeys: map[string]struct{}{"uns.read": {}, "uns.write": {}}}
	for _, tc := range []struct {
		name string
		edit func(*contextx.Subject)
		want bool
	}{
		{"raw data writer", func(*contextx.Subject) {}, true},
		{"App runtime", func(s *contextx.Subject) {
			s.APIKeyAppID = "app-runtime"
			s.APIKeyUsageType = repo.APIKeyUsageAppData
			s.KeyType = "app"
		}, false},
		{"OAuth without write consent", func(s *contextx.Subject) {
			s.AuthType = "mcpOAuth"
			s.APIKeyID = 0
			s.MCPGrantID = "read-grant"
			s.MCPRestricted = true
			s.MCPScopes = []string{"uns.read"}
		}, false},
		{"OAuth with write consent", func(s *contextx.Subject) {
			s.AuthType = "mcpOAuth"
			s.APIKeyID = 0
			s.MCPGrantID = "write-grant"
			s.MCPRestricted = true
			s.MCPScopes = []string{"uns.read", "uns.write"}
		}, true},
		{"missing write resource", func(s *contextx.Subject) { s.ResourceKeys = map[string]struct{}{"uns.read": {}} }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			subject := base
			tc.edit(&subject)
			require.Equal(t, tc.want, scopedBatchAllowed(contextx.WithSubject(context.Background(), subject), "recordTransactionExecute"))
		})
	}
}

func TestWhoamiIdentifiesPlatformKeyWithoutHuman(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	(&Service{}).addCodeTools(server, contextx.Subject{AuthType: "apiKey", APIKeyID: 91, APIKeyName: "Builder", KeyType: "service", ResourceKeys: map[string]struct{}{}})
	ct, st := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, st, nil)
	require.NoError(t, err)
	defer ss.Close()
	client, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, ct, nil)
	require.NoError(t, err)
	defer client.Close()
	result, err := client.CallTool(ctx, &mcp.CallToolParams{Name: "whoami", Arguments: map[string]any{}})
	require.NoError(t, err)
	require.False(t, result.IsError)
	var identity map[string]any
	require.NoError(t, json.Unmarshal([]byte(result.Content[0].(*mcp.TextContent).Text), &identity))
	require.Equal(t, "key:91", identity["id"])
	require.Equal(t, "service", identity["kind"])
	require.Equal(t, "0", identity["userId"])
	require.Equal(t, "Builder", identity["name"])
}
