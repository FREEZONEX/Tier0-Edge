package mqtt_test

import (
	"backend/internal/repo"
	"backend/internal/testkit"
	"context"
	"testing"
)

func TestSessionPermissionSeeds(t *testing.T) {
	testkit.NewTestDB(t)
	ctx := context.Background()
	iam := repo.NewIAMRepo(ctx)
	for _, tc := range []struct{ method, path, key string }{
		{"GET", "/api/core/mqtt/sessions", "mqtt.auth.manage"},
		{"POST", "/api/core/mqtt/topic-observer", "uns.source.manage"},
		{"POST", "/api/core/mqtt/sessions/disconnect", "mqtt.auth.write"},
	} {
		actions, err := iam.MatchAction(ctx, "api", tc.method, tc.path)
		if err != nil {
			t.Fatal(err)
		}
		if len(actions) != 1 || actions[0].ResourceKey != tc.key {
			t.Fatalf("%s %s: unexpected permission mapping %+v", tc.method, tc.path, actions)
		}
	}
	actions, err := iam.MatchAction(ctx, "api", "DELETE", "/api/core/mqtt/sessions")
	if err != nil || len(actions) != 0 {
		t.Fatalf("undeclared method must not match: %+v %v", actions, err)
	}
}
