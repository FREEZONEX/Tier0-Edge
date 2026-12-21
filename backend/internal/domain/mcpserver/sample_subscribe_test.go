package mcpserver

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/unsv2"
	"backend/internal/infra/samplestream"
	"backend/internal/repo"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

func sampleSubscribeTestSubject() contextx.Subject {
	return contextx.Subject{
		AuthType: "apiKey", APIKeyID: 91, KeyType: "service",
		APIKeyPermission: repo.APIKeyPermissionFull,
		ResourceKeys:     map[string]struct{}{"uns.read": {}, "uns.write": {}},
	}
}

func TestSampleSubscriptionManagementToolsAndMutations(t *testing.T) {
	t.Setenv("TIER0_RUNTIME_MODE", "native")

	subject := sampleSubscribeTestSubject()
	ctx := contextx.WithSubject(context.Background(), subject)
	service := &Service{}
	names := []string{
		"sampleSubscriptionCreate", "sampleSubscriptionGet", "sampleSubscriptionRegister",
		"sampleSubscriptionUnregister", "sampleSubscriptionDelete",
	}
	for _, name := range names {
		operation, ok := unsv2.FindResourceOperation(name)
		require.True(t, ok, name)
		require.NotNil(t, operation.MCP, name)
		require.True(t, *operation.MCP, name)
		require.True(t, resourceExecutable(ctx, operation), name)
	}
	require.True(t, resourceReadOnly(mustResourceOperation(t, "sampleSubscriptionGet")))
	for _, name := range []string{"sampleSubscriptionCreate", "sampleSubscriptionRegister", "sampleSubscriptionUnregister", "sampleSubscriptionDelete"} {
		require.False(t, resourceReadOnly(mustResourceOperation(t, name)), name)
		require.True(t, resourceMutating(mustResourceOperation(t, name)), name)
	}
	// The raw SSE endpoint remains HTTP-only; MCP uses the bounded tool below.
	sampleOperation := mustResourceOperation(t, "sampleSubscribe")
	require.NotNil(t, sampleOperation.MCP)
	require.False(t, *sampleOperation.MCP)
	require.False(t, resourceExecutable(ctx, sampleOperation))
	view := operationView(ctx, operation{Name: "sampleSubscribe", Handler: "UnsV2SampleSubscribe", Suffix: "/uns/samples:subscribe"})
	require.Equal(t, "GET", view["method"])
	require.Equal(t, true, view["mcpExecutable"])
	require.Equal(t, []string{sampleSubscribeToolName}, view["mcpTools"])

	allowed := map[string]map[string]any{}
	for _, definition := range service.allowedTools(ctx) {
		raw, err := json.Marshal(definition)
		require.NoError(t, err)
		var view map[string]any
		require.NoError(t, json.Unmarshal(raw, &view))
		allowed[definition.name] = view
	}
	for _, name := range append([]string{"uns_sample_subscribe"}, []string{
		"uns_sample_subscription_create", "uns_sample_subscription_get", "uns_sample_subscription_register",
		"uns_sample_subscription_unregister", "uns_sample_subscription_delete",
	}...) {
		require.Contains(t, allowed, name)
	}
	require.Equal(t, true, allowed["uns_sample_subscribe"]["readOnly"])
	require.Equal(t, true, allowed["uns_sample_subscription_get"]["readOnly"])
	for _, name := range []string{"uns_sample_subscription_create", "uns_sample_subscription_register", "uns_sample_subscription_unregister", "uns_sample_subscription_delete"} {
		require.Equal(t, false, allowed[name]["readOnly"], name)
	}

	routes := map[string]codeRoute{}
	for _, route := range service.codeRoutes(ctx) {
		routes[route.operation.Name] = route
	}
	require.Equal(t, "uns_sample_subscription_register", routes["sampleSubscriptionRegister"].tool)
	require.NotContains(t, routes, "sampleSubscribe")
	route, args, err := service.resolveCodeRequest(ctx, apiRequest{
		Method: "POST", Path: "/openapi/v2/uns/sample-subscriptions:register",
		Body: json.RawMessage(`{"subscriptionId":"sub_1","collectionId":"orders","recordIds":["r1"],"expectedVersion":1}`),
	})
	require.NoError(t, err)
	require.Equal(t, "sampleSubscriptionRegister", route.operation.Name)
	require.Equal(t, "uns_sample_subscription_register", route.tool)
	require.Equal(t, "sub_1", args["subscriptionId"])
	spec := service.codeSpec(ctx)
	require.Contains(t, spec, "/openapi/v2/uns/sample-subscriptions:register")
	require.NotContains(t, spec, "/openapi/v2/uns/samples:subscribe")

	// App data keys only receive explicitly appAllowed operations.
	app := contextx.Subject{
		AuthType: "apiKey", KeyType: "app", APIKeyUsageType: repo.APIKeyUsageAppData, APIKeyAppID: "runtime-app",
		APIKeyPermission: repo.APIKeyPermissionRead,
		ResourceKeys:     map[string]struct{}{"uns.read": {}},
	}
	appAllowed := map[string]bool{}
	for _, definition := range service.allowedTools(contextx.WithSubject(context.Background(), app)) {
		appAllowed[definition.name] = true
	}
	require.True(t, appAllowed["uns_sample_subscribe"])
	require.True(t, appAllowed["uns_sample_subscription_create"])
}

