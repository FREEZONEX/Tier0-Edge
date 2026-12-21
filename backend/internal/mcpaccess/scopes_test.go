package mcpaccess

import (
	"slices"
	"testing"

	"backend/internal/contextx"
)

func deploymentUser() contextx.Subject {
	user := contextx.Subject{
		AuthType: "mcpOAuth", UserID: 1, MCPGrantID: "grant",
		ResourceKeys: map[string]struct{}{
			"uns.read": {}, "uns.app.read": {}, "uns.app.manage": {},
			"uns.app.credentials": {}, "asset.file.upload": {},
		},
	}
	return Constrain(user, []string{"uns.read", "uns.app.manage", AppDeployScope})
}

func TestCanDeployAppRequiresExplicitGrantAndCurrentResources(t *testing.T) {
	user := deploymentUser()
	if !CanDeployApp(user) || !AllowedMutation(user, "meta.create", "app", false) {
		t.Fatal("explicit deployment and app management should permit app setup")
	}
	if Has(user, "uns.write") || contextx.HasResource(user, "uns.write") || AllowedMutation(user, "record.create", "record", false) {
		t.Fatal("deployment must not add UNS data writes")
	}
	for _, key := range []string{"uns.read", "uns.app.read", "uns.app.manage", "uns.app.credentials", "asset.file.upload"} {
		t.Run(key, func(t *testing.T) {
			current := deploymentUser()
			delete(current.ResourceKeys, key)
			if CanDeployApp(current) || Has(Constrain(current, user.MCPScopes), AppDeployScope) {
				t.Fatal("missing a required resource must disable deployment")
			}
		})
	}
	for name, change := range map[string]func(*contextx.Subject){
		"session":       func(s *contextx.Subject) { s.AuthType = "session" },
		"personalKey":   func(s *contextx.Subject) { s.AuthType, s.APIKeyID, s.KeyType = "apiKey", 1, "personal" },
		"serviceKey":    func(s *contextx.Subject) { s.AuthType, s.APIKeyID, s.KeyType = "apiKey", 1, "service" },
		"workload":      func(s *contextx.Subject) { s.APIKeyAppID, s.APIKeyUsageType = "app", "app-data" },
		"keyID":         func(s *contextx.Subject) { s.APIKeyID = 1 },
		"keyType":       func(s *contextx.Subject) { s.KeyType = "app" },
		"keyPermission": func(s *contextx.Subject) { s.APIKeyPermission = "full" },
		"fleet":         func(s *contextx.Subject) { s.FleetTask = &contextx.FleetTaskSubject{} },
		"noUser":        func(s *contextx.Subject) { s.UserID = 0 },
		"noGrant":       func(s *contextx.Subject) { s.MCPGrantID = " " },
		"unrestricted":  func(s *contextx.Subject) { s.MCPRestricted = false },
		"noAppManage":   func(s *contextx.Subject) { s.MCPScopes = []string{"uns.read", AppDeployScope} },
		"legacy": func(s *contextx.Subject) {
			s.MCPScopes = []string{"uns.read", "uns.app.manage", "uns.write", "uns.delete"}
		},
		"prefix": func(s *contextx.Subject) { s.MCPScopes = []string{"uns.read", "uns.app.manage", "uns.app.deploy.any"} },
	} {
		t.Run(name, func(t *testing.T) {
			current := deploymentUser()
			change(&current)
			if CanDeployApp(current) {
				t.Fatal("unexpected authorization")
			}
		})
	}
}

func TestAppDeployScopeIsOAuthOnly(t *testing.T) {
	session := contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: deploymentUser().ResourceKeys}
	if !slices.Contains(Available(session), AppDeployScope) {
		t.Fatal("eligible users must be able to consent")
	}
	key := session
	key.AuthType, key.KeyType, key.APIKeyID, key.APIKeyPermission = "apiKey", "personal", 1, "full"
	if slices.Contains(Available(key), AppDeployScope) || Has(Constrain(key, Scopes()), AppDeployScope) {
		t.Fatal("API keys cannot request deployment")
	}
	for _, requested := range [][]string{{"uns.read", "uns.app.manage"}, {"uns.read", AppDeployScope}} {
		limited := Constrain(session, requested)
		if Has(limited, AppDeployScope) || contextx.HasResource(limited, "uns.app.credentials") || contextx.HasResource(limited, "asset.file.upload") {
			t.Fatal("partial consent may not add deployment resources")
		}
	}
}
