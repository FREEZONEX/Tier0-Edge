package repo

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"gorm.io/gorm"
)

const EdgeSampleWindowRetentionRecoveryLimit = 8

const edgeSampleWindowRecoveryBytes = 8 * 1024 * 1024

type retentionWindowRecoveryProof struct {
	retentionWindowProof
	CollectionID  string     `json:"collectionId"`
	SourceBinding string     `json:"sourceBinding"`
	ConfirmedAt   *time.Time `json:"confirmedAt"`
}

// This is the persisted sample-append-v1 row encoding, including optional
// legacy bridge identities. Hash verification must match the sender's field
// order and omit rules; unknown fields fail closed on this recovery path.
type retentionWindowSample struct {
	RecordID      string          `json:"recordId"`
	Time          int64           `json:"time"`
	Quality       string          `json:"quality,omitempty"`
	Sample        json.RawMessage `json:"sample"`
	LegacyEventID string          `json:"legacyEventId,omitempty"`
	LegacyHash    string          `json:"legacyHash,omitempty"`
}

type retentionWindowIntent struct {
	Policy        CollectionStoragePolicy `json:"policy"`
	Generation    string                  `json:"generation"`
	SourceBinding string                  `json:"sourceBinding"`
	Samples       []struct {
		RecordID   string `json:"recordId"`
		Time       int64  `json:"time"`
		Quality    string `json:"quality"`
		Generation string `json:"generation"`
	} `json:"samples"`
}

type retentionWindowAck struct {
	Local    bool   `json:"local,omitempty"`
	BatchID  string `json:"batchId"`
	Hash     string `json:"hash"`
	Count    int    `json:"count"`
	Failures []struct {
		Index int    `json:"index"`
		Code  string `json:"code"`
	} `json:"failures"`
}

type retentionWindowPage struct {
	Status       string
	WindowID     int64
	CollectionID string
	OffsetIndex  int
	BatchID      string
	SampleCount  int
	Payload      json.RawMessage
	Intent       json.RawMessage
	Result       json.RawMessage
	ConfirmedAt  *time.Time
}

type retentionWindowProof struct {
	EventID    string          `json:"eventId"`
	RecordID   string          `json:"recordId"`
	Time       int64           `json:"time"`
	Generation string          `json:"generation"`
	Quality    string          `json:"quality"`
	Sample     json.RawMessage `json:"sample"`
}

func retentionWindowProofs(page retentionWindowPage) ([]retentionWindowProof, retentionWindowIntent, error) {
	var intent retentionWindowIntent
	var ack retentionWindowAck
	var rows []retentionWindowSample
	decoder := json.NewDecoder(bytes.NewReader(page.Payload))
	decoder.DisallowUnknownFields()
	if json.Unmarshal(page.Intent, &intent) != nil || json.Unmarshal(page.Result, &ack) != nil {
		return nil, intent, ErrConflict
	}
	// A locally isolated missing/oversized source is never a Center ACK. Its
	// rejected manifest remains repairable but has no cleanup proof to adopt.
	if ack.Local {
		if page.Status != "rejected" || len(ack.Failures) == 0 {
			return nil, intent, ErrConflict
		}
		return nil, intent, nil
	}
	if decoder.Decode(&rows) != nil ||
		page.SampleCount < 1 || page.SampleCount > MaxCollectionStorageSampleBatch || len(rows) != page.SampleCount ||
		page.OffsetIndex < 0 || page.OffsetIndex > len(intent.Samples)-len(rows) || intent.Policy.CollectionID != page.CollectionID ||
		intent.Policy.CenterID == "" || intent.Policy.TargetCollectionID == "" || ack.BatchID != page.BatchID || ack.Count != len(rows) {
		return nil, intent, ErrConflict
	}
	// The wire preserves PostgreSQL JSONB key order, not Go struct field order.
	canonical, err := json.Marshal(json.RawMessage(page.Payload))
	if err != nil {
		return nil, intent, err
	}
	hash := sha256.Sum256(canonical)
	if ack.Hash != hex.EncodeToString(hash[:]) {
		return nil, intent, ErrConflict
	}
	failed := make(map[int]bool, len(ack.Failures))
	previous := -1
	for _, failure := range ack.Failures {
		if failure.Index <= previous || failure.Index >= len(rows) || failure.Code == "" {
			return nil, intent, ErrConflict
		}
		previous, failed[failure.Index] = failure.Index, true
	}
	if (page.Status == "done") != (len(ack.Failures) == 0) {
		return nil, intent, ErrConflict
	}
	if intent.Policy.Mode != "both" && intent.Policy.Mode != "center" {
		return nil, intent, ErrConflict
	}
	proofs := make([]retentionWindowProof, 0, len(rows)-len(failed))
	for i, row := range rows {
		original := intent.Samples[page.OffsetIndex+i]
		if original.RecordID != row.RecordID || original.Time != row.Time || original.Quality != row.Quality {
			return nil, intent, ErrConflict
		}
		if failed[i] || intent.Policy.Mode != "both" {
			continue
		}
		generation := original.Generation
		if generation == "" {
			generation = intent.Generation
		}
		value, err := strconv.ParseUint(generation, 10, 64)
		if err != nil || value == 0 || row.Time <= 0 || row.Time > 253402300799999 {
			return nil, intent, ErrConflict
		}
		proofs = append(proofs, retentionWindowProof{EventID: fmt.Sprintf("sample-window/%s/%d", page.BatchID, i),
			RecordID: row.RecordID, Time: row.Time, Generation: generation, Quality: row.Quality, Sample: row.Sample})
	}
	return proofs, intent, nil
}

