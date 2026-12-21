package sourcestreamworker

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"backend/internal/domain/sourcestream"
	"backend/internal/repo"
	"github.com/stretchr/testify/require"
)

func crossPartitionTestBatch(id string, stream int64) collectorEnvelope {
	return collectorEnvelope{
		MessageID: id,
		SourceID:  1,
		Plans:     []sourcestream.ExecutionRef{{SourceID: 1, SourceRevision: 1, StreamID: stream, VersionID: 1, EntryID: "collect"}},
		Members:   make([]collectorMember[collectorInput], 1),
	}
}

func TestCrossPartitionCollectorGroupsCompatibleAndSeparatesOtherStreams(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var mu sync.Mutex
	var grouped [][]string
	var singles []string
	c := newCrossPartitionCollector(ctx, 4, func(_ context.Context, batch collectorEnvelope) error {
		mu.Lock()
		singles = append(singles, batch.MessageID)
		mu.Unlock()
		return nil
	}, func(_ context.Context, batches []collectorEnvelope) error {
		ids := make([]string, len(batches))
		for i := range batches {
			ids[i] = batches[i].MessageID
		}
		mu.Lock()
		grouped = append(grouped, ids)
		mu.Unlock()
		return nil
	})
	requests := []crossPartitionRequest{
		{ctx: ctx, partition: 0, batch: crossPartitionTestBatch("a", 1), done: make(chan error, 1)},
		{ctx: ctx, partition: 1, batch: crossPartitionTestBatch("b", 1), done: make(chan error, 1)},
		{ctx: ctx, partition: 2, batch: crossPartitionTestBatch("c", 2), done: make(chan error, 1)},
	}
	for _, req := range requests {
		c.queue <- req
	}
	finished := make(chan struct{})
	go func() { c.run(ctx); close(finished) }()
	for _, req := range requests {
		select {
		case err := <-req.done:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("request did not complete")
		}
	}
	cancel()
	<-finished
	require.Equal(t, [][]string{{"a", "b"}}, grouped)
	require.Equal(t, []string{"c"}, singles)
}

func TestCrossPartitionCollectorFailureFallsBackIndependently(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	failure := errors.New("one partition failed")
	var groups atomic.Int32
	c := newCrossPartitionCollector(ctx, 4, func(_ context.Context, batch collectorEnvelope) error {
		if batch.MessageID == "bad" {
			return failure
		}
		return nil
	}, func(_ context.Context, _ []collectorEnvelope) error {
		groups.Add(1)
		return errors.New("group failed")
	})
	requests := []crossPartitionRequest{
		{ctx: ctx, partition: 0, batch: crossPartitionTestBatch("bad", 1), done: make(chan error, 1)},
		{ctx: ctx, partition: 1, batch: crossPartitionTestBatch("good", 1), done: make(chan error, 1)},
	}
	for _, req := range requests {
		c.queue <- req
	}
	finished := make(chan struct{})
	go func() { c.run(ctx); close(finished) }()
	require.ErrorIs(t, <-requests[0].done, failure)
	require.NoError(t, <-requests[1].done)
	cancel()
	<-finished
	require.EqualValues(t, 1, groups.Load())
}

func TestCrossPartitionCollectorStopsInflightGroup(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := make(chan struct{})
	c := newCrossPartitionCollector(ctx, 4, func(ctx context.Context, _ collectorEnvelope) error {
		return ctx.Err()
	}, func(ctx context.Context, _ []collectorEnvelope) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	})
	requests := []crossPartitionRequest{
		{ctx: ctx, partition: 0, batch: crossPartitionTestBatch("a", 1), done: make(chan error, 1)},
		{ctx: ctx, partition: 1, batch: crossPartitionTestBatch("b", 1), done: make(chan error, 1)},
	}
	for _, req := range requests {
		c.queue <- req
	}
	finished := make(chan struct{})
	go func() { c.run(ctx); close(finished) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("group did not start")
	}
	cancel()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("collector did not stop")
	}
	for _, req := range requests {
		require.ErrorIs(t, <-req.done, context.Canceled)
	}
}

