package samplestream

import (
	"context"
	"testing"
	"time"
)

func collectTestHandler(t *testing.T, points []string) (*Hub, *Registry, *StreamHandler, Definition) {
	t.Helper()
	hub, err := New(200, 1<<20, 64<<10, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	registry, err := NewRegistry(10, 200, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	definition, err := registry.Create("owner")
	if err != nil {
		t.Fatal(err)
	}
	definition, err = registry.Modify("owner", definition.ID, "machines", points, definition.Version, true)
	if err != nil {
		t.Fatal(err)
	}
	handler := &StreamHandler{
		Hub: hub, Registry: registry,
		Authorize:        func(context.Context, Definition) error { return nil },
		ReauthorizeEvery: 20 * time.Millisecond,
		Lifetime:         time.Minute,
	}
	return hub, registry, handler, definition
}

func TestCollectSnapshotsChangesAndMaxEvents(t *testing.T) {
	hub, _, handler, definition := collectTestHandler(t, []string{"a", "b"})
	a := Point{CollectionID: "machines", RecordID: "a"}
	b := Point{CollectionID: "machines", RecordID: "b"}
	if err := hub.Publish(testSample(a, `{"value":1}`)); err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(30*time.Millisecond, func() {
		_ = hub.Publish(testSample(b, `{"value":2}`))
	})
	events, err := handler.Collect(context.Background(), "owner", definition.ID, true, 3, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 3 {
		t.Fatalf("expected 3 events, got %d: %#v", len(events), events)
	}
	if events[0].Name != "snapshot" || events[1].Name != "snapshot" || events[2].Name != "change" {
		t.Fatalf("unexpected event order: %s, %s, %s", events[0].Name, events[1].Name, events[2].Name)
	}
	present, ok := events[0].Data.(snapshotPresent)
	if !ok || present.State != "present" || present.RecordID != "a" || present.Quality != "Good" {
		t.Fatalf("unexpected snapshot present: %#v", events[0].Data)
	}
	missing, ok := events[1].Data.(snapshotMissing)
	if !ok || missing.State != "missing" || missing.RecordID != "b" || missing.Freshness != "unknown" {
		t.Fatalf("unexpected snapshot missing: %#v", events[1].Data)
	}
	change, ok := events[2].Data.(SampleFrame)
	if !ok || change.RecordID != "b" || change.Sequence == "" || string(change.Data) != `{"value":2}` {
		t.Fatalf("unexpected change: %#v", events[2].Data)
	}
}

func TestCollectTimeoutWithoutSnapshotReturnsEmpty(t *testing.T) {
	_, _, handler, definition := collectTestHandler(t, []string{"a"})
	started := time.Now()
	events, err := handler.Collect(context.Background(), "owner", definition.ID, false, 10, 30*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 0 {
		t.Fatalf("expected no events before timeout, got %#v", events)
	}
	if time.Since(started) < 20*time.Millisecond {
		t.Fatalf("collect returned before its timeout: %v", time.Since(started))
	}
}

func TestCollectResetOnSubscriptionDelete(t *testing.T) {
	_, registry, handler, definition := collectTestHandler(t, []string{"a"})
	time.AfterFunc(30*time.Millisecond, func() {
		_ = registry.Delete("owner", definition.ID)
	})
	events, err := handler.Collect(context.Background(), "owner", definition.ID, false, 10, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Name != "reset" {
		t.Fatalf("expected one reset event, got %#v", events)
	}
	data, ok := events[0].Data.(map[string]any)
	if !ok || data["reason"] != "SUBSCRIPTION_CHANGED" || data["retryable"] != false {
		t.Fatalf("unexpected reset payload: %#v", events[0].Data)
	}
}

func TestCollectRejectsInvalidBoundsAndMissingSubscription(t *testing.T) {
	_, _, handler, definition := collectTestHandler(t, []string{"a"})
	for _, tc := range []struct {
		name       string
		owner, id  string
		max        int
		timeout    time.Duration
		wantErrors bool
	}{
		{"zero max", "owner", definition.ID, 0, time.Second, true},
		{"zero timeout", "owner", definition.ID, 1, 0, true},
		{"other owner", "other", definition.ID, 1, 10 * time.Millisecond, true},
		{"missing id", "owner", "missing", 1, 10 * time.Millisecond, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events, err := handler.Collect(context.Background(), tc.owner, tc.id, false, tc.max, tc.timeout)
			if tc.wantErrors && err == nil {
				t.Fatalf("expected error, got events %#v", events)
			}
		})
	}
}
