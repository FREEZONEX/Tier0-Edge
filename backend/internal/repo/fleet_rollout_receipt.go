package repo

import (
	"context"
	"time"
)

type FleetRolloutSampleReceipt struct {
	EventID            string `json:"eventId"`
	TargetCollectionID string `json:"targetCollectionId"`
	RecordID           string `json:"recordId"`
	SampleTime         int64  `json:"sampleTime"`
	Quality            string `json:"quality"`
	CommittedAt        int64  `json:"committedAt"`
}

// FindFleetRolloutSample verifies a concrete Edge event against the center's
// transaction receipt and Sample row. It never infers success from queue state
// or a different Stream's data.
func FindFleetRolloutSample(ctx context.Context, nodeID, localCollectionID, recordID, eventID, field string, sampleTime, previewStartedAt int64) (FleetRolloutSampleReceipt, bool, error) {
	if nodeID == "" || localCollectionID == "" || recordID == "" || eventID == "" || field == "" || sampleTime <= 0 || previewStartedAt <= 0 {
		return FleetRolloutSampleReceipt{}, false, ErrInvalidArgument
	}
	var row FleetRolloutSampleReceipt
	canonicalID := nodeID + "/" + eventID
	query := GetUnsConn(ctx).WithContext(ctx).Raw(`
		SELECT ? AS event_id, binding.target_collection_id, sample.record_id,
		       (extract(epoch FROM sample.time) * 1000)::bigint AS sample_time,
		       sample.quality, CASE WHEN receipt.event_id = ? THEN receipt.committed_at
		                            ELSE GREATEST(receipt.committed_at, projection.committed_at) END AS committed_at
		FROM public.uns_storage_inbound_collection AS binding
		JOIN public.uns_collection_storage_receipt AS receipt
		  ON receipt.event_id IN (?, ?)
		LEFT JOIN LATERAL (
		  SELECT MIN(record_receipt.committed_at) AS committed_at
		  FROM public.uns_collection_storage_receipt AS record_receipt
		  WHERE (record_receipt.event_id = (? || binding.target_collection_id || '/' || ?) OR record_receipt.event_id = ?)
		    AND record_receipt.payload_hash = receipt.payload_hash
		    AND record_receipt.committed_at >= ?
		) AS projection ON receipt.event_id = ?
		JOIN public.uns_sample AS sample
		  ON sample.collection_id = receipt.sample_collection_id
		 AND sample.record_id = receipt.sample_record_id
		 AND sample.time = receipt.sample_time
		WHERE binding.node_id = ? AND binding.collection_id = ?
		  AND (receipt.event_id = ? OR projection.committed_at IS NOT NULL)
		  AND sample.collection_id = binding.target_collection_id
		  AND sample.record_id = ? AND sample.time = ?
		  AND jsonb_exists(sample.data, ?) AND receipt.committed_at >= ?
		ORDER BY (receipt.event_id = ?) DESC
		LIMIT 1`, canonicalID, canonicalID, canonicalID, FleetBatchSampleReceiptID(nodeID, eventID),
		nodeID+"/@record/"+eventID+"/", recordID, canonicalID, previewStartedAt,
		FleetBatchSampleReceiptID(nodeID, eventID), nodeID, localCollectionID, canonicalID,
		recordID, time.UnixMilli(sampleTime).UTC(), field, previewStartedAt, canonicalID)
	result := query.Scan(&row)
	if result.Error != nil {
		return FleetRolloutSampleReceipt{}, false, result.Error
	}
	return row, result.RowsAffected == 1, nil
}
