package repo

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"gorm.io/gorm"
)

type CollectionStorageWindowPage struct {
	OffsetIndex int
	BatchID     string
	SampleCount int
	Payload     json.RawMessage
	Status      string
}

// A full 10,240-Sample upload can span 21 ordinary writes of up to 500 Samples.
const MaxCollectionStorageWindowMerge = 21

// MergeCollectionStorageWindows coalesces only untouched fresh intents. The
// original generation travels on each member; frozen retry bodies never move.
func MergeCollectionStorageWindows(ctx context.Context, windows []CollectionStorageWindow, payload []byte) (CollectionStorageWindow, error) {
	var merged CollectionStorageWindow
	if len(windows) < 2 || len(windows) > MaxCollectionStorageWindowMerge {
		return merged, ErrInvalidArgument
	}
	type member struct {
		RecordID   string `json:"recordId"`
		Time       int64  `json:"time"`
		Quality    string `json:"quality,omitempty"`
		Generation string `json:"generation,omitempty"`
	}
	type intent struct {
		Policy        CollectionStoragePolicy `json:"policy"`
		Samples       []member                `json:"samples"`
		Generation    string                  `json:"generation,omitempty"`
		SourceBinding string                  `json:"sourceBinding,omitempty"`
	}
	var target intent
	if json.Unmarshal(payload, &target) != nil || target.Generation != "" || target.SourceBinding != "" || len(target.Samples) > MaxCollectionStorageSampleBatch {
		return merged, ErrInvalidArgument
	}
	type original struct {
		ID      int64  `json:"id"`
		Version string `json:"version"`
		Events  int64  `json:"events"`
		Bytes   int64  `json:"bytes"`
	}
	first := windows[0]
	ids := make([]int64, len(windows))
	expected := make([]original, len(windows))
	position := 0
	for i, window := range windows {
		var source intent
		if window.ID <= 0 || (i > 0 && window.ID <= windows[i-1].ID) || window.CollectionID != first.CollectionID ||
			window.LockedBy == "" || window.LockedBy != first.LockedBy || window.LockedUntilTime != first.LockedUntilTime ||
			window.Attempts != 0 || window.QueuedEvents <= 0 || window.QueuedBytes <= 0 || window.LeaseVersion == "" ||
			json.Unmarshal(window.Payload, &source) != nil || source.Generation == "" || source.SourceBinding != "" ||
			source.Policy != target.Policy || source.Policy.CollectionID != window.CollectionID || len(source.Samples) == 0 ||
			window.QueuedEvents != int64(len(source.Samples)) {
			return merged, ErrInvalidArgument
		}
		for _, sample := range source.Samples {
			if sample.Generation == "" {
				sample.Generation = source.Generation
			}
			if position >= len(target.Samples) || target.Samples[position] != sample {
				return merged, ErrInvalidArgument
			}
			position++
		}
		ids[i] = window.ID
		expected[i] = original{window.ID, window.LeaseVersion, window.QueuedEvents, window.QueuedBytes}
	}
	if position != len(target.Samples) {
		return merged, ErrInvalidArgument
	}
	originalJSON, err := json.Marshal(expected)
	if err != nil {
		return merged, err
	}
	var updated struct {
		QueuedEvents int64
		QueuedBytes  int64
		UpdatedTime  time.Time
		LeaseVersion string
	}
	err = GetUnsConn(ctx).WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Freeze and lease mutations use the same row lock. A separate following
		// statement sees any page committed while these locks were acquired.
		var locked []int64
		if err := tx.Raw(`SELECT id FROM public.uns_collection_storage_window WHERE id IN ? ORDER BY id FOR UPDATE`, ids).Scan(&locked).Error; err != nil {
			return err
		}
		if len(locked) != len(windows) {
			return ErrConflict
		}
		result := tx.Raw(`WITH expected AS MATERIALIZED (
	 SELECT * FROM jsonb_to_recordset(?::jsonb) AS e(id bigint,version text,events bigint,bytes bigint)
	), owned AS MATERIALIZED (
	 SELECT w.id,w.queued_events,w.queued_bytes,w.next_retry_time FROM public.uns_collection_storage_window w JOIN expected e ON e.id=w.id
	 WHERE w.collection_id=? AND w.status='pending' AND w.attempts=0 AND w.locked_by=? AND w.locked_until_time=?
	 AND w.locked_until_time>floor(extract(epoch FROM statement_timestamp())*1000)::bigint
     AND w.next_retry_time<=floor(extract(epoch FROM statement_timestamp())*1000)::bigint
	 AND w.xmin::text=e.version AND w.queued_events=e.events AND w.queued_bytes=e.bytes
	 AND NOT EXISTS(SELECT 1 FROM public.uns_collection_storage_window_page p WHERE p.window_id=w.id)
	), updated AS (
	 UPDATE public.uns_collection_storage_window w SET payload=?::jsonb,
	 next_retry_time=(SELECT max(next_retry_time) FROM owned),
     queued_events=(SELECT sum(queued_events) FROM owned),queued_bytes=(SELECT sum(queued_bytes) FROM owned),
	 updated_time=statement_timestamp()
	 WHERE w.id=? AND (SELECT count(*) FROM owned)=?
	 AND NOT EXISTS(SELECT 1 FROM public.uns_collection_storage_window o
	  WHERE o.collection_id=? AND o.status='pending' AND o.id>? AND o.id<?
	  AND NOT EXISTS(SELECT 1 FROM expected e WHERE e.id=o.id))
	 RETURNING w.queued_events,w.queued_bytes,w.updated_time,w.xmin::text AS lease_version
	), removed AS (
	 DELETE FROM public.uns_collection_storage_window w USING expected e
	 WHERE w.id=e.id AND w.id<>? AND EXISTS(SELECT 1 FROM updated) RETURNING w.id
	) SELECT updated.* FROM updated WHERE (SELECT count(*) FROM removed)=?`,
			string(originalJSON), first.CollectionID, first.LockedBy, first.LockedUntilTime, string(payload), first.ID,
			len(windows), first.CollectionID, first.ID, windows[len(windows)-1].ID, first.ID, len(windows)-1).Scan(&updated)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrConflict
		}
		return nil
	}, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return CollectionStorageWindow{}, err
	}
	merged = first
	merged.Payload = payload
	merged.QueuedEvents, merged.QueuedBytes = updated.QueuedEvents, updated.QueuedBytes
	merged.UpdatedTime, merged.LeaseVersion = updated.UpdatedTime, updated.LeaseVersion
	return merged, nil
}