func mustResourceOperation(t *testing.T, name string) unsv2.ResourceOperation {
	t.Helper()
	operation, ok := unsv2.FindResourceOperation(name)
	require.True(t, ok, name)
	return operation
}

func TestSampleSubscribeToolValidationAndSchema(t *testing.T) {
	t.Setenv("TIER0_RUNTIME_MODE", "native")

	subject := sampleSubscribeTestSubject()
	server := mcp.NewServer(&mcp.Implementation{Name: "sample-subscribe-test", Version: "1"}, nil)
	(&Service{}).addSampleSubscribeTool(server, subject)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ct, st := mcp.NewInMemoryTransports()
	session, err := server.Connect(ctx, st, nil)
	require.NoError(t, err)
	defer session.Close()
	client, err := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil).Connect(ctx, ct, nil)
	require.NoError(t, err)
	defer client.Close()

	tools, err := client.ListTools(ctx, nil)
	require.NoError(t, err)
	require.Len(t, tools.Tools, 1)
	require.Equal(t, sampleSubscribeToolName, tools.Tools[0].Name)
	require.True(t, tools.Tools[0].Annotations.ReadOnlyHint)
	schema, err := json.Marshal(tools.Tools[0].InputSchema)
	require.NoError(t, err)
	for _, field := range []string{"subscriptionId", "collectionId", "recordIds", "includeSnapshot", "freshnessMs", "maxEvents", "timeoutMs"} {
		require.Contains(t, string(schema), `"`+field+`"`)
	}

	reply, err := client.CallTool(ctx, &mcp.CallToolParams{Name: sampleSubscribeToolName, Arguments: map[string]any{"maxEvents": 201}})
	require.NoError(t, err)
	require.True(t, reply.IsError)
	var failure struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal([]byte(reply.Content[0].(*mcp.TextContent).Text), &failure))
	require.Equal(t, "INVALID_REQUEST", failure.Error.Code)
}

func TestCodeModeExposesBoundedSampleSubscribe(t *testing.T) {
	t.Setenv("TIER0_RUNTIME_MODE", "native")

	subject := sampleSubscribeTestSubject()
	server := mcp.NewServer(&mcp.Implementation{Name: "code-mode-test", Version: "1"}, nil)
	(&Service{}).addCodeTools(server, subject)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ct, st := mcp.NewInMemoryTransports()
	session, err := server.Connect(ctx, st, nil)
	require.NoError(t, err)
	defer session.Close()
	client, err := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil).Connect(ctx, ct, nil)
	require.NoError(t, err)
	defer client.Close()
	tools, err := client.ListTools(ctx, nil)
	require.NoError(t, err)
	names := map[string]bool{}
	for _, tool := range tools.Tools {
		names[tool.Name] = true
	}
	for _, name := range []string{"docs", "search", "execute", "whoami", sampleSubscribeToolName} {
		require.True(t, names[name], name)
	}
	require.False(t, names["uns_sample_subscription_create"], "management operations are invoked through execute in Code Mode")
}

func TestSampleSubscribeResultRedactsCredentialFields(t *testing.T) {
	events := []samplestream.CollectedEvent{{
		Name: "change",
		Data: samplestream.SampleFrame{
			Point:   samplestream.Point{CollectionID: "machines", RecordID: "a"},
			Data:    json.RawMessage(`{"value":1,"password":"stream-secret"}`),
			Time:    1000,
			Quality: "Good",
		},
	}}
	value, err := sampleSubscribeResult(events, "sub_1")
	require.NoError(t, err)
	raw, err := json.Marshal(value)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "stream-secret")
	require.Contains(t, string(raw), "[REDACTED]")
	require.Equal(t, "subscription", value["mode"])
	require.Equal(t, "sub_1", value["subscriptionId"])
	require.Equal(t, 1, value["eventCount"])
}