func TestCrossPartitionCollectorBypassesIncompatibleBatch(t *testing.T) {
	ctx := t.Context()
	var calls, groups atomic.Int32
	c := newCrossPartitionCollector(ctx, 4, func(context.Context, collectorEnvelope) error {
		calls.Add(1)
		return nil
	}, func(context.Context, []collectorEnvelope) error {
		groups.Add(1)
		return nil
	})
	batch := crossPartitionTestBatch("a", 1)
	batch.Plans = append(batch.Plans, batch.Plans[0])
	require.NoError(t, c.submit(ctx, 0, batch))
	require.EqualValues(t, 1, calls.Load())
	require.Zero(t, groups.Load())
}

func TestCrossPartitionCollectorBoundsGroups(t *testing.T) {
	ctx := t.Context()
	requests := make([]crossPartitionRequest, 9)
	for i := range requests {
		batch := crossPartitionTestBatch("point", 1)
		batch.Members = make([]collectorMember[collectorInput], repo.MaxProgramSourceSampleBatch)
		requests[i] = crossPartitionRequest{ctx: ctx, partition: i, batch: batch, done: make(chan error, 1)}
	}
	groups := partitionCollectorRequests(requests)
	require.Len(t, groups, 2)
	require.Len(t, groups[0], crossPartitionMaxGroupSize)
	require.Len(t, groups[1], 1)
}

func TestCrossPartitionCollectorCancellationKeepsPartitionFenced(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := make(chan string, 2)
	release := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	c := newCrossPartitionCollector(ctx, 4, func(_ context.Context, batch collectorEnvelope) error {
		started <- batch.MessageID
		if batch.MessageID == "first" {
			<-release
		}
		return nil
	}, func(context.Context, []collectorEnvelope) error { return nil })
	finished := make(chan struct{})
	go func() { c.run(ctx); close(finished) }()
	firstCtx, cancelFirst := context.WithCancel(ctx)
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { first <- c.submit(firstCtx, 0, crossPartitionTestBatch("first", 1)) }()
	require.Equal(t, "first", <-started)
	cancelFirst()
	go func() { second <- c.submit(ctx, 0, crossPartitionTestBatch("second", 1)) }()
	select {
	case err := <-first:
		t.Fatalf("canceled request returned before its processing finished: %v", err)
	case id := <-started:
		t.Fatalf("successor started before the uncertain predecessor: %s", id)
	case <-time.After(30 * time.Millisecond):
	}
	releaseOnce.Do(func() { close(release) })
	require.ErrorIs(t, <-first, context.Canceled)
	require.Equal(t, "second", <-started)
	require.NoError(t, <-second)
	cancel()
	<-finished
}

func TestCrossPartitionCollectorSerializesEachPartition(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := make(chan string, 2)
	release := make(chan struct{})
	c := newCrossPartitionCollector(ctx, 4, func(ctx context.Context, batch collectorEnvelope) error {
		started <- batch.MessageID
		if batch.MessageID == "first" {
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}, func(context.Context, []collectorEnvelope) error { return nil })
	finished := make(chan struct{})
	go func() { c.run(ctx); close(finished) }()
	first := make(chan error, 1)
	second := make(chan error, 1)
	go func() { first <- c.submit(ctx, 0, crossPartitionTestBatch("first", 1)) }()
	require.Equal(t, "first", <-started)
	go func() { second <- c.submit(ctx, 0, crossPartitionTestBatch("second", 1)) }()
	select {
	case id := <-started:
		t.Fatalf("same partition started before its predecessor: %s", id)
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	require.NoError(t, <-first)
	require.Equal(t, "second", <-started)
	require.NoError(t, <-second)
	cancel()
	<-finished
}
