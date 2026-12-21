package sourcestream

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"testing"
	"time"

	"backend/internal/streamexec"
	"github.com/stretchr/testify/require"
)

func TestDeferredMQTTQueueBoundsIndividualCallsInsideGroups(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	observed := make(chan []streamexec.ProgramCall, 1)
	q := newDeferredMQTTQueue(t.Context(), 3, 128, func(ctx context.Context, job deferredMQTTJob) error {
		close(entered)
		select {
		case <-release:
		case <-ctx.Done():
			return ctx.Err()
		}
		observed <- job.calls
		return nil
	})
	defer q.close()
	calls := []streamexec.ProgramCall{{Input: json.RawMessage(`1`)}, {Input: json.RawMessage(`2`)}}
	require.True(t, q.offer(deferredMQTTJob{calls: calls}))
	<-entered
	calls[0].Input[0] = '9'
	require.False(t, q.offer(deferredMQTTJob{calls: calls}), "two more calls exceed the three-call total limit")
	require.EqualValues(t, 2, q.accepted.Load())
	require.EqualValues(t, 2, q.dropped.Load())
	require.EqualValues(t, 2, q.rejected.Load())
	q.mu.Lock()
	require.EqualValues(t, 2, q.rejectedItems)
	require.Equal(t, 2, q.peakItems)
	q.mu.Unlock()
	require.Zero(t, q.shutdownDropped.Load())
	close(release)
	got := <-observed
	require.Equal(t, "1", string(got[0].Input))
	require.Equal(t, "2", string(got[1].Input))
}

func TestDeferredMQTTQueueReportsByteLimit(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	job := deferredMQTTJob{call: streamexec.ProgramCall{Input: json.RawMessage(`{"value":1}`)}}
	q := newDeferredMQTTQueue(t.Context(), 10, job.size(), func(ctx context.Context, _ deferredMQTTJob) error {
		close(entered)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	defer q.close()
	require.True(t, q.offer(job))
	<-entered
	require.False(t, q.offer(job))
	q.mu.Lock()
	require.EqualValues(t, 1, q.rejectedBytes)
	require.Zero(t, q.rejectedItems)
	require.Equal(t, job.size(), q.peakBytes)
	q.mu.Unlock()
	close(release)
}

func TestDeferredMQTTQueueOrdersEachPointAndRunsOthersInParallel(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	finished := make(chan string, 3)
	q := newDeferredMQTTQueue(t.Context(), 16, 1024, func(ctx context.Context, job deferredMQTTJob) error {
		if string(job.call.Input) == "a1" {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		finished <- string(job.call.Input)
		return nil
	})
	defer q.close()
	first := deferredMQTTJob{inputSourceID: 1, orderKey: "point-a", call: streamexec.ProgramCall{Input: []byte("a1")}}
	second := first
	second.call.Input = []byte("a2")
	other := first
	other.call.Input = []byte("b1")
	for i := 0; i < 100; i++ {
		other.orderKey = strconv.Itoa(i)
		if q.lane(first) != q.lane(other) {
			break
		}
	}
	require.NotEqual(t, q.lane(first), q.lane(other))
	require.True(t, q.offer(first))
	<-entered
	require.True(t, q.offer(second))
	require.True(t, q.offer(other))
	select {
	case got := <-finished:
		require.Equal(t, "b1", got)
	case <-time.After(time.Second):
		t.Fatal("another point was blocked")
	}
	close(release)
	require.Equal(t, "a1", <-finished)
	require.Equal(t, "a2", <-finished)
}

func TestDeferredMQTTQueueIsBoundedAndIndependent(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	received := make(chan string, 2)
	q := newDeferredMQTTQueue(t.Context(), 2, 128, func(ctx context.Context, job deferredMQTTJob) error {
		if job.streamID == 1 {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		received <- string(job.call.Input)
		return errors.New("network unavailable")
	})
	require.NotNil(t, q)
	defer q.close()
	first := deferredMQTTJob{streamID: 1, call: streamexec.ProgramCall{Input: json.RawMessage(`{"v":1}`)}}
	second := deferredMQTTJob{streamID: 2, call: streamexec.ProgramCall{Input: json.RawMessage(`{"v":2}`)}}
	require.True(t, q.offer(first))
	<-entered
	require.True(t, q.offer(second))
	second.call.Input[5] = '9'
	require.False(t, q.offer(second), "a stalled sender must not block an ingress caller")
	require.EqualValues(t, 2, q.accepted.Load())
	require.EqualValues(t, 1, q.dropped.Load())
	close(release)
	require.Equal(t, `{"v":1}`, <-received)
	require.Equal(t, `{"v":2}`, <-received, "queued payload must be frozen")
	require.Eventually(t, func() bool {
		q.mu.Lock()
		defer q.mu.Unlock()
		return q.failed.Load() == 2 && q.pending == 0 && q.bytes == 0
	}, time.Second, 10*time.Millisecond)
}

func TestDeferredMQTTQueueCloseDropsPendingAndRejectsNewJobs(t *testing.T) {
	entered := make(chan struct{})
	q := newDeferredMQTTQueue(t.Context(), 2, 32, func(ctx context.Context, job deferredMQTTJob) error {
		close(entered)
		<-ctx.Done()
		return ctx.Err()
	})
	require.True(t, q.offer(deferredMQTTJob{call: streamexec.ProgramCall{Input: json.RawMessage(`1`)}}))
	<-entered
	require.True(t, q.offer(deferredMQTTJob{call: streamexec.ProgramCall{Input: json.RawMessage(`2`)}}))
	q.close()
	require.False(t, q.offer(deferredMQTTJob{}))
	require.EqualValues(t, 1, q.failed.Load())
	require.EqualValues(t, 2, q.dropped.Load())
	require.EqualValues(t, 1, q.rejected.Load())
	require.EqualValues(t, 1, q.shutdownDropped.Load())
	q.mu.Lock()
	require.Zero(t, q.pending)
	require.Zero(t, q.bytes)
	q.mu.Unlock()
}
