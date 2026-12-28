// Package sourcestreamworker implements the local enterprise execution loop.
// Product Streams are mappings; JetStream streams below are durable storage.
package sourcestreamworker

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"backend/internal/domain/dataingest"
	"backend/internal/domain/sourcestream"
	"backend/internal/domain/unsmeta"
	"backend/internal/infra/loglimit"
	"backend/internal/repo"
	"backend/internal/runtimeenv"
	"backend/internal/streamexec"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/zeromicro/go-zero/core/logx"
)

const workerOwner = "tier0.enterprise.source-stream.async-v1"

var (
	expiredMessageLog  = loglimit.New("source_stream.message_expired")
	acknowledgementLog = loglimit.New("source_stream.acknowledgement")
	isolationLog       = loglimit.New("source_stream.failure_isolation")
	intervalLog        = loglimit.New("source_stream.interval_publication")
	activationLog      = loglimit.New("source_stream.candidate_activation")
	taskExpiryLog      = loglimit.New("source_stream.task_expiry")
	deliveryOutboxLog  = loglimit.New("source_stream.delivery_outbox")
	watchReconcileLog  = loglimit.New("source_stream.watch_reconcile")
)

const (
	intervalHotPoll       = 250 * time.Millisecond
	deliveryOutboxHotPoll = 500 * time.Millisecond
	idleDatabasePoll      = time.Second
	idlePlanPoll          = 2 * time.Second
	activePlanPoll        = time.Second
)

const rawCollectorWindows = 3
const rawPullSize = sourcestream.RawSampleWindowSize
const rawSpeculativeMinSize = sourcestream.MaxRawSampleWindowSize / 2
const notificationPublishPending = 256
const fleetNotificationPublishPending = 1024
const fleetNotificationPublishWindow = fleetNotificationPublishPending / 4

// The advisory-lock session remains the ownership fence. A short database/VM
// stall must not cancel every source watch; real disconnects and caller
// cancellation still fail immediately instead of waiting for this allowance.
const workerOwnerHeartbeatTimeout = 10 * time.Second

// Leave bounded time for output persistence after the maximum program budget.
const workerOperationTimeout = time.Duration(streamexec.MaxProgramTimeoutMs)*time.Millisecond + 15*time.Second
const workerAckWait = workerOperationTimeout + 15*time.Second

type Sink interface {
	sourcestream.StreamSink
	EnsureStreamStorage(context.Context) error
	SetResourceEventPublisher(repo.ResourceEventPublisher)
}

type Worker struct {
	service                  *sourcestream.Service
	sink                     Sink
	connection               *nats.Conn
	ingress                  *nats.Conn
	ingressJS                nats.JetStreamContext
	mappedCapacity           mappedRawCapacity
	sourceIngress            sync.Map
	js                       nats.JetStreamContext
	fleetNotifyMu            sync.Mutex
	fleetNotifyJS            nats.JetStreamContext
	fleetNotifyEnd           bool
	cancel                   context.CancelFunc
	done                     chan struct{}
	ready                    atomic.Bool
	replicaNoticeOwner       atomic.Bool
	subscriptions            []*nats.Subscription
	durableSamples           *nats.Subscription
	partitionedSamples       []*nats.Subscription
	legacyPartitionedSamples []*nats.Subscription
	collectorLookahead       collectorStoredReader
	policy                   messagePolicy
	watchStatus              watchReadiness
	programWatches           programWatchRetries
}

