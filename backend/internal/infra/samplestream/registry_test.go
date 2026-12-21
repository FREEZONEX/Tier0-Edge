package samplestream

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestRegistryLifecycleAndIsolation(t *testing.T) {
	r, err := NewRegistry(10, 200, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	created, err := r.Create("owner-a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Get("owner-b", created.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-owner access: %v", err)
	}
	points := make([]string, 200)
	for i := range points {
		points[i] = fmt.Sprintf("point-%03d", i)
	}
	registered, err := r.Modify("owner-a", created.ID, "machines", points, created.Version, true)
	if err != nil || len(registered.RecordIDs) != 200 {
		t.Fatalf("register points: %+v %v", registered, err)
	}
	_, changed, release, err := r.Open("owner-a", created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := r.Open("owner-a", created.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate stream: %v", err)
	}
	if _, err := r.Modify("owner-a", created.ID, "machines", []string{"point-000"}, created.Version, false); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale version: %v", err)
	}
	updated, err := r.Modify("owner-a", created.ID, "machines", []string{"point-000"}, registered.Version, false)
	if err != nil || len(updated.RecordIDs) != 199 {
		t.Fatalf("unregister: %v", err)
	}
	select {
	case <-changed:
	default:
		t.Fatal("active stream not notified of change")
	}
	_, changed2, release2, err := r.Open("owner-a", created.ID)
	if err != nil {
		t.Fatal(err)
	}
	release()
	select {
	case <-changed2:
		t.Fatal("old release closed replacement stream")
	default:
	}
	if err := r.Delete("owner-a", created.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed2:
	default:
		t.Fatal("delete did not close stream")
	}
	release2()
}

func TestDynamicSessionTracksUpdatesAndFencesOldVersions(t *testing.T) {
	r, err := NewRegistry(10, 200, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	created, err := r.Create("owner")
	if err != nil {
		t.Fatal(err)
	}
	registered, err := r.Modify("owner", created.ID, "machines", []string{"a"}, created.Version, true)
	if err != nil {
		t.Fatal(err)
	}
	_, session, changed, release, err := r.openDynamic("owner", created.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, _, _, err := r.Open("owner", created.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate connection: %v", err)
	}
	updated, err := r.Modify("owner", created.ID, "machines", []string{"b"}, registered.Version, true)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
	default:
		t.Fatal("missing change notification")
	}
	if err := r.writeDynamic("owner", created.ID, registered.Version, session, func() error { t.Fatal("stale write"); return nil }); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale write not fenced: %v", err)
	}
	current, next, err := r.refreshDynamic("owner", created.ID, session)
	if err != nil || current.Version != updated.Version || len(current.RecordIDs) != 2 {
		t.Fatalf("refresh: %+v %v", current, err)
	}
	if err := r.writeDynamic("owner", created.ID, current.Version, session, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := r.Delete("owner", created.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-next:
	default:
		t.Fatal("missing delete notification")
	}
	if _, _, err := r.refreshDynamic("owner", created.ID, session); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted session refreshed: %v", err)
	}
}

