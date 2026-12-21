package sourcestream

import (
	"testing"

	"backend/internal/domain/mqtt"

	"github.com/stretchr/testify/require"
)

func TestHTTPProtocolAdvertisesImplementedSourceRolesAndCredentials(t *testing.T) {
	for _, definition := range (&Service{}).Protocols()["list"].([]map[string]any) {
		if definition["id"] != HTTP {
			continue
		}
		require.ElementsMatch(t, []ConnectionRole{ClientRole, ServerRole}, definition["roles"])
		require.ElementsMatch(t, []string{"basic", "bearer", "custom", "http"}, definition["credentialKinds"])
		// The initial contract remains a client; the UI explicitly chooses Server.
		source := definition["document"].(SourceDefinition)
		require.Equal(t, ClientRole, source.ConnectionRole())
		require.Equal(t, "none", source.HTTPAuthentication())
		return
	}
	t.Fatal("HTTP Source definition is missing")
}

func TestMQTTProtocolWithLocalBrokerDisabledSupportsExternalClients(t *testing.T) {
	s := &Service{mqttServerDisabled: true}
	catalog := s.Protocols()
	require.Empty(t, catalog["ingress"].(map[string]any)["mqttBroker"])
	for _, definition := range catalog["list"].([]map[string]any) {
		if definition["id"] != MQTT {
			continue
		}
		require.Equal(t, []ConnectionRole{ClientRole}, definition["roles"])
		require.NoError(t, s.checkMQTTServer(SourceDefinition{Protocol: MQTT, Role: ClientRole}))
		require.ErrorIs(t, s.checkMQTTServer(SourceDefinition{Protocol: MQTT, Role: ServerRole}), mqtt.ErrManagedDisabled)
		require.NoError(t, s.checkMQTTServer(SourceDefinition{Protocol: OPCUA, Role: ServerRole}))
		return
	}
	t.Fatal("MQTT Source definition is missing")
}