// Adopt only the bounded exact keys which the real retention sweep is about
// to inspect. Frozen batch receipts stay durable even when retention is disabled
// for months; ordinary upload never expands them into per-Sample ledger rows.
func adoptEdgeSampleWindowRetention(tx *gorm.DB, collection string, keys []edgeSampleRetentionKey, now time.Time, grace int64) error {
	if len(keys) == 0 {
		return nil
	}
	input, err := json.Marshal(keys)
	if err != nil {
		return err
	}
	var pages []retentionWindowPage
	err = tx.Raw(`WITH requested AS MATERIALIZED (
	 SELECT s.record_id,s.time,s.edge_retention_generation AS generation
	 FROM jsonb_to_recordset(?::jsonb) AS k(record_id text,sample_time timestamptz)
	 JOIN public.uns_sample s ON s.collection_id=? AND s.record_id=k.record_id AND s.time=k.sample_time
	 WHERE s.edge_retention_generation IS NOT NULL AND NOT EXISTS(
	  SELECT 1 FROM public.uns_edge_sample_retention_delivery d WHERE d.collection_id=s.collection_id
	   AND d.record_id=s.record_id AND d.sample_time=s.time AND d.generation=s.edge_retention_generation
	   AND d.confirmed_at IS NOT NULL AND d.removed_at IS NULL
	   AND d.digest=public.edge_sample_retention_digest(s.data,s.quality))
	), windows AS MATERIALIZED (
	 SELECT DISTINCT w.id,w.payload FROM requested k JOIN public.uns_collection_storage_window w
	 ON w.collection_id=? AND w.source_generations @> ARRAY[k.generation] AND w.status IN ('done','rejected')
	), positions AS MATERIALIZED (
	 SELECT DISTINCT w.id,(m.ordinality-1)::integer AS position
	 FROM windows w CROSS JOIN LATERAL jsonb_array_elements(w.payload->'samples') WITH ORDINALITY AS m(value,ordinality)
	 JOIN requested k ON m.value->>'recordId'=k.record_id
	  AND (m.value->>'time')::bigint=(extract(epoch FROM k.time)*1000)::bigint
	  AND COALESCE(NULLIF(m.value->>'generation',''),w.payload->>'generation')=k.generation::text
	), candidates AS MATERIALIZED (
	 SELECT p.window_id,p.offset_index,p.sample_count,
	  octet_length(p.payload::text)+octet_length(w.payload::text)+COALESCE(octet_length(p.result::text),0) AS bytes
	 FROM public.uns_collection_storage_window_page p JOIN public.uns_collection_storage_window w ON w.id=p.window_id
	 WHERE p.status IN ('done','rejected') AND p.confirmed_at<=?::timestamptz-make_interval(secs=>?)
	  AND EXISTS(SELECT 1 FROM positions m WHERE m.id=p.window_id AND m.position>=p.offset_index AND m.position<p.offset_index+p.sample_count)
	 ORDER BY p.window_id,p.offset_index LIMIT ? FOR SHARE OF p
	), sized AS MATERIALIZED (
	 SELECT c.*,row_number() OVER(ORDER BY window_id,offset_index) AS position,
	  sum(sample_count) OVER(ORDER BY window_id,offset_index) AS total_members,
	  sum(bytes) OVER(ORDER BY window_id,offset_index) AS total_bytes FROM candidates c
	) SELECT p.window_id,w.collection_id,p.offset_index,p.batch_id,p.sample_count,p.payload,p.status,
	 w.payload AS intent,p.result,p.confirmed_at
	 FROM sized c JOIN public.uns_collection_storage_window_page p USING(window_id,offset_index)
	 JOIN public.uns_collection_storage_window w ON w.id=p.window_id
	 WHERE c.position=1 OR(c.total_members<=? AND c.total_bytes<=?)
	 ORDER BY p.window_id,p.offset_index`, string(input), collection, collection, now, grace, EdgeSampleWindowRetentionRecoveryLimit, MaxCollectionStorageSampleBatch, edgeSampleWindowRecoveryBytes).Scan(&pages).Error
	if err != nil {
		return err
	}
	wanted := make(map[SampleKey]bool, len(keys))
	for _, key := range keys {
		wanted[SampleKey{CollectionID: key.CollectionID, RecordID: key.RecordID, Millis: key.SampleTime.UnixMilli()}] = true
	}
	proofs := make([]retentionWindowRecoveryProof, 0, len(keys))
	allProofs := make([]retentionWindowRecoveryProof, 0)
	for _, page := range pages {
		members, intent, err := retentionWindowProofs(page)
		if err != nil {
			return err
		}
		for _, member := range members {
			proof := retentionWindowRecoveryProof{retentionWindowProof: member, CollectionID: page.CollectionID, SourceBinding: intent.SourceBinding, ConfirmedAt: page.ConfirmedAt}
			allProofs = append(allProofs, proof)
			key := SampleKey{CollectionID: page.CollectionID, RecordID: member.RecordID, Millis: member.Time}
			if wanted[key] {
				proofs = append(proofs, proof)
			}
		}
	}
	if err := insertEdgeSampleWindowProofs(tx, proofs); err != nil {
		return err
	}
	return retireEdgeSampleWindowProofs(tx, pages, allProofs)
}