func Start(ctx context.Context, url string, service *sourcestream.Service, sink Sink) (*Worker, error) {
	if service == nil || sink == nil || url == "" {
		return nil, sourcestream.ErrUnavailable
	}
	policy, err := loadMessagePolicy()
	if err != nil {
		return nil, err
	}
	if err := sink.EnsureStreamStorage(ctx); err != nil {
		return nil, err
	}
	w := &Worker{service: service, sink: sink, done: make(chan struct{}), policy: policy}
	conn, err := nats.Connect(url, nats.Name("tier0-source-stream"), nats.Timeout(5*time.Second), nats.ReconnectWait(time.Second), nats.MaxReconnects(-1), nats.DisconnectErrHandler(func(*nats.Conn, error) { w.ready.Store(false) }), nats.ReconnectHandler(func(*nats.Conn) { w.ready.Store(true) }))
	if err != nil {
		return nil, sourcestream.ErrUnavailable
	}
	w.connection = conn
	js, err := conn.JetStream(nats.MaxWait(5*time.Second), nats.PublishAsyncMaxPending(notificationPublishPending), nats.PublishAsyncTimeout(5*time.Second))
	if err != nil {
		conn.Close()
		return nil, err
	}
	w.js = js
	for _, spec := range []struct {
		name, subject string
		storage       nats.StorageType
	}{
		{"TIER0_SOURCE_RAW", "tier0.raw.source.*", nats.FileStorage},
		// Resource events are best-effort after commit, never a durable queue.
		// Keeping the hot ring in memory avoids parallel file-store writes,
		// segment churn and disk pressure while preserving its configured limits.
		{"TIER0_UNS_EVENTS", "tier0.events.topic.*", nats.MemoryStorage},
		{"TIER0_SOURCE_DELIVERY", "tier0.delivery.task.*", nats.FileStorage},
		{"TIER0_SOURCE_DLQ", "tier0.dlq.>", nats.FileStorage},
	} {
		info, infoErr := js.StreamInfo(spec.name, nats.Context(ctx))
		createStream := func() error {
			config := nats.StreamConfig{Name: spec.name, Subjects: []string{spec.subject}, Storage: spec.storage, Retention: nats.LimitsPolicy, Replicas: 1, Duplicates: 2 * time.Minute}
			policy.apply(&config)
			if spec.storage == nats.FileStorage {
				config.Compression = nats.S2Compression
			}
			if spec.name == "TIER0_UNS_EVENTS" {
				config.MaxBytes = min(config.MaxBytes, runtimeenv.UNSEventStreamMaxBytes)
			}
			_, createErr := js.AddStream(&config, nats.Context(ctx))
			return createErr
		}
		if errors.Is(infoErr, nats.ErrStreamNotFound) {
			err = createStream()
		} else if infoErr != nil {
			err = infoErr
		} else if len(info.Config.Subjects) != 1 || info.Config.Subjects[0] != spec.subject {
			err = errors.New("SourceStream.natsConfigurationConflict")
		} else if info.Config.Storage != spec.storage {
			if spec.name != "TIER0_UNS_EVENTS" || info.Config.Storage != nats.FileStorage {
				err = errors.New("SourceStream.natsConfigurationConflict")
			} else {
				// The events stream is best-effort and its limits ring can be
				// recreated during upgrade; acked history is not replayed.
				if err = js.DeleteStream(spec.name, nats.Context(ctx)); err == nil {
					err = createStream()
				}
			}
		} else {
			// Apply changed bounds to existing queues too; preserve unrelated
			// storage, replication and consumer configuration. Never purge.
			config := info.Config
			policy.apply(&config)
			if spec.storage == nats.FileStorage {
				config.Compression = nats.S2Compression
			}
			if spec.name == "TIER0_UNS_EVENTS" {
				config.MaxBytes = min(config.MaxBytes, runtimeenv.UNSEventStreamMaxBytes)
			}
			_, err = js.UpdateStream(&config, nats.Context(ctx))
		}
		if err != nil {
			conn.Close()
			return nil, err
		}
	}
	for _, spec := range []struct{ subject, durable, stream string }{
		{"tier0.raw.source.*", "tier0-source-raw-v1", "TIER0_SOURCE_RAW"},
		{"tier0.events.topic.*", "tier0-uns-event-match-v1", "TIER0_UNS_EVENTS"},
		{"tier0.delivery.task.*", "tier0-source-delivery-v1", "TIER0_SOURCE_DELIVERY"},
	} {
		pending := 1
		if spec.stream == "TIER0_SOURCE_RAW" {
			pending = rawCollectorWindows * sourcestream.MaxRawSampleWindowSize
		} else if spec.stream == "TIER0_UNS_EVENTS" {
			pending = notificationPublishPending
		}
		// Align the pull window and acknowledgement allowance in place.
		// Retain the durable consumer's pending deliveries across upgrades.
		info, infoErr := js.ConsumerInfo(spec.stream, spec.durable, nats.Context(ctx))
		if infoErr != nil && !errors.Is(infoErr, nats.ErrConsumerNotFound) {
			conn.Close()
			return nil, infoErr
		}
		if infoErr == nil && (info.Config.AckWait != workerAckWait || info.Config.MaxAckPending != pending) {
			config := info.Config
			config.AckWait = workerAckWait
			config.MaxAckPending = pending
			if _, err := js.UpdateConsumer(spec.stream, &config, nats.Context(ctx)); err != nil {
				conn.Close()
				return nil, err
			}
		}
		sub, err := js.PullSubscribe(spec.subject, spec.durable, nats.BindStream(spec.stream), nats.ManualAck(), nats.AckExplicit(), nats.AckWait(workerAckWait), nats.MaxAckPending(pending), nats.MaxDeliver(-1))
		if err != nil {
			conn.Close()
			return nil, err
		}
		w.subscriptions = append(w.subscriptions, sub)
	}
	if err := ensureDurableCollectorStream(ctx, js, policy.maxMsgs, policy.maxBytes); err != nil {
		conn.Close()
		return nil, err
	}
	w.durableSamples, err = openDurableCollectorConsumer(ctx, js)
	if err != nil {
		conn.Close()
		return nil, err
	}
	if err := ensurePartitionedCollectorStream(ctx, js, policy.maxMsgs, policy.maxBytes); err != nil {
		conn.Close()
		return nil, err
	}
	if modern, err := jetstream.New(conn); err == nil {
		if stream, err := modern.Stream(ctx, partitionedCollectorStream); err == nil {
			w.collectorLookahead = stream
		} else {
			isolationLog.Errorf(ctx, "SourceStream collector lookahead unavailable; using single-envelope processing")
		}
	} else {
		isolationLog.Errorf(ctx, "SourceStream collector lookahead unavailable; using single-envelope processing")
	}
	for partition := range durableCollectorPartitions {
		sub, err := openPartitionedCollectorConsumer(ctx, js, partition)
		if err != nil {
			conn.Close()
			return nil, err
		}
		w.partitionedSamples = append(w.partitionedSamples, sub)
	}
	if _, legacyErr := js.StreamInfo(legacyPartitionedCollectorStream); legacyErr == nil {
		for partition := range legacyDurableCollectorPartitions {
			sub, err := openLegacyPartitionedCollectorConsumer(ctx, js, partition)
			if err != nil {
				conn.Close()
				return nil, err
			}
			w.legacyPartitionedSamples = append(w.legacyPartitionedSamples, sub)
		}
	} else if !errors.Is(legacyErr, nats.ErrStreamNotFound) {
		conn.Close()
		return nil, legacyErr
	}
	// RAW acceptance shares the durable stream, but stays independent of
	// the pull consumer's ACK and post-commit notification bursts.
	ingress, err := nats.Connect(url, nats.Name("tier0-source-ingress"), nats.Timeout(5*time.Second), nats.ReconnectWait(time.Second), nats.MaxReconnects(-1))
	if err != nil {
		conn.Close()
		return nil, sourcestream.ErrUnavailable
	}
	ingressJS, err := ingress.JetStream(nats.MaxWait(5*time.Second), nats.PublishAsyncMaxPending(128), nats.PublishAsyncTimeout(5*time.Second))
	if err != nil {
		ingress.Close()
		conn.Close()
		return nil, err
	}
	w.ingress, w.ingressJS = ingress, ingressJS
	runCtx, cancel := context.WithCancel(ctx)
	w.cancel = cancel
	if err := repo.ConfigureResourceEventBatchPublisher(repo.GetUnsConn(ctx), w.PublishResourceNotifications); err != nil {
		cancel()
		ingress.Close()
		conn.Close()
		return nil, err
	}
	sink.SetResourceEventPublisher(w.publish)
	w.ready.Store(true)
	go w.run(runCtx)
	return w, nil
}

func (w *Worker) Ready() bool {
	return w != nil && w.ready.Load() && w.connection.IsConnected() && w.ingress.IsConnected()
}

func (w *Worker) WatchState(query sourcestream.WatchQuery) string {
	if !w.Ready() {
		return "starting"
	}
	state := w.watchStatus.state(query)
	if state == "starting" {
		return w.programWatches.state(query)
	}
	return state
}
func (w *Worker) Close() {
	if w == nil {
		return
	}
	w.cancel()
	<-w.done
	w.ingress.Close()
	w.connection.Close()
	w.closeFleetNotificationPublisher()
	w.ready.Store(false)
}

// Fleet receivers share one ACK context on the existing connection. Its window
// cannot consume the ordinary Source/Stream publisher's asynchronous capacity.
func (w *Worker) fleetNotificationPublisher() (nats.JetStreamContext, error) {
	w.fleetNotifyMu.Lock()
	defer w.fleetNotifyMu.Unlock()
	if w.fleetNotifyEnd || w.connection.IsClosed() {
		return nil, nats.ErrConnectionClosed
	}
	if w.fleetNotifyJS == nil {
		js, err := w.connection.JetStream(nats.MaxWait(5*time.Second), nats.PublishAsyncMaxPending(fleetNotificationPublishPending), nats.PublishAsyncTimeout(5*time.Second))
		if err != nil {
			return nil, err
		}
		w.fleetNotifyJS = js
	}
	return w.fleetNotifyJS, nil
}

func (w *Worker) closeFleetNotificationPublisher() {
	w.fleetNotifyMu.Lock()
	defer w.fleetNotifyMu.Unlock()
	w.fleetNotifyEnd = true
	if w.fleetNotifyJS != nil {
		w.fleetNotifyJS.CleanupPublisher()
		w.fleetNotifyJS = nil
	}
}

func (w *Worker) publish(ctx context.Context, subject, id string, payload []byte) error {
	send, err := w.canPublish(ctx, subject, id, payload)
	if err != nil || !send {
		return err
	}
	_, err = w.js.Publish(subject, payload, nats.MsgId(id), nats.Context(ctx))
	return err
}

func (w *Worker) canPublish(ctx context.Context, subject, id string, payload []byte) (bool, error) {
	return w.canPublishBefore(ctx, subject, id, payload, w.policy.deadline(subject, payload, time.Now()))
}

func (w *Worker) canPublishBefore(ctx context.Context, subject, id string, payload []byte, deadline time.Time) (bool, error) {
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if startsReplicaSampleNotice(payload) && !w.replicaNoticeOwner.Load() {
		return false, errReplicaNoticeOwnerUnavailable
	}
	if int64(len(payload)) > w.connection.MaxPayload() {
		return false, errors.New("SourceStream.messageTooLarge")
	}
	if !time.Now().Before(deadline) {
		// Message retention is enforced at publish time as well as consumption.
		expiredMessageLog.Errorf(ctx, "SourceStream expired message discarded before publication: subject=%s id=%s", subject, id)
		return false, nil
	}
	return true, nil
}

