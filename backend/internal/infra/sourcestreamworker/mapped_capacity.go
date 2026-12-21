package sourcestreamworker

import (
	"context"
	"errors"
	"sync"
	"time"

	"backend/internal/infra/loglimit"
	"github.com/nats-io/nats.go"
)

const mappedBrokerTimeout = 5 * time.Second

var mappedPublishLog = loglimit.New("source_stream.mapped_publication")

// All local OPC UA watches share the same durable RAW retention budget.
type mappedRawCapacity struct {
	mu             sync.Mutex
	messages       int64
	bytes          int64
	reserved       int64
	reservedBytes  int64
	checked        time.Time
	created        time.Time
	retentionBytes int64
	recent         [64]mappedStoredWindow
	next           int
}

// A successfully stored, non-duplicate PubAck proves these payload bytes are
// reclaimable once the whole range is still retained and below the ACK floor.
type mappedStoredWindow struct {
	first, last  uint64
	payloadBytes int64
}

func (g *mappedRawCapacity) remember(published mappedStoredWindow) {
	if published.first != 0 {
		g.mu.Lock()
		// Keep credits for a meaningful fraction of retained bytes. One
		// PubAck per slot would forget all but ~64 RAWs and stall a full
		// DiscardOld stream even with thousands of acknowledged deliveries.
		prev := &g.recent[(g.next+len(g.recent)-1)%len(g.recent)]
		target := g.retentionBytes / int64(len(g.recent))
		if prev.first != 0 && prev.last < published.first && prev.payloadBytes < target {
			prev.last = published.last
			prev.payloadBytes += published.payloadBytes
			g.mu.Unlock()
			return
		}
		g.recent[g.next] = published
		g.next = (g.next + 1) % len(g.recent)
		g.mu.Unlock()
	}
}

func (w *Worker) publishOPCUAWindow(ctx context.Context, subject string, messages []mappedPublication, observe func(int64)) error {
	for len(messages) != 0 {
		if !time.Now().Before(messages[0].deadline) {
			_, err := w.canPublishBefore(ctx, subject, messages[0].id, messages[0].data, messages[0].deadline)
			if err != nil {
				return err
			}
			messages = messages[1:]
			continue
		}
		count, release, err := w.reserveMappedCapacity(ctx, subject, messages)
		if err == nil {
			if count == 0 {
				if !pause(ctx, 20*time.Millisecond) {
					return ctx.Err()
				}
				continue
			}
			var confirmed int
			confirmed, err = w.publishMappedWindow(ctx, subject, messages[:count], observe)
			release()
			messages = messages[confirmed:]
			if err == nil {
				continue
			}
		}
		var brokerErr *nats.APIError
		transient := errors.Is(err, context.DeadlineExceeded) || errors.Is(err, nats.ErrTimeout) ||
			errors.Is(err, nats.ErrDisconnected) || errors.Is(err, nats.ErrNoResponders) ||
			errors.Is(err, nats.ErrNoStreamResponse) || errors.As(err, &brokerErr) && brokerErr.Code >= 500
		if ctx.Err() != nil || !transient {
			return err
		}
		// Keep the uncertain suffix with its original IDs; only the prefix
		// whose PubAck was observed can be released before a retry.
		mappedPublishLog.Errorf(ctx, "SourceStream RAW broker unavailable, retrying the pending window")
		if !pause(ctx, 100*time.Millisecond) {
			return ctx.Err()
		}
	}
	return nil
}

func (w *Worker) reserveMappedCapacity(ctx context.Context, subject string, messages []mappedPublication) (int, func(), error) {
	g := &w.mappedCapacity
	g.mu.Lock()
	defer g.mu.Unlock()
	// Includes file-store framing and JetStream conditional-publish headers,
	// including the previous ID (all generated RAW IDs have the same length).
	cost := func(message mappedPublication) int64 {
		return int64(len(subject) + len(message.data) + 2*len(message.id) + 256)
	}
	if time.Since(g.checked) > time.Second || (g.messages < 1 || g.bytes < cost(messages[0])) && time.Since(g.checked) >= 10*time.Millisecond {
		probeCtx, cancel := context.WithTimeout(ctx, mappedBrokerTimeout)
		defer cancel()
		info, err := w.ingressJS.StreamInfo("TIER0_SOURCE_RAW", nats.Context(probeCtx))
		if err != nil {
			return 0, nil, err
		}
		consumer, err := w.ingressJS.ConsumerInfo("TIER0_SOURCE_RAW", "tier0-source-raw-v1", nats.Context(probeCtx))
		if err != nil {
			return 0, nil, err
		}
		waiting := int64(consumer.NumPending) + int64(consumer.NumAckPending)
		if waiting > 0 && info.State.LastSeq > consumer.AckFloor.Stream {
			// A NAK'd head can remain pending after every later delivery has
			// been acknowledged. DiscardOld evicts by stream sequence.
			waiting = max(waiting, int64(min(info.State.Msgs, info.State.LastSeq-consumer.AckFloor.Stream)))
		}
		if g.created != info.Created {
			clear(g.recent[:])
			g.created = info.Created
		}
		// Keep headroom for other publishers and refresh periodically between
		// windows. Retained, acknowledged history is available for eviction.
		g.messages = min(4096, info.Config.MaxMsgs-info.Config.MaxMsgs/10-waiting-g.reserved)
		byteLimit := info.Config.MaxBytes
		g.retentionBytes = byteLimit
		g.bytes = byteLimit - byteLimit/10 - g.reservedBytes
		if waiting > 0 {
			// Without per-consumer byte counts, spend free bytes plus a proven
			// lower bound for retained, acknowledged history. Exclude ranges
			// with possible holes and keep framing outside the reclaim credit.
			g.bytes -= int64(info.State.Bytes)
			if info.State.NumDeleted == 0 {
				for _, stored := range g.recent {
					if stored.first >= info.State.FirstSeq && stored.last <= consumer.AckFloor.Stream {
						g.bytes += stored.payloadBytes
					}
				}
			}
		} else if g.reserved == 0 && g.bytes < cost(messages[0]) {
			// An empty consumer can accept a single large message. The broker
			// itself enforces the exact stored message/stream byte limits.
			g.bytes = cost(messages[0])
			g.messages = min(g.messages, 1)
		}
		g.checked = time.Now()
	}
	var count int
	var bytes int64
	for _, message := range messages {
		size := cost(message)
		if int64(count+1) > g.messages || bytes+size > g.bytes {
			break
		}
		count++
		bytes += size
	}
	if count == 0 {
		return 0, nil, nil
	}
	g.messages -= int64(count)
	g.bytes -= bytes
	g.reserved += int64(count)
	g.reservedBytes += bytes
	return count, func() {
		g.mu.Lock()
		g.reserved -= int64(count)
		g.reservedBytes -= bytes
		g.mu.Unlock()
	}, nil
}
