package contextx

// 测试目标：已认证主体的统一身份形状；覆盖人员、服务、绑定 App，拒绝伪造零用户与 Fleet 混用。

import "testing"

func TestHasIdentity(t *testing.T) {
	for _, tc := range []struct {
		name    string
		subject Subject
		want    bool
	}{
		{"session", Subject{UserID: 1, AuthType: "session"}, true},
		{"personal", Subject{UserID: 1, AuthType: "apiKey", APIKeyID: 2, KeyType: "personal"}, true},
		{"service", Subject{AuthType: "apiKey", APIKeyID: 2, KeyType: "service"}, true},
		{"App", Subject{AuthType: "apiKey", APIKeyID: 2, KeyType: "app", APIKeyUsageType: "app-data", APIKeyAppID: "application"}, true},
		{"App without data usage", Subject{AuthType: "apiKey", APIKeyID: 2, KeyType: "app", APIKeyAppID: "application"}, false},
		{"App external usage", Subject{AuthType: "apiKey", APIKeyID: 2, KeyType: "app", APIKeyUsageType: "external", APIKeyAppID: "application"}, false},
		{"App invalid binding", Subject{AuthType: "apiKey", APIKeyID: 2, KeyType: "app", APIKeyUsageType: "app-data", APIKeyAppID: " application "}, false},
		{"empty", Subject{}, false},
		{"negative user", Subject{UserID: -1, AuthType: "apiKey", APIKeyID: 2, KeyType: "service"}, false},
		{"personal without user", Subject{AuthType: "apiKey", APIKeyID: 2, KeyType: "personal"}, false},
		{"Agent without user", Subject{AuthType: "apiKey", APIKeyID: 2, KeyType: "agent"}, false},
		{"service without Key", Subject{AuthType: "apiKey", KeyType: "service"}, false},
		{"service without authentication", Subject{APIKeyID: 2, KeyType: "service"}, false},
		{"service with App", Subject{AuthType: "apiKey", APIKeyID: 2, KeyType: "service", APIKeyAppID: "application"}, false},
		{"service with App usage", Subject{AuthType: "apiKey", APIKeyID: 2, KeyType: "service", APIKeyUsageType: "app-data"}, false},
		{"unbound App", Subject{AuthType: "apiKey", APIKeyID: 2, KeyType: "app"}, false},
		{"Fleet", Subject{UserID: 1, FleetTask: &FleetTaskSubject{}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := HasIdentity(tc.subject); got != tc.want {
				t.Fatalf("HasIdentity = %v, want %v", got, tc.want)
			}
		})
	}
}
