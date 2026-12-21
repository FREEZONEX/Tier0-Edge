package repo

import (
	"context"
	"database/sql"
	"errors"
	"sync/atomic"
	"time"

	"backend/internal/streamexec"

	"github.com/zeromicro/go-zero/core/logx"
	"gorm.io/gorm"
)

// Resource notifications are best effort after commit, not a durable queue.
// Never return a publish failure as a failed data write or retry device effects.
type ResourceEventPublisher func(context.Context, string, string, []byte) error

type ResourceEventNotification struct {
	Subject, ID string
	Data        []byte
	ReceivedAt  time.Time // From this notification's encoded metadata, when available.
}

type ResourceEventBatchPublisher func(context.Context, []ResourceEventNotification) []error

type resourceEventTransport struct{ publisher atomic.Value }

func (*resourceEventTransport) Name() string              { return "uns-direct-resource-events" }
func (*resourceEventTransport) Initialize(*gorm.DB) error { return nil }

// Initial registration runs before serving requests. A restarted Worker replaces
// only the publisher, so existing GORM sessions retain the same transport without
// mutating the plugin registry while transactions are publishing.
func ConfigureResourceEventPublisher(db *gorm.DB, publish ResourceEventPublisher) error {
	if publish == nil {
		return ErrInvalidArgument
	}
	return ConfigureResourceEventBatchPublisher(db, func(ctx context.Context, messages []ResourceEventNotification) []error {
		failures := make([]error, len(messages))
		for i, message := range messages {
			if ctx.Err() != nil {
				failures[i] = ctx.Err()
			} else {
				failures[i] = publish(ctx, message.Subject, message.ID, message.Data)
			}
		}
		return failures
	})
}

func ConfigureResourceEventBatchPublisher(db *gorm.DB, publish ResourceEventBatchPublisher) error {
	if db == nil || publish == nil {
		return ErrInvalidArgument
	}
	if transport, ok := db.Config.Plugins["uns-direct-resource-events"].(*resourceEventTransport); ok {
		transport.publisher.Store(publish)
		return nil
	}
	transport := &resourceEventTransport{}
	transport.publisher.Store(publish)
	return db.Use(transport)
}

const resourceNotificationMaxCount = 4096
const resourceNotificationMaxBytes = 4 * 1024 * 1024

// MaxResourceNotificationsPerTransaction is the existing transaction-local
// count budget. Bulk receivers can pre-split; Topic fanout also consumes it.
const MaxResourceNotificationsPerTransaction = resourceNotificationMaxCount

type realtimeReset struct {
	collectionID, recordID string
	before                 int
}

type realtimePoint struct{ collectionID, recordID string }

type realtimeUndo struct {
	index int
	value CommittedProgramSample
}

type realtimeSavepoint struct {
	start   int
	touched map[int]struct{}
}

type resourceNotifications struct {
	budget             resourceNotificationBudget
	batch              *batchNotifications
	messages           []ResourceEventNotification
	writes             []string
	bytes              int
	samples            []CommittedProgramSample
	realtimeSamples    []CommittedProgramSample
	realtimeResets     []realtimeReset
	realtimePositions  map[realtimePoint]int
	realtimeParents    map[realtimePoint]realtimeRecordVersion
	realtimeUndo       []realtimeUndo
	realtimeSavepoints []realtimeSavepoint
	sampleGap          bool
	realtimeSampleGap  bool
}
type resourceNotificationsKey struct{}

type strictResourceNotificationsKey struct{}
type collectorNotificationCapacityKey struct{}
type resourceNotificationBudgetKey struct{}

type resourceNotificationBudget struct{ count, bytes int }

// WithResourceNotificationBudget allows larger admitted API batches to stage
// more notifications before commit, within a bounded best-effort budget.
func WithResourceNotificationBudget(ctx context.Context, count, bytes int) context.Context {
	return context.WithValue(ctx, resourceNotificationBudgetKey{}, resourceNotificationBudget{count, bytes})
}

// ErrResourceNotificationCapacity asks a bulk caller to retry smaller atomic
// groups. It is a scheduling limit, never an invalid business member.
var ErrResourceNotificationCapacity = errors.New("transaction resource notification capacity exceeded")

