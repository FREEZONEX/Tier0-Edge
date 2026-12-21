// openapiInfoLogic_test.go — OpenapiInfoLogic 测试。
//
// 测试目标：OpenAPI 服务信息（产品名/版本/能力列表/MQTT broker 地址）入口。
// 正常路径：返回配置的产品版本和已启用的 MQTT 地址，未配置时分别回退到 "dev" 和 "emqx"。
// 异常情况：关闭内置 MQTT 后忽略残留地址，覆盖 nil svcCtx 与环境变量回退路径。
package info

import (
	"os"
	"testing"

	"backend/internal/config"
	"backend/internal/runtimeenv"
	"backend/internal/svc"
	"backend/internal/svc/svctest"
	"backend/internal/types"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOpenapiInfo_ManagedMQTT(t *testing.T) {
	deployment := runtimeenv.BuildDeployment
	t.Cleanup(func() { runtimeenv.BuildDeployment = deployment })
	for _, tc := range []struct {
		deployment, setting, broker, wantBroker string
	}{
		{runtimeenv.K3s, "", "", ""},
		{runtimeenv.K3s, "false", "stale.example:1883", ""},
		{runtimeenv.K3s, "true", "mqtt.example:1883", "mqtt.example:1883"},
		{runtimeenv.Docker, "", "", "emqx"},
		{runtimeenv.Native, "", "", "emqx"},
	} {
		t.Run(tc.deployment+"/"+tc.setting, func(t *testing.T) {
			runtimeenv.BuildDeployment = tc.deployment
			t.Setenv("TIER0_MANAGED_MQTT_ENABLED", tc.setting)
			svcCtx := &svc.ServiceContext{}
			svcCtx.Config.Cluster.ExternalMqttBrokerHost = tc.broker
			resp, err := NewOpenapiInfoLogic(svctest.CtxWithUser(1), svcCtx).OpenapiInfo()
			require.NoError(t, err)
			data := resp.Data.(types.InfoResp)
			assert.Equal(t, tc.wantBroker, data.MqttBroker)
			assert.Contains(t, data.Capabilities, "uns.read")
			if tc.wantBroker == "" {
				assert.NotContains(t, data.Capabilities, "mqtt")
			} else {
				assert.Contains(t, data.Capabilities, "mqtt")
			}
		})
	}
}

func TestOpenapiInfo_Configured(t *testing.T) {
	t.Setenv("TIER0_MANAGED_MQTT_ENABLED", "true")
	svcCtx := svctest.NewTestServiceContext(t)
	svcCtx.Config.ProductVersion = "v1.2.3"
	svcCtx.Config.Cluster.ExternalMqttBrokerHost = "mqtt.example.com:1883"

	l := NewOpenapiInfoLogic(svctest.CtxWithUser(1), svcCtx)
	resp, err := l.OpenapiInfo()
	require.NoError(t, err)
	data, ok := resp.Data.(types.InfoResp)
	require.True(t, ok)
	require.Equal(t, "edge-enterprise", data.Name)
	require.Equal(t, "v1.2.3", data.Version)
	require.Equal(t, "mqtt.example.com:1883", data.MqttBroker)
	require.Contains(t, data.Capabilities, "uns.read")
	require.Contains(t, data.Capabilities, "mqtt")
}

func TestOpenapiInfo_Defaults(t *testing.T) {
	t.Setenv("TIER0_MANAGED_MQTT_ENABLED", "true")
	svcCtx := svctest.NewTestServiceContext(t)
	svcCtx.Config.ProductVersion = ""
	svcCtx.Config.Cluster.ExternalMqttBrokerHost = ""

	t.Setenv("PRODUCT_VERSION", "")
	l := NewOpenapiInfoLogic(svctest.CtxWithUser(1), svcCtx)
	resp, err := l.OpenapiInfo()
	require.NoError(t, err)
	data := resp.Data.(types.InfoResp)
	require.Equal(t, "dev", data.Version)
	require.Equal(t, "emqx", data.MqttBroker)
}

func TestOpenapiProductVersion_EnvFallback(t *testing.T) {
	t.Setenv("PRODUCT_VERSION", "v9.9.9")
	require.Equal(t, "v9.9.9", openapiProductVersion(&svc.ServiceContext{Config: config.Config{}}))
	require.Equal(t, "v9.9.9", openapiProductVersion(nil))

	t.Setenv("PRODUCT_VERSION", "  ")
	require.Equal(t, "dev", openapiProductVersion(nil))
}

func TestOpenapiMqttBrokerHost_NilSvcCtx(t *testing.T) {
	require.Equal(t, "emqx", openapiMqttBrokerHost(nil))

	svcCtx := &svc.ServiceContext{Config: config.Config{}}
	svcCtx.Config.Cluster.ExternalMqttBrokerHost = "  "
	require.Equal(t, "emqx", openapiMqttBrokerHost(svcCtx))

	svcCtx.Config.Cluster.ExternalMqttBrokerHost = " broker "
	require.Equal(t, "broker", openapiMqttBrokerHost(svcCtx))
}

// 防止误用未设置环境变量的情况污染其他用例。
func TestOpenapiInfo_EnvProductVersionOverride(t *testing.T) {
	old, had := os.LookupEnv("PRODUCT_VERSION")
	defer func() {
		if had {
			_ = os.Setenv("PRODUCT_VERSION", old)
		} else {
			_ = os.Unsetenv("PRODUCT_VERSION")
		}
	}()
	_ = os.Unsetenv("PRODUCT_VERSION")

	svcCtx := svctest.NewTestServiceContext(t)
	svcCtx.Config.ProductVersion = "  "
	resp, err := NewOpenapiInfoLogic(svctest.CtxWithUser(1), svcCtx).OpenapiInfo()
	require.NoError(t, err)
	require.Equal(t, "dev", resp.Data.(types.InfoResp).Version)
}