// PublishResourceNotifications sends post-commit notifications in their
// original order. A bounded window overlaps the JetStream acknowledgements.
func (w *Worker) PublishResourceNotifications(ctx context.Context, messages []repo.ResourceEventNotification) []error {
	failures := make([]error, len(messages))
	strict := repo.StrictResourceNotifications(ctx)
	waitCapacity := strict || repo.CollectorNotificationCapacity(ctx)
	pipeline := waitCapacity
	if waitCapacity {
		bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		ctx = bounded
	}
	if len(messages) == 1 {
		message := messages[0]
		failures[0] = w.publish(ctx, message.Subject, message.ID, message.Data)
		return failures
	}
	// Ordinary batches retain half of their original asynchronous capacity.
	publisher, window := w.js, notificationPublishPending/2
	if strict {
		var err error
		publisher, err = w.fleetNotificationPublisher()
		if err != nil {
			for i := range failures {
				failures[i] = err
			}
			return failures
		}
		window = fleetNotificationPublishWindow
	}
	confirm := func(index int, future nats.PubAckFuture) {
		if future == nil {
			return
		}
		select {
		case <-future.Ok():
		case err := <-future.Err():
			failures[index] = err
		case <-ctx.Done():
			failures[index] = ctx.Err()
		}
	}
	var pending [fleetNotificationPublishWindow]nats.PubAckFuture
	for start := 0; start < len(messages); start += window {
		end := min(start+window, len(messages))
		for i, message := range messages[start:end] {
			if pipeline && start > 0 {
				// Refill each freed slot immediately. Waiting for the whole
				// window leaves the broker idle behind its slowest ACK.
				confirm(start+i-window, pending[i])
			}
			pending[i] = nil
			var send bool
			var err error
			// Collector receipts and Fleet notifications freeze the same ingress
			// time as the wire event. Older receipts still require decoding.
			if waitCapacity && !message.ReceivedAt.IsZero() {
				send, err = w.canPublishBefore(ctx, message.Subject, message.ID, message.Data, w.policy.ingressDeadline(message.ReceivedAt, time.Now()))
			} else {
				send, err = w.canPublish(ctx, message.Subject, message.ID, message.Data)
			}
			if send {
				for {
					stallWait := 10 * time.Millisecond
					if waitCapacity {
						if err = ctx.Err(); err != nil {
							break
						}
						deadline, _ := ctx.Deadline()
						stallWait = min(stallWait, time.Until(deadline))
						if stallWait <= 0 {
							err = context.DeadlineExceeded
							break
						}
					}
					pending[i], err = publisher.PublishAsync(message.Subject, message.Data, nats.MsgId(message.ID), nats.StallWait(stallWait))
					if !waitCapacity || !errors.Is(err, nats.ErrTooManyStalledMsgs) {
						break
					}
					// This error removes the future before the client sends the
					// message. Wait for room without retrying broker or ACK failures;
					// ordinary best-effort publications keep their short-stall behavior.
				}
			}
			failures[start+i] = err
		}
		if !pipeline {
			for i, future := range pending[:end-start] {
				confirm(start+i, future)
			}
		}
	}
	if pipeline {
		// The ring may contain the preceding full window's tail followed by
		// the final partial window. Confirm every point before returning.
		for i := max(0, len(messages)-window); i < len(messages); i++ {
			confirm(i, pending[i%window])
		}
	}
	return failures
}

func (w *Worker) run(ctx context.Context) {
	defer close(w.done)
	for ctx.Err() == nil {
		owner, err := repo.NewSourceStreamRepo(ctx).OwnWorker(ctx, workerOwner)
		if err == nil {
			ownerCtx, cancel := context.WithCancel(ctx)
			w.replicaNoticeOwner.Store(true)
			var jobs sync.WaitGroup
			start := func(fn func(context.Context)) { jobs.Add(1); go func() { defer jobs.Done(); fn(ownerCtx) }() }
			start(w.sourceLoop)
			start(w.acquisitionLoop)
			start(w.service.StructureNotificationsLoop)
			start(w.service.ManagedServersLoop)
			start(w.intervalLoop)
			start(w.deliveryOutboxLoop)
			collectorGate := newCollectorAdmission(ownerCtx)
			processCollector := collectorAdmissionWithGate(collectorGate, w.processCollectorBatch)
			processCollectorGroup := func(ctx context.Context, batches []collectorEnvelope) error {
				return runCollectorAdmission(ctx, collectorGate, func() error { return w.processCollectorGroup(ctx, batches) })
			}
			crossPartition := newCrossPartitionCollector(ownerCtx, cap(collectorGate), processCollector, processCollectorGroup)
			start(crossPartition.run)
			if w.durableSamples != nil {
				start(func(ctx context.Context) {
					for ctx.Err() == nil {
						if err := consumeDurableCollectorLoop(ctx, w.durableSamples, processCollector); err != nil && ctx.Err() == nil {
							isolationLog.Errorf(ctx, "SourceStream durable collector consumer unavailable: error=%v", err)
							if !pause(ctx, time.Second) {
								return
							}
						}
					}
				})
			}
			for partition, sub := range w.partitionedSamples {
				partition, sub := partition, sub
				start(func(ctx context.Context) {
					partitionProcess := func(ctx context.Context, batch collectorEnvelope) error {
						return crossPartition.submit(ctx, partition, batch)
					}
					for ctx.Err() == nil {
						if err := consumePartitionedCollectorLoopWithLookahead(ctx, sub, partition, w.collectorLookahead, partitionProcess, processCollectorGroup); err != nil && ctx.Err() == nil {
							isolationLog.Errorf(ctx, "SourceStream partitioned collector unavailable: partition=%d error=%v", partition, err)
							if !pause(ctx, time.Second) {
								return
							}
						}
					}
				})
			}
			for partition, sub := range w.legacyPartitionedSamples {
				partition, sub := partition, sub
				start(func(ctx context.Context) {
					for ctx.Err() == nil {
						if err := consumeLegacyPartitionedCollectorLoop(ctx, sub, partition, processCollector); err != nil && ctx.Err() == nil {
							isolationLog.Errorf(ctx, "SourceStream legacy partitioned collector unavailable: partition=%d error=%v", partition, err)
							if !pause(ctx, time.Second) {
								return
							}
						}
					}
				})
			}
			for i, sub := range w.subscriptions {
				i, sub := i, sub
				start(func(ctx context.Context) { w.consume(ctx, i, sub) })
			}
			ticker := time.NewTicker(2 * time.Second)
			monitor := true
			for monitor {
				select {
				case <-ctx.Done():
					monitor = false
				case <-ticker.C:
					if err := pingWorkerOwner(ownerCtx, owner); err != nil {
						if ownerCtx.Err() == nil {
							logx.WithContext(ownerCtx).Errorf("SourceStream worker ownership heartbeat failed: timeout=%t", errors.Is(err, context.DeadlineExceeded))
						}
						monitor = false
					}
				}
			}
			ticker.Stop()
			w.replicaNoticeOwner.Store(false)
			cancel()
			jobs.Wait()
			repo.ReleaseStreamWorker(owner, workerOwner)
		} else if !errors.Is(err, repo.ErrConflict) {
			logx.WithContext(ctx).Error("SourceStream worker ownership unavailable")
		}
		if !pause(ctx, time.Second) {
			return
		}
	}
}

func pingWorkerOwner(ctx context.Context, owner *sql.Conn) error {
	ctx, cancel := context.WithTimeout(ctx, workerOwnerHeartbeatTimeout)
	defer cancel()
	return owner.PingContext(ctx)
}

func decodeRaw(message *nats.Msg) (sourcestream.RawInput, error) {
	var wire struct {
		sourcestream.RawInput
		CollectorBatch json.RawMessage `json:"collectorBatch"`
	}
	err := decodeIngress(message.Data, &wire)
	input := wire.RawInput
	if err == nil && wire.CollectorBatch != nil {
		err = errCollectorEnvelope
	}
	if err == nil && message.Subject != "tier0.raw.source."+strconv.FormatInt(input.SourceID, 10) {
		err = repo.ErrInvalidArgument
	}
	return input, err
}