// Mark a new manifest adopted only when every successful original generation
// is gone or has its own durable exact proof. Unvisited/live members keep their
// sole batch evidence; pre-existing eager adoption markers are never cleared.
func retireEdgeSampleWindowProofs(tx *gorm.DB, pages []retentionWindowPage, proofs []retentionWindowRecoveryProof) error {
	if len(pages) == 0 {
		return nil
	}
	var sourceFiltered bool
	if err := tx.Raw(`SELECT pg_catalog.row_security_active('public.uns_sample'::pg_catalog.regclass)`).Scan(&sourceFiltered).Error; err != nil {
		return err
	}
	if sourceFiltered {
		return nil
	} // An RLS-hidden original is not proof of absence.
	type pageKey struct {
		WindowID int64  `json:"windowId"`
		Offset   int    `json:"offset"`
		BatchID  string `json:"batchId"`
	}
	keys := make([]pageKey, 0, len(pages))
	for _, page := range pages {
		keys = append(keys, pageKey{page.WindowID, page.OffsetIndex, page.BatchID})
	}
	keyJSON, err := json.Marshal(keys)
	if err != nil {
		return err
	}
	proofJSON, err := json.Marshal(proofs)
	if err != nil {
		return err
	}
	return tx.Exec(`WITH expected AS MATERIALIZED (
	 SELECT "eventId" AS event_id,"collectionId" AS collection_id,"recordId" AS record_id,
	 TIMESTAMPTZ 'epoch'+time*interval '1 millisecond' AS sample_time,generation::xid8 AS generation,quality,sample
	 FROM jsonb_to_recordset(?::jsonb) AS e("eventId" text,"collectionId" text,"recordId" text,time bigint,generation text,quality text,sample jsonb)
	), bounds AS (SELECT min(sample_time) AS first_at,max(sample_time) AS last_at FROM expected), outstanding AS MATERIALIZED (
	 SELECT DISTINCT split_part(e.event_id,'/',2) AS batch_id FROM expected e JOIN public.uns_sample s
	 ON s.collection_id=e.collection_id AND s.record_id=e.record_id AND s.time=e.sample_time AND s.edge_retention_generation=e.generation
	 WHERE s.time>=(SELECT first_at FROM bounds) AND s.time<=(SELECT last_at FROM bounds)
	 AND NOT EXISTS(SELECT 1 FROM public.uns_edge_sample_retention_delivery d WHERE d.event_id=e.event_id
	  AND d.collection_id=e.collection_id AND d.record_id=e.record_id AND d.sample_time=e.sample_time AND d.generation=e.generation
	  AND d.confirmed_at IS NOT NULL AND d.digest=public.edge_sample_retention_digest(e.sample,e.quality))
	) UPDATE public.uns_collection_storage_window_page p SET retention_recovered_at=statement_timestamp()
	 FROM jsonb_to_recordset(?::jsonb) AS k("windowId" bigint,"offset" integer,"batchId" text)
	 WHERE p.window_id=k."windowId" AND p.offset_index=k."offset" AND p.batch_id=k."batchId"::uuid
	 AND p.retention_recovered_at IS NULL AND NOT EXISTS(SELECT 1 FROM outstanding o WHERE o.batch_id=k."batchId")`, string(proofJSON), string(keyJSON)).Error
}

