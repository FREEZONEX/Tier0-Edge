package outbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"

	"backend/internal/infra/loglimit"
	"backend/internal/repo"
	"backend/internal/streamexec"
)

var (
	cleanupErrorLog   = loglimit.New("outbox.cleanup")
	drainErrorLog     = loglimit.New("outbox.drain")
	markDoneErrorLog  = loglimit.New("outbox.mark_done")
	markRetryErrorLog = loglimit.New("outbox.mark_retry")
	handlerErrorLog   = loglimit.New("outbox.handler")
)

type EventHandler func(ctx context.Context, event repo.OutboxEvent) error
type BatchHandler func(context.Context, []repo.OutboxEvent) map[string]error

// ErrWaitingForPriorDelivery indicates that a Collection storage event was
// deferred behind an earlier delivery.
var ErrWaitingForPriorDelivery = errors.New(repo.CollectionStorageWaitingForPriorDelivery)

// ErrYieldStorageBatch releases the unattempted tail for the next queue turn.
var ErrYieldStorageBatch = errors.New("yield storage batch")

type Worker struct {
	store              *repo.OutboxRepo
	handlers           map[string]EventHandler
	batchHandlers      map[string]BatchHandler
	workerID           string
	batchSize          int
	lockTimeout        time.Duration
	interval           time.Duration
	idleWait           func(context.Context, bool)
	collectionRetry    func(context.Context, repo.OutboxEvent, error, int) (string, time.Duration)
	completedRetention time.Duration

	mu     sync.Mutex
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

type Option func(*Worker)

// WithBatchSize bounds the number of leased events waiting behind a slow handler.
func WithStore(store *repo.OutboxRepo) Option { return func(w *Worker) { w.store = store } }

func WithBatchSize(size int) Option {
	return func(w *Worker) {
		if size > 0 {
			w.batchSize = size
		}
	}
}

// WithIdleWait is opt-in. Other outboxes retain their polling interval.
func WithIdleWait(wait func(context.Context, bool)) Option {
	return func(w *Worker) { w.idleWait = wait }
}

// WithCollectionRetry is opt-in for the Fleet Collection handler only.
func WithCollectionRetry(retry func(context.Context, repo.OutboxEvent, error, int) (string, time.Duration)) Option {
	return func(w *Worker) { w.collectionRetry = retry }
}

func WithPollInterval(interval time.Duration) Option {
	return func(w *Worker) {
		if interval > 0 {
			w.interval = interval
		}
	}
}

// WithLease controls how long a claimed event remains exclusive to the worker.
func WithLease(timeout time.Duration) Option {
	return func(w *Worker) {
		if timeout > 0 {
			w.lockTimeout = timeout
		}
	}
}

// 仅对显式启用的消费者清理已完成中转记录；失败和待处理记录不受影响。
func WithCompletedRetention(retention time.Duration) Option {
	return func(w *Worker) { w.completedRetention = retention }
}

func NewWorker(ctx context.Context, options ...Option) *Worker {
	host, _ := os.Hostname()
	host = strings.TrimSpace(host)
	if host == "" {
		host = "backend"
	}
	worker := &Worker{
		store:         repo.NewOutboxRepo(ctx),
		handlers:      map[string]EventHandler{},
		batchHandlers: map[string]BatchHandler{},
		workerID:      fmt.Sprintf("%s-%d", host, os.Getpid()),
		batchSize:     10,
		lockTimeout:   2 * time.Minute,
		interval:      2 * time.Second,
	}
	for _, option := range options {
		option(worker)
	}
	return worker
}

func (w *Worker) Register(eventType string, handler EventHandler) {
	eventType = strings.TrimSpace(eventType)
	if w == nil || eventType == "" || handler == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.handlers[eventType] = handler
}

// RegisterBatch reuses durable leasing, retry scheduling and completion records.
// Missing per-event results are failures, never implicit acknowledgements.
func (w *Worker) RegisterBatch(eventType string, handler BatchHandler) {
	if w == nil || handler == nil || strings.TrimSpace(eventType) == "" {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.batchHandlers[eventType] = handler
	w.handlers[eventType] = func(context.Context, repo.OutboxEvent) error { return fmt.Errorf("batch handler required") }
}

func (w *Worker) Start(ctx context.Context) {
	if w == nil {
		return
	}
	w.mu.Lock()
	if w.cancel != nil {
		w.mu.Unlock()
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	w.cancel = cancel
	w.wg.Add(1)
	w.mu.Unlock()

	go w.loop(runCtx)
}

func (w *Worker) Stop() {
	if w == nil {
		return
	}
	w.mu.Lock()
	cancel := w.cancel
	w.cancel = nil
	w.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	w.wg.Wait()
}

func (w *Worker) loop(ctx context.Context) {
	defer w.wg.Done()
	nextCleanup := time.Time{}
	drained := false
	for {
		if ctx.Err() != nil {
			return
		}
		if w.completedRetention > 0 && !time.Now().Before(nextCleanup) {
			// 每批最多 1,000 条，即使持续有待消费事件也按时清理。
			nextCleanup = time.Now().Add(time.Minute)
			if count, err := w.pruneCompleted(ctx); err != nil {
				cleanupErrorLog.Errorf(ctx, "outbox completed cleanup failed: %v", err)
			} else if count == 1000 {
				// 满批说明仍可能有积压，下一轮消费后继续清理。
				nextCleanup = time.Time{}
			}
		}
		claimed, err := w.drain(ctx)
		if err != nil {
			drainErrorLog.Errorf(ctx, "outbox worker drain failed: %v", err)
		}
		if claimed > 0 {
			drained = true
			continue
		}
		if w.idleWait != nil && err == nil {
			w.idleWait(ctx, drained)
			drained = false
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(w.interval):
		}
	}
}

func (w *Worker) pruneCompleted(ctx context.Context) (int64, error) {
	if w.completedRetention <= 0 {
		return 0, nil
	}
	eventTypes, _ := w.snapshotHandlers()
	cleanupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return w.store.PruneCompletedOutbox(cleanupCtx, eventTypes, time.Now().UTC().Add(-w.completedRetention), 1000)
}

func (w *Worker) drain(ctx context.Context) (int, error) {
	eventTypes, handlers := w.snapshotHandlers()
	if len(eventTypes) == 0 {
		return 0, nil
	}
	claimStart := time.Now()
	events, err := w.store.ClaimOutboxByTypes(ctx, w.workerID, eventTypes, w.batchSize, int64(w.lockTimeout/time.Millisecond))
	streamexec.ObservePhase(ctx, "outbox.claim", claimStart, len(events))
	if err != nil {
		return 0, err
	}
	w.mu.Lock()
	batchHandlers := map[string]BatchHandler{}
	for k, h := range w.batchHandlers {
		batchHandlers[k] = h
	}
	w.mu.Unlock()
	if len(events) != 0 {
		first := events[0].EventType
		if handler := batchHandlers[first]; handler != nil {
			same := true
			for _, row := range events[1:] {
				if row.EventType != first {
					same = false
					break
				}
			}
			if same {
				w.handleBatch(ctx, events, handler)
				return len(events), nil
			}
		}
	}
	for eventType, handler := range batchHandlers {
		batch := []repo.OutboxEvent{}
		for _, e := range events {
			if e.EventType == eventType {
				batch = append(batch, e)
			}
		}
		if len(batch) > 0 {
			w.handleBatch(ctx, batch, handler)
		}
	}
	for _, event := range events {
		if batchHandlers[event.EventType] != nil {
			continue
		}
		handler := handlers[event.EventType]
		if handler == nil {
			continue
		}
		w.handle(ctx, event, handler)
	}
	return len(events), nil
}

func (w *Worker) snapshotHandlers() ([]string, map[string]EventHandler) {
	w.mu.Lock()
	defer w.mu.Unlock()
	handlers := make(map[string]EventHandler, len(w.handlers))
	eventTypes := make([]string, 0, len(w.handlers))
	for eventType, handler := range w.handlers {
		handlers[eventType] = handler
		eventTypes = append(eventTypes, eventType)
	}
	sort.Strings(eventTypes)
	return eventTypes, handlers
}

func (w *Worker) handle(ctx context.Context, event repo.OutboxEvent, handler EventHandler) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err := fmt.Errorf("panic: %v\n%s", recovered, debug.Stack())
			w.markRetry(ctx, event, err)
		}
	}()
	if err := handler(ctx, event); err != nil {
		w.markRetry(ctx, event, err)
		return
	}
	if err := w.store.MarkClaimedOutboxDone(ctx, event); err != nil {
		markDoneErrorLog.Errorf(ctx, "outbox mark done failed eventID=%s err=%v", event.EventID, err)
	}
}

