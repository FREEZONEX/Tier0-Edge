package mcpserver

import (
	"context"
	"encoding/json"
	"testing"

	"backend/internal/contextx"
	"backend/internal/domain/sourcestream"
	"backend/internal/domain/unsmeta"
	"backend/internal/domain/unsv2"
	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

func TestAgentModbusRegistrationPacket(t *testing.T) {
	t.Setenv("TIER0_RUNTIME_MODE", "native")
	testkit.NewTestDB(t)
	runtime := sourcestream.New(nil, nil, "")
	defer runtime.Close()
	uns := unsv2.New(unsmeta.New(), nil)
	uns.SetSourceRuntime(runtime)
	subject := contextx.Subject{UserID: 1, AuthType: "apiKey", APIKeyPermission: repo.APIKeyPermissionFull,
		ResourceKeys: map[string]struct{}{"uns.read": {}, "uns.write": {}, "uns.source": {}, "uns.source.manage": {}}}
	server := mcp.NewServer(&mcp.Implementation{Name: "source-test", Version: "1"}, nil)
	(&Service{uns: uns}).addResourceTools(server, subject)
	ct, st := mcp.NewInMemoryTransports()
	ctx := context.Background()
	session, err := server.Connect(ctx, st, nil)
	require.NoError(t, err)
	defer session.Close()
	client, err := mcp.NewClient(&mcp.Implementation{Name: "test-agent", Version: "1"}, nil).Connect(ctx, ct, nil)
	require.NoError(t, err)
	defer client.Close()

	call := func(operation string, args map[string]any) map[string]any {
		t.Helper()
		reply, err := client.CallTool(ctx, &mcp.CallToolParams{Name: resourceToolName(operation), Arguments: args})
		require.NoError(t, err)
		body := reply.Content[0].(*mcp.TextContent).Text
		require.False(t, reply.IsError, body)
		var result map[string]any
		require.NoError(t, json.Unmarshal([]byte(body), &result))
		return result
	}
	ranges := []any{map[string]any{"id": "temperature", "table": "holding-register", "address": 18504, "quantity": 2, "writable": false}}
	created := call("sourceDocumentCreate", map[string]any{"document": map[string]any{
		"name": "Brewery", "protocol": "modbus-tcp", "endpoint": "tcp://localhost:502", "runtimeLocation": "local",
		"modbus": map[string]any{"unitId": 10, "ranges": ranges, "registrationPacket": "FIRST"},
	}})
	get := func() map[string]any {
		return call("sourceDocumentGet", map[string]any{"id": created["id"], "view": "full"})
	}
	current := get()
	options := current["document"].(map[string]any)["modbus"].(map[string]any)
	require.Equal(t, "FIRST", options["registrationPacket"])
	for _, packet := range []string{"TASTEK", ""} {
		call("sourceDocumentUpdate", map[string]any{"id": current["id"], "expectedRevision": current["revision"],
			"patch": map[string]any{"modbus": map[string]any{"registrationPacket": packet}}})
		current = get()
		options = current["document"].(map[string]any)["modbus"].(map[string]any)
		saved, _ := options["registrationPacket"].(string)
		require.Equal(t, packet, saved)
		require.EqualValues(t, 10, options["unitId"])
		got, err := json.Marshal(options["ranges"])
		require.NoError(t, err)
		want, err := json.Marshal(ranges)
		require.NoError(t, err)
		require.JSONEq(t, string(want), string(got))
	}
}
