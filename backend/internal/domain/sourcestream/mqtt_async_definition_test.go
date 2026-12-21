package sourcestream

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMQTTAsyncPublishConfiguration(t *testing.T) {
	def := connectionSource(mqttSource())
	def.MQTT.QoS = 0
	def.MQTT.AsyncPublish = true
	require.NoError(t, def.Validate())
	raw, err := json.Marshal(def)
	require.NoError(t, err)
	var restored SourceDefinition
	require.NoError(t, json.Unmarshal(raw, &restored))
	require.True(t, restored.MQTT.AsyncPublish)
	for _, qos := range []int{1, 2} {
		invalid := def
		options := *def.MQTT
		options.QoS = qos
		invalid.MQTT = &options
		require.Error(t, invalid.Validate())
	}
	options := *def.MQTT
	options.DeviceIdentity = true
	invalid := def
	invalid.MQTT = &options
	require.Error(t, invalid.Validate())
	options.DeviceIdentity = false
	options.PayloadFormat = "sparkplug-b"
	require.Error(t, invalid.Validate())
	legacy := connectionSource(mqttSource())
	require.NoError(t, legacy.Validate())
	require.False(t, legacy.MQTT.AsyncPublish)
}
