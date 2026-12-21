package unsv2

import (
	"context"
	"errors"
	"testing"

	"backend/internal/contextx"
)

func TestSampleSubscriptionOwnerUsesAuthenticatedIdentity(t *testing.T) {
	user := contextx.Subject{UserID: 7, AuthType: "session"}
	first, err := SampleSubscriptionOwner(user)
	if err != nil || first == "" {
		t.Fatalf("valid user: %q %v", first, err)
	}
	second, err := SampleSubscriptionOwner(user)
	if err != nil || first != second {
		t.Fatalf("identity was not stable: %q %v", second, err)
	}
	other := user
	other.UserID = 8
	third, err := SampleSubscriptionOwner(other)
	if err != nil || third == first {
		t.Fatal("different users share a subscription owner")
	}
	key := contextx.Subject{UserID: 7, AuthType: "apiKey", APIKeyID: 15, APIKeyAppID: "app", APIKeyUsageType: "app-data", KeyType: "app"}
	fourth, err := SampleSubscriptionOwner(key)
	if err != nil || fourth == first {
		t.Fatal("session and API key identities were not isolated")
	}
	key.APIKeyID++
	fifth, err := SampleSubscriptionOwner(key)
	if err != nil || fourth == fifth {
		t.Fatal("different API keys share a subscription owner")
	}
	for _, invalid := range []contextx.Subject{{}, {UserID: -1}, {FleetTask: &contextx.FleetTaskSubject{NodeID: "node"}}} {
		if _, err := SampleSubscriptionOwner(invalid); err == nil {
			t.Fatal("unauthenticated or Fleet subject was accepted")
		}
	}
}

func TestSampleSubscriptionRequiresFreshSameIdentity(t *testing.T) {
	actor := contextx.Subject{UserID: 7, AuthType: "session"}
	ctx := contextx.WithSubject(context.Background(), actor)
	service := &Service{}
	if _, _, err := service.AuthorizeSampleSubscription(ctx, "machines", []string{"a"}); err == nil {
		t.Fatal("subscription accepted without refresh")
	}
	service.refresh = func(_ context.Context, subject contextx.Subject) (contextx.Subject, error) {
		subject.UserID++
		return subject, nil
	}
	if _, _, err := service.AuthorizeSampleSubscription(ctx, "machines", []string{"a"}); err == nil {
		t.Fatal("subscription accepted changed identity")
	}
	failure := errors.New("refresh failed")
	service.refresh = func(context.Context, contextx.Subject) (contextx.Subject, error) { return contextx.Subject{}, failure }
	if _, _, err := service.AuthorizeSampleSubscription(ctx, "machines", []string{"a"}); !errors.Is(err, failure) {
		t.Fatalf("refresh error not propagated: %v", err)
	}
}