// WithStrictResourceNotifications is used when combining formerly independent
// writes. A single original member can retain its ordinary best-effort boundary.
func WithStrictResourceNotifications(ctx context.Context, strict bool) context.Context {
	return context.WithValue(ctx, strictResourceNotificationsKey{}, strict)
}

// StrictResourceNotifications reports the Fleet bulk writer's bounded delivery
// scope. Its publisher may wait for local capacity until the request deadline.
func StrictResourceNotifications(ctx context.Context) bool {
	strict, _ := ctx.Value(strictResourceNotificationsKey{}).(bool)
	return strict
}

func WithCollectorNotificationCapacity(ctx context.Context) context.Context {
	return context.WithValue(ctx, collectorNotificationCapacityKey{}, true)
}

func CollectorNotificationCapacity(ctx context.Context) bool {
	bounded, _ := ctx.Value(collectorNotificationCapacityKey{}).(bool)
	return bounded
}

// MetadataEventTransaction scopes notifications to the actual outer commit.
// A rolled-back savepoint discards its notifications too. Callers opening an
// outer UNS write transaction must use this helper, not plain GORM Transaction.
func MetadataEventTransaction(ctx context.Context, db *gorm.DB, fn func(*gorm.DB) error, options ...*sql.TxOptions) error {
	pending, _ := ctx.Value(resourceNotificationsKey{}).(*resourceNotifications)
	if pending == nil && db.Statement != nil && db.Statement.Context != nil {
		pending, _ = db.Statement.Context.Value(resourceNotificationsKey{}).(*resourceNotifications)
	}
	owner := pending == nil
	if owner {
		if db.Statement != nil {
			if _, inside := db.Statement.ConnPool.(gorm.TxCommitter); inside {
				return ErrInvalidArgument // cannot observe an unwrapped outer commit
			}
		}
		budget, _ := ctx.Value(resourceNotificationBudgetKey{}).(resourceNotificationBudget)
		pending = &resourceNotifications{budget: budget}
	}
	// A savepoint can flush several notification parts before rolling back.
	var batchSavepoint batchNotifications
	if pending.batch != nil {
		batchSavepoint = *pending.batch
	}
	start, size, writeStart := len(pending.messages), pending.bytes, len(pending.writes)
	sampleStart, realtimeSampleStart := len(pending.samples), len(pending.realtimeSamples)
	realtimeResetStart, realtimeUndoStart := len(pending.realtimeResets), len(pending.realtimeUndo)
	pending.realtimeSavepoints = append(pending.realtimeSavepoints, realtimeSavepoint{start: realtimeSampleStart})
	sampleGap, realtimeSampleGap := pending.sampleGap, pending.realtimeSampleGap
	ctx = context.WithValue(ctx, resourceNotificationsKey{}, pending)
	started := time.Now()
	var beginElapsed, bodyElapsed time.Duration
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		beginElapsed = time.Since(started)
		if owner {
			streamexec.ObservePhase(ctx, "postgres-begin", started, 0)
		}
		bodyStarted := time.Now()
		defer func() { bodyElapsed = time.Since(bodyStarted) }()
		if err := fn(tx); err != nil {
			return err
		}
		if owner {
			return bindRealtimeSampleRevisions(tx, pending.realtimeSamples, pending.realtimeResets, pending.realtimeParents)
		}
		return nil
	}, options...)
	pending.realtimeSavepoints = pending.realtimeSavepoints[:len(pending.realtimeSavepoints)-1]
	if owner {
		streamexec.ObservePhase(ctx, "postgres-transaction", started, len(pending.messages)-start)
		streamexec.ObservePhase(ctx, "postgres-begin-commit", started.Add(bodyElapsed), len(pending.messages)-start)
		streamexec.ObservePhase(ctx, "postgres-commit", started.Add(beginElapsed+bodyElapsed), len(pending.messages)-start)
	}
	if err != nil {
		if pending.batch != nil {
			*pending.batch = batchSavepoint
		}
		pending.messages, pending.bytes, pending.writes = pending.messages[:start], size, pending.writes[:writeStart]
		for i := len(pending.realtimeUndo) - 1; i >= realtimeUndoStart; i-- {
			undo := pending.realtimeUndo[i]
			pending.realtimeSamples[undo.index] = undo.value
		}
		pending.realtimeUndo = pending.realtimeUndo[:realtimeUndoStart]
		pending.samples, pending.realtimeSamples = pending.samples[:sampleStart], pending.realtimeSamples[:realtimeSampleStart]
		pending.realtimeResets = pending.realtimeResets[:realtimeResetStart]
		pending.realtimeParents = nil
		pending.rebuildRealtimePositions()
		pending.sampleGap, pending.realtimeSampleGap = sampleGap, realtimeSampleGap
		return err
	}
	if !owner {
		return nil
	}
	if publish, _ := ctx.Value(samplePostCommitKey{}).(*func()); publish != nil {
		*publish = func() { publishMetadataCommit(ctx, db, pending) }
	} else {
		publishMetadataCommit(ctx, db, pending)
	}
	return nil
}

