package sourcestream

import (
	"testing"

	auditdomain "backend/internal/domain/audit"
	"backend/internal/types"
	"github.com/stretchr/testify/require"
)

func TestSourceStreamAuditMeta(t *testing.T) {
	cases := []struct {
		action string
		res    string
		biz    string
		ok     bool
	}{
		{"OpenapiSourceCreate", auditdomain.ResTypeSource, auditdomain.BizCreate, true},
		{"OpenapiSourceCredentialSave", auditdomain.ResTypeSource, auditdomain.BizCredential, true},
		{"OpenapiStreamDeploy", auditdomain.ResTypeStream, auditdomain.BizDeploy, true},
		{"OpenapiStreamRollback", auditdomain.ResTypeStream, auditdomain.BizRollback, true},
		{"OpenapiStreamInvoke", auditdomain.ResTypeStream, auditdomain.BizInvoke, true},
		{"OpenapiSourceList", "", "", false},
		{"OpenapiStreamValidate", "", "", false},
	}
	for _, c := range cases {
		t.Run(c.action, func(t *testing.T) {
			res, biz, ok := sourceStreamAuditMeta(c.action)
			require.Equal(t, c.ok, ok)
			require.Equal(t, c.res, res)
			require.Equal(t, c.biz, biz)
		})
	}
}

func TestSourceStreamAuditTarget(t *testing.T) {
	id, name, detail := sourceStreamAuditTarget("OpenapiSourceCreate", &types.SourceSaveReq{Document: map[string]any{"name": "PLC-1"}})
	require.Empty(t, id)
	require.Equal(t, "PLC-1", name)
	require.NotNil(t, detail)

	id, _, detail = sourceStreamAuditTarget("OpenapiStreamRollback", &types.StreamRollbackReq{StreamId: 42, VersionId: 3})
	require.Equal(t, "42", id)
	require.Equal(t, "3", detail["versionId"])

	id, _, detail = sourceStreamAuditTarget("OpenapiSourceCredentialSave", &types.SourceCredentialSaveReq{SourceId: 7, Kind: "password", Secret: "do-not-record"})
	require.Equal(t, "7", id)
	require.Equal(t, "password", detail["credentialKind"])
	require.NotContains(t, detail, "secret")
}

func TestEnvelopeResourceID(t *testing.T) {
	require.Equal(t, "9", envelopeResourceID(&types.SourceStreamEnvelope{Data: map[string]any{"streamId": float64(9)}}))
	require.Equal(t, "11", envelopeResourceID(&types.SourceStreamEnvelope{Data: map[string]any{"id": "11"}}))
	require.Empty(t, envelopeResourceID(nil))
}