func TestDynamicRemovalWaitsForInFlightWrite(t *testing.T) {
	r, err := NewRegistry(10, 200, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	created, err := r.Create("owner")
	if err != nil {
		t.Fatal(err)
	}
	registered, err := r.Modify("owner", created.ID, "machines", []string{"a"}, created.Version, true)
	if err != nil {
		t.Fatal(err)
	}
	_, session, _, release, err := r.openDynamic("owner", created.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	started, finish := make(chan struct{}), make(chan struct{})
	writeDone, removeDone := make(chan error, 1), make(chan error, 1)
	go func() {
		writeDone <- r.writeDynamic("owner", created.ID, registered.Version, session, func() error {
			close(started)
			<-finish
			return nil
		})
	}()
	<-started
	go func() {
		_, err := r.Modify("owner", created.ID, "machines", []string{"a"}, registered.Version, false)
		removeDone <- err
	}()
	select {
	case err := <-removeDone:
		t.Fatalf("removal passed an in-flight frame: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	close(finish)
	if err := <-writeDone; err != nil {
		t.Fatal(err)
	}
	if err := <-removeDone; err != nil {
		t.Fatal(err)
	}
	if err := r.writeDynamic("owner", created.ID, registered.Version, session, func() error { t.Fatal("stale frame sent"); return nil }); !errors.Is(err, ErrConflict) {
		t.Fatalf("old version was not fenced: %v", err)
	}
}

func TestRegistryCapacityAndAtomicFailure(t *testing.T) {
	r, err := NewRegistry(1, 2, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	created, err := r.Create("owner")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Create("owner"); !errors.Is(err, ErrCapacity) {
		t.Fatalf("expected capacity: %v", err)
	}
	registered, err := r.Modify("owner", created.ID, "machines", []string{"a", "b"}, created.Version, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Modify("owner", created.ID, "machines", []string{"a", "missing"}, registered.Version, false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected missing point: %v", err)
	}
	unchanged, err := r.Get("owner", created.ID)
	if err != nil || len(unchanged.RecordIDs) != 2 || unchanged.Version != registered.Version {
		t.Fatalf("partial mutation: %+v %v", unchanged, err)
	}
	unchanged.RecordIDs[0] = "altered"
	reloaded, err := r.Get("owner", created.ID)
	if err != nil || reloaded.RecordIDs[0] == "altered" {
		t.Fatal("caller mutated registry state")
	}
}

func TestRegistryExpiryDoesNotExpireActiveStream(t *testing.T) {
	r, err := NewRegistry(1, 2, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	created, err := r.Create("owner")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Modify("owner", created.ID, "machines", []string{"a"}, created.Version, true); err != nil {
		t.Fatal(err)
	}
	_, _, release, err := r.Open("owner", created.ID)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	if _, err := r.Create("other"); !errors.Is(err, ErrCapacity) {
		t.Fatalf("active subscription expired: %v", err)
	}
	release()
	time.Sleep(5 * time.Millisecond)
	if _, err := r.Create("other"); err != nil {
		t.Fatalf("idle entry was not reclaimed: %v", err)
	}
}

func TestRegistryRemovalFencesInFlightWrite(t *testing.T) {
	r, err := NewRegistry(10, 200, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	created, err := r.Create("owner")
	if err != nil {
		t.Fatal(err)
	}
	registered, err := r.Modify("owner", created.ID, "machines", []string{"a", "b"}, created.Version, true)
	if err != nil {
		t.Fatal(err)
	}
	_, active, release, err := r.Open("owner", created.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	started, finish := make(chan struct{}), make(chan struct{})
	writeDone, removeDone := make(chan error, 1), make(chan error, 1)
	point := Point{CollectionID: "machines", RecordID: "a"}
	go func() {
		writeDone <- r.WriteFrame("owner", created.ID, registered.Version, active, &point, func() error {
			close(started)
			<-finish
			return nil
		})
	}()
	<-started
	go func() {
		_, err := r.Modify("owner", created.ID, "machines", []string{"a"}, registered.Version, false)
		removeDone <- err
	}()
	select {
	case err := <-removeDone:
		t.Fatalf("removal passed an in-flight frame: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	if _, err := r.Create("another-owner"); err != nil {
		t.Fatalf("blocked unrelated subscriber: %v", err)
	}
	close(finish)
	if err := <-writeDone; err != nil {
		t.Fatal(err)
	}
	if err := <-removeDone; err != nil {
		t.Fatal(err)
	}
	called := false
	if err := r.WriteFrame("owner", created.ID, registered.Version, active, &point, func() error { called = true; return nil }); !errors.Is(err, ErrConflict) || called {
		t.Fatalf("old stream wrote after removal: %v, called=%v", err, called)
	}
}
