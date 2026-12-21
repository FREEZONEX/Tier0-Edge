package sourcestreamworker

import (
	"context"
	"strconv"
	"strings"
	"time"

	"backend/internal/domain/sourcestream"
	"backend/internal/repo"
	"github.com/nats-io/nats.go"
)

const mappedIngressWindow = 16384

// OPC UA exposes observations, with no protocol ACK controlled by an emit
// callback. Read ahead at most one window while the preceding window waits for
// durable storage. Join the reader on failure or ownership/configuration change.
func watchOPCUAWindows(ctx context.Context, watch func(context.Context, func(sourcestream.SourceInput) error) error, persist func([]sourcestream.SourceInput) error) error {
	return watchMappedWindows(ctx, watch, func(inputs []sourcestream.SourceInput) (int, error) {
		err := persist(inputs)
		if err != nil {
			return 0, err
		}
		return len(inputs), nil
	}, mappedIngressWindow)
}

type mappedPublication struct {
	sourceID   int64
	id         string
	data       []byte
	deadline   time.Time
	receivedAt int64
	members    int
}

func mappedPlans(ctx context.Context, matcher *sourcestream.SourceInputMatcher, id, revision int64, group []sourcestream.ExecutionPlan, ingress *sourceIngressState) ([]sourcestream.ExecutionPlan, error) {
	if ingress != nil && ctx.Err() == nil {
		if plans := matcher.DurablePointPlans(group); plans != nil {
			return plans, nil
		}
	}
	return matcher.Plans(ctx, id, revision)
}

func (w *Worker) publishMappedInputs(ctx context.Context, matcher *sourcestream.SourceInputMatcher, id, revision int64, group []sourcestream.ExecutionPlan, inputs []sourcestream.SourceInput, observe func(int64)) (int, error) {
	var ingress *sourceIngressState
	if w.durableSamples != nil && len(inputs) > 0 && strings.HasPrefix(inputs[0].ResourceRef, "opcua:") {
		state, release, err := w.acquireSourceIngress(ctx, id)
		if err != nil {
			return 0, err
		}
		ingress = state
		defer release()
	}
	// Freeze active references once at the window's acceptance boundary.
	// In particular a same-version rollback gets its new evidence generation.
	current, err := mappedPlans(ctx, matcher, id, revision, group, ingress)
	if err != nil {
		return 0, err
	}
	active := make([]sourcestream.ExecutionPlan, 0, len(group))
	for _, plan := range current {
		shared := group == nil && plan.SourceAcquisitionKey() == "" && (plan.Entry != nil || plan.Definition.Program != nil)
		if shared || groupContains(group, plan) {
			active = append(active, plan)
		}
	}
	return w.publishActiveInputs(ctx, ingress, id, active, inputs, observe, group == nil, len(current) == 1)
}

