package sourcestreamworker

import (
	"context"
	"sync"
	"time"

	"backend/internal/repo"
	"backend/internal/streamexec"
)

const (
	crossPartitionGatherWait          = 2 * time.Millisecond
	crossPartitionMaxGroupSize        = 8
	crossPartitionMaxConcurrentGroups = 8
)

type crossPartitionRequest struct {
	ctx       context.Context
	partition int
	batch     collectorEnvelope
	done      chan error
}

type crossPartitionCollector struct {
	ctx    context.Context
	queue  chan crossPartitionRequest
	lanes  [durableCollectorPartitions]chan struct{}
	slots  chan struct{}
	single func(context.Context, collectorEnvelope) error
	group  func(context.Context, []collectorEnvelope) error
}

func newCrossPartitionCollector(ctx context.Context, concurrency int, single func(context.Context, collectorEnvelope) error, group func(context.Context, []collectorEnvelope) error) *crossPartitionCollector {
	c := &crossPartitionCollector{
		ctx: ctx, queue: make(chan crossPartitionRequest, durableCollectorPartitions),
		slots: make(chan struct{}, max(1, min(crossPartitionMaxConcurrentGroups, concurrency))), single: single, group: group,
	}
	for i := range c.lanes {
		c.lanes[i] = make(chan struct{}, 1)
	}
	return c
}

func (c *crossPartitionCollector) submit(ctx context.Context, partition int, batch collectorEnvelope) error {
	if partition < 0 || partition >= len(c.lanes) || c.single == nil || c.group == nil {
		return repo.ErrInvalidArgument
	}
	select {
	case c.lanes[partition] <- struct{}{}:
		defer func() { <-c.lanes[partition] }()
	case <-ctx.Done():
		return ctx.Err()
	case <-c.ctx.Done():
		return c.ctx.Err()
	}
	if len(batch.Plans) != 1 || len(batch.Members) == 0 {
		return c.processSingle(ctx, batch)
	}
	req := crossPartitionRequest{ctx: ctx, partition: partition, batch: batch, done: make(chan error, 1)}
	select {
	case c.queue <- req:
	case <-ctx.Done():
		return ctx.Err()
	case <-c.ctx.Done():
		return c.ctx.Err()
	}
	select {
	case err := <-req.done:
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	case <-c.ctx.Done():
		return c.ctx.Err()
	}
}

func (c *crossPartitionCollector) run(ctx context.Context) {
	var jobs sync.WaitGroup
	defer jobs.Wait()
	for {
		var first crossPartitionRequest
		select {
		case <-ctx.Done():
			return
		case first = <-c.queue:
		}
		requests := []crossPartitionRequest{first}
		timer := time.NewTimer(crossPartitionGatherWait)
	collect:
		for len(requests) < durableCollectorPartitions {
			select {
			case next := <-c.queue:
				requests = append(requests, next)
			case <-timer.C:
				break collect
			case <-ctx.Done():
				timer.Stop()
				return
			}
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		for _, group := range partitionCollectorRequests(requests) {
			grouped := len(group) > 1
			if grouped {
				select {
				case c.slots <- struct{}{}:
				case <-ctx.Done():
					return
				}
			}
			jobs.Add(1)
			go func(group []crossPartitionRequest, grouped bool) {
				defer jobs.Done()
				if grouped {
					defer func() { <-c.slots }()
				}
				c.process(group)
			}(group, grouped)
		}
	}
}

func partitionCollectorRequests(requests []crossPartitionRequest) [][]crossPartitionRequest {
	var groups [][]crossPartitionRequest
	for _, req := range requests {
		placed := false
		if len(req.batch.Plans) == 1 && len(req.batch.Members) > 0 {
			for i, group := range groups {
				if len(group) >= crossPartitionMaxGroupSize || len(group[0].batch.Plans) != 1 || group[0].batch.Plans[0] != req.batch.Plans[0] {
					continue
				}
				members, unique := len(req.batch.Members), true
				for _, item := range group {
					members += len(item.batch.Members)
					if item.partition == req.partition {
						unique = false
					}
				}
				if unique && members <= 8*repo.MaxProgramSourceSampleBatch {
					groups[i] = append(group, req)
					placed = true
					break
				}
			}
		}
		if !placed {
			groups = append(groups, []crossPartitionRequest{req})
		}
	}
	return groups
}

func (c *crossPartitionCollector) process(requests []crossPartitionRequest) {
	active := requests[:0]
	for _, req := range requests {
		if err := req.ctx.Err(); err != nil {
			req.done <- err
		} else {
			active = append(active, req)
		}
	}
	if len(active) == 0 {
		return
	}
	if len(active) > 1 {
		deadline := time.Now().Add(workerOperationTimeout / 2)
		for _, req := range active {
			if d, ok := req.ctx.Deadline(); ok && d.Before(deadline) {
				deadline = d
			}
		}
		ctx, cancel := context.WithDeadline(active[0].ctx, deadline)
		stop := context.AfterFunc(c.ctx, cancel)
		batches := make([]collectorEnvelope, len(active))
		for i := range active {
			batches[i] = active[i].batch
		}
		started := time.Now()
		err := c.group(ctx, batches)
		if err == nil {
			streamexec.ObservePhase(ctx, "collector-cross-partition-group", started, len(active))
		}
		stop()
		cancel()
		if err == nil {
			for _, req := range active {
				req.done <- nil
			}
			return
		}
	}
	var jobs sync.WaitGroup
	for _, req := range active {
		jobs.Go(func() {
			if err := req.ctx.Err(); err != nil {
				req.done <- err
				return
			}
			req.done <- c.processSingle(req.ctx, req.batch)
		})
	}
	jobs.Wait()
}

func (c *crossPartitionCollector) processSingle(ctx context.Context, batch collectorEnvelope) error {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(c.ctx, cancel)
	defer func() { stop(); cancel() }()
	return c.single(ctx, batch)
}
