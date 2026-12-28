package sourcestreamworker

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestAdaptivePollDelayReducesIdleProbeFrequency(t *testing.T) {
	for _, tc := range []struct {
		name string
		old  time.Duration
		idle time.Duration
	}{
		{name: "interval and managed timer", old: intervalHotPoll, idle: idleDatabasePoll},
		{name: "delivery outbox", old: deliveryOutboxHotPoll, idle: idleDatabasePoll},
		{name: "plan reconciliation", old: activePlanPoll, idle: idlePlanPoll},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.idle <= tc.old {
				t.Fatalf("idle poll %s must be longer than active poll %s", tc.idle, tc.old)
			}
			if got := adaptivePollDelay(false, nil, tc.old, tc.idle); got != tc.idle {
				t.Fatalf("idle poll delay = %s, want %s", got, tc.idle)
			}
		})
	}
}

func TestAdaptivePollDelayRestoresHotPollingForWorkAndErrors(t *testing.T) {
	pollErr := errors.New("synthetic database read failure")
	for _, tc := range []struct {
		name    string
		hasWork bool
		err     error
	}{
		{name: "new work", hasWork: true},
		{name: "query error", err: pollErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := adaptivePollDelay(tc.hasWork, tc.err, 25*time.Millisecond, time.Second); got != 25*time.Millisecond {
				t.Fatalf("poll delay = %s, want hot retry after work or error", got)
			}
		})
	}
}

func TestAdaptiveIdlePollObservesNewWorkOnNextBoundedCycle(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	workAvailable := make(chan struct{})
	go func() {
		time.Sleep(15 * time.Millisecond)
		close(workAvailable)
	}()

	const idlePoll = 20 * time.Millisecond
	for {
		select {
		case <-workAvailable:
			return
		default:
		}
		if !pause(ctx, adaptivePollDelay(false, nil, time.Millisecond, idlePoll)) {
			t.Fatal("poll loop stopped before observing new work")
		}
		select {
		case <-workAvailable:
			return
		default:
		}
	}
}

func TestAdaptivePollCancellationStopsWait(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if pause(ctx, idleDatabasePoll) {
		t.Fatal("canceled polling loop must stop instead of waiting")
	}
}