func publishMetadataCommit(ctx context.Context, db *gorm.DB, pending *resourceNotifications) {
	publishCommittedProgramSamples(db, pending)
	if notifier, _ := db.Config.Plugins["record-change-notifier"].(*recordChangeNotifier); notifier != nil {
		notifier.notify()
		if notifier.writes != nil && len(pending.writes) > 0 {
			notifier.writes(ctx, pending.writes)
		}
	}
	if len(pending.messages) == 0 {
		return
	}
	transport, _ := db.Config.Plugins["uns-direct-resource-events"].(*resourceEventTransport)
	if transport == nil {
		logx.WithContext(ctx).Errorf("UNS resource notifications not published: transport unavailable count=%d", len(pending.messages))
		return
	}
	bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	publish := transport.publisher.Load().(ResourceEventBatchPublisher)
	started := time.Now()
	defer func() { streamexec.ObservePhase(ctx, "notification-confirm", started, len(pending.messages)) }()
	for i, failure := range publish(bounded, pending.messages) {
		if failure != nil {
			// Do not log payloads, credentials, or transport error bodies.
			logx.WithContext(ctx).Errorf("UNS resource notification failed after commit: event=%s; no database retry", pending.messages[i].ID)
		}
	}
}

func stageResourceNotification(tx *gorm.DB, message ResourceEventNotification, requireCapacity bool) error {
	pending, _ := tx.Statement.Context.Value(resourceNotificationsKey{}).(*resourceNotifications)
	if pending == nil {
		return ErrInvalidArgument
	}
	if pending.batch != nil {
		return pending.batch.add(tx, message)
	}
	// Transaction-local memory only. Overflow drops notifications, not committed
	// business data; no queue or goroutine survives the request.
	if len(pending.messages) >= max(pending.budget.count, resourceNotificationMaxCount) || pending.bytes+len(message.Data) > max(pending.budget.bytes, resourceNotificationMaxBytes) {
		if strict, _ := tx.Statement.Context.Value(strictResourceNotificationsKey{}).(bool); strict {
			return ErrResourceNotificationCapacity
		}
		if requireCapacity {
			return ErrInvalidArgument
		}
		logx.WithContext(tx.Statement.Context).Error("UNS resource notification discarded: transaction notification budget exceeded")
		return nil
	}
	pending.messages = append(pending.messages, message)
	pending.bytes += len(message.Data)
	return nil
}

// ConfigureRecordChangeNotifier adds an after-commit wake hint; durable events live in PostgreSQL.
type recordChangeNotifier struct {
	notify func()
	writes func(context.Context, []string)
}

func (*recordChangeNotifier) Name() string              { return "record-change-notifier" }
func (*recordChangeNotifier) Initialize(*gorm.DB) error { return nil }
func ConfigureRecordChangeNotifier(db *gorm.DB, notify func(), writes ...func(context.Context, []string)) error {
	var reporter func(context.Context, []string)
	if len(writes) > 0 {
		reporter = writes[0]
	}
	if db == nil || notify == nil {
		return ErrInvalidArgument
	}
	return db.Use(&recordChangeNotifier{notify: notify, writes: reporter})
}
