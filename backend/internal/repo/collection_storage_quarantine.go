package repo

import (
	"context"
	"encoding/json"
	"time"

	"gorm.io/gorm"
)

// CollectionMemberFailure is a definite authenticated item outcome. It keeps
// its original outbox row, payload and destination for inspection and repair.
type CollectionMemberFailure struct {
	Status string
	Code   string
	Scope  string
}

func (f CollectionMemberFailure) Error() string { return f.Code }

func BlockedCollectionStorageEvents(ctx context.Context, policy CollectionStoragePolicy, events []OutboxEvent) (map[string]string, error) {
	ids := make([]int64, 0, len(events))
	for _, e := range events {
		ids = append(ids, e.ID)
	}
	memberIDs, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	var blocked []struct{ EventID, Scope string }
	// A released repair keeps its scope until the real ACK. Both branches use
	// small partial indexes, never the ordinary pending backlog or audit history.
	err = GetUnsConn(ctx).WithContext(ctx).Raw(`
WITH parents AS NOT MATERIALIZED (
	SELECT id, blocking_scope, payload #>> '{value,recordId}' AS record_id
	FROM uns_collection_storage_outbox
	WHERE status IN ('rejected','blocked') AND blocking_scope<>'' AND payload #>> '{policy,centerId}'=?
	  AND payload #>> '{policy,targetCollectionId}'=? AND payload #>> '{policy,collectionId}'=?
	UNION ALL
	SELECT id,blocking_scope,payload #>> '{value,recordId}' AS record_id
	FROM uns_collection_storage_outbox
	WHERE status='pending' AND event_type='collection.storage.deliver' AND blocking_scope<>''
	  AND payload #>> '{policy,centerId}'=? AND payload #>> '{policy,targetCollectionId}'=?
	  AND payload #>> '{policy,collectionId}'=?
)
SELECT e.event_id, b.scope FROM uns_collection_storage_outbox e CROSS JOIN LATERAL (
	SELECT CASE WHEN EXISTS (SELECT 1 FROM parents p WHERE p.id<e.id AND p.blocking_scope='collection') THEN 'collection'
	  WHEN EXISTS (SELECT 1 FROM parents p WHERE p.id<e.id AND p.blocking_scope='record' AND p.record_id=e.payload #>> '{value,recordId}') THEN 'record' END AS scope
) b WHERE EXISTS (SELECT 1 FROM parents) AND e.id IN (SELECT value::bigint FROM jsonb_array_elements_text(?::jsonb)) AND b.scope IS NOT NULL`,
		policy.CenterID, policy.TargetCollectionID, policy.CollectionID,
		policy.CenterID, policy.TargetCollectionID, policy.CollectionID, string(memberIDs)).Scan(&blocked).Error
	result := make(map[string]string, len(blocked))
	for _, row := range blocked {
		result[row.EventID] = row.Scope
	}
	return result, err
}

// Update all rejected parents and their dependent members in one transaction.
// A stale worker cannot retire a row after another lease has acquired it.
func (r *OutboxRepo) ParkCollectionStorageMembers(ctx context.Context, groups map[CollectionMemberFailure][]OutboxEvent) error {
	if len(groups) == 0 {
		return nil
	}
	if r.table != "uns_collection_storage_outbox" {
		return ErrInvalidArgument
	}
	for _, rows := range groups {
		for _, event := range rows {
			if _, _, virtual := collectionHeadLease(event); virtual {
				return ErrConflict
			}
		}
	}
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		store := NewStorageOutboxRepo(tx)
		now := time.Now().UnixMilli()
		// Install parents before dependents. A repair may have released a
		// previously observed parent while independent members were on the
		// wire. Lock a still-parked predecessor before parking its dependent.
		for _, status := range []string{"rejected", "blocked"} {
			for failure, rows := range groups {
				if failure.Status != status {
					continue
				}
				q := store.claimedStorageOutboxBatch(ctx, rows).Where("event_type=?", CollectionStorageEvent)
				if status == "blocked" {
					q = q.Where(`EXISTS (SELECT 1 FROM uns_collection_storage_outbox p
						WHERE p.status IN ('blocked','rejected') AND p.blocking_scope=? AND p.id<uns_collection_storage_outbox.id
						  AND p.payload #>> '{policy,centerId}'=uns_collection_storage_outbox.payload #>> '{policy,centerId}'
						  AND p.payload #>> '{policy,targetCollectionId}'=uns_collection_storage_outbox.payload #>> '{policy,targetCollectionId}'
						  AND p.payload #>> '{policy,collectionId}'=uns_collection_storage_outbox.payload #>> '{policy,collectionId}'
						  AND (p.blocking_scope='collection' OR p.payload #>> '{value,recordId}'=uns_collection_storage_outbox.payload #>> '{value,recordId}')
						ORDER BY p.id LIMIT 1 FOR SHARE)`, failure.Scope)
				}
				result := q.Model(&OutboxEvent{}).Updates(touchValues(map[string]any{
					"status": failure.Status, "last_error": failure.Code, "blocking_scope": failure.Scope,
					"locked_by": "", "locked_until_time": 0,
				}, now))
				if result.Error != nil {
					return result.Error
				}
				if result.RowsAffected != int64(len(rows)) {
					if status == "rejected" {
						return ErrConflict
					}
					// Rows still holding our live lease lost their blocker. Let
					// the worker reconsider those rows against the current state.
					if err := store.ReleaseClaimedStorageBatch(ctx, rows); err != nil {
						return err
					}
				}
			}
		}
		return nil
	})
}
