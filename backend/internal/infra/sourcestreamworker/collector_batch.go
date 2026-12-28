package sourcestreamworker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"backend/internal/domain/sourcestream"
	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
)

// Bound collector work below the shared database pool so ingress and control calls can progress.
func newCollectorAdmission(ctx context.Context) chan struct{} {
	limit := durableCollectorPartitions / 2
	if db := repo.GetUnsConn(ctx); db != nil {
		if pool, err := db.DB(); err == nil {
			if maxOpen := pool.Stats().MaxOpenConnections; maxOpen > 0 {
				limit = max(1, min(durableCollectorPartitions, maxOpen-max(2, maxOpen/5)))
			}
		}
	}
	return make(chan struct{}, limit)
}

func runCollectorAdmission(ctx context.Context, gate chan struct{}, process func() error) error {
	select {
	case gate <- struct{}{}:
		defer func() { <-gate }()
		return process()
	case <-ctx.Done():
		return ctx.Err()
	}
}

func collectorAdmission(ctx context.Context, process func(context.Context, collectorEnvelope) error) func(context.Context, collectorEnvelope) error {
	return collectorAdmissionWithGate(newCollectorAdmission(ctx), process)
}

func collectorAdmissionWithLimit(limit int, process func(context.Context, collectorEnvelope) error) func(context.Context, collectorEnvelope) error {
	return collectorAdmissionWithGate(make(chan struct{}, limit), process)
}

func collectorAdmissionWithGate(gate chan struct{}, process func(context.Context, collectorEnvelope) error) func(context.Context, collectorEnvelope) error {
	return func(ctx context.Context, batch collectorEnvelope) error {
		return runCollectorAdmission(ctx, gate, func() error { return process(ctx, batch) })
	}
}

// A sealed broker delivery owns its members and their frozen plan references.
// Pull sizes, process restarts and changing configuration cannot regroup them.
type collectorMember[T any] struct {
	MessageID string `json:"messageId"`
	Input     T      `json:"input"`
}

// Keep source JSON intact until the executor consumes it, including integers
// outside the exact range of float64.
type collectorInput struct {
	ResourceRef string                      `json:"resourceRef"`
	ReceivedAt  int64                       `json:"receivedAt"`
	Data        json.RawMessage             `json:"data"`
	Message     *sourcestream.SourceMessage `json:"message,omitempty"`
}

type collectorFrame[T any] struct {
	Members   []T                         `json:"collectorBatch"`
	MessageID string                      `json:"messageId"`
	SourceID  int64                       `json:"sourceId"`
	Plans     []sourcestream.ExecutionRef `json:"plans"`
}

type collectorEnvelope = collectorFrame[collectorMember[collectorInput]]

// Our producer writes the discriminator first. The decoder also accepts JSON
// key reordering. This hint only selects the speculative consumer path.
func startsCollectorBatch(message *nats.Msg) bool {
	return bytes.HasPrefix(message.Data, []byte(`{"collectorBatch":`))
}