func (w *Worker) publishActiveInputs(ctx context.Context, ingress *sourceIngressState, id int64, active []sourcestream.ExecutionPlan, inputs []sourcestream.SourceInput, observe func(int64), shared, solePlan bool) (int, error) {
	subject := "tier0.raw.source." + strconv.FormatInt(id, 10)
	reports := make(map[sourcestream.ExecutionRef][]sourcestream.SourceInput)
	standard := make(map[sourcestream.ExecutionRef]int)
	partitionable := make(map[sourcestream.ExecutionRef]bool)
	direct := ingress != nil && !shared && solePlan && len(active) == 1 && active[0].HasPointMQTTSubscription() && active[0].RolloutBindingIdentity == ""
	previews := make([]*sourcestream.PointPreview, len(active))
	for i, plan := range active {
		if !shared && plan.Entry != nil {
			previews[i] = w.service.PointPreview(plan.ExecutionRef)
		}
		if direct {
			// The active subscription already verified the single-point template.
			// Both local and mirrored storage are eligible without a rollout.
			// The durable writer checks the live policy in its transaction.
			ref := plan.ExecutionRef
			reports[ref] = nil
			ref.DetachedPointMQTT = true
			standard[ref] = sourcestream.MaxRawSampleWindowSize
			partitionable[ref] = sourcestream.CanPartitionCollectorPlan(plan)
			continue
		}
		if limit := sourcestream.BatchCollectorInputBudget(plan); limit > 0 {
			supported, err := sourcestream.CollectorBatchStorageSupported(ctx, plan)
			if err != nil {
				return 0, err
			}
			if supported {
				ref := plan.ExecutionRef
				if ingress != nil && plan.HasPointMQTTSubscription() {
					reports[ref] = nil
					ref.DetachedPointMQTT = true
				}
				standard[ref] = limit
				// A single direct workflow can use full RAW batches. Keep the
				// established partition mapping for shared Sources so that
				// neighboring plans do not drain each other's queues.
				partitionable[ref] = !(ref.DetachedPointMQTT && solePlan) && sourcestream.CanPartitionCollectorPlan(plan)
			}
		}
	}
	raws := make([]sourcestream.RawInput, 0, len(inputs))
	var matched []int
	for pos, input := range inputs {
		// Legacy scalar programs have no status field. Never dispatch a bad
		// sample as a scalar value. PointOutput emits a separate typed event.
		if input.PointStatus != "" {
			continue
		}
		refs := make([]sourcestream.ExecutionRef, 0, len(active))
		for i, plan := range active {
			matches := plan.Definition.Model == sourcestream.Publish && plan.Definition.MatchesResource(input.ResourceRef)
			if plan.Entry != nil || shared {
				matches = plan.MatchesSourceInput(id, input.ResourceRef)
			}
			if matches {
				refs = append(refs, plan.ExecutionRef)
				// Output rules have run. Preview only matched events, before
				// MQTT and RAW diverge, never their retries or acknowledgements.
				if previews[i] != nil {
					previews[i].Observe(input)
				}
			}
		}
		if len(refs) == 0 {
			continue
		}
		if observe != nil {
			w.service.ObserveCollectionAlarmInput(id, refs, input)
		}
		for i, ref := range refs {
			if _, ok := reports[ref]; ok {
				reports[ref] = append(reports[ref], input)
				refs[i].DetachedPointMQTT = true
			}
		}
		raw := sourcestream.RawInput{MessageID: w.policy.newRawID(input.ReceivedAt), SourceID: id, Input: input, Plans: refs}
		if input.DeliveryID != "" {
			raw.MessageID = input.DeliveryID
		}
		raws = append(raws, raw)
		matched = append(matched, pos)
	}
	if observe == nil {
		// Filtered events can be timer-driven. Only actual observations
		// contribute to Source health and raw quality monitoring.
		observe = func(int64) {}
	}
	if ingress != nil && len(raws) > 0 {
		// Offer once before the first durable publish or drain. RAW retries and
		// consumer restarts only see the storage side. A full MQTT queue has
		// no effect on RAW acceptance, and neither path awaits the other.
		publishReports := func() {
			for _, plan := range active {
				if matched := reports[plan.ExecutionRef]; len(matched) > 0 {
					w.service.EnqueuePointMQTT(ctx, plan, plan.PointMQTTInputs(matched))
				}
			}
		}
		if len(w.partitionedSamples) == durableCollectorPartitions {
			partitioned, eligible := preparePartitionedCollectorWindows(raws, standard, partitionable, w.connection.MaxPayload(), direct)
			if eligible {
				publishReports()
				mode := partitionedIngress
				if direct {
					mode = pointIngress
				}
				if err := w.switchSourceIngressMode(ctx, ingress, id, mode); err != nil {
					return 0, err
				}
				if err := publishPartitionedCollectorWindows(ctx, partitioned, func(ctx context.Context, publication partitionedCollectorPublication) error {
					return publishPartitionedCollectorUntilAccepted(ctx, w.ingressJS, id, publication)
				}); err != nil {
					return 0, err
				}
				for _, publication := range partitioned {
					observe(publication.batch.receivedAt)
				}
				return len(inputs), nil
			}
		}
		durable, eligible := prepareDurableCollectorWindows(raws, standard, w.connection.MaxPayload())
		if eligible {
			publishReports()
		} else if len(reports) > 0 {
			// Unbatchable deliveries still execute the original full program.
			if direct {
				// The ordinary path must freeze a fresh reference at admission.
				current, err := w.service.NewSourceInputMatcher().Plans(ctx, id, active[0].SourceRevision)
				if err != nil {
					return 0, err
				}
				if len(current) != 1 || current[0].ExecutionRef != active[0].ExecutionRef {
					return 0, repo.ErrConflict
				}
			}
			for _, raw := range raws {
				for i := range raw.Plans {
					raw.Plans[i].DetachedPointMQTT = false
				}
			}
		}
		if err := w.switchSourceIngress(ctx, ingress, id, eligible); err != nil {
			return 0, err
		}
		if eligible {
			for _, batch := range durable {
				if err := publishDurableCollectorUntilAccepted(ctx, w.ingressJS, id, batch); err != nil {
					return 0, err
				}
				observe(batch.receivedAt)
			}
			return len(inputs), nil
		}
	}
	messages, err := w.packCollectorInputs(raws, standard)
	if err != nil {
		return 0, err
	}
	if len(messages) > 0 && strings.HasPrefix(inputs[0].ResourceRef, "opcua:") {
		if err := w.publishOPCUAWindow(ctx, subject, messages, observe); err != nil {
			return 0, err
		}
		return len(inputs), nil
	}
	confirmed, err := w.publishMappedWindow(ctx, subject, messages, observe)
	if err == nil {
		return len(inputs), nil
	}
	// MQTT acknowledges this durable prefix even when publishing a later
	// packet failed. Include unmatched observations preceding the failed one.
	n := 0
	for _, m := range messages[:confirmed] {
		n += m.members
	}
	return matched[n], err
}

