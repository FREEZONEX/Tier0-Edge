package mcpserver

import (
	"encoding/json"
	"testing"

	"backend/internal/domain/unsv2"
	"github.com/stretchr/testify/require"
)

func TestSanitizeResourceOutputRedactsSecretsAndPreservesSourceCredentialRef(t *testing.T) {
	aggOut, err := sanitizeResourceOutput("recordAggregatePipeline", "/uns/records/aggregate", map[string]any{
		"items": []any{
			map[string]any{
				"device":   "plc-1",
				"password": "super-secret-password",
				"apiKey":   "sk-live-secret",
			},
		},
	})
	require.NoError(t, err)
	rawAgg, err := json.Marshal(aggOut)
	require.NoError(t, err)
	require.NotContains(t, string(rawAgg), "super-secret-password")
	require.NotContains(t, string(rawAgg), "sk-live-secret")
	require.Contains(t, string(rawAgg), "plc-1")

	srcOut, err := sanitizeResourceOutput("sourceDocumentGet", "/uns/sources/documents/get", map[string]any{
		"id":       "42",
		"revision": 3,
		"document": map[string]any{
			"protocol":      "http",
			"endpoint":      "https://plc.local",
			"credentialRef": "opaque-ref-123",
			"token":         "raw-bearer-leak",
		},
	})
	require.NoError(t, err)
	rawSrc, err := json.Marshal(srcOut)
	require.NoError(t, err)
	require.Contains(t, string(rawSrc), "opaque-ref-123")
	require.NotContains(t, string(rawSrc), "raw-bearer-leak")

	updateOp, ok := unsv2.FindResourceOperation("sourceDocumentUpdate")
	require.True(t, ok)
	require.True(t, sourceInlineCredentialBlocked(updateOp, json.RawMessage(`{"id":"42","document":{"password":"secret"}}`)))
	require.False(t, sourceInlineCredentialBlocked(updateOp, json.RawMessage(`{"id":"42","document":{"name":"PLC-1"}}`)))
}
