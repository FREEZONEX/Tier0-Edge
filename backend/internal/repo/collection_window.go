package repo

import (
	"context"
	"encoding/json"
	"time"

	"gorm.io/gorm"
)

// CollectionStorageWindow is one staged mirror intent. It lives outside the
// delivery queue so an ingest window never waits on the queue's accounting row.
type CollectionStorageWindow struct {
	ID              int64           `gorm:"column:id;primaryKey" json:"id"`
	WindowID        string          `gorm:"column:window_id" json:"windowId"`
	CollectionID    string          `gorm:"column:collection_id" json:"collectionId"`
	Payload         json.RawMessage `gorm:"column:payload;type:jsonb" json:"payload"`
	Status          string          `gorm:"column:status" json:"status"`
	Attempts        int             `gorm:"column:attempts" json:"attempts"`
	NextRetryTime   int64           `gorm:"column:next_retry_time" json:"nextRetryTime"`
	LastError       string          `gorm:"column:last_error" json:"lastError"`
	LockedBy        string          `gorm:"column:locked_by" json:"lockedBy"`
	LockedUntilTime int64           `gorm:"column:locked_until_time" json:"lockedUntilTime"`
	LeaseVersion    string          `gorm:"column:lease_version;->" json:"-"`
	CreatedTime     time.Time       `gorm:"column:created_time" json:"createdTime"`
	UpdatedTime     time.Time       `gorm:"column:updated_time" json:"updatedTime"`
	QueuedEvents    int64           `gorm:"column:queued_events" json:"-"`
	QueuedBytes     int64           `gorm:"column:queued_bytes" json:"-"`
}

func (CollectionStorageWindow) TableName() string { return "public.uns_collection_storage_window" }

// CollectionStorageWindowSampleAllowance reserves local queue storage per Sample.
const CollectionStorageWindowSampleAllowance = CollectionStorageRowAllowance + 2048

// EnqueueCollectionStorageWindow stages one intent with shared queue admission.
func EnqueueCollectionStorageWindow(ctx context.Context, tx *gorm.DB, collectionID, windowID string, payload []byte, charges ...FleetQueueUsage) error {
	if tx == nil || tx.Statement == nil || collectionID == "" || windowID == "" || len(payload) == 0 {
		return ErrInvalidArgument
	}
	if _, ok := tx.Statement.ConnPool.(gorm.TxCommitter); !ok {
		return tx.WithContext(ctx).Transaction(func(inner *gorm.DB) error {
			return EnqueueCollectionStorageWindow(ctx, inner, collectionID, windowID, payload, charges...)
		})
	}
	usage, err := collectionStorageWindowUsage(payload, charges)
	if err != nil {
		return err
	}
	if err := WindowStorageHeadroom(tx, usage); err != nil {
		return err
	}
	return tx.WithContext(ctx).Exec(`
		INSERT INTO public.uns_collection_storage_window
		 (window_id,collection_id,payload,queued_events,queued_bytes,created_time,updated_time)
		VALUES (?::uuid,?,?::jsonb,?,?,(SELECT statement_timestamp()),(SELECT statement_timestamp()))`,
		windowID, collectionID, string(payload), usage.Events, usage.Bytes).Error
}

// Capture the upload window at admission, using the same database-clock
// schedule as legacy outbox events.
func EnqueueCollectionStorageUploadWindow(ctx context.Context, tx *gorm.DB, collectionID, windowID string, payload []byte, charges ...FleetQueueUsage) error {
	if tx == nil || tx.Statement == nil || collectionID == "" || windowID == "" || len(payload) == 0 {
		return ErrInvalidArgument
	}
	if _, ok := tx.Statement.ConnPool.(gorm.TxCommitter); !ok {
		return tx.WithContext(ctx).Transaction(func(inner *gorm.DB) error {
			return EnqueueCollectionStorageUploadWindow(ctx, inner, collectionID, windowID, payload, charges...)
		})
	}
	usage, err := collectionStorageWindowUsage(payload, charges)
	if err != nil {
		return err
	}
	if err := WindowStorageHeadroom(tx, usage); err != nil {
		return err
	}
	return tx.WithContext(ctx).Exec(`WITH schedule AS MATERIALIZED (`+collectionStorageAdmissionSQL+`)
		INSERT INTO public.uns_collection_storage_window
		 (window_id,collection_id,payload,queued_events,queued_bytes,next_retry_time,created_time,updated_time)
		SELECT ?::uuid,?,?::jsonb,?,?,greatest(next_retry_time,release_at_ms),at,at FROM schedule`,
		defaultStorageUploadIntervalMS, windowID, collectionID, string(payload), usage.Events, usage.Bytes).Error
}

