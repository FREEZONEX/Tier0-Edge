package repo

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func collectionHeadLease(event OutboxEvent) (int64, int64, bool) {
	if !strings.HasPrefix(event.LockedBy, "ch/") {
		return 0, 0, false
	}
	parts := strings.Split(event.LockedBy, "/")
	if len(parts) != 4 || parts[0] != "ch" {
		return 0, 0, false
	}
	if _, err := uuid.Parse(parts[1]); err != nil {
		return 0, 0, false
	}
	head, e1 := strconv.ParseInt(parts[2], 10, 64)
	last, e2 := strconv.ParseInt(parts[3], 10, 64)
	return head, last, e1 == nil && e2 == nil && head > 0 && last >= head && (event.HeadLeaseID == 0 || event.HeadLeaseID == head)
}

// MaterializeCollectionHeadLease converts only the immutable claimed identities,
// never every ID in a numeric range. Hold the actual live head until all remaining
// members have ordinary row leases, then update the caller's window to that owner.
func (r *OutboxRepo) MaterializeCollectionHeadLease(ctx context.Context, events []OutboxEvent) error {
	if len(events) == 0 {
		return nil
	}
	first := events[0]
	head, last, virtual := collectionHeadLease(first)
	if !virtual {
		if first.HeadLeaseID != 0 {
			return ErrConflict
		}
		return nil
	}
	var members []string
	set := make(map[string]bool, len(events))
	for _, event := range events {
		if event.LockedBy != first.LockedBy || event.LockedUntilTime != first.LockedUntilTime || event.AggregateID != first.AggregateID || event.ID < head || event.ID > last || set[event.EventID] {
			return ErrConflict
		}
		set[event.EventID] = true
		if event.ID == head {
			members = event.HeadLeaseMembers
		}
	}
	if len(members) != len(events) {
		return ErrConflict
	}
	for _, id := range members {
		if !set[id] {
			return ErrConflict
		}
	}
	owner := uuid.NewString()
	membersJSON := outboxEventIDsJSON(members)
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current OutboxEvent
		if err := tx.Table("uns_collection_storage_outbox").Where("id=? AND aggregate_id=? AND status='pending' AND locked_by=? AND locked_until_time=? AND locked_until_time>floor(extract(epoch FROM statement_timestamp())*1000)::bigint", head, first.AggregateID, first.LockedBy, first.LockedUntilTime).Clauses(clause.Locking{Strength: "UPDATE"}).Take(&current).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrConflict
			}
			return err
		}
		var pending []OutboxEvent
		if err := tx.Table("uns_collection_storage_outbox").Select("id,event_id,locked_by,locked_until_time").Where("aggregate_id=? AND event_id IN (SELECT jsonb_array_elements_text(?::jsonb)) AND id BETWEEN ? AND ? AND status='pending'", first.AggregateID, membersJSON, head, last).Order("id").Clauses(clause.Locking{Strength: "UPDATE"}).Find(&pending).Error; err != nil {
			return err
		}
		var now int64
		if err := tx.Raw("SELECT floor(extract(epoch FROM statement_timestamp())*1000)::bigint").Scan(&now).Error; err != nil {
			return err
		}
		for _, row := range pending {
			if row.LockedUntilTime >= now && row.LockedBy != first.LockedBy {
				return ErrConflict
			}
		}
		return tx.Table("uns_collection_storage_outbox").Where("aggregate_id=? AND event_id IN (SELECT jsonb_array_elements_text(?::jsonb)) AND id BETWEEN ? AND ? AND status='pending'", first.AggregateID, membersJSON, head, last).
			Updates(map[string]any{"locked_by": owner, "locked_until_time": first.LockedUntilTime, "updated_time": gorm.Expr("statement_timestamp()")}).Error
	})
	if err != nil {
		return err
	}
	for i := range events {
		events[i].LockedBy = owner
		events[i].HeadLeaseID = 0
		events[i].HeadLeaseMembers = nil
	}
	return nil
}

