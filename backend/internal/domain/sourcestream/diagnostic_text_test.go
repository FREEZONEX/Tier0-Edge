package sourcestream

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"backend/internal/streamexec"
	"github.com/stretchr/testify/require"
)

func TestDiagnosticRedaction(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"opc.tcp://joe:private@host:123/ns?token=private&id=17 refused", "opc.tcp://joe:[REDACTED]@host:123/ns?token=[REDACTED]&id=17 refused"},
		{"密码=秘密 设备未上线", "密码=[REDACTED] 设备未上线"},
		{"Authorization: Bearer private\nreason: bad device", "Authorization: [REDACTED]\nreason: bad device"},
		{"authorization: Token private, reason=denied", "authorization: [REDACTED], reason=denied"},
		{"Cookie: first=private; second=private\ntimeout", "Cookie: [REDACTED]\ntimeout"},
		{`{"access_token":"private","msg":"invalid pressure","password":"two words"}`, `{"access_token":[REDACTED],"msg":"invalid pressure","password":[REDACTED]}`},
		{"const apiKey = 'private'; throw new Error('bad range');", "const apiKey = [REDACTED]; throw new Error('bad range');"},
		{"read /device/123: connection refused, retry=3", "read /device/123: connection refused, retry=3"},
	} {
		got := maskDiagnostic(tc.input)
		require.Equal(t, tc.want, got)
		require.Equal(t, got, maskDiagnostic(got))
	}
	ctx, guard := WithProgramSecretGuard(context.Background())
	guard.observeCredential(Credential{Secret: "device-value"})
	guard.observeData(json.RawMessage(`{"rows":[{"refresh_token":"session-value","Authorization":"Bearer example-credential"}]}`))
	input := json.RawMessage(`{"nested":[{"clientSecret":"input-value"}]}`)
	failure := &streamexec.ScriptFailure{Message: "invalid: input-value"}
	err := observedProgramFailure{errors.Join(failure, streamexec.ErrExecution), &RunError{Message: "device-value unreachable"}}
	logs := []streamexec.Log{{Message: "sensor session-value example-credential"}}
	redactExecution(ctx, input, logs, err)
	require.Equal(t, "sensor [REDACTED] [REDACTED]", logs[0].Message)
	require.Equal(t, "invalid: [REDACTED]", failure.Message)
	require.Equal(t, "[REDACTED] unreachable", err.hostError.Message)
	result := streamexec.ProgramResult{Data: json.RawMessage(`"session-value"`)}
	guard.RedactResult(&result)
	require.JSONEq(t, `"session-value"`, string(result.Data))
}