func collectionStorageWindowUsage(payload []byte, charges []FleetQueueUsage) (FleetQueueUsage, error) {
	if len(charges) > 0 {
		usage := charges[0]
		if usage.Events < 1 || usage.Bytes < int64(len(payload)) {
			return usage, ErrInvalidArgument
		}
		return usage, nil
	}
	var intent struct {
		Samples []json.RawMessage `json:"samples"`
	}
	if err := json.Unmarshal(payload, &intent); err != nil {
		return FleetQueueUsage{}, err
	}
	count := int64(max(1, len(intent.Samples)))
	return FleetQueueUsage{Events: count, Bytes: int64(len(payload)) + count*(2*MaxCollectionStorageValueBytes+CollectionStorageWindowSampleAllowance)}, nil
}

// ClaimCollectionStorageWindows leases the oldest ready intents. Claiming in id
// order with a single expander preserves the per-Collection window order.
func ClaimCollectionStorageWindows(ctx context.Context, worker string, limit int, lockMS int64) ([]CollectionStorageWindow, error) {
	return ClaimCollectionStorageAppendWindows(ctx, worker, limit, lockMS, "")
}

// A Center that negotiated independent Sample append may lease multiple
// windows for the same Collection. Legacy peers retain the FIFO head.
func ClaimCollectionStorageAppendWindows(ctx context.Context, worker string, limit int, lockMS int64, appendCenter string) ([]CollectionStorageWindow, error) {
	if limit <= 0 || lockMS <= 0 || worker == "" {
		return nil, ErrInvalidArgument
	}
	var out []CollectionStorageWindow
	err := GetUnsConn(ctx).WithContext(ctx).Raw(`
WITH timing AS MATERIALIZED (
 SELECT floor(extract(epoch FROM statement_timestamp())*1000)::bigint AS ms
), claimable AS MATERIALIZED (
 SELECT w.id FROM public.uns_collection_storage_window w CROSS JOIN timing t
 WHERE w.status='pending' AND w.next_retry_time<=t.ms AND w.locked_until_time<t.ms
  -- Legacy unselected intents preserve expansion order. A frozen append page
  -- already owns its independent retry body, so its backoff must not block
  -- newer pure Sample windows (or force them through the legacy outbox).
  AND ((?<>'' AND w.payload #>> '{policy,centerId}'=?)
   OR EXISTS(SELECT 1 FROM public.uns_collection_storage_window_page p WHERE p.window_id=w.id)
   OR w.id=(SELECT o.id FROM public.uns_collection_storage_window o
    WHERE o.collection_id=w.collection_id AND o.status='pending'
     AND NOT EXISTS(SELECT 1 FROM public.uns_collection_storage_window_page p WHERE p.window_id=o.id)
    ORDER BY o.id LIMIT 1))
  AND NOT EXISTS (SELECT 1 FROM public.uns_collection_storage_window older
   WHERE older.collection_id=w.collection_id AND older.status='pending' AND older.id<w.id
    -- Avoid decompressing both manifests for disjoint points. Unknown
    -- hashes and collisions still require the full destination fence.
    AND CASE WHEN (COALESCE(older.sample_record_hashes,public.collection_window_record_hashes(older.payload))
                  && COALESCE(w.sample_record_hashes,public.collection_window_record_hashes(w.payload))) IS FALSE
             THEN false
             ELSE older.payload #>> '{policy,centerId}' IS NOT DISTINCT FROM w.payload #>> '{policy,centerId}'
              AND older.payload #>> '{policy,targetCollectionId}' IS NOT DISTINCT FROM w.payload #>> '{policy,targetCollectionId}'
        END
   -- Keep the ordered outer LIMIT effective instead of hashing every pending pair.
   OFFSET 0)
 ORDER BY w.id LIMIT ?
 FOR UPDATE OF w SKIP LOCKED
)
UPDATE public.uns_collection_storage_window w
-- A lease changes xmin, not delivery progress. Leaving the indexed
-- updated_time untouched permits HOT updates without reindexing all Samples.
SET locked_by=?, locked_until_time=t.ms+?
FROM claimable c, timing t
WHERE w.id=c.id
RETURNING w.id,w.window_id,w.collection_id,w.payload,w.status,w.attempts,w.next_retry_time,
 w.last_error,w.locked_by,w.locked_until_time,w.created_time,w.updated_time,w.queued_events,w.queued_bytes,w.xmin::text AS lease_version`,
		appendCenter, appendCenter, limit, worker, lockMS).Scan(&out).Error
	return out, err
}

