package sourcestreamworker

import (
	"context"
	"errors"
	"strconv"
	"time"

	"backend/internal/repo"
	"github.com/nats-io/nats.go"
)

const (
	legacyIngress = iota + 1
	durableIngress
	partitionedIngress
	pointIngress
)

type sourceIngressState struct {
	gate chan struct{}
	mode int
}

func (w *Worker) acquireSourceIngress(ctx context.Context, sourceID int64) (*sourceIngressState, func(), error) {
	if w == nil || w.ingressJS == nil || sourceID <= 0 {
		return nil, nil, repo.ErrInvalidArgument
	}
	candidate := &sourceIngressState{gate: make(chan struct{}, 1)}
	candidate.gate <- struct{}{}
	stored, _ := w.sourceIngress.LoadOrStore(sourceID, candidate)
	state := stored.(*sourceIngressState)
	select {
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	case <-state.gate:
	}
	return state, func() { state.gate <- struct{}{} }, nil
}

func (w *Worker) guardSourceIngress(ctx context.Context, sourceID int64, durable bool) (func(), error) {
	state, release, err := w.acquireSourceIngress(ctx, sourceID)
	if err != nil {
		return nil, err
	}
	if err := w.switchSourceIngress(ctx, state, sourceID, durable); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

func (w *Worker) switchSourceIngress(ctx context.Context, state *sourceIngressState, sourceID int64, durable bool) error {
	mode := legacyIngress
	if durable {
		mode = durableIngress
	}
	return w.switchSourceIngressMode(ctx, state, sourceID, mode)
}

func (w *Worker) switchSourceIngressMode(ctx context.Context, state *sourceIngressState, sourceID int64, mode int) error {
	if state == nil || mode < legacyIngress || mode > pointIngress {
		return repo.ErrInvalidArgument
	}
	if state.mode == mode {
		return nil
	}
	checks := []struct {
		mode    int
		drained func(context.Context, nats.JetStreamContext, int64) (bool, error)
	}{
		{legacyIngress, legacyCollectorSourceDrained},
		{durableIngress, durableCollectorSourceDrained},
		{partitionedIngress, partitionedCollectorSourceDrained},
	}
	for ctx.Err() == nil {
		ready := true
		for _, check := range checks {
			// The two V2 mappings share the same stream and the same 64
			// consumers. Only the producer width/header differs, so switching
			// between them (or entering either from a cold start) must not wait
			// for a continuously busy V2 queue. Cross-version drains remain a
			// deployment concern; leaving V2 still waits for its pending data.
			if check.mode == partitionedIngress && (mode == partitionedIngress || mode == pointIngress) {
				continue
			}
			// The two mappings share V2. On a mode change (or a cold start
			// with unknown mapping) drain the old subjects before rerouting.
			if check.mode == mode && mode != partitionedIngress {
				continue
			}
			drained, err := check.drained(ctx, w.ingressJS, sourceID)
			if err != nil {
				return err
			}
			if !drained {
				ready = false
				break
			}
		}
		if ready {
			state.mode = mode
			return nil
		}
		if !pause(ctx, 100*time.Millisecond) {
			break
		}
	}
	return ctx.Err()
}

func partitionedCollectorSourceDrained(ctx context.Context, js nats.JetStreamContext, sourceID int64) (bool, error) {
	if js == nil || sourceID <= 0 {
		return false, repo.ErrInvalidArgument
	}
	for partition := range durableCollectorPartitions {
		subject, err := partitionedCollectorSubject(partition, sourceID)
		if err != nil {
			return false, err
		}
		_, err = js.GetLastMsg(partitionedCollectorStream, subject, nats.Context(ctx))
		if errors.Is(err, nats.ErrMsgNotFound) {
			continue
		}
		if err != nil {
			return false, err
		}
		return false, nil
	}
	return true, nil
}

func legacyCollectorSourceDrained(ctx context.Context, js nats.JetStreamContext, sourceID int64) (bool, error) {
	if js == nil || sourceID <= 0 {
		return false, repo.ErrInvalidArgument
	}
	consumer, err := js.ConsumerInfo("TIER0_SOURCE_RAW", "tier0-source-raw-v1", nats.Context(ctx))
	if err != nil {
		return false, err
	}
	message, err := js.GetLastMsg("TIER0_SOURCE_RAW", "tier0.raw.source."+strconv.FormatInt(sourceID, 10), nats.Context(ctx))
	if errors.Is(err, nats.ErrMsgNotFound) {
		return consumer.NumPending == 0 && consumer.NumAckPending == 0, nil
	}
	if err != nil {
		return false, err
	}
	return message.Sequence <= consumer.AckFloor.Stream, nil
}

func durableCollectorSourceDrained(ctx context.Context, js nats.JetStreamContext, sourceID int64) (bool, error) {
	if js == nil || sourceID <= 0 {
		return false, repo.ErrInvalidArgument
	}
	_, err := js.GetLastMsg(durableCollectorStream, durableCollectorSubjectPrefix+strconv.FormatInt(sourceID, 10), nats.Context(ctx))
	if errors.Is(err, nats.ErrMsgNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return false, nil
}