// Rotate before probing so an offline destination cannot starve other bindings.
// Staging rechecks and locks this exact binding after network discovery.
func NextCollectionSampleBackfillBinding(ctx context.Context) (CollectionSampleBackfillBinding, error) {
	var binding CollectionSampleBackfillBinding
	err := GetUnsConn(ctx).WithContext(ctx).Raw(`WITH gate AS MATERIALIZED (
 SELECT pg_try_advisory_xact_lock(814206122,100) AS acquired
), candidate AS MATERIALIZED (
 SELECT b.id FROM public.uns_collection_storage_sample_binding b
 WHERE (SELECT acquired FROM gate)
 AND (COALESCE(b.policy->>'targetCollectionId','')<>'' OR EXISTS (
  ` + collectorTargetSQL + `
  AND m.collection_id=b.policy->>'collectionId' AND m.center_id=b.policy->>'centerId'
  AND p.destination_revision::text=b.policy->>'revision'))
 AND (
 EXISTS(SELECT 1 FROM public.uns_collection_storage_sample_backfill k WHERE k.binding_id=b.id AND k.status='pending')
 OR EXISTS(SELECT 1 FROM public.uns_collection_storage_sample_backfill_batch k WHERE k.binding_id=b.id AND k.status='pending'))
 ORDER BY b.last_scan_at,b.id LIMIT 1 FOR NO KEY UPDATE OF b SKIP LOCKED
)
 UPDATE public.uns_collection_storage_sample_binding AS selected SET last_scan_at=clock_timestamp()
 FROM candidate WHERE selected.id=candidate.id
 RETURNING selected.id,selected.policy,
 EXISTS(SELECT 1 FROM public.uns_collection_storage_sample_backfill k WHERE k.binding_id=selected.id AND k.status='pending') AS has_markers,
 EXISTS(SELECT 1 FROM public.uns_collection_storage_sample_backfill_batch k WHERE k.binding_id=selected.id AND k.status='pending') AS has_batches`).Scan(&binding).Error
	return binding, err
}