func FinishCollectionStorageWindow(ctx context.Context, window CollectionStorageWindow, now time.Time) error {
	result := GetUnsConn(ctx).WithContext(ctx).Exec(`
UPDATE public.uns_collection_storage_window
SET status='done', locked_by='', locked_until_time=0, updated_time=?::timestamptz
WHERE id=? AND status='pending' AND locked_by=? AND locked_until_time=?`,
		now.UTC(), window.ID, window.LockedBy, window.LockedUntilTime)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrConflict
	}
	return nil
}

// RetryStorageWindowAfter uses the database clock and the exact claimed
// generation. A sender whose lease was reclaimed cannot postpone a new owner.
func RetryStorageWindowAfter(ctx context.Context, window CollectionStorageWindow, attempts int, delay time.Duration, code string) error {
	result := GetUnsConn(ctx).WithContext(ctx).Exec(`UPDATE public.uns_collection_storage_window
 SET attempts=?, next_retry_time=floor(extract(epoch FROM statement_timestamp())*1000)::bigint+?,
 last_error=?,locked_by='',locked_until_time=0,updated_time=statement_timestamp()
 WHERE id=? AND status='pending' AND locked_by=? AND locked_until_time=? AND xmin::text=?
 AND locked_until_time>floor(extract(epoch FROM statement_timestamp())*1000)::bigint`,
		attempts, delay.Milliseconds(), code, window.ID, window.LockedBy, window.LockedUntilTime, window.LeaseVersion)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrConflict
	}
	return nil
}

func RetryCollectionStorageWindow(ctx context.Context, window CollectionStorageWindow, attempts int, nextRetryTime int64, lastError string) error {
	return GetUnsConn(ctx).WithContext(ctx).Exec(`
UPDATE public.uns_collection_storage_window
SET attempts=?, next_retry_time=?, last_error=?, locked_by='', locked_until_time=0,
 updated_time=(SELECT statement_timestamp())
WHERE id=? AND status='pending' AND locked_by=? AND locked_until_time=?`,
		attempts, nextRetryTime, lastError, window.ID, window.LockedBy, window.LockedUntilTime).Error
}

// PruneCollectionStorageWindows drops completed intents once their window can no
// longer be replayed.
func PruneCollectionStorageWindows(ctx context.Context, before time.Time, limit int) (int64, error) {
	if before.IsZero() || limit <= 0 || limit > 1000 {
		return 0, ErrInvalidArgument
	}
	result := GetUnsConn(ctx).WithContext(ctx).Exec(`
DELETE FROM public.uns_collection_storage_window
WHERE id IN (
 SELECT w.id FROM public.uns_collection_storage_window w
 WHERE w.status='done' AND w.updated_time<?::timestamptz
  -- Direct append manifests are the only durable batch-level evidence until
  -- the separate generation-safe retention path has adopted them.
  AND NOT EXISTS(SELECT 1 FROM public.uns_collection_storage_window_page p WHERE p.window_id=w.id
                 AND (p.retention_recovered_at IS NULL OR p.status<>'done'))
 ORDER BY w.id LIMIT ?
)`, before.UTC(), limit)
	return result.RowsAffected, result.Error
}

// ReleaseCollectionStorageWindows returns leased intents this worker never started,
// so a failed predecessor cannot stall them for the rest of the lease. Every entry
// comes from one claim, so the lease identity is shared.
func ReleaseCollectionStorageWindows(ctx context.Context, windows []CollectionStorageWindow) error {
	if len(windows) == 0 {
		return nil
	}
	lease := windows[0]
	ids := make([]int64, len(windows))
	for i, window := range windows {
		if window.LockedBy != lease.LockedBy || window.LockedUntilTime != lease.LockedUntilTime {
			return ErrInvalidArgument
		}
		ids[i] = window.ID
	}
	return GetUnsConn(ctx).WithContext(ctx).Exec(`
UPDATE public.uns_collection_storage_window
SET locked_by='', locked_until_time=0
WHERE id IN ? AND status='pending' AND locked_by=? AND locked_until_time=?`,
		ids, lease.LockedBy, lease.LockedUntilTime).Error
}
