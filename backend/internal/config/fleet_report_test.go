package config

import "testing"

func TestFleetReportEndpoint(t *testing.T) {
	for _, tc := range []struct {
		name, origin, public, explicit, want string
		disabled                             bool
	}{
		{"managed", "https://center.example:8443/", "", "", "wss://center.example:8443/mqtt", false},
		{"k3s-without-emqx", "https://center.example", "", "", "", true},
		{"separate-ui-wss", "https://center.example", "wss://broker.example/mqtt", "", "wss://broker.example/mqtt", false},
		{"plain-ui", "http://center.example", "", "", "", false},
		{"no-tls", "https://center.example", "ws://broker.example/mqtt", "", "", false},
		{"pinned", "https://center.example", "", "mqtts://broker.example", "mqtts://broker.example", false},
		{"external", "https://center.example", "", "wss://external.example/mqtt", "wss://external.example/mqtt", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := Config{}
			c.Cluster.ExternalHTTPBaseURL = tc.origin
			c.Cluster.ManagementMQTTURL = tc.explicit
			c.Gateway.MqttWsUpstreamUrl = "ws://emqx:8083/mqtt"
			if tc.disabled {
				c.DisableManagedMQTT()
			}
			c.configureFleetReports(tc.public)
			if c.Cluster.ManagementMQTTURL != tc.want {
				t.Fatalf("got %q, want %q", c.Cluster.ManagementMQTTURL, tc.want)
			}
			wantLocal := !tc.disabled && tc.want != "" && tc.explicit == ""
			if (c.Cluster.ManagedReportUpstream != "") != wantLocal {
				t.Fatal("unexpected private subscriber route")
			}
		})
	}
}