func (w *Worker) markRetry(ctx context.Context, event repo.OutboxEvent, err error) {
	attempts := event.Attempts + 1
	now := time.Now().UTC()
	next := NextRetryTime(attempts, now)
	message := ""
	deferred := event.EventType == repo.CollectionStorageEvent && errors.Is(err, ErrWaitingForPriorDelivery)
	switch {
	case deferred:
		attempts, next, message = event.Attempts, now.UnixMilli(), repo.CollectionStorageWaitingForPriorDelivery
	case err != nil && event.EventType == repo.CollectionStorageEvent && w.collectionRetry != nil:
		code, delay := w.collectionRetry(ctx, event, err, attempts)
		message, next = code, now.Add(delay).UnixMilli()
	case err != nil:
		message = err.Error()
	}
	if markErr := w.store.MarkClaimedOutboxRetry(ctx, event, attempts, next, message); markErr != nil {
		markRetryErrorLog.Errorf(ctx, "outbox mark retry failed eventID=%s err=%v", event.EventID, markErr)
	}
	if !deferred {
		handlerErrorLog.Errorf(ctx, "outbox handler failed eventID=%s eventType=%s attempts=%d err=%v", event.EventID, event.EventType, attempts, err)
	}
}

func (w *Worker) handleBatch(ctx context.Context, events []repo.OutboxEvent, handler BatchHandler) {
	defer func() {
		if recovered := recover(); recovered != nil {
			if !w.materializeHeadLease(ctx, events) {
				return
			}
			for _, e := range events {
				w.markRetry(ctx, e, fmt.Errorf("batch handler panic"))
			}
		}
	}()
	var pages *collectionPageAcks
	if len(events) != 0 && events[0].EventType == repo.CollectionStorageEvent {
		pages = &collectionPageAcks{store: w.store}
		ctx = context.WithValue(ctx, collectionPageKey{}, pages)
		defer pages.wait()
	}
	deliveryStart := time.Now()
	results := handler(ctx, events)
	streamexec.ObservePhase(ctx, "outbox.deliver", deliveryStart, len(events))
	if pages != nil {
		pages.wait()
	}
	if len(events) != 0 && events[0].HeadLeaseID != 0 {
		for _, row := range events {
			if result, ok := results[row.EventID]; !ok || result != nil {
				// Install individual leases before completion can retire the
				// head. Retry, parking and release then use their normal fences.
				if !w.materializeHeadLease(ctx, events) {
					return
				}
				break
			}
		}
	}
	confirmed := make([]repo.OutboxEvent, 0, len(events))
	type failedEvent struct {
		event repo.OutboxEvent
		err   error
	}
	var failed []failedEvent
	var deferred []repo.OutboxEvent
	var yielded []repo.OutboxEvent
	parked := make(map[repo.CollectionMemberFailure][]repo.OutboxEvent)
	for _, e := range events {
		if pages != nil && pages.persisted[e.EventID] {
			continue
		}
		var memberFailure repo.CollectionMemberFailure
		err, ok := results[e.EventID]
		if !ok {
			err = fmt.Errorf("batch receipt missing")
		}
		switch {
		case err == nil:
			confirmed = append(confirmed, e)
		case errors.Is(err, ErrYieldStorageBatch):
			yielded = append(yielded, e)
		case e.EventType != repo.CollectionStorageEvent:
			w.markRetry(ctx, e, err)
		case errors.Is(err, ErrWaitingForPriorDelivery):
			deferred = append(deferred, e)
		case errors.As(err, &memberFailure):
			parked[memberFailure] = append(parked[memberFailure], e)
		default:
			failed = append(failed, failedEvent{event: e, err: err})
		}
	}
	// Persist Collection receipts while the lease is live, before retrying or
	// releasing the unconfirmed events.
	ackStart := time.Now()
	count, err := w.store.CompleteClaimedOutboxBatch(ctx, confirmed)
	if err != nil {
		markDoneErrorLog.Errorf(ctx, "outbox mark batch done failed count=%d err=%v", len(confirmed), err)
		return
	}
	streamexec.ObservePhase(ctx, "outbox.ack", ackStart, int(count))
	if pages != nil && pages.onComplete != nil {
		pages.onComplete(len(pages.persisted) + int(count))
	}
	if err := w.store.ParkCollectionStorageMembers(ctx, parked); err != nil {
		markRetryErrorLog.Errorf(ctx, "outbox park collection members failed: %v", err)
		return
	}
	for _, retry := range failed {
		w.markRetry(ctx, retry.event, retry.err)
	}
	if err := w.store.MarkClaimedCollectionStorageBatchDeferred(ctx, deferred); err != nil {
		markRetryErrorLog.Errorf(ctx, "outbox mark batch deferred failed count=%d err=%v", len(deferred), err)
	}
	if err := w.store.ReleaseClaimedStorageBatch(ctx, yielded); err != nil {
		markRetryErrorLog.Errorf(ctx, "outbox release unattempted batch failed count=%d err=%v", len(yielded), err)
	}
}

func (w *Worker) materializeHeadLease(ctx context.Context, events []repo.OutboxEvent) bool {
	if len(events) == 0 || events[0].HeadLeaseID == 0 {
		return true
	}
	if err := w.store.MaterializeCollectionHeadLease(ctx, events); err != nil {
		markRetryErrorLog.Errorf(ctx, "outbox materialize collection head lease failed: %v", err)
		return false
	}
	return true
}
