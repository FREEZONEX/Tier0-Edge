package bootstrap

import (
	"context"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"backend/internal/config"
	"backend/internal/infra/streamexecutor"
	"backend/internal/runtimeenv"

	"github.com/stretchr/testify/require"
)

func TestNewStreamExecutorSelectsConfiguredTransport(t *testing.T) {
	executor, err := newStreamExecutor(config.SourceStreamConf{
		ExecutorMode:   "local",
		ExecutorBinary: "/bin/true",
		ExecutorSlots:  3,
		ExecutorSocket: "/run/stream-executor/legacy.sock",
	})
	require.NoError(t, err)
	local, ok := executor.(*streamexecutor.Local)
	require.True(t, ok)
	require.Equal(t, 3, local.ExecutionSlots())

	executor, err = newStreamExecutor(config.SourceStreamConf{ExecutorSocket: "/run/stream-executor/legacy.sock"})
	require.NoError(t, err)
	_, ok = executor.(*streamexecutor.Client)
	require.True(t, ok)

	_, err = newStreamExecutor(config.SourceStreamConf{ExecutorMode: "invalid"})
	require.Error(t, err)
}

func TestContainerizedK3sExecutorSupportsLocalAndHTTPS(t *testing.T) {
	prior := runtimeenv.BuildDeployment
	runtimeenv.BuildDeployment = runtimeenv.K3s
	t.Cleanup(func() { runtimeenv.BuildDeployment = prior })
	t.Setenv("TIER0_K3S_CONTAINERIZED", "true")
	for _, conf := range []config.SourceStreamConf{{}, {ExecutorMode: "socket", ExecutorSocket: "/run/executor.sock"}, {ExecutorSocket: "/run/executor.sock"}, {ExecutorMode: "https"}} {
		_, err := newStreamExecutor(conf)
		require.Error(t, err)
	}

	executable, err := os.Executable()
	require.NoError(t, err)
	executor, err := newStreamExecutor(config.SourceStreamConf{ExecutorMode: "local", ExecutorBinary: executable, ExecutorSlots: 8})
	require.NoError(t, err)
	require.IsType(t, &streamexecutor.Local{}, executor)
	require.Equal(t, 8, executor.ExecutionSlots())
	details := make(map[string]string)
	app := &App{StreamExecutor: executor}
	require.NoError(t, app.streamExecutorReadiness(context.Background(), details))
	require.Equal(t, "ok", details["streamExecutor"])

	app.StreamExecutor, err = newStreamExecutor(config.SourceStreamConf{
		ExecutorMode: "local", ExecutorBinary: filepath.Join(t.TempDir(), "missing-executor"),
	})
	require.NoError(t, err)
	details = make(map[string]string)
	require.Error(t, app.streamExecutorReadiness(context.Background(), details))
	require.Empty(t, details)

	token := strings.Repeat("x", 32)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/readyz" || r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	caFile := filepath.Join(t.TempDir(), "executor-ca.pem")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	require.NoError(t, os.WriteFile(caFile, certPEM, 0600))
	executor, err = newStreamExecutor(config.SourceStreamConf{
		ExecutorMode: "https", ExecutorHTTPSURL: server.URL, ExecutorTLSCAFile: caFile, ExecutorLocalToken: token,
	})
	require.NoError(t, err, "legacy containerized installs keep their HTTPS endpoint")
	require.IsType(t, &streamexecutor.Client{}, executor)
	require.NoError(t, executor.Ready(context.Background()))

	t.Setenv("TIER0_K3S_CONTAINERIZED", "false")
	_, err = newStreamExecutor(config.SourceStreamConf{ExecutorSocket: "/run/legacy.sock"})
	require.Error(t, err, "K3s must reject the old host Unix listener regardless of the profile flag")
	runtimeenv.BuildDeployment = runtimeenv.Docker
	_, err = newStreamExecutor(config.SourceStreamConf{ExecutorHTTPSURL: "https://executor:8443"})
	require.Error(t, err, "HTTPS cannot change Docker/native transport")
}
