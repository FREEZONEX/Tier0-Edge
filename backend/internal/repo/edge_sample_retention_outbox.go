package repo

import (
	"context"
	"encoding/json"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func (r *OutboxRepo) completeStorageBatchWithProofs(ctx context.Context, events []OutboxEvent, proofs map[string]struct{}, compactCloudOutput bool) (int64, error) {
	if !compactCloudOutput && sameCollectionStorageLease(events) {
		return r.completeCollectionStorageLeaseWithProofs(ctx, events, proofs)
	}
	var count int64
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		store := NewStorageOutboxRepo(tx)
		var completed []OutboxEvent
		rows := store.claimedStorageOutboxBatch(ctx, events).
			Clauses(clause.Returning{Columns: []clause.Column{{Name: "event_id"}}})
		result := store.markOutboxDoneRows(rows, &completed, compactCloudOutput)
		if result.Error != nil {
			return result.Error
		}
		count = result.RowsAffected
		verified := make([]string, 0, len(proofs))
		for _, event := range completed {
			if _, ok := proofs[event.EventID]; ok {
				verified = append(verified, event.EventID)
			}
		}
		return saveEdgeSampleRetentionProofIDs(ctx, tx, verified)
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

func sameCollectionStorageLease(events []OutboxEvent) bool {
	if len(events) == 0 {
		return false
	}
	first := events[0]
	for _, event := range events {
		if event.EventType != CollectionStorageEvent || event.LockedBy != first.LockedBy || event.LockedUntilTime != first.LockedUntilTime {
			return false
		}
	}
	return true
}

// A normal Collection prefix has one lease. Retire only its actual current
// members, intersect those returned identities with authenticated proof flags,
// and verify the local generation/digest in the same atomic SQL statement.
// This avoids returning the whole member set to Go and sending it back to PG.
func (r *OutboxRepo) completeCollectionStorageLeaseWithProofs(ctx context.Context, events []OutboxEvent, proofs map[string]struct{}) (int64, error) {
	proofFilter := collectionStorageProofFilter(len(events), proofs)
	where := r.claimedStorageOutboxBatch(ctx, events).Statement.Clauses["WHERE"].Expression.(clause.Where)
	// clause.Where implements clause.Interface: passing it directly to a Raw
	// placeholder emits its WHERE keyword as well as its expression.
	lease := clause.And(where.Exprs...)
	var count int64
	err := r.db.WithContext(ctx).Raw(`WITH completed AS (
		UPDATE public.uns_collection_storage_outbox SET status='done',locked_by='',locked_until_time=0,updated_time=statement_timestamp()
		WHERE ? RETURNING event_id
	), expected AS MATERIALIZED (
		SELECT d.event_id,d.collection_id,d.record_id,d.sample_time,d.generation,d.digest
		FROM public.uns_edge_sample_retention_delivery d JOIN completed c ON c.event_id=d.event_id
		WHERE ? AND d.confirmed_at IS NULL
	)`+edgeSampleVerifiedProofCTEs+`, saved AS (`+edgeSampleConfirmVerifiedProofSQL+` RETURNING event_id)
	SELECT count(*) FROM completed`, lease, proofFilter).Scan(&count).Error
	if err != nil {
		return 0, err
	}
	return count, nil
}

// Apply original authenticated flags only after intersecting actual RETURNING
// identities. A JSON object lookup cannot become a rescanned member relation in
// a generic plan; an all-proven page needs no second identity payload at all.
func collectionStorageProofFilter(members int, proofs map[string]struct{}) clause.Expr {
	if len(proofs) == 0 {
		return clause.Expr{SQL: "FALSE"}
	}
	if len(proofs) == members {
		return clause.Expr{SQL: "TRUE"}
	}
	encoded, _ := json.Marshal(proofs)
	return clause.Expr{SQL: "jsonb_exists(?::jsonb,d.event_id)", Vars: []any{string(encoded)}}
}
