package repo

import (
	"context"
	"encoding/json"
)

func RecordCollectionLegacySampleBatchAck(ctx context.Context, batchID string, eventIDs []string) error {
	if len(eventIDs) == 0 {
		return nil
	}
	members, err := json.Marshal(eventIDs)
	if err != nil {
		return err
	}
	return GetUnsConn(ctx).WithContext(ctx).Exec(`INSERT INTO public.uns_collection_legacy_sample_batch_ack(batch_id,event_ids)
		VALUES(?,?::jsonb) ON CONFLICT (batch_id) DO NOTHING`, batchID, string(members)).Error
}

// A batch ACK proves the original event value at the Center. The retention
// sweep rechecks the local generation and digest before deleting anything.
func ReconcileCollectionLegacySampleBatchAcks(ctx context.Context, limit int) (int64, error) {
	var count int64
	err := GetUnsConn(ctx).WithContext(ctx).Raw(`WITH pages AS MATERIALIZED (
		SELECT batch_id,event_ids,acked_at FROM public.uns_collection_legacy_sample_batch_ack
		ORDER BY acked_at,batch_id LIMIT ? FOR UPDATE SKIP LOCKED
	), members AS MATERIALIZED (
		SELECT k.event_id,min(p.acked_at) AS acked_at
		FROM pages p CROSS JOIN LATERAL jsonb_array_elements_text(p.event_ids) AS k(event_id)
		GROUP BY k.event_id
	), saved AS (
		UPDATE public.uns_edge_sample_retention_delivery d SET confirmed_at=m.acked_at
		FROM members m WHERE d.event_id=m.event_id AND d.confirmed_at IS NULL
		RETURNING d.event_id
	), retired AS (
		DELETE FROM public.uns_collection_legacy_sample_batch_ack a USING pages p
		WHERE a.batch_id=p.batch_id RETURNING a.batch_id
	)
	SELECT count(*) FROM retired`, limit).Scan(&count).Error
	return count, err
}
