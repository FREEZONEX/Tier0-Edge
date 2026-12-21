package bootstrap

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// 测试目标：血缘导出的默认实例名优先用管理员配置的入口地址，回环地址和未配置时退回节点 key。
func TestLineageInstanceName(t *testing.T) {
	for _, key := range []string{"CLUSTER_EXTERNAL_HTTP_BASE_URL", "ENTRANCE_URL", "APP_GATEWAY_LOGIN_URL", "ENTRANCE_DOMAIN", "APP_GATEWAY_EXTERNAL_HOST"} {
		t.Setenv(key, "")
	}
	require.Equal(t, "edge-0123456789abcdef", lineageInstanceName("http://10.0.0.8:8088", "edge-0123456789abcdef"), "a fallback local IP is not stable")
	t.Setenv("ENTRANCE_DOMAIN", "plant-a.example.com")
	require.Equal(t, "plant-a.example.com", lineageInstanceName("https://plant-a.example.com:8443", "edge-0123456789abcdef"))
	require.Equal(t, "edge-0123456789abcdef", lineageInstanceName("http://127.0.0.1:8088", "edge-0123456789abcdef"))
	require.Equal(t, "edge-0123456789abcdef", lineageInstanceName("http://localhost:8088", "edge-0123456789abcdef"))
	require.Equal(t, "edge-0123456789abcdef", lineageInstanceName("::bad", "edge-0123456789abcdef"))
}
