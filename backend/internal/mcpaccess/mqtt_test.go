package mcpaccess

import (
	"slices"
	"testing"

	"backend/internal/contextx"
)

func TestMQTTGrantRequiresCurrentPermissions(t *testing.T) {
	user := contextx.Subject{UserID: 1, AuthType: "mcpOAuth", MCPGrantID: "grant", ResourceKeys: map[string]struct{}{
		"uns.read": {}, "mqtt.auth.manage": {}, "mqtt.auth.write": {}, "mqtt.auth.delete": {}, "uns.write": {},
	}}
	scopes := []string{"uns.read", MQTTManageScope}
	for _, requested := range [][]string{{"uns.read"}, {"uns.read", "uns.write", "uns.delete"}, {"uns.read", "mqtt.manage.extra"}, {MQTTManageScope}} {
		limited := Constrain(user, requested)
		if CanManageMQTT(limited) || Has(limited, MQTTManageScope) || contextx.HasResource(limited, "mqtt.auth.delete") {
			t.Fatal("unrelated or incomplete scopes must not enable MQTT")
		}
	}
	granted := Constrain(user, scopes)
	if !CanManageMQTT(granted) || !CanWrite(granted) || !contextx.HasResource(granted, "mqtt.auth.delete") || contextx.HasResource(granted, "uns.write") {
		t.Fatal("MQTT must preserve existing device permissions without adding UNS writes")
	}
	for _, key := range []string{"uns.read", "mqtt.auth.manage", "mqtt.auth.write"} {
		delete(user.ResourceKeys, key)
		limited := Constrain(user, scopes)
		if Has(limited, MQTTManageScope) || CanManageMQTT(limited) || contextx.HasResource(limited, "mqtt.auth.delete") {
			t.Fatalf("MQTT still available after losing %s", key)
		}
		user.ResourceKeys[key] = struct{}{}
	}
	delete(user.ResourceKeys, "mqtt.auth.delete")
	limited := Constrain(user, scopes)
	if !CanManageMQTT(limited) || contextx.HasResource(limited, "mqtt.auth.delete") {
		t.Fatal("managing devices must not require or add permission to delete")
	}
}

func TestMQTTGrantRequiresUserOAuth(t *testing.T) {
	session := contextx.Subject{AuthType: "session", UserID: 1, ResourceKeys: map[string]struct{}{
		"uns.read": {}, "mqtt.auth.manage": {}, "mqtt.auth.write": {}, "mqtt.auth.delete": {},
	}}
	if !slices.Contains(Available(session), MQTTManageScope) || CanManageMQTT(Constrain(session, Scopes())) {
		t.Fatal("a browser session may consent but cannot call the tool")
	}
	session.AuthType, session.MCPGrantID = "mcpOAuth", "grant"
	for name, change := range map[string]func(*contextx.Subject){
		"missingGrant": func(s *contextx.Subject) { s.MCPGrantID = " " },
		"missingUser":  func(s *contextx.Subject) { s.UserID = 0 },
		"personalKey":  func(s *contextx.Subject) { s.AuthType, s.APIKeyID, s.APIKeyPermission = "apiKey", 1, "full_access" },
		"workload":     func(s *contextx.Subject) { s.APIKeyAppID, s.APIKeyUsageType = "app", "app-data" },
		"serviceKey":   func(s *contextx.Subject) { s.KeyType = "service" },
		"fleet":        func(s *contextx.Subject) { s.FleetTask = &contextx.FleetTaskSubject{} },
	} {
		t.Run(name, func(t *testing.T) {
			s := Constrain(session, Scopes())
			change(&s)
			if CanManageMQTT(s) || slices.Contains(Available(s), MQTTManageScope) || contextx.HasResource(Constrain(s, Scopes()), "mqtt.auth.delete") {
				t.Fatal("MQTT available to an ineligible principal")
			}
		})
	}
}