func insertEdgeSampleWindowProofs(tx *gorm.DB, proofs []retentionWindowRecoveryProof) error {
	if len(proofs) == 0 {
		return nil
	}
	payload, err := json.Marshal(proofs)
	if err != nil {
		return err
	}
	return tx.Exec(`WITH expected AS MATERIALIZED (
	 SELECT "eventId" AS event_id,"collectionId" AS collection_id,"recordId" AS record_id,
	 TIMESTAMPTZ 'epoch'+time*interval '1 millisecond' AS sample_time,generation::xid8 AS generation,
	 quality,sample,"sourceBinding" AS source_binding,"confirmedAt" AS confirmed_at FROM jsonb_to_recordset(?::jsonb)
	 AS e("eventId" text,"collectionId" text,"recordId" text,time bigint,generation text,quality text,sample jsonb,"sourceBinding" text,"confirmedAt" timestamptz)
	), bounds AS (SELECT min(sample_time) AS first_at,max(sample_time) AS last_at FROM expected)
	INSERT INTO public.uns_edge_sample_retention_delivery
	 (event_id,collection_id,record_id,sample_time,generation,digest,admitted_at,confirmed_at)
	SELECT e.event_id,s.collection_id,s.record_id,s.time,s.edge_retention_generation,
	 public.edge_sample_retention_digest(e.sample,e.quality),s.received_at,COALESCE(e.confirmed_at,statement_timestamp())
	FROM expected e JOIN public.uns_sample s ON s.collection_id=e.collection_id AND s.record_id=e.record_id AND s.time=e.sample_time
	 AND s.edge_retention_generation=e.generation
	WHERE s.time>=(SELECT first_at FROM bounds) AND s.time<=(SELECT last_at FROM bounds)
	 AND s.data=e.sample AND s.quality=e.quality
	 AND(e.source_binding='' OR s.edge_storage_binding_id::text=e.source_binding)
	ON CONFLICT(event_id) DO NOTHING`, string(payload)).Error
}

// EdgeSampleWindowGCCursor is process-scoped cold-maintenance progress, never
// an ACK or retention grant. A zero cursor starts (or wraps) the bounded scan.
type EdgeSampleWindowGCCursor struct {
	WindowID    int64
	OffsetIndex int
}

