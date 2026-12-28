package sourcestream_test

// 校验平台代读的权限、资源范围、配置快照与只读操作；数据库使用隔离 testkit。
import (
	"backend/internal/testkit/scripttest"
	"context"
	"encoding/base64"
	"encoding/json"
	"testing"

	"backend/internal/contextx"
	domain "backend/internal/domain/sourcestream"
	"backend/internal/repo"
	"backend/internal/streamexec"
	"backend/internal/testkit"
	"github.com/stretchr/testify/require"
)

func TestSourceReaderAuthorizationAndReadOnlyBoundary(t *testing.T) {
	testkit.NewTestDB(t)
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, ResourceKeys: map[string]struct{}{
		"uns.source": {}, "uns.read": {}, "uns.stream.manage": {},
	}})
	runtime := &protocolFixture{resources: []domain.NativeResource{
		{ID: "opcua:temperature", Models: []domain.AccessModel{domain.Publish, domain.RequestReply}},
		{ID: "opcua:pressure", Models: []domain.AccessModel{domain.Publish}},
		{ID: "opcua:reset", Models: []domain.AccessModel{domain.RequestReply, domain.Subscribe}},
	}}
	s := domain.New(runtime, scripttest.New(t), base64.StdEncoding.EncodeToString(make([]byte, 32)))
	defer s.Close()
	def := domain.SourceDefinition{Name: "受控只读源", Protocol: domain.OPCUA, Endpoint: "opc.tcp://fixture:4840", RuntimeLocation: "local", OPCUA: &domain.OPCUAOptions{SecurityMode: "None", SecurityPolicy: "None", SamplingIntervalMs: 100, NodeIDs: []string{"temperature", "pressure", "reset"}}}
	view, err := s.CreateSource(ctx, def, 0)
	require.NoError(t, err)
	id := view["id"].(int64)
	_, err = testkit.SetLegacySourceState(ctx, s, id, 1, "enabled")
	require.NoError(t, err)
	_, err = s.Discover(ctx, id, 2, "")
	require.NoError(t, err)
	grants := []streamexec.SourceGrant{{Alias: "boiler", SourceID: id, ConfigRevision: 1, ReadResources: []string{"opcua:temperature", "opcua:reset"}}}
	read, err := s.SourceReader(ctx, grants)
	require.NoError(t, err)
	call := streamexec.SourceCall{ID: 1, Alias: "boiler", ResourceRef: "opcua:temperature", Input: json.RawMessage(`{}`)}
	data, err := read(context.Background(), call)
	require.NoError(t, err)
	require.JSONEq(t, `{"applied":{"operation":"read"}}`, string(data))
	require.Equal(t, 1, runtime.calls)
	for _, input := range []string{`{"operation":"write","value":100}`, `null`, `[]`, `broken`} {
		bad := call
		bad.Input = json.RawMessage(input)
		_, err = read(ctx, bad)
		require.ErrorIs(t, err, streamexec.ErrSourceDenied)
	}
	bad := call
	bad.ResourceRef = "opcua:reset"
	_, err = read(ctx, bad)
	require.ErrorIs(t, err, streamexec.ErrSourceDenied, "Methods cannot be read as Variables")
	bad.ResourceRef = "opcua:unknown"
	_, err = read(ctx, bad)
	require.ErrorIs(t, err, streamexec.ErrSourceDenied)
	require.Equal(t, 1, runtime.calls, "rejected calls must never reach protocol runtime")
	// 修改调用方原清单，不能增加可读的已发现点位。
	grants[0].ReadResources[0] = "opcua:pressure"
	bad.ResourceRef = "opcua:pressure"
	_, err = read(ctx, bad)
	require.ErrorIs(t, err, streamexec.ErrSourceDenied)
	// 停用时禁止读取；恢复后原配置快照仍然有效。
	view, err = s.SetSourceState(ctx, id, currentSourceRevision(t, ctx, s, id), "disabled", "")
	require.NoError(t, err)
	_, err = read(ctx, call)
	require.Error(t, err)
	require.Equal(t, 1, runtime.calls)
	view, err = s.SetSourceState(ctx, id, view["revision"].(int64), "enabled", "")
	require.NoError(t, err)
	require.EqualValues(t, 1, view["configRevision"])
	_, err = read(ctx, call)
	require.NoError(t, err)
	require.Equal(t, 2, runtime.calls)
	// 通过正式配置写入路径生成新修订，旧授权不得继续使用。
	def.Endpoint = "opc.tcp://fixture:4841"
	view, err = s.UpdateSource(ctx, id, view["revision"].(int64), def, "")
	require.NoError(t, err)
	require.EqualValues(t, 2, view["configRevision"])
	_, err = read(ctx, call)
	require.ErrorIs(t, err, repo.ErrConflict)
	require.Equal(t, 2, runtime.calls)
	_, err = s.SourceReader(context.Background(), grants)
	require.ErrorIs(t, err, domain.ErrForbidden)
	for _, missing := range []string{"uns.source", "uns.read", "uns.stream.manage"} {
		keys := map[string]struct{}{"uns.source": {}, "uns.read": {}, "uns.stream.manage": {}}
		delete(keys, missing)
		_, err = s.SourceReader(contextx.WithSubject(ctx, contextx.Subject{UserID: 1, ResourceKeys: keys}), grants)
		require.ErrorIs(t, err, domain.ErrForbidden)
	}
}
