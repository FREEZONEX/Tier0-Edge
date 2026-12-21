package sourcestream

import (
	"context"
	"sync"
	"time"

	"backend/internal/streamexec"
)

type pureBatchExecutor interface {
	ExecutePureProgramBatch(context.Context, []streamexec.ProgramRequest) ([]streamexec.ProgramResult, error)
}

type rawProbeBatchReply struct {
	result streamexec.ProgramResult
	ok     bool
}

type rawProbeBatchEvent struct {
	request *streamexec.ProgramRequest
	reply   chan rawProbeBatchReply
}

type rawProbeBatchCapture struct {
	events   chan<- rawProbeBatchEvent
	fallback *sync.Mutex
	sent     bool
}

func (c *rawProbeBatchCapture) execute(ctx context.Context, request streamexec.ProgramRequest) (streamexec.ProgramResult, bool) {
	replies := make(chan rawProbeBatchReply, 1)
	select {
	case c.events <- rawProbeBatchEvent{request: &request, reply: replies}:
		c.sent = true
	case <-ctx.Done():
		return streamexec.ProgramResult{}, false
	}
	select {
	case result := <-replies:
		return result.result, result.ok
	case <-ctx.Done():
		return streamexec.ProgramResult{}, false
	}
}

func executeRawProbeBatch(ctx context.Context, executor pureBatchExecutor, indexes []int, samples []*rawSourceSamples, run func(int) error, failures []error) {
	started := time.Now()
	events := make(chan rawProbeBatchEvent, len(indexes))
	var workers sync.WaitGroup
	var fallback sync.Mutex
	for _, index := range indexes {
		capture := &rawProbeBatchCapture{events: events, fallback: &fallback}
		samples[index].batchCapture = capture
		workers.Go(func() {
			defer func() { samples[index].batchCapture = nil }()
			failures[index] = run(index)
			if !capture.sent {
				events <- rawProbeBatchEvent{}
			}
		})
	}
	requests := make([]streamexec.ProgramRequest, 0, len(indexes))
	replies := make([]chan rawProbeBatchReply, 0, len(indexes))
	for range indexes {
		event := <-events
		if event.request != nil {
			requests = append(requests, *event.request)
			replies = append(replies, event.reply)
		}
	}
	streamexec.ObservePhase(ctx, "raw-batch-prepare", started, len(indexes))
	var results []streamexec.ProgramResult
	var err error
	if len(requests) > 0 && ctx.Err() == nil {
		started = time.Now()
		results, err = executor.ExecutePureProgramBatch(ctx, requests)
		streamexec.ObservePhase(ctx, "raw-batch-execute", started, len(requests))
		if err != nil {
			streamexec.ObservePhase(ctx, "raw-batch-rejected", started, len(requests))
		}
	}
	ok := err == nil && len(results) == len(requests)
	for i, reply := range replies {
		value := rawProbeBatchReply{ok: ok}
		if ok {
			value.result = results[i]
		}
		reply <- value
	}
	workers.Wait()
}
