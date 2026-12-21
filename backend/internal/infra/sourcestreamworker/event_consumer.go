package sourcestreamworker

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"backend/internal/domain/dataingest"
	"github.com/nats-io/nats.go"
)

const eventStream = "TIER0_UNS_EVENTS"
const eventConsumer = "tier0-uns-event-match-v1"

// Collection-only notifications have no script subscriber. Check the full
// event header while leaving its Sample JSON untouched on that hot path.
func decodeEventDelivery(data []byte) (dataingest.StreamEvent, error) {
	var wire struct {
		dataingest.StreamEvent
		Payload json.RawMessage `json:"data"`
	}
	err := decodeIngress(data, &wire)
	event := wire.StreamEvent
	if err == nil && (event.CollectionID == "" || event.MetadataTopicID != "") && len(wire.Payload) > 0 {
		err = decodeIngress(wire.Payload, &event.Data)
	}
	return event, err
}

// Pull ahead without executing past a failed event. Collection-only events
// complete with a pipelineable ACK. Topic effects, invalid messages and DLQ
// still complete on their original ordered path.
func (w *Worker) consumeEventNotifications(ctx context.Context, sub *nats.Subscription) {
	w.consumeOrderedEvents(ctx, sub, func(message *nats.Msg, metadata *nats.MsgMetadata) bool {
		return w.consumeMessageWithMetadata(ctx, 1, message, false, metadata)
	})
}

func (w *Worker) consumeOrderedEvents(ctx context.Context, sub *nats.Subscription, handle func(*nats.Msg, *nats.MsgMetadata) bool) {
	type delivery struct {
		message  *nats.Msg
		metadata *nats.MsgMetadata
	}
	pending := make(map[uint64]delivery, notificationPublishPending)
	var next uint64
	var refreshed time.Time
	for ctx.Err() == nil {
		messages, err := sub.Fetch(notificationPublishPending, nats.MaxWait(100*time.Millisecond))
		if err != nil && !errors.Is(err, nats.ErrTimeout) && !errors.Is(err, context.DeadlineExceeded) {
			if !pause(ctx, 100*time.Millisecond) {
				return
			}
			continue
		}
		for _, message := range messages {
			meta, err := message.Metadata()
			if err != nil {
				continue
			}
			seq := meta.Sequence.Stream
			if seq < next {
				// A previous Collection ACK may have been lost on reconnect.
				_ = message.Ack()
				continue
			}
			pending[seq] = delivery{message: message, metadata: meta}
		}
		if len(pending) == 0 {
			continue
		}
		if pending[next].message == nil {
			// A previous owner may have left a delayed NAK at the head; newer
			// deliveries cannot prove it was completed. Only the durable ACK
			// floor or a message actually removed by retention can close a gap.
			info, err := w.js.ConsumerInfo(eventStream, eventConsumer, nats.Context(ctx))
			if err != nil {
				continue
			}
			next = max(next, info.AckFloor.Stream+1)
			for seq := range pending {
				if seq < next {
					delete(pending, seq)
				}
			}
			if len(pending) > 0 && pending[next].message == nil {
				stream, err := w.js.StreamInfo(eventStream, nats.Context(ctx))
				if err != nil {
					continue
				}
				next = max(next, stream.State.FirstSeq)
				// A stream may also have individual deletes inside its retained range.
				if stream.State.NumDeleted > 0 && next <= info.Delivered.Stream && pending[next].message == nil {
					if _, err := w.js.GetMsg(eventStream, next, nats.Context(ctx)); errors.Is(err, nats.ErrMsgNotFound) {
						next++
					}
				}
			}
		}
		// Keep speculative deliveries leased while an earlier Topic executes
		// or waits for redelivery. Never refresh a failed head removed below.
		leased := make([]*nats.Msg, 0, len(pending))
		for seq, delivery := range pending {
			if seq < next {
				delete(pending, seq)
				continue
			}
			leased = append(leased, delivery.message)
		}
		if time.Since(refreshed) > workerAckWait/3 {
			for _, message := range leased {
				_ = message.InProgress()
			}
			refreshed = time.Now()
		}
		if pending[next].message == nil {
			continue
		}
		stop := refreshRawLeases(ctx, leased, workerAckWait/3)
		for pending[next].message != nil && ctx.Err() == nil {
			delivery := pending[next]
			delete(pending, next)
			if !handle(delivery.message, delivery.metadata) {
				break
			}
			next++
		}
		stop()
	}
}
