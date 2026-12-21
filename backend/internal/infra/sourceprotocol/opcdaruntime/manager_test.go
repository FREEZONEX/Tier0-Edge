package opcdaruntime

import (
	"context"
	"errors"
	"testing"
)

type fakeSession struct {
	failure error
	closed  int
}

func (s *fakeSession) Read(_ context.Context, ids []string) ([]Reading, error) {
	if s.failure != nil {
		return nil, s.failure
	}
	return []Reading{{ItemID: ids[0], Quality: QualityGood}}, nil
}

func (s *fakeSession) Close(context.Context) { s.closed++ }

func TestManagerReconnectsAndReleases(t *testing.T) {
	failure := errors.New("connection lost")
	first := &fakeSession{failure: failure}
	second := &fakeSession{}
	created := []*fakeSession{first, second}
	calls := 0
	m := newManager(func(context.Context, Config) (session, error) {
		s := created[calls]
		calls++
		return s, nil
	})
	got, err := m.Read(context.Background(), 1, Config{Host: "device"}, []string{"point"})
	if err != nil || len(got) != 1 || got[0].ItemID != "point" || calls != 2 || first.closed != 1 {
		t.Fatalf("failed to reconnect: result=%v error=%v connections=%d first closed=%d", got, err, calls, first.closed)
	}
	if _, err := m.Read(context.Background(), 1, Config{Host: "device"}, []string{"point"}); err != nil || calls != 2 {
		t.Fatalf("connection was not reused: connections=%d error=%v", calls, err)
	}
	m.Release(1)
	if second.closed != 1 {
		t.Fatalf("release closed connection %d times", second.closed)
	}
	m.Close()
	m.Close()
	if _, err := m.Read(context.Background(), 1, Config{}, []string{"point"}); !errors.Is(err, ErrManagerClosed) {
		t.Fatalf("read after close: %v", err)
	}
}

func TestManagerChangesCredentialsAndIsolatesSources(t *testing.T) {
	var sessions []*fakeSession
	m := newManager(func(context.Context, Config) (session, error) {
		s := &fakeSession{}
		sessions = append(sessions, s)
		return s, nil
	})
	first := Config{Host: "device", Password: "old"}
	changed := Config{Host: "device", Password: "new"}
	for _, request := range []struct {
		id  int64
		cfg Config
	}{{1, first}, {2, first}, {1, changed}} {
		if _, err := m.Read(context.Background(), request.id, request.cfg, []string{"point"}); err != nil {
			t.Fatal(err)
		}
	}
	if len(sessions) != 3 || sessions[0].closed != 1 || sessions[1].closed != 0 {
		t.Fatalf("credential replacement crossed source boundaries: %+v", sessions)
	}
	m.Close()
	if sessions[1].closed != 1 || sessions[2].closed != 1 {
		t.Fatal("close did not release all source connections")
	}
}

func TestManagerDoesNotRetryCanceledRead(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls := 0
	m := newManager(func(context.Context, Config) (session, error) {
		calls++
		return &fakeSession{}, nil
	})
	if _, err := m.Read(ctx, 1, Config{}, []string{"point"}); !errors.Is(err, context.Canceled) || calls != 0 {
		t.Fatalf("canceled read: error=%v connections=%d", err, calls)
	}
	m.Close()
}
