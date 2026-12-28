package repo

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// ListenCollectionStorage opens one dedicated session to the sink database.
// It never holds a pool slot while idle and only dispatches a fixed set of
// invalidation hints. No notification is a grant, a lease, or a receipt.
func ListenCollectionStorage(ctx context.Context, wake func(string)) error {
	db, err := GetUnsConn(ctx).DB()
	if err != nil {
		return err
	}
	raw, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	var cfg *pgx.ConnConfig
	err = raw.Raw(func(driver any) error {
		conn, ok := driver.(*stdlib.Conn)
		if !ok {
			return errors.New("Fleet storage notifications require pgx")
		}
		cfg = conn.Conn().Config().Copy()
		// A live pgx config can hold the pool connection's bound callback.
		// Let pgx attach the listener's own queue before using WaitForNotification.
		cfg.OnNotification = nil
		return nil
	})
	raw.Close()
	if err != nil {
		return err
	}
	link, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return err
	}
	defer link.Close(context.Background())
	if _, err := link.Exec(ctx, "LISTEN tier0_fleet_storage"); err != nil {
		return err
	}
	// Subscribe before reading the backlog to close the startup race.
	wake("startup")
	for {
		n, err := link.WaitForNotification(ctx)
		if err != nil {
			return err
		}
		if n == nil {
			return errors.New("Fleet storage notification missing from listener queue")
		}
		switch n.Payload {
		case "window", "outbox", "backfill", "record", "mapping", "retention", "selection", "definition":
			wake(n.Payload)
		}
	}
}

// Compute the delay on the database clock. A nil deadline means there is no
// outstanding timed work. A due head left locked by a competing transaction
// gets a short contention backoff in the caller.
func storageDelay(ctx context.Context, query string, args ...any) (time.Duration, bool, error) {
	probe, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var v struct{ Delay *int64 }
	err := GetUnsConn(probe).WithContext(probe).Raw(query, args...).Scan(&v).Error
	if err != nil || v.Delay == nil {
		return 0, false, err
	}
	return time.Duration(min(max(0, *v.Delay), int64(300000))) * time.Millisecond, true, nil
}

const storageOutboxHeads = `heads AS (
 (
  SELECT aggregate_id,id FROM uns_collection_storage_outbox
  WHERE status='pending' ORDER BY aggregate_id,id LIMIT 1
 )
 UNION ALL
 SELECT following.* FROM heads h CROSS JOIN LATERAL (
  SELECT aggregate_id,id FROM uns_collection_storage_outbox
  WHERE status='pending' AND aggregate_id>h.aggregate_id
  ORDER BY aggregate_id,id LIMIT 1
 ) following
)`

func NextStorageOutbox(ctx context.Context) (time.Duration, bool, error) {
	return storageDelay(ctx, `WITH RECURSIVE `+storageOutboxHeads+`
 SELECT min(greatest(
  CASE WHEN h.event_type=? AND h.last_error=? THEN 0 ELSE h.next_retry_time END,
  h.locked_until_time+1,h.release_at_ms,
  CASE WHEN h.event_type=? THEN ceil(extract(epoch FROM h.created_time)*1000)::bigint+200 ELSE 0 END))
  -floor(extract(epoch FROM statement_timestamp())*1000)::bigint AS delay
 FROM uns_collection_storage_outbox h JOIN heads ON h.id=heads.id
 WHERE h.status='pending' AND h.event_type IN ?`, CollectionStorageEvent, CollectionStorageWaitingForPriorDelivery,
		ProgramCloudOutputEvent, []string{CollectionStorageEvent, ProgramCloudOutputEvent})
}

const recordBackfillCandidates = `FROM public.uns_collection_storage_record_backfill b
		LEFT JOIN public.uns_storage_policy p ON p.id='edge' AND p.center_id=b.center_id AND p.destination_revision=b.destination_revision
		LEFT JOIN public.uns_storage_collection_mapping m ON m.collection_id=b.collection_id
		    AND m.center_id=b.center_id AND m.target_collection_id<>'' AND m.target_revision>0 AND m.last_error=''
		LEFT JOIN public.uns_meta c ON c.id=b.collection_id AND c.kind='collection' AND c.deleted_at=0
		WHERE b.failure=''
		  AND (b.target_collection_id<>'' OR (p.id IS NOT NULL AND m.source_revision=c.revision))
		  AND NOT EXISTS (
		    SELECT 1 FROM public.uns_collection_storage_record_backfill a
		    WHERE a.failure='' AND a.id<b.id AND a.center_id=b.center_id AND a.collection_id=b.collection_id
		      AND (a.destination_revision=b.destination_revision OR
		           a.target_collection_id=COALESCE(NULLIF(b.target_collection_id,''),m.target_collection_id))
		  )`

func NextStorageRecord(ctx context.Context) (time.Duration, bool, error) {
	return storageDelay(ctx, `SELECT ceil(extract(epoch FROM (min(b.next_attempt_at)-statement_timestamp()))*1000)::bigint AS delay `+recordBackfillCandidates)
}

// The claim just found no eligible work. Ignore already-due rows fenced by an
// older point. Its own release, lease or completion wakes the next claim.
// Account for deadlines crossed while the previous query was executing.
func NextStorageWindow(ctx context.Context, elapsed time.Duration) (time.Duration, bool, error) {
	return storageDelay(ctx, `WITH timing AS (
 SELECT floor(extract(epoch FROM statement_timestamp())*1000)::bigint AS ms
 ) SELECT min(greatest(next_retry_time,locked_until_time+1))-max(t.ms) AS delay
 FROM public.uns_collection_storage_window w CROSS JOIN timing t
 WHERE w.status='pending' AND greatest(next_retry_time,locked_until_time+1)>=t.ms-?`, elapsed.Milliseconds()+2)
}

// Only network failures can be expedited. Never override upload deadlines,
// a server-directed retry delay or another sender's lease.
func ResumeStorageWindows(ctx context.Context, centerID string) error {
	if centerID == "" {
		return nil
	}
	return GetUnsConn(ctx).WithContext(ctx).Exec(`UPDATE public.uns_collection_storage_window
 SET next_retry_time=0 WHERE status='pending' AND attempts>0 AND locked_by='' AND locked_until_time=0
 AND last_error='FLEET_SAMPLE_DISCONNECTED' AND payload #>> '{policy,centerId}'=?`, centerID).Error
}