func LockCollectionSampleBackfillBinding(tx *gorm.DB, id string) (CollectionSampleBackfillBinding, error) {
	var binding CollectionSampleBackfillBinding
	err := tx.Raw(`SELECT id,policy FROM public.uns_collection_storage_sample_binding WHERE id=?::uuid FOR NO KEY UPDATE SKIP LOCKED`, id).Scan(&binding).Error
	if err == nil && binding.ID != "" {
		err = tx.Exec(`UPDATE public.uns_collection_storage_sample_binding SET last_scan_at=clock_timestamp() WHERE id=?::uuid`, id).Error
	}
	return binding, err
}

// PinCollectionSampleBackfillTarget preserves the exact mapping for any
// remaining markers even if the connection changes after this transaction.
// The worker holds the binding row and the shared metadata gate.
func PinCollectionSampleBackfillTarget(tx *gorm.DB, bindingID, target string) error {
	result := tx.Exec(`UPDATE public.uns_collection_storage_sample_binding
	 SET policy=jsonb_set(policy,'{targetCollectionId}',to_jsonb(?::text))
	 WHERE id=?::uuid AND COALESCE(policy->>'targetCollectionId','')=''`, target, bindingID)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrConflict
	}
	return nil
}

// Transfer exact markers only after a complete independent retry body exists in
// the same transaction. This is delivery ownership, never a retention receipt.
func StageCollectionStorageBackfillWindow(tx *gorm.DB, bindingID, collection, windowID, batchID string, intent, payload []byte, keys []CollectionSampleBackfillKey) error {
	keyJSON, err := json.Marshal(keys)
	if err != nil {
		return err
	}
	usage := FleetQueueUsage{Events: int64(len(keys)), Bytes: int64(len(intent)+len(payload)) + int64(len(keys))*(CollectionStorageRowAllowance+2048)}
	if err := WindowStorageHeadroom(tx, usage); err != nil {
		return err
	}
	var count int64
	err = tx.Raw(`WITH members AS MATERIALIZED (
     SELECT * FROM jsonb_to_recordset(?::jsonb) AS v("collectionId" text,"recordId" text,"time" timestamptz,"generation" text)
    ), staged_window AS (
     INSERT INTO public.uns_collection_storage_window(window_id,collection_id,payload,queued_events,queued_bytes,next_retry_time)
     SELECT ?::uuid,?,?::jsonb,?,?,max(k.release_at_ms)
     FROM public.uns_collection_storage_sample_backfill k JOIN members v
      ON k.collection_id=v."collectionId" AND k.record_id=v."recordId" AND k.sample_time=v."time" AND k.generation=v."generation"::xid8
     WHERE k.binding_id=?::uuid AND k.status='pending'
     HAVING count(*)=? RETURNING id
	), page AS (
	 INSERT INTO public.uns_collection_storage_window_page(window_id,offset_index,batch_id,sample_count,payload)
	 SELECT id,0,?::uuid,?,?::jsonb FROM staged_window RETURNING window_id
	), removed AS (
	 DELETE FROM public.uns_collection_storage_sample_backfill k
	 USING members v
	 WHERE EXISTS(SELECT 1 FROM page) AND k.binding_id=?::uuid AND k.status='pending'
	 AND k.collection_id=v."collectionId" AND k.record_id=v."recordId" AND k.sample_time=v."time" AND k.generation=v."generation"::xid8
	 RETURNING 1
	) SELECT count(*) FROM removed`, string(keyJSON), windowID, collection, string(intent), usage.Events, usage.Bytes, bindingID, len(keys), batchID, len(keys), string(payload), bindingID).Scan(&count).Error
	if err != nil {
		return err
	}
	if count != int64(len(keys)) {
		return ErrConflict
	}
	return nil
}