func (r *OutboxRepo) completeCollectionHeadLease(ctx context.Context, events []OutboxEvent, proofs map[string]struct{}) (int64, error) {
	first := events[0]
	head, last, ok := collectionHeadLease(first)
	if !ok {
		return 0, ErrConflict
	}
	type identity struct {
		ID      int64  `json:"id"`
		EventID string `json:"eventId"`
	}
	keys := make([]identity, 0, len(events))
	var members []string
	headKey := ""
	for _, event := range events {
		if event.AggregateID != first.AggregateID || event.ID < head || event.ID > last || event.HeadLeaseID != head {
			return 0, ErrConflict
		}
		keys = append(keys, identity{event.ID, event.EventID})
		if event.ID == head {
			members = event.HeadLeaseMembers
			headKey = event.EventID
		}
	}
	if headKey != "" && len(members) == 0 {
		return 0, ErrConflict
	}
	if len(members) == 0 {
		members = []string{""}
	}
	memberSet := make(map[string]bool, len(members))
	for _, id := range members {
		memberSet[id] = true
	}
	membersJSON, _ := json.Marshal(memberSet)
	keysJSON, _ := json.Marshal(keys)
	headLock := "FOR SHARE"
	if headKey != "" {
		headLock = "FOR UPDATE"
	}
	var count int64
	err := r.db.WithContext(ctx).Raw(`WITH owned AS MATERIALIZED (
	 SELECT h.id,h.aggregate_id FROM public.uns_collection_storage_outbox h
	 WHERE h.id=? AND h.aggregate_id=? AND h.status='pending' AND h.locked_by=? AND h.locked_until_time=?
	 AND h.locked_until_time>floor(extract(epoch FROM statement_timestamp())*1000)::bigint `+headLock+` OF h
	), requested AS MATERIALIZED (
	 SELECT k.id,k."eventId" FROM jsonb_to_recordset(?::jsonb) AS k(id bigint,"eventId" text)
	), eligible AS MATERIALIZED (
	 SELECT matched.id FROM owned h CROSS JOIN requested k CROSS JOIN LATERAL (
	  SELECT o.id FROM public.uns_collection_storage_outbox o WHERE o.id=k.id AND o.event_id=k."eventId"
	   AND o.status='pending' AND o.id<>? AND o.id BETWEEN ? AND ? AND o.aggregate_id=h.aggregate_id
	  LIMIT 1
	 ) matched
	), tails AS (
	 UPDATE public.uns_collection_storage_outbox o SET status='done',locked_by='',locked_until_time=0,updated_time=statement_timestamp()
	 WHERE o.status='pending' AND o.id=ANY(ARRAY(SELECT id FROM eligible)) RETURNING o.id,o.event_id
	), head_done AS (
	 UPDATE public.uns_collection_storage_outbox h SET status='done',locked_by='',locked_until_time=0,updated_time=statement_timestamp()
	 WHERE h.id IN (SELECT id FROM owned) AND h.event_id=? AND NOT EXISTS(
	  SELECT 1 FROM public.uns_collection_storage_outbox p WHERE p.aggregate_id=h.aggregate_id AND p.id>? AND p.id<=?
		   AND p.status='pending' AND jsonb_exists(?::jsonb,p.event_id) AND p.id NOT IN (SELECT id FROM tails)) RETURNING h.event_id
	), completed AS MATERIALIZED (
	 SELECT event_id FROM tails UNION ALL SELECT event_id FROM head_done
	), expected AS MATERIALIZED (
	 SELECT d.event_id,d.collection_id,d.record_id,d.sample_time,d.generation,d.digest
	 FROM public.uns_edge_sample_retention_delivery d JOIN completed c ON c.event_id=d.event_id
	 WHERE ? AND d.confirmed_at IS NULL
	)`+edgeSampleVerifiedProofCTEs+`, saved AS (`+edgeSampleConfirmVerifiedProofSQL+` RETURNING event_id)
	SELECT count(*) FROM completed`, head, first.AggregateID, first.LockedBy, first.LockedUntilTime,
		string(keysJSON), head, head, last, headKey, head, last, string(membersJSON), collectionStorageProofFilter(len(events), proofs)).Scan(&count).Error
	if err != nil {
		return 0, err
	}
	return count, nil
}