func (w *Worker) processCollectorBatch(ctx context.Context, e collectorEnvelope) error {
	if len(e.Members) == 0 || len(e.Members) > sourcestream.MaxRawSampleWindowSize || len(e.Plans) == 0 || len(e.Plans) > 1000 {
		return repo.ErrInvalidArgument
	}
	raws := make([]sourcestream.RawInput, len(e.Members))
	seen := make(map[sourcestream.ExecutionRef]bool, len(e.Plans))
	for _, ref := range e.Plans {
		if ref.SourceID != e.SourceID || seen[ref] {
			return repo.ErrInvalidArgument
		}
		seen[ref] = true
	}
	var failures []error
	for i := range e.Plans {
		for j, member := range e.Members {
			raws[j] = sourcestream.RawInput{MessageID: member.MessageID, SourceID: e.SourceID, Input: sourcestream.SourceInput{ResourceRef: member.Input.ResourceRef, ReceivedAt: member.Input.ReceivedAt, Data: member.Input.Data, Message: member.Input.Message}, Plans: e.Plans[i : i+1]}
		}
		if err := w.service.ProcessStandardCollectorBatch(ctx, e.MessageID, raws, w.sink); err != nil {
			if errors.Is(err, sourcestream.ErrBatchUnsupported) && !repo.IsDurableRawMessageID(e.MessageID) {
				// The program is write-only, so replaying it has no host side
				// effects. Preserve per-input behaviour for this window.
				for i := range raws {
					if fallback := w.service.ProcessRaw(ctx, raws[i], w.sink); fallback != nil {
						failures = append(failures, fallback)
					}
				}
				continue
			}
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (w *Worker) processCollectorGroup(ctx context.Context, envelopes []collectorEnvelope) error {
	batches := make([]sourcestream.CollectorInputBatch, len(envelopes))
	for i, envelope := range envelopes {
		if len(envelope.Members) == 0 || len(envelope.Members) > sourcestream.MaxRawSampleWindowSize || len(envelope.Plans) != 1 || envelope.Plans[0].SourceID != envelope.SourceID {
			return sourcestream.ErrBatchUnsupported
		}
		raws := make([]sourcestream.RawInput, len(envelope.Members))
		for j, member := range envelope.Members {
			raws[j] = sourcestream.RawInput{MessageID: member.MessageID, SourceID: envelope.SourceID, Input: sourcestream.SourceInput{ResourceRef: member.Input.ResourceRef, ReceivedAt: member.Input.ReceivedAt, Data: member.Input.Data, Message: member.Input.Message}, Plans: envelope.Plans}
		}
		partition, ok := durableCollectorPartition(raws[0])
		if !ok {
			return sourcestream.ErrBatchUnsupported
		}
		batches[i] = sourcestream.CollectorInputBatch{BatchID: envelope.MessageID, Inputs: raws, Partition: &partition}
	}
	return w.service.ProcessStandardCollectorGroup(ctx, batches, w.sink)
}

func (w *Worker) packCollectorInputs(raws []sourcestream.RawInput, standard map[sourcestream.ExecutionRef]int) ([]mappedPublication, error) {
	var messages []mappedPublication
	// Encode each member once. Pending bytes are bounded by one broker payload,
	// even when a protocol returns a window of very large observations.
	var wire collectorFrame[json.RawMessage]
	maxBytes := int(w.connection.MaxPayload()) - 256 // PubAck precondition headers
	var size int
	var latest, observed int64
	seal := func() error {
		if len(wire.Members) == 0 {
			return nil
		}
		expiry := time.UnixMilli(latest)
		unique := uuid.New()
		wire.MessageID = repo.StreamRawMessageID(unique[:], expiry)
		data, err := json.Marshal(wire)
		if err != nil {
			return err
		}
		messages = append(messages, mappedPublication{id: wire.MessageID, data: data, deadline: expiry, receivedAt: observed, members: len(wire.Members)})
		clear(wire.Members)
		wire.Members = wire.Members[:0]
		size, latest, observed = 0, 0, 0
		return nil
	}
	for _, raw := range raws {
		eligible := raw.Input.ReceivedAt > 0 && len(raw.Plans) != 0
		limit := sourcestream.MaxRawSampleWindowSize
		for _, ref := range raw.Plans {
			limit = min(limit, standard[ref])
		}
		eligible = eligible && limit > 0
		if len(wire.Members) != 0 && (!eligible || wire.SourceID != raw.SourceID || !slices.Equal(wire.Plans, raw.Plans)) {
			if err := seal(); err != nil {
				return nil, err
			}
		}
		if eligible {
			member, err := json.Marshal(collectorMember[sourcestream.SourceInput]{raw.MessageID, raw.Input})
			if err != nil {
				return nil, err
			}
			if len(wire.Members) > 0 && (size+1+len(member) > maxBytes || len(wire.Members) >= limit) {
				if err := seal(); err != nil {
					return nil, err
				}
			}
			if len(wire.Members) == 0 {
				wire.MessageID, wire.SourceID, wire.Plans = raw.MessageID, raw.SourceID, raw.Plans
				header, err := json.Marshal(wire)
				if err != nil {
					return nil, err
				}
				size = len(header)
			}
			if size+len(member) <= maxBytes {
				wire.Members = append(wire.Members, member)
				size += len(member) + 1
				latest = max(latest, repo.StreamRawExpiry(raw.MessageID))
				observed = max(observed, raw.Input.ReceivedAt)
				continue
			}
			// Large individual observations can still fit the original encoding.
		}
		data, err := json.Marshal(raw)
		if err != nil {
			return nil, err
		}
		messages = append(messages, mappedPublication{id: raw.MessageID, data: data, deadline: w.policy.rawDeadline(raw, time.Now()), receivedAt: raw.Input.ReceivedAt, members: 1})
	}
	if err := seal(); err != nil {
		return nil, err
	}
	return messages, nil
}

// A standard watch can read ahead while waiting for one durable PubAck. An
// MQTT packet registers its completion with the protocol's ordered ACK queue.
// A synchronous MQTT driver must wait here for the same durability boundary.
const partitionedIngressWindow = 32768

func collectorIngressWindow(plans []sourcestream.ExecutionPlan) int {
	if len(plans) == 0 {
		return sourcestream.MaxRawSampleWindowSize
	}
	// Flush a polled scalar table as soon as its last point arrives. A
	// partially received round is still bounded by the short idle timer.
	if size := plans[0].ScalarPollSize(); size > 0 {
		return min(size, sourcestream.MaxRawSampleWindowSize)
	}
	return partitionedIngressWindow
}

func watchMappedWindows(ctx context.Context, watch func(context.Context, func(sourcestream.SourceInput) error) error, persist func([]sourcestream.SourceInput) (int, error), limit int) error {
	return watchMappedWindowsTimed(ctx, watch, persist, limit, nil)
}

// An optional tick flushes closed point windows even while a subscription is
// silent. Both ticks and input batches have one writer, including on shutdown.
func watchMappedWindowsTimed(ctx context.Context, watch func(context.Context, func(sourcestream.SourceInput) error) error, persist func([]sourcestream.SourceInput) (int, error), limit int, ticks <-chan time.Time) error {
	ctx, cancel := context.WithCancel(ctx)
	type delivery struct {
		input sourcestream.SourceInput
		ack   chan error
		size  int
	}
	const maxWindowBytes = 32 << 20
	const maxQueueBytes = 2 * maxWindowBytes
	inputSize := func(input sourcestream.SourceInput) int {
		encoded, err := json.Marshal(input)
		if err != nil {
			return maxWindowBytes
		}
		return len(encoded) + 256
	}
	var queueBudgetMu sync.Mutex
	var queuedBytes int
	queueSpace := make(chan struct{}, 1)
	signalQueueSpace := func() {
		select {
		case queueSpace <- struct{}{}:
		default:
		}
	}
	reserveQueueBytes := func(size int, deliveryDone <-chan struct{}, deliveryCtx context.Context) error {
		for {
			queueBudgetMu.Lock()
			if queuedBytes == 0 || queuedBytes+size <= maxQueueBytes {
				queuedBytes += size
				queueBudgetMu.Unlock()
				return nil
			}
			queueBudgetMu.Unlock()
			select {
			case <-queueSpace:
			case <-ctx.Done():
				return ctx.Err()
			case <-deliveryDone:
				return deliveryCtx.Err()
			}
		}
	}
	releaseQueueBytes := func(size int) {
		queueBudgetMu.Lock()
		queuedBytes -= size
		queueBudgetMu.Unlock()
		signalQueueSpace()
	}
	queue := make(chan delivery, limit)
	done := make(chan struct{})
	var watchErr error
	go func() {
		defer close(done)
		defer close(queue)
		watchErr = watch(sourcestream.WithDeferredMQTTAcceptance(ctx), func(input sourcestream.SourceInput) error {
			item := delivery{input: input, size: inputSize(input)}
			if strings.HasPrefix(input.ResourceRef, "mqtt:") {
				item.ack = make(chan error, 1)
			}
			var deliveryDone <-chan struct{}
			if input.DeliveryContext != nil {
				deliveryDone = input.DeliveryContext.Done()
			}
			if err := reserveQueueBytes(item.size, deliveryDone, input.DeliveryContext); err != nil {
				return err
			}
			select {
			case queue <- item:
			case <-ctx.Done():
				releaseQueueBytes(item.size)
				return ctx.Err()
			case <-deliveryDone:
				releaseQueueBytes(item.size)
				return input.DeliveryContext.Err()
			}
			if item.ack == nil {
				return nil
			}
			wait := func(waitCtx context.Context) error {
				select {
				case err := <-item.ack:
					return err
				case <-waitCtx.Done():
					return waitCtx.Err()
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			if input.DeferMQTTAcceptance != nil {
				input.DeferMQTTAcceptance(wait)
				return nil
			}
			return wait(ctx)
		})
	}()
	defer func() { cancel(); <-done }()
	inputs := make([]sourcestream.SourceInput, 0, limit)
	var acks []chan error
	var pending *delivery
	for {
		var first delivery
		var ok bool
		if pending != nil {
			first, pending = *pending, nil
		} else {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-ticks:
				// Queued observations predate this timer. Process them before
				// closing a window or refreshing a stale value.
				if len(queue) > 0 {
					continue
				}
				if _, err := persist(nil); err != nil {
					return err
				}
				continue
			case first, ok = <-queue:
				if !ok {
					return watchErr
				}
				releaseQueueBytes(first.size)
			}
		}
		inputs = append(inputs[:0], first.input)
		acks = append(acks[:0], first.ack)
		windowBytes := first.size
		// Flush sparse traffic promptly. A busy source can fill a full SQL
		// batch across several device notification packets.
		const idleWindow = 20 * time.Millisecond
		const busyWindow = 3 * time.Second
		const minBusyWindowInputs = 16
		timer := time.NewTimer(idleWindow)
		extended := false
	collect:
		for len(inputs) < limit {
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
				if ticks == nil && !extended && limit >= sourcestream.MaxRawSampleWindowSize && len(inputs) >= minBusyWindowInputs {
					extended = true
					timer.Reset(busyWindow - idleWindow)
					continue
				}
				break collect
			case item, ok := <-queue:
				if !ok {
					break collect
				}
				releaseQueueBytes(item.size)
				size := item.size
				if size > 0 && windowBytes+size > maxWindowBytes {
					pending = &item
					break collect
				}
				windowBytes += size
				inputs = append(inputs, item.input)
				acks = append(acks, item.ack)
			}
		}
		timer.Stop()
		accepted, err := persist(inputs)
		for i, ack := range acks {
			if ack == nil {
				continue
			}
			if i < accepted {
				ack <- nil
			} else {
				ack <- err
			}
		}
		// Let the protocol acknowledge its confirmed prefix before closing
		// the watch on a rejected suffix. The ordered queue stops on failure.
		if err != nil && accepted > 0 && accepted < len(inputs) && inputs[accepted].SynchronizeMQTTAcceptance != nil {
			_ = inputs[accepted].SynchronizeMQTTAcceptance()
		}
		clear(inputs)
		if err != nil {
			return err
		}
	}
}

func decodeCollectorBatch(message *nats.Msg) (collectorEnvelope, error) {
	var e collectorEnvelope
	if err := decodeIngress(message.Data, &e); err != nil {
		return e, err
	}
	if e.Members == nil || message.Subject != "tier0.raw.source."+strconv.FormatInt(e.SourceID, 10) ||
		e.SourceID <= 0 || repo.StreamRawExpiry(e.MessageID) == 0 || message.Header.Get(nats.MsgIdHdr) != e.MessageID {
		return e, repo.ErrInvalidArgument
	}
	return e, nil
}

var errCollectorEnvelope = errors.New("SourceStream.collectorBatch")

func hasCollectorPlan(plans []sourcestream.ExecutionPlan) bool {
	for _, p := range plans {
		// The same protocol watch survives candidate activation. Select its
		// read-ahead window now; publishMappedInputs still freezes active refs.
		p.Candidate = false
		if sourcestream.BatchCollectorInputBudget(p) > 0 {
			return true
		}
	}
	return false
}

// Overlap preparation and SQL for at most the existing collector concurrency
// limit. A failed predecessor fences later commits. Ordinary processing then
// retries in delivery order and applies the usual NAK/DLQ policy.
func (w *Worker) consumeCollectorWindows(ctx context.Context, messages []*nats.Msg) {
	for len(messages) > 0 && ctx.Err() == nil {
		n := 0
		for n < len(messages) && startsCollectorBatch(messages[n]) {
			n++
		}
		if n == 0 {
			if !w.consumeMessage(ctx, 0, messages[0], true) {
				return
			}
			messages = messages[1:]
			continue
		}
		var prior *unsmeta.SourceSampleOrder
		results := make([]chan bool, n)
		started, committed := 0, 0
		failed := false
		for started < n {
			i := started
			ordered, order := unsmeta.OrderSourceSampleWindow(ctx, prior)
			prior = order
			results[i] = make(chan bool, 1)
			go func() {
				message := messages[i]
				batch, err := decodeCollectorBatch(message)
				metadata, metaErr := message.Metadata()
				ok := false
				if err == nil && metaErr == nil && len(batch.Plans) == 1 {
					deadline := minTime(time.UnixMilli(repo.StreamRawExpiry(batch.MessageID)), metadata.Timestamp.Add(w.policy.maxAge))
					opCtx, cancel := context.WithDeadline(ordered, minTime(deadline, time.Now().Add(workerOperationTimeout)))
					ok = opCtx.Err() == nil && w.processCollectorBatch(opCtx, batch) == nil
					cancel()
				}
				results[i] <- order.Finish(ordered, ok)
			}()
			started++
			if started-committed == rawCollectorWindows {
				if !<-results[committed] {
					failed = true
					break
				}
				committed++
			}
		}
		for i := committed; i < started; i++ {
			// When launch stopped on a failed head its result was already read.
			if failed && i == committed {
				continue
			}
			if <-results[i] && i == committed {
				committed++
			}
		}
		if committed > 0 {
			w.confirmCommittedRaw(ctx, messages[:committed])
		}
		if committed < n {
			// Probe/fence errors carry no disposition. Revalidate in order,
			// leaving the unprocessed suffix pending when a head needs retry.
			for i, message := range messages[committed:n] {
				if !w.consumeMessage(ctx, 0, message, true) {
					for _, suffix := range messages[committed+i+1:] {
						_ = suffix.NakWithDelay(time.Second)
					}
					return
				}
			}
		}
		messages = messages[n:]
	}
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