func (w *Worker) prepareRawSampleWindow(ctx context.Context, messages []*nats.Msg) func(context.Context) bool {
	deadline := time.Now().Add(workerOperationTimeout)
	raws := make([]sourcestream.RawInput, 0, len(messages))
	for _, message := range messages {
		metadata, err := message.Metadata()
		if err != nil {
			return nil
		}
		input, err := decodeRaw(message)
		if err != nil {
			return nil
		}
		if expiry := w.policy.rawDeadline(input, metadata.Timestamp); expiry.Before(deadline) {
			deadline = expiry
		}
		raws = append(raws, input)
	}
	if !time.Now().Before(deadline) {
		return nil
	}
	opCtx, cancel := context.WithDeadline(ctx, deadline)
	commit := w.service.PrepareRawSampleWindow(opCtx, raws, w.sink)
	cancel()
	if commit == nil {
		return nil
	}
	return func(parent context.Context) bool {
		commitCtx, cancel := context.WithDeadline(parent, deadline)
		defer cancel()
		return commitCtx.Err() == nil && commit(commitCtx)
	}
}

func (w *Worker) consume(ctx context.Context, kind int, sub *nats.Subscription) {
	if kind == 1 {
		w.consumeEventNotifications(ctx, sub)
		return
	}
	size, wait := 1, time.Second
	if kind == 0 {
		size, wait = rawPullSize, 40*time.Millisecond
	}
	coalesce := false
	coalesceSize := rawPullSize
	for ctx.Err() == nil {
		var messages []*nats.Msg
		var err error
		if kind == 0 && coalesce {
			messages, err = fetchRawWindow(ctx, sub, 100*time.Millisecond, coalesceSize)
		} else {
			messages, err = sub.Fetch(size, nats.MaxWait(wait))
		}
		if kind == 0 && (errors.Is(err, nats.ErrTimeout) || errors.Is(err, context.DeadlineExceeded)) {
			continue
		}
		if err != nil {
			if !pause(ctx, 100*time.Millisecond) {
				return
			}
			continue
		}
		if kind == 0 && len(messages) >= rawSpeculativeMinSize && !startsCollectorBatch(messages[0]) {
			messages, coalesce = w.consumeBackloggedSampleWindows(ctx, sub, messages)
		} else {
			coalesce = w.consumeMessages(ctx, kind, messages)
		}
		coalesceSize = rawPullSize
		if coalesce {
			last := messages[len(messages)-1]
			metadata, err := last.Metadata()
			if err == nil && metadata.NumPending >= rawPullSize {
				if raw, err := decodeRaw(last); err == nil && len(raw.Plans) != 0 {
					// The next window is still validated against its own immutable plans.
					coalesceSize = max(rawPullSize, min(sourcestream.MaxRawSampleWindowSize,
						repo.MaxProgramSourceSampleBatch/len(raw.Plans), int(metadata.NumPending)))
				}
			}
		}
	}
}

// Fetch's initial no_wait request returns whatever is pending immediately.
// After a proven pure Sample batch, briefly collect pending and arriving RAWs
// together. Every batch still probes again; a non-pure/fallback path disables
// coalescing for the next pull. Neither this hint nor this fetch acknowledges.
func fetchRawWindow(ctx context.Context, sub *nats.Subscription, wait time.Duration, size int) ([]*nats.Msg, error) {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	batch, err := sub.FetchBatch(size, nats.Context(ctx))
	if err != nil {
		return nil, err
	}
	messages := make([]*nats.Msg, 0, size)
	for message := range batch.Messages() {
		messages = append(messages, message)
	}
	if len(messages) > 0 {
		return messages, nil // Match Fetch: already-received inputs survive a partial fetch error.
	}
	if err := batch.Error(); err != nil {
		return nil, err
	}
	return nil, nats.ErrTimeout
}

// Fallback retains input order even for host effects and checkpoints. Refresh
// every pending RAW lease while an earlier invocation is executing; no ACK is
// sent until its ordinary processing/commit path has succeeded.
func (w *Worker) consumeMessages(ctx context.Context, kind int, messages []*nats.Msg) bool {
	if kind == 0 && len(messages) > 1 {
		stop := refreshRawLeases(ctx, messages, workerAckWait/3)
		defer stop()
	}
	if kind == 0 {
		for _, message := range messages {
			if metadata, err := message.Metadata(); err == nil {
				streamexec.ObservePhase(ctx, "raw-queue", metadata.Timestamp, 1)
			}
		}
	}
	if kind == 0 && len(messages) > 1 {
		if startsCollectorBatch(messages[0]) {
			w.consumeCollectorWindows(ctx, messages)
			return false
		}
		if commit := w.prepareRawSampleWindow(ctx, messages); commit != nil && commit(ctx) {
			w.confirmCommittedRaw(ctx, messages)
			return true
		}
	}
	return w.consumeMessagesInOrder(ctx, kind, messages)
}

func (w *Worker) consumeMessagesInOrder(ctx context.Context, kind int, messages []*nats.Msg) bool {
	for _, message := range messages {
		if ctx.Err() != nil {
			break
		}
		w.consumeMessage(ctx, kind, message, len(messages) > 1)
	}
	return false
}

// consumeMessage reports whether the delivery completed, including an acknowledged DLQ.
func (w *Worker) consumeMessage(ctx context.Context, kind int, message *nats.Msg, refreshLease bool) bool {
	if ctx.Err() != nil {
		return false
	}
	metadata, err := message.Metadata()
	if err != nil {
		return false
	}
	return w.consumeMessageWithMetadata(ctx, kind, message, refreshLease, metadata)
}