// RetireGoneEdgeSampleWindows only retires old fully successful pages after
// validating their ACK and finding no remaining exact original generation.
// It writes no per-Sample proof. Any live sibling keeps its sole manifest.
// Call at the normal low-frequency prune cadence, storing next even when a
// corrupt page is reported, so that page cannot starve unrelated maintenance.
func RetireGoneEdgeSampleWindows(ctx context.Context, before time.Time, after EdgeSampleWindowGCCursor, maxPages int) (next EdgeSampleWindowGCCursor, retired int, err error) {
	next = after
	if before.IsZero() || maxPages < 1 || maxPages > EdgeSampleWindowRetentionRecoveryLimit || after.WindowID < 0 || after.OffsetIndex < 0 {
		return next, 0, ErrInvalidArgument
	}
	var validationErr error
	err = GetUnsConn(ctx).WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := edgeSampleRetentionTimeouts(tx); err != nil {
			return err
		}
		var sourceFiltered bool
		if err := tx.Raw(`SELECT pg_catalog.row_security_active('public.uns_sample'::pg_catalog.regclass)`).Scan(&sourceFiltered).Error; err != nil {
			return err
		}
		if sourceFiltered {
			return nil
		}
		var pages []retentionWindowPage
		if err := tx.Raw(`WITH candidates AS MATERIALIZED (
	 SELECT p.window_id,p.offset_index,p.sample_count,
	 octet_length(p.payload::text)+octet_length(w.payload::text)+COALESCE(octet_length(p.result::text),0) AS bytes
	 FROM public.uns_collection_storage_window_page p JOIN public.uns_collection_storage_window w ON w.id=p.window_id
	 WHERE w.status='done' AND w.updated_time<? AND p.status='done' AND p.confirmed_at IS NOT NULL
	 AND p.retention_recovered_at IS NULL AND(p.window_id,p.offset_index)>(?,?)
	 ORDER BY p.window_id,p.offset_index LIMIT ? FOR UPDATE OF p SKIP LOCKED
	), sized AS MATERIALIZED (
	 SELECT c.*,row_number() OVER(ORDER BY window_id,offset_index) AS position,
	 sum(sample_count) OVER(ORDER BY window_id,offset_index) AS total_members,
	 sum(bytes) OVER(ORDER BY window_id,offset_index) AS total_bytes FROM candidates c
	) SELECT p.window_id,w.collection_id,p.offset_index,p.batch_id,p.sample_count,p.payload,p.status,
	 w.payload AS intent,p.result,p.confirmed_at FROM sized c
	 JOIN public.uns_collection_storage_window_page p USING(window_id,offset_index)
	 JOIN public.uns_collection_storage_window w ON w.id=p.window_id
	 WHERE c.position=1 OR(c.total_members<=? AND c.total_bytes<=?) ORDER BY p.window_id,p.offset_index`,
			before.UTC(), after.WindowID, after.OffsetIndex, maxPages, MaxCollectionStorageSampleBatch, edgeSampleWindowRecoveryBytes).Scan(&pages).Error; err != nil {
			return err
		}
		if len(pages) == 0 {
			next = EdgeSampleWindowGCCursor{}
			return nil
		}
		type identity struct {
			BatchID      string `json:"batchId"`
			CollectionID string `json:"collectionId"`
			RecordID     string `json:"recordId"`
			Time         int64  `json:"time"`
			Generation   string `json:"generation"`
		}
		type pageKey struct {
			WindowID int64  `json:"windowId"`
			Offset   int    `json:"offset"`
			BatchID  string `json:"batchId"`
		}
		members := make([]identity, 0)
		keys := make([]pageKey, 0, len(pages))
		for _, page := range pages {
			next = EdgeSampleWindowGCCursor{WindowID: page.WindowID, OffsetIndex: page.OffsetIndex}
			proofs, intent, err := retentionWindowProofs(page)
			if err != nil {
				validationErr = errors.Join(validationErr, err)
				continue
			}
			if intent.Policy.Mode != "both" || len(proofs) != page.SampleCount {
				continue
			}
			keys = append(keys, pageKey{page.WindowID, page.OffsetIndex, page.BatchID})
			for _, proof := range proofs {
				members = append(members, identity{page.BatchID, page.CollectionID, proof.RecordID, proof.Time, proof.Generation})
			}
		}
		if len(keys) == 0 {
			return nil
		}
		memberJSON, err := json.Marshal(members)
		if err != nil {
			return err
		}
		keyJSON, err := json.Marshal(keys)
		if err != nil {
			return err
		}
		result := tx.Exec(`WITH expected AS MATERIALIZED (
	 SELECT "batchId" AS batch_id,"collectionId" AS collection_id,"recordId" AS record_id,
	 TIMESTAMPTZ 'epoch'+time*interval '1 millisecond' AS sample_time,generation::xid8 AS generation
	 FROM jsonb_to_recordset(?::jsonb) AS e("batchId" text,"collectionId" text,"recordId" text,time bigint,generation text)
	), bounds AS (SELECT min(sample_time) AS first_at,max(sample_time) AS last_at FROM expected), live AS MATERIALIZED (
	 SELECT DISTINCT e.batch_id FROM expected e JOIN public.uns_sample s ON s.collection_id=e.collection_id
	 AND s.record_id=e.record_id AND s.time=e.sample_time AND s.edge_retention_generation=e.generation
	 WHERE s.time>=(SELECT first_at FROM bounds) AND s.time<=(SELECT last_at FROM bounds)
	) UPDATE public.uns_collection_storage_window_page p SET retention_recovered_at=statement_timestamp()
	 FROM jsonb_to_recordset(?::jsonb) AS k("windowId" bigint,"offset" integer,"batchId" text)
	 WHERE p.window_id=k."windowId" AND p.offset_index=k."offset" AND p.batch_id=k."batchId"::uuid
	 AND p.retention_recovered_at IS NULL AND NOT EXISTS(SELECT 1 FROM live l WHERE l.batch_id=k."batchId")`, string(memberJSON), string(keyJSON))
		if result.Error != nil {
			return result.Error
		}
		retired = int(result.RowsAffected)
		return nil
	})
	if err != nil {
		return after, 0, err
	}
	return next, retired, validationErr
}

