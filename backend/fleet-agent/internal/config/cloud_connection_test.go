package config

import (
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCloudNetworkBootstrapDoesNotRequireABroker(t *testing.T) {
	const origin = "https://api.example.net"
	for _, tc := range []struct {
		bootstrap, broker string
		valid             bool
	}{
		{origin, "", true},
		{origin, "wss://broker.example/mqtt", true},
		{"", "", false},
		{"http://api.example.net", "", false},
		{origin + "/path", "", false},
		{"https://unrelated.example", "", false},
		{"", "mqtts://legacy.example", true},
	} {
		meta, _ := json.Marshal(map[string]string{"centerType": "cloud", "networkMode": "tailscale", "nodeID": "11-101", "clientID": "11&101", "httpBaseURL": origin, "networkBootstrapURL": tc.bootstrap, "mqttURL": tc.broker})
		cfg := Config{AccessToken: "11&101&fixture#" + base64.RawURLEncoding.EncodeToString(meta)}
		err := ApplyConnectionToken(&cfg)
		if !tc.valid {
			require.Error(t, err)
			require.False(t, cfg.CenterConfigured())
			continue
		}
		require.NoError(t, err)
		require.True(t, cfg.CenterConfigured())
		require.Equal(t, tc.bootstrap, cfg.TokenNetworkBootstrapURL)
		require.Empty(t, cfg.FleetBootstrapURL)
	}
}