func (w *Worker) consumeMessageWithMetadata(ctx context.Context, kind int, message *nats.Msg, refreshLease bool, metadata *nats.MsgMetadata) bool {
	if ctx.Err() != nil {
		return false
	}
	var event dataingest.StreamEvent
	var eventErr error
	var replicaNotice *repo.ReplicaSampleNotice
	var deadline time.Time
	if kind == 1 {
		if startsReplicaSampleNotice(message.Data) {
			replicaNotice, eventErr = decodeReplicaSampleNotice(message)
			event.ReceivedAt = replicaNotice.ReceivedAt
		} else {
			event, eventErr = decodeEventDelivery(message.Data)
		}
		deadline = w.policy.ingressDeadline(event.ReceivedAt, metadata.Timestamp)
	} else {
		deadline = w.policy.deadline(message.Subject, message.Data, metadata.Timestamp)
	}
	if !time.Now().Before(deadline) {
		expiredMessageLog.Errorf(ctx, "SourceStream expired queued message discarded: stream=%s", metadata.Stream)
		err := message.AckSync()
		return err == nil
	}
	expiryCtx, expiryCancel := context.WithDeadline(ctx, deadline)
	opCtx, cancel := expiryCtx, func() {}
	if replicaNotice == nil {
		opCtx, cancel = context.WithTimeout(expiryCtx, workerOperationTimeout)
	}
	var processErr error
	var collectionNotification, sealedBatch bool
	switch kind {
	case 0:
		if refreshLease {
			// The prior envelope may have spent most of this one's
			// original AckWait. Refresh it before ordered fallback.
			_ = message.InProgress()
		}
		var input sourcestream.RawInput
		if !startsCollectorBatch(message) {
			input, processErr = decodeRaw(message)
		}
		if startsCollectorBatch(message) || errors.Is(processErr, errCollectorEnvelope) {
			var batch collectorEnvelope
			batch, processErr = decodeCollectorBatch(message)
			if processErr == nil {
				sealedBatch = true
				processErr = w.processCollectorBatch(opCtx, batch)
			}
		} else if processErr == nil {
			processErr = w.service.ProcessRaw(opCtx, input, w.sink)
		}
	case 1:
		if replicaNotice != nil {
			sealedBatch = true
			processErr = eventErr
			if processErr == nil {
				processErr = w.processReplicaSampleNotice(opCtx, message, metadata, replicaNotice)
			}
			collectionNotification = processErr == nil && replicaNotice.MetadataTopicID == ""
			break
		}
		processErr = eventErr
		canonical := event.Origin == "metadata" || event.MetadataTopicID != "" || event.CollectionID != ""
		expectedSubject := "tier0.events.topic." + strconv.FormatInt(event.TopicID, 10)
		if canonical {
			expectedSubject = repo.MetadataEventSubject(event.MetadataTopicID, event.CollectionID)
		}
		if processErr == nil && message.Subject != expectedSubject {
			processErr = repo.ErrInvalidArgument
		}
		if processErr == nil && !canonical {
			processErr = w.service.MatchEvent(opCtx, event)
		}
		if processErr == nil {
			processErr = w.service.MatchProgramEvent(opCtx, event, w.sink)
			collectionNotification = processErr == nil && event.CollectionID != "" && event.MetadataTopicID == ""
		}
	case 2:
		var task struct {
			ID string `json:"id"`
		}
		processErr = decodeIngress(message.Data, &task)
		if processErr == nil && message.Subject != "tier0.delivery.task."+task.ID {
			processErr = repo.ErrInvalidArgument
		}
		if processErr == nil {
			// Old envelopes contain only id. Read the persistent ingress
			// time so upgrading cannot renew an old device command.
			stored, taskErr := repo.NewSourceStreamRepo(opCtx).Task(opCtx, task.ID)
			processErr = taskErr
			if taskErr == nil {
				if receivedDeadline := time.UnixMilli(stored.ReceivedAt).Add(w.policy.maxAge); receivedDeadline.Before(deadline) {
					deadline = receivedDeadline
				}
				if !time.Now().Before(deadline) {
					_, processErr = repo.NewSourceStreamRepo(opCtx).ExpireStreamTasks(opCtx, time.Now().Add(-w.policy.maxAge).UnixMilli())
				} else {
					deliveryCtx, deliveryCancel := context.WithDeadline(opCtx, deadline)
					processErr = w.service.Deliver(deliveryCtx, task.ID)
					deliveryCancel()
				}
			}
		}
	}
	cancel()
	expiryCancel()
	// A timeout must not restart an expired operation. Dispatching
	// commands retain the existing result-unknown safety semantics.
	if !time.Now().Before(deadline) {
		processErr = nil
	}
	if processErr == nil {
		if kind == 0 {
			confirmRawMessage(ctx, message)
		} else {
			var err error
			if collectionNotification {
				// A validated Collection-only notification has no deployable
				// Topic entry. A lost ACK safely replays the same validation.
				err = message.Ack()
			} else {
				err = message.AckSync()
			}
			if err != nil {
				acknowledgementLog.Errorf(ctx, "SourceStream consumer acknowledgement failed")
			}
			return err == nil
		}
		return true
	}
	terminal, failureClass, reason := failureDisposition(processErr)
	if terminal {
		// Only terminal rejections carry a fixed contract reason worth an
		// operator line; retryable transient failures would spam under load.
		isolationLog.Errorf(ctx, "SourceStream delivery rejected: class=%s reason=%s error=%v", failureClass, reason, processErr)
	}
	// A database read failure after restart cannot distinguish a pending
	// transaction from a committed batch with unsent notifications. Preserve a
	// valid sealed delivery for retry through its original retention window.
	if terminal || metadata.NumDelivered >= 5 && !sealedBatch {
		// Business DLQ is explicit, not a built-in JetStream promise.
		id := fmt.Sprintf("%s:%d", metadata.Stream, metadata.Sequence.Stream)
		dead := nats.NewMsg("tier0.dlq." + metadata.Stream)
		dead.Data = message.Data
		dead.Header.Set(nats.MsgIdHdr, id)
		dead.Header.Set("Tier0-Original-Subject", message.Subject)
		dead.Header.Set("Tier0-Error", "SourceStream.executionFailed")
		dead.Header.Set("Tier0-Failure-Class", failureClass)
		dead.Header.Set("Tier0-Error-Reason", reason)
		dead.Header.Set("Tier0-Delivery-Count", strconv.FormatUint(metadata.NumDelivered, 10))
		if _, err := w.js.PublishMsg(dead, nats.Context(ctx)); err == nil {
			err = message.AckSync()
			return err == nil
		} else {
			isolationLog.Errorf(ctx, "SourceStream failure isolation publish failed; original message remains unacknowledged")
		}
	} else {
		_ = message.NakWithDelay(time.Duration(min(metadata.NumDelivered, 30)) * time.Second)
	}
	return false
}

func canPrefetchRawSamples(messages []*nats.Msg) bool {
	if len(messages) < rawSpeculativeMinSize {
		return false
	}
	raw, err := decodeRaw(messages[len(messages)-1])
	return err == nil && len(raw.Plans) == 1
}

// Prepare the next batch while earlier windows write. Each SQL transaction
// waits for its predecessor before COMMIT. Only the contiguous confirmed prefix
// is acknowledged; rejected probes and all following windows replay in order.
func (w *Worker) consumeBackloggedSampleWindows(ctx context.Context, sub *nats.Subscription, messages []*nats.Msg) ([]*nats.Msg, bool) {
	type flight struct {
		messages []*nats.Msg
		done     <-chan bool
		stop     func()
	}
	var pending []flight
	var prior *unsmeta.SourceSampleOrder
	finish := func(f flight) bool {
		ok := <-f.done
		if ok {
			w.confirmCommittedRaw(ctx, f.messages)
		} else {
			w.consumeMessagesInOrder(ctx, 0, f.messages)
		}
		f.stop()
		return ok
	}
	last := messages
	pure := true
	for len(messages) > 0 {
		stop := refreshRawLeases(ctx, messages, workerAckWait/3)
		ordered, order := unsmeta.OrderSourceSampleWindow(ctx, prior)
		done := make(chan bool, 1)
		// Preparation is a read-only probe. Start it before the previous
		// window finishes, including its receipt lookup and decoding.
		go func(batch []*nats.Msg) {
			commit := w.prepareRawSampleWindow(ordered, batch)
			done <- order.Finish(ordered, commit != nil && commit(ordered))
		}(messages)
		pending = append(pending, flight{messages, done, stop})
		prior = order
		last = messages
		if !canPrefetchRawSamples(messages) {
			break
		}
		if len(pending) == rawCollectorWindows {
			pure = finish(pending[0])
			pending = pending[1:]
			if !pure {
				break
			}
		}
		messages, _ = fetchRawWindow(ctx, sub, 100*time.Millisecond, sourcestream.MaxRawSampleWindowSize)
	}
	for _, f := range pending {
		if !finish(f) {
			pure = false
		}
	}
	return last, pure
}

// Confirm only committed windows. If flushing is interrupted, redelivery uses
// the durable per-input receipts to suppress already committed writes.
func (w *Worker) confirmCommittedRaw(ctx context.Context, messages []*nats.Msg) {
	started := time.Now()
	for _, message := range messages {
		if ctx.Err() != nil {
			return
		}
		if err := message.Ack(); err != nil {
			acknowledgementLog.Errorf(ctx, "SourceStream consumer acknowledgement failed")
		}
	}
	flushCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := w.connection.FlushWithContext(flushCtx); err != nil {
		acknowledgementLog.Errorf(ctx, "SourceStream consumer acknowledgement flush failed")
	}
	streamexec.ObservePhase(ctx, "raw-ack-confirm", started, len(messages))
}