// RecoverEdgeSampleWindowRetention is a bounded LOCAL background operation.
// The trusted ACK and frozen page are already durable; no network call or
// upload-hot-path work is needed. A missing/changed local generation never
// receives cleanup permission, and failed members never acquire a proof.
func RecoverEdgeSampleWindowRetention(ctx context.Context, maxPages int) (int, error) {
	if maxPages < 1 || maxPages > EdgeSampleWindowRetentionRecoveryLimit {
		return 0, ErrInvalidArgument
	}
	processed := 0
	for processed < maxPages {
		completed := 0
		var validationErr error
		err := GetUnsConn(ctx).WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := edgeSampleRetentionTimeouts(tx); err != nil {
				return err
			}
			var pages []retentionWindowPage
			// Bound identities before fetching bodies, so a group of large pages
			// cannot multiply the old single-page memory budget. The first page
			// always progresses under its existing independent wire bound.
			if err := tx.Raw(`WITH candidates AS MATERIALIZED (
 SELECT p.window_id,p.offset_index,p.sample_count,
  octet_length(p.payload::text)+octet_length(w.payload::text)+COALESCE(octet_length(p.result::text),0) AS bytes
 FROM public.uns_collection_storage_window_page p JOIN public.uns_collection_storage_window w ON w.id=p.window_id
 WHERE p.retention_recovered_at IS NULL AND p.status IN ('done','rejected')
 ORDER BY p.window_id,p.offset_index LIMIT ? FOR UPDATE OF p SKIP LOCKED
), sized AS MATERIALIZED (
 SELECT c.*,row_number() OVER(ORDER BY window_id,offset_index) AS position,
  sum(sample_count) OVER(ORDER BY window_id,offset_index) AS total_members,
  sum(bytes) OVER(ORDER BY window_id,offset_index) AS total_bytes FROM candidates c
)
SELECT p.window_id,w.collection_id,p.offset_index,p.batch_id,p.sample_count,p.payload,p.status,
 w.payload AS intent,p.result,p.confirmed_at
 FROM sized c JOIN public.uns_collection_storage_window_page p USING(window_id,offset_index)
 JOIN public.uns_collection_storage_window w ON w.id=p.window_id
 WHERE c.position=1 OR (c.total_members<=? AND c.total_bytes<=?)
 ORDER BY p.window_id,p.offset_index`, maxPages-processed, MaxCollectionStorageSampleBatch, edgeSampleWindowRecoveryBytes).Scan(&pages).Error; err != nil {
				return err
			}
			if len(pages) == 0 {
				return nil
			}
			proofs := make([]retentionWindowRecoveryProof, 0)
			type pageKey struct {
				WindowID int64  `json:"windowId"`
				Offset   int    `json:"offset"`
				BatchID  string `json:"batchId"`
			}
			keys := make([]pageKey, 0, len(pages))
			for _, page := range pages {
				members, intent, err := retentionWindowProofs(page)
				if err != nil {
					// Earlier pages used to commit in their own transactions. Keep
					// that validated prefix when a later durable manifest is bad.
					validationErr = err
					break
				}
				for _, member := range members {
					proofs = append(proofs, retentionWindowRecoveryProof{retentionWindowProof: member, CollectionID: page.CollectionID, SourceBinding: intent.SourceBinding, ConfirmedAt: page.ConfirmedAt})
				}
				keys = append(keys, pageKey{page.WindowID, page.OffsetIndex, page.BatchID})
			}
			if len(keys) == 0 {
				return validationErr
			}
			if len(proofs) > 0 {
				payload, err := json.Marshal(proofs)
				if err != nil {
					return err
				}
				if err := tx.Exec(`WITH expected AS MATERIALIZED (
	 SELECT "eventId" AS event_id,"collectionId" AS collection_id,"recordId" AS record_id,
  TIMESTAMPTZ 'epoch'+time*interval '1 millisecond' AS sample_time,
	  generation::xid8 AS generation,quality,sample,"sourceBinding" AS source_binding,"confirmedAt" AS confirmed_at
	 FROM jsonb_to_recordset(?::jsonb)
	 AS e("eventId" text,"collectionId" text,"recordId" text,time bigint,generation text,quality text,sample jsonb,"sourceBinding" text,"confirmedAt" timestamptz)
), bounds AS (SELECT min(sample_time) AS first_at,max(sample_time) AS last_at FROM expected)
 INSERT INTO public.uns_edge_sample_retention_delivery
 (event_id,collection_id,record_id,sample_time,generation,digest,admitted_at,confirmed_at)
 SELECT e.event_id,s.collection_id,s.record_id,s.time,s.edge_retention_generation,
	  public.edge_sample_retention_digest(e.sample,e.quality),s.received_at,COALESCE(e.confirmed_at,statement_timestamp())
	 FROM expected e JOIN public.uns_sample s ON s.collection_id=e.collection_id AND s.record_id=e.record_id AND s.time=e.sample_time
  AND s.edge_retention_generation=e.generation
 WHERE s.time>=(SELECT first_at FROM bounds) AND s.time<=(SELECT last_at FROM bounds)
  AND s.data=e.sample AND s.quality=e.quality
	  AND (e.source_binding='' OR s.edge_storage_binding_id::text=e.source_binding)
	 ON CONFLICT(event_id) DO NOTHING`, string(payload)).Error; err != nil {
					return err
				}
			}
			keyJSON, err := json.Marshal(keys)
			if err != nil {
				return err
			}
			result := tx.Exec(`UPDATE public.uns_collection_storage_window_page p SET retention_recovered_at=statement_timestamp()
 FROM jsonb_to_recordset(?::jsonb) AS k("windowId" bigint,"offset" integer,"batchId" text)
 WHERE p.window_id=k."windowId" AND p.offset_index=k."offset" AND p.batch_id=k."batchId"::uuid
 AND p.retention_recovered_at IS NULL`, string(keyJSON))
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != int64(len(keys)) {
				return ErrConflict
			}
			completed = len(keys)
			return nil
		})
		if err != nil {
			return processed, err
		}
		processed += completed
		if validationErr != nil {
			return processed, validationErr
		}
		if completed == 0 {
			break
		}
	}
	return processed, nil
}