// NextCollectionStorageWindowPage returns the frozen retry page or the next
// unmaterialized offset. Only fenced owners may create or acknowledge a page.
func NextCollectionStorageWindowPage(ctx context.Context, window CollectionStorageWindow) (CollectionStorageWindowPage, error) {
	var page CollectionStorageWindowPage
	err := GetUnsConn(ctx).WithContext(ctx).Raw(`SELECT offset_index,batch_id,sample_count,payload,status
	 FROM public.uns_collection_storage_window_page WHERE window_id=? ORDER BY offset_index DESC LIMIT 1`, window.ID).Scan(&page).Error
	if err != nil {
		return page, err
	}
	if page.BatchID != "" && page.Status != "pending" {
		page.OffsetIndex += page.SampleCount
		page.BatchID, page.Payload, page.Status = "", nil, ""
	}
	return page, nil
}

func FreezeCollectionStorageWindowPage(ctx context.Context, window CollectionStorageWindow, page CollectionStorageWindowPage) (CollectionStorageWindowPage, error) {
	var frozen CollectionStorageWindowPage
	result := GetUnsConn(ctx).WithContext(ctx).Raw(`WITH owned AS MATERIALIZED (
	 SELECT id FROM public.uns_collection_storage_window
	 WHERE id=? AND status='pending' AND locked_by=? AND locked_until_time=?
	 AND locked_until_time>floor(extract(epoch FROM statement_timestamp())*1000)::bigint FOR UPDATE
	) INSERT INTO public.uns_collection_storage_window_page
	 (window_id,offset_index,batch_id,sample_count,payload)
	 SELECT id,?,?::uuid,?,?::jsonb FROM owned
	 ON CONFLICT DO NOTHING RETURNING offset_index,batch_id,sample_count,payload,status`,
		window.ID, window.LockedBy, window.LockedUntilTime, page.OffsetIndex, page.BatchID, page.SampleCount, string(page.Payload)).Scan(&frozen)
	if result.Error != nil {
		return frozen, result.Error
	}
	if result.RowsAffected != 1 {
		return frozen, ErrConflict
	}
	return frozen, nil
}

func AcknowledgeCollectionStorageWindowPage(ctx context.Context, window CollectionStorageWindow, page CollectionStorageWindowPage, failed, final bool, resultJSON []byte) error {
	status := "done"
	if failed {
		status = "rejected"
	}
	db := GetUnsConn(ctx).WithContext(ctx)
	var result *gorm.DB
	if final {
		// The last receipt and terminal window commit together. Check its final
		// offset against the original intent and preserve earlier rejections.
		result = db.Exec(`WITH owned AS MATERIALIZED (
	 SELECT w.id,(? OR EXISTS (SELECT 1 FROM public.uns_collection_storage_window_page p
	  WHERE p.window_id=w.id AND p.status='rejected')) AS rejected
	 FROM public.uns_collection_storage_window w WHERE w.id=? AND w.status='pending'
	 AND w.locked_by=? AND w.locked_until_time=?
	 AND w.locked_until_time>floor(extract(epoch FROM statement_timestamp())*1000)::bigint
	 AND jsonb_array_length(w.payload->'samples')=?
	 AND NOT EXISTS (SELECT 1 FROM public.uns_collection_storage_window_page p
	  WHERE p.window_id=w.id AND p.offset_index<>? AND p.status='pending') FOR UPDATE
	), acknowledged AS (
	 UPDATE public.uns_collection_storage_window_page p
	 SET status=?,result=?::jsonb,confirmed_at=statement_timestamp() FROM owned w
	 WHERE p.window_id=w.id AND p.offset_index=? AND p.batch_id=?::uuid AND p.sample_count=? AND p.status='pending'
	 RETURNING p.window_id,w.rejected
	) UPDATE public.uns_collection_storage_window w
	 SET status=CASE WHEN a.rejected THEN 'rejected' ELSE 'done' END,
	 last_error=CASE WHEN a.rejected THEN 'SAMPLE_APPEND_MEMBERS_REJECTED' ELSE '' END,
	 locked_by='',locked_until_time=0,updated_time=statement_timestamp()
	 FROM acknowledged a WHERE w.id=a.window_id`, failed, window.ID, window.LockedBy, window.LockedUntilTime,
			page.OffsetIndex+page.SampleCount, page.OffsetIndex, status, string(resultJSON), page.OffsetIndex, page.BatchID, page.SampleCount)
	} else {
		result = db.Exec(`UPDATE public.uns_collection_storage_window_page p
	 SET status=?,result=?::jsonb,confirmed_at=statement_timestamp() FROM public.uns_collection_storage_window w
	 WHERE w.id=? AND w.status='pending' AND w.locked_by=? AND w.locked_until_time=?
	 AND w.locked_until_time>floor(extract(epoch FROM statement_timestamp())*1000)::bigint
	 AND p.window_id=w.id AND p.offset_index=? AND p.batch_id=?::uuid AND p.status='pending'`,
			status, string(resultJSON), window.ID, window.LockedBy, window.LockedUntilTime, page.OffsetIndex, page.BatchID)
	}
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrConflict
	}
	return nil
}

