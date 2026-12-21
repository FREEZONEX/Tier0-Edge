package unsv2

import (
	"context"
	"errors"
	"testing"
	"time"

	"backend/internal/contextx"
	"backend/internal/infra/samplestream"
)

func TestSampleSubscriptionRejectsHighAvailability(t *testing.T) {
	nativeEdgeTestProduct(t)
	service := New(nil, func(_ context.Context, subject contextx.Subject) (contextx.Subject, error) { return subject, nil })
	ctx := graphContext("uns.read")
	t.Setenv("FLEET_HA_ENABLED", "false")
	created, err := service.CreateSampleSubscription(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("FLEET_HA_ENABLED", "TrUe")
	for _, operation := range []func() error{
		func() error { _, err := service.CreateSampleSubscription(ctx); return err },
		func() error { _, err := service.GetSampleSubscription(ctx, created.ID); return err },
		func() error { _, _, err := service.SampleStreamHandler(ctx); return err },
		func() error {
			_, err := service.CollectSampleStream(ctx, SampleStreamCollectInput{SubscriptionID: created.ID, MaxEvents: 1, Timeout: time.Second})
			return err
		},
	} {
		var fault *Fault
		if err := operation(); !errors.As(err, &fault) || fault.Code != "TEMPORARILY_UNAVAILABLE" {
			t.Fatalf("HA subscription was not rejected: %v", err)
		}
	}
	t.Setenv("FLEET_HA_ENABLED", "false")
	if err := service.DeleteSampleSubscription(ctx, created.ID); err != nil {
		t.Fatal(err)
	}
}

func TestSampleSubscriptionServiceIdentityAndRevocation(t *testing.T) {
	nativeEdgeTestProduct(t)
	revoked := false
	service := New(nil, func(_ context.Context, subject contextx.Subject) (contextx.Subject, error) {
		if revoked {
			subject.ResourceKeys = map[string]struct{}{}
		}
		return subject, nil
	})
	ctx := graphContext("uns.read")
	if _, err := service.Execute(ctx, "sampleSubscriptionCreate", []byte(`{"owner":"forged"}`)); err == nil {
		t.Fatal("unrecognized subscription input was accepted")
	}
	result, err := service.Execute(ctx, "sampleSubscriptionCreate", []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	created, ok := result.(samplestream.Definition)
	if !ok {
		t.Fatalf("unexpected create result: %T", result)
	}
	if _, err := service.GetSampleSubscription(ctx, created.ID); err != nil {
		t.Fatal(err)
	}
	other := contextx.WithSubject(ctx, contextx.Subject{UserID: 2, ResourceKeys: map[string]struct{}{"uns.read": {}}})
	if _, err := service.GetSampleSubscription(other, created.ID); err == nil {
		t.Fatal("another user accessed the subscription")
	}
	revoked = true
	if _, err := service.GetSampleSubscription(ctx, created.ID); err == nil {
		t.Fatal("revoked identity accessed the subscription")
	}
	revoked = false
	if err := service.DeleteSampleSubscription(ctx, created.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.GetSampleSubscription(ctx, created.ID); err == nil {
		t.Fatal("deleted subscription remained available")
	}
}

func TestCollectSampleStreamRejectsInvalidInput(t *testing.T) {
	nativeEdgeTestProduct(t)
	service := New(nil, func(_ context.Context, subject contextx.Subject) (contextx.Subject, error) { return subject, nil })
	ctx := graphContext("uns.read")
	for name, input := range map[string]SampleStreamCollectInput{
		"no target":            {MaxEvents: 1, Timeout: time.Second},
		"mixed targets":        {SubscriptionID: "sub_1", CollectionID: "orders", RecordIDs: []string{"r1"}, MaxEvents: 1, Timeout: time.Second},
		"zero max events":      {SubscriptionID: "sub_1", MaxEvents: 0, Timeout: time.Second},
		"excessive max events": {SubscriptionID: "sub_1", MaxEvents: 201, Timeout: time.Second},
		"zero timeout":         {SubscriptionID: "sub_1", MaxEvents: 1},
		"excessive timeout":    {SubscriptionID: "sub_1", MaxEvents: 1, Timeout: time.Minute + time.Millisecond},
		"negative freshness":   {SubscriptionID: "sub_1", MaxEvents: 1, Timeout: time.Second, FreshnessWindow: -time.Millisecond},
		"excessive freshness":  {SubscriptionID: "sub_1", MaxEvents: 1, Timeout: time.Second, FreshnessWindow: 25 * time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := service.CollectSampleStream(ctx, input)
			var fault *Fault
			if !errors.As(err, &fault) || fault.Code != "INVALID_REQUEST" {
				t.Fatalf("expected INVALID_REQUEST, got %v", err)
			}
		})
	}
}