func confirmRawMessage(ctx context.Context, message *nats.Msg) {
	started := time.Now()
	if err := message.AckSync(); err != nil {
		acknowledgementLog.Errorf(ctx, "SourceStream consumer acknowledgement failed")
	}
	streamexec.ObservePhase(ctx, "raw-ack-confirm", started, 1)
}

func refreshRawLeases(ctx context.Context, messages []*nats.Msg, interval time.Duration) func() {
	done, stopped := make(chan struct{}), make(chan struct{})
	refresh := func() {
		for _, message := range messages {
			_ = message.InProgress()
		}
	}
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-done:
				return
			case <-ticker.C:
				refresh()
			}
		}
	}()
	return func() { close(done); <-stopped }
}

func (w *Worker) deliveryOutboxLoop(ctx context.Context) {
	r := repo.NewSourceStreamRepo(ctx)
	for ctx.Err() == nil {
		hasWork := false
		var pollErr error
		expired, err := r.ExpireStreamTasks(ctx, time.Now().Add(-w.policy.maxAge).UnixMilli())
		if err != nil {
			taskExpiryLog.Errorf(ctx, "SourceStream task expiry failed: %v", err)
			pollErr = err
		} else {
			hasWork = expired > 0
		}
		tasks, err := r.PendingDelivery(ctx)
		if err != nil {
			deliveryOutboxLog.Errorf(ctx, "SourceStream pending delivery lookup failed: %v", err)
			pollErr = err
		} else {
			hasWork = hasWork || len(tasks) > 0
			for _, task := range tasks {
				data, marshalErr := json.Marshal(map[string]any{"id": task.ID, "receivedAt": task.ReceivedAt})
				if marshalErr != nil {
					deliveryOutboxLog.Errorf(ctx, "SourceStream delivery task encoding failed: task=%s error=%v", task.ID, marshalErr)
					pollErr = marshalErr
					break
				}
				if err := w.publish(ctx, "tier0.delivery.task."+task.ID, task.ID, data); err != nil {
					deliveryOutboxLog.Errorf(ctx, "SourceStream delivery task publication failed: task=%s error=%v", task.ID, err)
					pollErr = err
					break
				}
				if err := r.MarkDeliverySent(ctx, task.ID); err != nil {
					deliveryOutboxLog.Errorf(ctx, "SourceStream delivery task acknowledgement failed: task=%s error=%v", task.ID, err)
					pollErr = err
					break
				}
			}
		}
		if !pause(ctx, adaptivePollDelay(hasWork, pollErr, deliveryOutboxHotPoll, idleDatabasePoll)) {
			return
		}
	}
}

type watchedSource struct {
	signature string
	cancel    context.CancelFunc
	done      chan struct{}
}

type sourceWatchSpec struct {
	Targets        []sourcestream.ExecutionRef `json:",omitempty"`
	Revision       int64
	Refs           []string
	QoS            int
	AcquisitionKey string
}

func (w *Worker) intervalLoop(ctx context.Context) {
	catalog := w.service.NewActivePlanCatalog()
	published := map[int64]string{}
	for ctx.Err() == nil {
		hasWork := false
		var pollErr error
		plans, err := catalog.Plans(ctx)
		if err != nil {
			if ctx.Err() == nil {
				intervalLog.Errorf(ctx, "SourceStream active plan scan failed: %v", err)
				pollErr = err
			}
		} else {
			if err := w.publishProgramIntervals(ctx, plans, time.Now().UTC()); err != nil && !errors.Is(err, repo.ErrConflict) {
				intervalLog.Errorf(ctx, "SourceStream program interval publication failed: %v", err)
				pollErr = err
			}
			active := map[int64]bool{}
			for _, plan := range plans {
				if plan.Definition.Program == nil || plan.Definition.Program.Trigger.Kind != sourcestream.IntervalTrigger {
					continue
				}
				hasWork = true
				active[plan.StreamID] = true
				now := time.Now().UTC()
				interval := int64(plan.Definition.Program.Trigger.IntervalMs)
				if interval < sourcestream.MinIntervalMs {
					continue
				}
				id := fmt.Sprintf("interval:%d:%d:%d", plan.StreamID, plan.VersionID, now.UnixMilli()/interval)
				if published[plan.StreamID] == id {
					continue
				}
				input := sourcestream.RawInput{MessageID: id, Trigger: sourcestream.IntervalTrigger, Plans: []sourcestream.ExecutionRef{plan.ExecutionRef}, Input: sourcestream.SourceInput{ResourceRef: "interval", ReceivedAt: now.UnixMilli(), Data: map[string]any{"timestamp": now.UnixMilli()}}}
				raw, err := json.Marshal(input)
				if err == nil {
					err = w.publish(ctx, "tier0.raw.source.0", id, raw)
				}
				if err == nil {
					published[plan.StreamID] = id
				} else {
					intervalLog.Errorf(ctx, "SourceStream interval publication failed: stream=%d error=%v", plan.StreamID, err)
					pollErr = err
				}
			}
			for id := range published {
				if !active[id] {
					delete(published, id)
				}
			}
		}
		if !pause(ctx, adaptivePollDelay(hasWork, pollErr, intervalHotPoll, idleDatabasePoll)) {
			return
		}
	}
}

