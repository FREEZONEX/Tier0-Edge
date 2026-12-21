// 验证 EtherCAT 仅使用本地主站，资源发现只暴露已配置的只读点，缺少运行时有明确诊断。
package sourceprotocol

import (
	"encoding/json"
	"testing"

	"backend/internal/domain/sourcestream"
	"backend/internal/industrialread"
	"backend/internal/industrialread/wire"
	"github.com/stretchr/testify/require"
)

func TestEtherCATLocalReadOnly(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	h := industrialHandler{sourcestream.EtherCAT}
	const ref = "ethercat:deviceType"
	r := wireRequest{Definition: sourcestream.SourceDefinition{
		Protocol: sourcestream.EtherCAT, Endpoint: "ethercat://local/0",
		Industrial: json.RawMessage(`{"points":[{"id":"deviceType","address":"0:0x1000:0:uint32"}]}`),
	}}
	ctx := t.Context()
	_, err := h.reader(r)
	require.Error(t, err)
	r.Definition.Industrial = json.RawMessage(`{}`)
	initial, err := h.Discover(ctx, r)
	require.NoError(t, err)
	require.Empty(t, initial)
	_, err = h.Invoke(ctx, r, ref, nil)
	require.ErrorContains(t, err, "undeclared")
	r.Definition.WatchIndustrial = &industrialread.Acquisition{PollIntervalMs: 1000, Points: []wire.ScalarPoint{{ID: "deviceType", Address: "0:0x1000:0:uint32", Count: 1}}}
	src, err := h.reader(r)
	require.NoError(t, err)
	resources, err := h.Discover(ctx, r)
	require.NoError(t, err)
	require.Len(t, resources, 1)
	require.Equal(t, ref, resources[0].ID)
	require.Equal(t, []sourcestream.AccessModel{sourcestream.Publish}, resources[0].Models)
	require.Equal(t, true, resources[0].Metadata["readOnly"])
	_, err = src.ReadAt(ctx, "127.0.0.1:1234", ref)
	require.Error(t, err)
	_, err = h.Invoke(ctx, r, ref, map[string]any{"operation": "write", "value": 1})
	require.ErrorContains(t, err, "write unavailable")
	_, err = h.Invoke(ctx, r, "ethercat:other", nil)
	require.ErrorContains(t, err, "undeclared")
	err = h.Probe(ctx, r)
	require.Error(t, err)
	detail := fieldbusProbeDiagnostic(err, sourcestream.NativeErrorInfo(err))
	require.NotNil(t, detail)
	require.Equal(t, "SOURCE_ETHERCAT_UNAVAILABLE", detail.Code)
	for _, endpoint := range []string{"ethercat://local/01", "ethercat://local/256", "ethercat://remote/0", "ethercat://local/0?x", "ethercat://local/../0", "ethercat://local/0#", "tcp://host:1234", "serial://local/0"} {
		r.Definition.Endpoint = endpoint
		_, err = h.reader(r)
		require.Error(t, err, endpoint)
	}
}