// A local source failure is terminal only for this exact original index. It is
// not a Center receipt: confirmed_at stays NULL and no retention proof is due.
func RejectCollectionStorageWindowSample(ctx context.Context, window CollectionStorageWindow, page CollectionStorageWindowPage, code string) error {
	resultJSON, err := json.Marshal(map[string]any{"local": true, "offset": page.OffsetIndex, "failures": []map[string]any{{"index": 0, "code": code}}})
	if err != nil {
		return err
	}
	result := GetUnsConn(ctx).WithContext(ctx).Exec(`WITH owned AS MATERIALIZED (
	 SELECT id FROM public.uns_collection_storage_window
	 WHERE id=? AND status='pending' AND locked_by=? AND locked_until_time=?
	 AND locked_until_time>floor(extract(epoch FROM statement_timestamp())*1000)::bigint FOR UPDATE
	) INSERT INTO public.uns_collection_storage_window_page
	 (window_id,offset_index,batch_id,sample_count,payload,status,result,retention_recovered_at)
	 SELECT id,?,?::uuid,1,?::jsonb,'rejected',?::jsonb,statement_timestamp() FROM owned
	 ON CONFLICT DO NOTHING`, window.ID, window.LockedBy, window.LockedUntilTime, page.OffsetIndex, page.BatchID, string(page.Payload), string(resultJSON))
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrConflict
	}
	return nil
}

// The window is retired only after every bounded page has an independent
// durable target receipt. Rejected pages remain visible and do not hold FIFO.
func FinishCollectionStorageWindowAppend(ctx context.Context, window CollectionStorageWindow) error {
	result := GetUnsConn(ctx).WithContext(ctx).Exec(`UPDATE public.uns_collection_storage_window w
	 SET status=CASE WHEN EXISTS(SELECT 1 FROM public.uns_collection_storage_window_page p WHERE p.window_id=w.id AND p.status='rejected') THEN 'rejected' ELSE 'done' END,
	 last_error=CASE WHEN EXISTS(SELECT 1 FROM public.uns_collection_storage_window_page p WHERE p.window_id=w.id AND p.status='rejected') THEN 'SAMPLE_APPEND_MEMBERS_REJECTED' ELSE '' END,
	 locked_by='',locked_until_time=0,updated_time=?
	 WHERE w.id=? AND w.status='pending' AND w.locked_by=? AND w.locked_until_time=?
	 AND w.locked_until_time>floor(extract(epoch FROM statement_timestamp())*1000)::bigint
	 AND NOT EXISTS(SELECT 1 FROM public.uns_collection_storage_window_page p WHERE p.window_id=w.id AND p.status='pending')`,
		time.Now().UTC(), window.ID, window.LockedBy, window.LockedUntilTime)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrConflict
	}
	return nil
}

// Park preserves the original intent and any frozen pages for explicit repair,
// while allowing independent subsequent Sample windows to continue.
func ParkCollectionStorageWindow(ctx context.Context, window CollectionStorageWindow, code string) error {
	result := GetUnsConn(ctx).WithContext(ctx).Exec(`UPDATE public.uns_collection_storage_window
	 SET status='rejected',last_error=?,locked_by='',locked_until_time=0,updated_time=statement_timestamp()
	 WHERE id=? AND status='pending' AND locked_by=? AND locked_until_time=?
	 AND locked_until_time>floor(extract(epoch FROM statement_timestamp())*1000)::bigint`,
		code, window.ID, window.LockedBy, window.LockedUntilTime)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrConflict
	}
	return nil
}
