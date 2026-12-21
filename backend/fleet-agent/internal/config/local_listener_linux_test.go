package config

import (
	"strings"
	"testing"

	"backend/internal/runtimeenv"
	"github.com/stretchr/testify/require"
)

func TestK3sLocalListenerAuthenticationAndProtocol(t *testing.T) {
	previous := runtimeenv.BuildDeployment
	runtimeenv.BuildDeployment = runtimeenv.K3s
	t.Cleanup(func() { runtimeenv.BuildDeployment = previous })
	if !runtimeenv.SupportsK3sInstallation() {
		t.Skip("unsupported K3s build target")
	}
	const addr = ":18080"
	token := strings.Repeat("t", 32)
	t.Setenv("FLEET_AGENT_HTTP_ADDR", addr)
	t.Setenv("FLEET_AGENT_LOCAL_TOKEN", token)
	cfg := Config{HTTPAddr: addr, LocalProtocol: "https", LocalTokenHash: HashLocalToken(token)}
	require.Error(t, cfg.validateLocalListener())
	cfg.TLSCertFile, cfg.TLSKeyFile = "/tls/agent.crt", "/tls/agent.key"
	require.NoError(t, cfg.validateLocalListener())

	cfg.LocalProtocol = "http"
	require.Error(t, cfg.validateLocalListener())
	cfg.TLSCertFile, cfg.TLSKeyFile = "", ""
	require.NoError(t, cfg.validateLocalListener())
	cfg.LocalProtocol = "auto"
	require.Error(t, cfg.validateLocalListener())
	cfg.LocalProtocol = "http"
	t.Setenv("FLEET_AGENT_LOCAL_TOKEN", "short")
	require.Error(t, cfg.validateLocalListener())
	t.Setenv("FLEET_AGENT_LOCAL_TOKEN", token)
	cfg.LocalTokenHash = nil
	require.Error(t, cfg.validateLocalListener())
}
