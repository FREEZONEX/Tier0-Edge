package secrets

import (
	"os"
	"strings"
)

// Broker credentials must be supplied by the installation.
func InternalMQTTPassword(username string) string {
	// Stream deployments no longer run legacy Node-RED services. Do not keep
	// their broker identities usable after retiring the corresponding routes.
	if strings.TrimSpace(os.Getenv("SOURCE_STREAM_NATS_URL")) != "" &&
		(strings.TrimSpace(username) == "sourceflow" || strings.TrimSpace(username) == "eventflow") {
		return ""
	}
	switch strings.TrimSpace(username) {
	case "backend":
		return InternalToken("MQTT_BACKEND_PASSWORD")
	case "sourceflow":
		return InternalToken("MQTT_SOURCEFLOW_PASSWORD")
	case "eventflow":
		return InternalToken("MQTT_EVENTFLOW_PASSWORD")
	default:
		return ""
	}
}

func AllowInternalMQTTUser(username, password string) bool {
	want := InternalMQTTPassword(username)
	return want != "" && strings.TrimSpace(password) == want
}

func EMQXAPIKey() (string, string) {
	return InternalToken("EMQX_API_KEY"),
		InternalToken("EMQX_API_SECRET")
}

func InternalToken(key string) string {
	return strings.TrimSpace(os.Getenv(key))
}
