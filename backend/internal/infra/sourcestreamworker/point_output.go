package sourcestreamworker

import (
	"context"
	"strings"
	"time"

	"backend/internal/domain/sourcestream"
)

// Each watch attempt owns its state. Errors end the attempt, so a rejected RAW
// batch cannot suppress the first reading following a reconnect.
func (w *Worker) watchPointOutputs(ctx context.Context, watch func(context.Context, func(sourcestream.SourceInput) error) error, matcher *sourcestream.SourceInputMatcher, group []sourcestream.ExecutionPlan, observe func(int64)) error {
	id, revision := group[0].SourceID, group[0].SourceRevision
	states := map[sourcestream.ExecutionRef]*sourcestream.PointOutput{}
	const resolution = 250 * time.Millisecond
	ticker := time.NewTicker(resolution)
	defer ticker.Stop()
	var nextTick time.Time
	process := func(inputs []sourcestream.SourceInput, disconnected bool) (int, error) {
		now := time.Now()
		due := !now.Before(nextTick)
		if due {
			nextTick = now.Add(resolution)
		}
		// Check idle timers in memory before taking a lock or querying the
		// active catalog. Stale releases never pass the catalog check below.
		pending := make(map[sourcestream.ExecutionRef][]sourcestream.SourceInput)
		if len(inputs) == 0 {
			for ref, state := range states {
				var out []sourcestream.SourceInput
				if disconnected {
					out = state.Disconnect(now)
				} else {
					out = state.Tick(now)
				}
				if len(out) > 0 {
					pending[ref] = out
				}
			}
			if len(pending) == 0 {
				return 0, nil
			}
		}
		var ingress *sourceIngressState
		if strings.HasPrefix(group[0].Entry.ResourceRefs[0], "opcua:") && w.durableSamples != nil {
			state, release, err := w.acquireSourceIngress(ctx, id)
			if err != nil {
				return 0, err
			}
			ingress = state
			defer release()
		}
		current, err := mappedPlans(ctx, matcher, id, revision, group, ingress)
		if err != nil {
			return 0, err
		}
		var plain []sourcestream.ExecutionPlan
		active := make(map[sourcestream.ExecutionRef]*sourcestream.PointOutput)
		for _, plan := range current {
			if !groupContains(group, plan) || plan.Candidate {
				continue
			}
			if !plan.HasPointOutput() {
				plain = append(plain, plan)
				continue
			}
			ref := plan.ExecutionRef
			state := states[ref]
			if state == nil {
				state = plan.NewPointOutput()
			}
			active[ref] = state
			out := pending[ref]
			watermark := now
			for _, input := range inputs {
				if !plan.MatchesSourceInput(id, input.ResourceRef) {
					continue
				}
				observe(input.ReceivedAt)
				w.service.ObserveCollectionAlarmInput(id, []sourcestream.ExecutionRef{ref}, input)
				// Preserve monotonic time for silence intervals and align
				// windows to receipt time, even when a batch was queued.
				watermark = now.Add(time.Duration(input.ReceivedAt-now.UnixMilli()) * time.Millisecond)
				out = append(out, state.Observe(input, watermark)...)
			}
			if due && len(inputs) > 0 {
				out = append(out, state.Tick(watermark)...)
			}
			if len(out) > 0 {
				if _, err := w.publishActiveInputs(ctx, ingress, id, []sourcestream.ExecutionPlan{plan}, out, nil, false, len(current) == 1); err != nil {
					return 0, err
				}
			}
		}
		states = active
		if len(plain) > 0 && len(inputs) > 0 {
			return w.publishActiveInputs(ctx, ingress, id, plain, inputs, observe, false, len(current) == 1)
		}
		return len(inputs), nil
	}
	var failed bool
	persist := func(inputs []sourcestream.SourceInput) (int, error) {
		n, err := process(inputs, false)
		failed = err != nil
		return n, err
	}
	err := watchMappedWindowsTimed(ctx, watch, persist, mappedIngressWindow, ticker.C)
	// A cancellation or storage failure says nothing about device quality.
	if err != nil && ctx.Err() == nil && !failed {
		if _, sendErr := process(nil, true); sendErr != nil {
			return sendErr
		}
	}
	return err
}