func (w *Worker) publishMappedWindow(ctx context.Context, subject string, messages []mappedPublication, observe func(int64)) (int, error) {
	// A rejected predecessor fences all its successors on the server. Other
	// publishers may interleave; retry that suffix serially with the same IDs.
	var stored mappedStoredWindow
	defer func() { w.mappedCapacity.remember(stored) }()
	confirmed := func(ack *nats.PubAck, message mappedPublication) {
		if ack.Stream == "TIER0_SOURCE_RAW" && !ack.Duplicate {
			if stored.first == 0 || ack.Sequence < stored.first {
				stored.first = ack.Sequence
			}
			stored.last = max(stored.last, ack.Sequence)
			stored.payloadBytes += int64(len(message.data))
		}
		observe(message.receivedAt)
	}
	pending := make([]nats.PubAckFuture, len(messages))
	previous := ""
	if len(messages) > 1 {
		for i, message := range messages {
			send, err := w.canPublishBefore(ctx, subject, message.id, message.data, message.deadline)
			if !send || err != nil {
				break
			}
			pending[i], err = w.ingressJS.PublishAsync(subject, message.data, nats.MsgId(message.id),
				nats.ExpectLastMsgId(previous), nats.ExpectStream("TIER0_SOURCE_RAW"), nats.StallWait(2*time.Millisecond))
			if err != nil {
				break
			}
			previous = message.id
		}
	}
	for i, message := range messages {
		if future := pending[i]; future != nil {
			select {
			case <-ctx.Done():
				return i, ctx.Err()
			case ack := <-future.Ok():
				confirmed(ack, message)
				continue
			case <-future.Err():
				// A lost PubAck can refer to an already stored message.
			}
		}
		send, err := w.canPublishBefore(ctx, subject, message.id, message.data, message.deadline)
		if err != nil {
			return i, err
		}
		if send {
			publishCtx, cancel := context.WithTimeout(ctx, mappedBrokerTimeout)
			ack, err := w.ingressJS.Publish(subject, message.data, nats.MsgId(message.id), nats.Context(publishCtx))
			cancel()
			if err != nil {
				return i, err
			}
			confirmed(ack, message)
		}
	}
	return len(messages), nil
}