func (w *Worker) sourceLoop(ctx context.Context) {
	catalog := w.service.NewActivePlanCatalog()
	watchers := map[int64]watchedSource{}
	defer func() {
		for _, watch := range watchers {
			watch.cancel()
		}
		for _, watch := range watchers {
			<-watch.done
		}
	}()
	for ctx.Err() == nil {
		hasWork := false
		var reconcileErr error
		plans, err := catalog.WatchPlans(ctx)
		if err == nil {
			hasWork = len(plans) > 0
			programPlans := plans[:0]
			for _, plan := range plans {
				if (plan.Entry != nil || plan.Definition.Program != nil) && plan.SourceAcquisitionKey() == "" {
					programPlans = append(programPlans, plan)
				}
			}
			plans = programPlans
			wanted, candidateKeys := watchSpecs(plans)
			activePlans := []sourcestream.ExecutionPlan{}
			for _, plan := range plans {
				if !plan.Candidate {
					activePlans = append(activePlans, plan)
				}
				if _, _, watched := plan.SourceEventScope(); watched && plan.Entry == nil && plan.Definition.Program == nil {
					source, err := repo.NewSourceStreamRepo(ctx).Source(ctx, plan.SourceID)
					if err != nil {
						continue
					}
					var def sourcestream.SourceDefinition
					if json.Unmarshal([]byte(source.Document), &def) != nil {
						continue
					}
					spec := wanted[plan.SourceID]
					if def.MQTT != nil && spec.QoS < def.MQTT.QoS {
						spec.QoS = def.MQTT.QoS
						wanted[plan.SourceID] = spec
					}
				}
			}
			activeScopes, _ := watchSpecs(activePlans)
			expansions := map[int64]string{}
			for id, key := range candidateKeys {
				spec := wanted[id]
				active, hasActive := activeScopes[id]
				// Preserve the legacy connection's configured QoS in fallback.
				if hasActive && active.QoS < spec.QoS {
					for _, plan := range activePlans {
						if plan.SourceID == id && plan.Entry == nil && plan.Definition.Program == nil {
							active.QoS = spec.QoS
							break
						}
					}
				}
				fullJSON, _ := json.Marshal(spec)
				activeJSON, _ := json.Marshal(active)
				if hasActive && string(fullJSON) == string(activeJSON) {
					continue
				}
				if w.programWatches.allowed(id, key, time.Now()) {
					expansions[id] = key
				} else if hasActive {
					wanted[id] = active
				} else {
					delete(wanted, id)
				}
			}
			signatures := map[int64]string{}
			collectors := make(map[int64]bool)
			for _, plan := range plans {
				if sourcestream.BatchCollectorInputBudget(plan) > 0 {
					collectors[plan.SourceID] = true
				}
			}
			for id, spec := range wanted {
				seen := map[string]bool{}
				for _, ref := range spec.Refs {
					seen[ref] = true
				}
				spec.Refs = nil
				for ref := range seen {
					spec.Refs = append(spec.Refs, ref)
				}
				sort.Strings(spec.Refs)
				wanted[id] = spec
				raw, _ := json.Marshal(spec)
				signatures[id] = fmt.Sprintf("%x:%t", sha256.Sum256(raw), collectors[id])
			}
			for id, watch := range watchers {
				finished := false
				select {
				case <-watch.done:
					finished = true
				default:
				}
				if signatures[id] != watch.signature || finished {
					watch.cancel()
					<-watch.done
					delete(watchers, id)
				}
			}
			for id, spec := range wanted {
				if _, exists := watchers[id]; exists {
					continue
				}
				watchCtx, cancel := context.WithCancel(ctx)
				done := make(chan struct{})
				watchers[id] = watchedSource{signature: signatures[id], cancel: cancel, done: done}
				go func(id int64, spec sourceWatchSpec, candidateKey string, collector bool) {
					defer close(done)
					for watchCtx.Err() == nil {
						observe, finish := w.watchStatus.begin(watchCtx, id, spec)
						attemptCtx := sourcestream.WithWatchObserver(watchCtx, func(ready bool) {
							observe(ready)
							if ready {
								w.programWatches.clear(id, candidateKey)
								if err := w.service.ActivateReadyProgramV2(watchCtx); err != nil {
									activationLog.Errorf(watchCtx, "SourceStream candidate activation failed")
								}
							}
						})
						recordObservation, stopObservation := sourceObservation(attemptCtx, id, spec.Revision)
						matcher := w.service.NewSourceInputMatcher()
						subject := "tier0.raw.source." + strconv.FormatInt(id, 10)
						watch := func(ctx context.Context, emit func(sourcestream.SourceInput) error) error {
							return w.service.WatchInputs(ctx, id, spec.Revision, spec.Refs, spec.QoS, emit, spec.Targets...)
						}
						if collector {
							_ = watchMappedWindows(attemptCtx, watch, func(inputs []sourcestream.SourceInput) (int, error) {
								return w.publishMappedInputs(attemptCtx, matcher, id, spec.Revision, nil, inputs, recordObservation)
							}, partitionedIngressWindow)
						} else {
							_ = watch(sourcestream.WithDeferredMQTTAcceptance(attemptCtx), func(input sourcestream.SourceInput) error {
								deliveryCtx, releaseDelivery := sourceDeliveryContext(watchCtx, input.DeliveryContext)
								defer releaseDelivery()
								if w.durableSamples != nil && strings.HasPrefix(input.ResourceRef, "opcua:") {
									release, err := w.guardSourceIngress(deliveryCtx, id, false)
									if err != nil {
										return err
									}
									defer release()
								}
								started := time.Now()
								refs, err := matcher.Match(deliveryCtx, id, spec.Revision, input.ResourceRef)
								streamexec.ObservePhase(watchCtx, "mqtt-plan-lookup", started, 1)
								if err != nil {
									return err
								}
								if len(refs) == 0 {
									return nil
								}
								w.service.ObserveCollectionAlarmInput(id, refs, input)
								message := sourcestream.RawInput{MessageID: w.policy.newRawID(input.ReceivedAt), SourceID: id, Input: input, Plans: refs}
								data, err := json.Marshal(message)
								if err != nil {
									return err
								}
								canPublish := func(publishCtx context.Context, started time.Time) (bool, error) {
									if err := watchCtx.Err(); err != nil {
										return false, err
									}
									deadline := w.policy.rawDeadline(message, started)
									return w.canPublishBefore(publishCtx, subject, message.MessageID, data, deadline)
								}
								observe := func(started time.Time, err error) {
									streamexec.ObservePhase(watchCtx, "raw-enqueue-confirm", started, 1)
									if err == nil {
										recordObservation(input.ReceivedAt)
									}
								}
								persist := func(publishCtx context.Context) error {
									started := time.Now()
									send, err := canPublish(publishCtx, started)
									if send {
										_, err = w.ingressJS.Publish(subject, data, nats.MsgId(message.MessageID), nats.Context(publishCtx))
									}
									observe(started, err)
									return err
								}
								if input.DeferOrderedMQTTAcceptance != nil {
									input.DeferOrderedMQTTAcceptance(sourcestream.OrderedMQTTAcceptance{
										ID: message.MessageID, Persist: persist,
										Start: func(publishCtx context.Context, previousID string) (func(context.Context) error, error) {
											started := time.Now()
											if send, err := canPublish(publishCtx, started); !send {
												return nil, err
											}
											// A rejected predecessor breaks the chain on the
											// server, even when another RAW publisher interleaves.
											future, err := w.ingressJS.PublishAsync(subject, data, nats.MsgId(message.MessageID),
												nats.ExpectLastMsgId(previousID), nats.ExpectStream("TIER0_SOURCE_RAW"), nats.StallWait(2*time.Millisecond))
											if err != nil {
												return nil, err
											}
											return func(ctx context.Context) error {
												var err error
												select {
												case <-future.Ok():
												case err = <-future.Err():
												case <-ctx.Done():
													err = ctx.Err()
												}
												observe(started, err)
												return err
											}, nil
										},
									})
									return nil
								}
								if input.DeferMQTTAcceptance != nil {
									input.DeferMQTTAcceptance(persist)
									return nil
								}
								return persist(deliveryCtx)
							})
						}
						stopObservation()
						finish("source-watch-failed")
						if candidateKey != "" && watchCtx.Err() == nil {
							current, err := w.service.WatchPlans(watchCtx)
							if err == nil {
								_, currentKeys := watchSpecs(current)
								if currentKeys[id] == candidateKey {
									w.programWatches.record(id, candidateKey, spec, time.Now())
									return // main loop restores active scope during backoff
								}
							}
						}
						if !pause(watchCtx, time.Second) {
							return
						}
					}
				}(id, spec, expansions[id], collectors[id])
			}
			if err := w.service.ActivateReadyProgramV2(ctx); err != nil {
				activationLog.Errorf(ctx, "SourceStream ready candidate activation failed")
			}
		} else if ctx.Err() == nil {
			reconcileErr = err
			watchReconcileLog.Errorf(ctx, "SourceStream source watch plan reconciliation failed: %v", err)
		}
		hasWork = hasWork || len(watchers) > 0
		delay := idlePlanPoll
		if hasWork || reconcileErr != nil {
			delay = activePlanPoll
		}
		if !pause(ctx, delay) {
			return
		}
	}
}

func sourceDeliveryContext(watchCtx, deliveryCtx context.Context) (context.Context, func()) {
	if deliveryCtx == nil {
		return watchCtx, func() {}
	}
	ctx, cancel := context.WithCancel(watchCtx)
	if deliveryCtx.Err() != nil {
		cancel()
	}
	stop := context.AfterFunc(deliveryCtx, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

func adaptivePollDelay(hasWork bool, pollErr error, active, idle time.Duration) time.Duration {
	if hasWork || pollErr != nil {
		return active
	}
	return idle
}

func waitForPoll(ctx context.Context, duration time.Duration, wake <-chan struct{}) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-wake:
		return true
	case <-timer.C:
		return true
	}
}

