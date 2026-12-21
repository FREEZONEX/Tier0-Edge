// TASK-028 ReadyzLogic 单元测试：
//
//	目标：覆盖就绪检查入口。
//	正常路径：依赖各检查一次，返回当前启用依赖的就绪状态。
//	异常情况：数据库、Modbus 或配置后缺失的 NATS worker 导致 503。
package system

import (
	"context"
	"net"
	"net/http"
	"path/filepath"
	"sync/atomic"
	"testing"

	"backend/internal/bootstrap"
	"backend/internal/domain/sourcestream"
	"backend/internal/infra/sourceprotocol"
	"backend/internal/runtimeenv"
	"backend/internal/svc"
	"backend/internal/svc/svctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadyzLogic_Readyz_OK(t *testing.T) {
	svcCtx := svctest.NewTestServiceContext(t)
	ctx := context.Background()
	socket := filepath.Join(t.TempDir(), "modbus.sock")
	listener, err := net.Listen("unix", socket)
	require.NoError(t, err)
	var probes atomic.Int32
	var unavailable atomic.Bool
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/readyz" {
			http.NotFound(w, r)
			return
		}
		probes.Add(1)
		if unavailable.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})}
	t.Cleanup(func() { _ = server.Close() })
	go func() { _ = server.Serve(listener) }()
	svcCtx.App.SourceModbus = sourceprotocol.NewRemoteModbus(socket)
	l := NewReadyzLogic(ctx, svcCtx)

	resp, err := l.Readyz()
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.Equal(t, 200, resp.Code)
	assert.Equal(t, map[string]string{"db": "ok", "cache": "ok", "sourceModbus": "ok"}, resp.Data)
	assert.EqualValues(t, 1, probes.Load())

	unavailable.Store(true)
	resp, err = l.Readyz()
	requireHTTPError(t, err, http.StatusServiceUnavailable)
	assert.Nil(t, resp)
	assert.EqualError(t, err, sourcestream.ErrUnavailable.Error())
	require.ErrorIs(t, svcCtx.App.Ready(ctx), sourcestream.ErrUnavailable)

	unavailable.Store(false)
	svcCtx.App.Config.SourceStream.NATSURL = "nats://unused"
	resp, err = l.Readyz()
	requireHTTPError(t, err, http.StatusServiceUnavailable)
	assert.Nil(t, resp)
	assert.EqualError(t, err, sourcestream.ErrUnavailable.Error())
}

func TestReadyzLogic_Readyz_StoreUnavailable(t *testing.T) {
	svcCtx := &svc.ServiceContext{App: &bootstrap.App{}}
	l := NewReadyzLogic(context.Background(), svcCtx)

	resp, err := l.Readyz()
	requireHTTPError(t, err, http.StatusServiceUnavailable)
	assert.Nil(t, resp)
	assert.EqualError(t, err, "database not initialized")
}

func TestReadyzLogicK3sPodProbeKeepsDetailedDependencyFailure(t *testing.T) {
	svcCtx := svctest.NewTestServiceContext(t)
	svcCtx.App.SourceModbus = nil
	svcCtx.App.Config.SourceStream.ExecutorHTTPSURL = "https://stream-executor:8443"
	prior := runtimeenv.BuildDeployment
	runtimeenv.BuildDeployment = runtimeenv.K3s
	t.Cleanup(func() { runtimeenv.BuildDeployment = prior })
	t.Setenv("TIER0_K3S_CONTAINERIZED", "true")
	l := NewReadyzLogic(context.Background(), svcCtx)
	resp, err := l.PodReadyz()
	require.NoError(t, err)
	require.Equal(t, map[string]string{"db": "ok", "cache": "ok"}, resp.Data)
	_, err = l.Readyz()
	requireHTTPError(t, err, http.StatusServiceUnavailable)
	t.Setenv("TIER0_K3S_CONTAINERIZED", "false")
	_, err = l.PodReadyz()
	requireHTTPError(t, err, http.StatusServiceUnavailable)
}