func pause(ctx context.Context, duration time.Duration) bool {
	return waitForPoll(ctx, duration, nil)
}

// Collection scopes are independent from SDK entry subscriptions.
type mappedSourceWatch struct {
	revision    int64
	fingerprint string
	cancel      context.CancelFunc
	done        chan struct{}
}

func watchFinished(done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	default:
		return false
	}
}

func (w *Worker) acquisitionLoop(ctx context.Context) {
	catalog := w.service.NewActivePlanCatalog()
	watchers := map[string]mappedSourceWatch{}
	defer func() {
		for _, watch := range watchers {
			watch.cancel()
		}
		for _, watch := range watchers {
			<-watch.done
		}
	}()
	for ctx.Err() == nil {
		hasWork := false
		var reconcileErr error
		plans, err := catalog.WatchPlans(ctx)
		if err == nil {
			hasWork = len(plans) > 0
			w.service.UpdateCollectionAlarmStreams(plans)
			wanted := map[string][]sourcestream.ExecutionPlan{}
			for _, plan := range plans {
				if acquisition := plan.SourceAcquisitionKey(); acquisition != "" {
					query := plan.ProgramWatchQuery()
					raw, _ := json.Marshal(query)
					key := fmt.Sprintf("program:%d:%x", plan.SourceID, sha256.Sum256(raw))
					wanted[key] = append(wanted[key], plan)
					continue
				}
				if plan.Definition.Model == sourcestream.Publish && plan.Definition.Program == nil && plan.Entry == nil {
					key := fmt.Sprint(plan.SourceID)
					if plan.Definition.Collection == nil || plan.Definition.Collection.MQTT == nil {
						data, _ := json.Marshal(plan.Definition.Collection)
						refs, _ := json.Marshal(plan.Definition.ResourceRefs())
						key += fmt.Sprintf(":%x", sha256.Sum256(append(data, refs...)))
					}
					wanted[key] = append(wanted[key], plan)
				}
			}
			for id, watch := range watchers {
				if watchFingerprint(wanted[id]) != watch.fingerprint || watchFinished(watch.done) {
					watch.cancel()
					<-watch.done
					delete(watchers, id)
				}
			}
			for key, group := range wanted {
				id, revision := group[0].SourceID, group[0].SourceRevision
				if _, exists := watchers[key]; exists {
					continue
				}
				watchCtx, cancel := context.WithCancel(ctx)
				done := make(chan struct{})
				watchers[key] = mappedSourceWatch{revision: revision, fingerprint: watchFingerprint(group), cancel: cancel, done: done}
				go func(id, revision int64, group []sourcestream.ExecutionPlan) {
					defer close(done)
					spec := sourceWatchSpec{Revision: revision}
					for _, plan := range group {
						if plan.Entry != nil {
							query := plan.ProgramWatchQuery()
							spec.Refs = append(spec.Refs, query.ResourceRefs...)
							spec.QoS, spec.AcquisitionKey = query.QoS, query.AcquisitionKey
							continue
						}
						spec.Refs = append(spec.Refs, plan.Definition.ResourceRefs()...)
						if plan.Definition.Collection != nil && plan.Definition.Collection.MQTT != nil {
							spec.QoS = max(spec.QoS, plan.Definition.Collection.MQTT.QoS)
						}
					}
					var failures atomic.Int32
					adsWatch := len(spec.Refs) > 0 && strings.HasPrefix(spec.Refs[0], "ads:")
					for watchCtx.Err() == nil {
						observe, finish := w.watchStatus.beginScope(watchCtx, id, "collection:"+key, spec)
						attemptCtx := sourcestream.WithWatchObserver(watchCtx, func(ready bool) {
							observe(ready)
							if adsWatch && ready {
								failures.Store(0)
							}
							if ready && spec.AcquisitionKey != "" {
								if err := w.service.ActivateReadyProgramV2(watchCtx); err != nil {
									activationLog.Errorf(watchCtx, "SourceStream acquisition candidate activation failed")
								}
							}
						})
						closePreviews := w.service.OpenPointPreviews(group)
						recordObservation, stopObservation := sourceObservation(attemptCtx, id, revision)
						watch := func(ctx context.Context, emit func(sourcestream.SourceInput) error) error {
							// Draining accepted tail data must not mark a lost watch healthy.
							defer stopObservation()
							return w.service.WatchMappedInputs(ctx, id, revision, group, emit)
						}
						matcher := w.service.NewSourceInputMatcher()
						persist := func(inputs []sourcestream.SourceInput) (int, error) {
							return w.publishMappedInputs(attemptCtx, matcher, id, revision, group, inputs, recordObservation)
						}
						if len(group) > 0 && group[0].IsCenterSource() {
							// Remote subscription ACKs require durable acceptance;
							// local OPC UA read-ahead windows do not provide that fence.
							_ = watch(attemptCtx, func(input sourcestream.SourceInput) error {
								_, err := persist([]sourcestream.SourceInput{input})
								return err
							})
						} else if slices.ContainsFunc(group, sourcestream.ExecutionPlan.NeedsPointWindow) {
							// Direct point reports also use the short flush window when
							// every observation is forwarded without a filter.
							_ = w.watchPointOutputs(attemptCtx, watch, matcher, group, recordObservation)
						} else if hasCollectorPlan(group) {
							if err := watchMappedWindows(attemptCtx, watch, persist, collectorIngressWindow(group)); err != nil && watchCtx.Err() == nil {
								isolationLog.Errorf(attemptCtx, "SourceStream collector window watch failed: %v", err)
							}
						} else if len(spec.Refs) > 0 && strings.HasPrefix(spec.Refs[0], "opcua:") {
							_ = watchMappedWindows(attemptCtx, watch, persist, mappedIngressWindow)
						} else {
							// MQTT acknowledges the protocol delivery after this callback.
							_ = watch(attemptCtx, func(input sourcestream.SourceInput) error {
								_, err := persist([]sourcestream.SourceInput{input})
								return err
							})
						}
						closePreviews()
						finish("source-watch-failed")
						delay := time.Second
						if adsWatch {
							delay = adsRetryDelay(failures.Add(1))
						}
						if !pause(watchCtx, delay) {
							return
						}
					}
				}(id, revision, group)
			}
		} else if ctx.Err() == nil {
			reconcileErr = err
			watchReconcileLog.Errorf(ctx, "SourceStream acquisition plan reconciliation failed: %v", err)
		}
		hasWork = hasWork || len(watchers) > 0
		delay := idlePlanPoll
		if hasWork || reconcileErr != nil {
			delay = activePlanPoll
		}
		if !pause(ctx, delay) {
			return
		}
	}
}

func adsRetryDelay(n int32) time.Duration {
	switch {
	case n <= 3:
		return time.Second
	case n <= 6:
		return 5 * time.Second
	case n <= 10:
		return 15 * time.Second
	default:
		return 30 * time.Second
	}
}

func watchFingerprint(plans []sourcestream.ExecutionPlan) string {
	if len(plans) == 0 {
		return ""
	}
	refs := make([]string, 0, len(plans))
	for _, p := range plans {
		refs = append(refs, fmt.Sprintf("%d:%d:%d", p.StreamID, p.VersionID, p.SourceRevision))
	}
	sort.Strings(refs)
	return fmt.Sprint(refs)
}
func groupContains(group []sourcestream.ExecutionPlan, plan sourcestream.ExecutionPlan) bool {
	// Same-version activation changes the RAW evidence generation without
	// changing the existing protocol watch's acquisition membership.
	plan.RolloutBindingIdentity = ""
	for _, p := range group {
		p.RolloutBindingIdentity = ""
		if p.ExecutionRef == plan.ExecutionRef {
			return true
		}
	}
	return false
}
