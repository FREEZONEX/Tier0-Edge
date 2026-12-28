package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"backend/internal/streamexec"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// ErrStorageBackfillBusy reports that the metadata gate is currently owned by a
// mutation. Workers retry promptly without treating the contention as idle.
var ErrStorageBackfillBusy = errors.New("collection storage backfill metadata gate busy")

const (
	// Replay yields its binding and Record locks after each independently bounded
	// page. The per-item bound remains separate from the larger page budget.
	MaxCollectionSampleBackfillRows      = 4096
	MaxCollectionSampleBackfillBytes     = 8 * 1024 * 1024
	maxCollectionSampleBackfillItemBytes = 2 * 1024 * 1024
)

// CheckCollectionSampleAdmission does not wait for the queue's global budget or
// accounting locks. Busy admission uses the same durable recovery as a full queue.
// Other failures remain database failures and must abort the caller's transaction.
func CheckCollectionSampleAdmission(tx *gorm.DB, payloads []json.RawMessage) error {
	var budget FleetQueueBudget
	err := tx.Raw(`SELECT * FROM public.uns_storage_queue_budget WHERE budget_id='collection-storage' FOR UPDATE SKIP LOCKED`).Scan(&budget).Error
	if err != nil {
		return err
	}
	if budget.BudgetID == "" {
		var exists bool
		if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM public.uns_storage_queue_budget WHERE budget_id='collection-storage')`).Scan(&exists).Error; err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("Collection storage queue budget is missing")
		}
		return ErrFleetQueueFull
	}
	var row struct {
		Singleton bool
		FleetQueueUsage
	}
	if err := tx.Raw(`SELECT * FROM public.uns_collection_storage_outbox_usage WHERE singleton FOR UPDATE SKIP LOCKED`).Scan(&row).Error; err != nil {
		return err
	}
	if !row.Singleton {
		var exists bool
		if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM public.uns_collection_storage_outbox_usage WHERE singleton)`).Scan(&exists).Error; err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("Collection storage queue usage row is missing")
		}
		return ErrFleetQueueFull
	}
	raw, err := json.Marshal(payloads)
	if err != nil {
		return err
	}
	var size int64
	if err := tx.Raw(`SELECT COALESCE(sum(octet_length(value::text)),0) FROM jsonb_array_elements(?::jsonb)`, string(raw)).Scan(&size).Error; err != nil {
		return err
	}
	return WindowStorageHeadroom(tx, FleetQueueUsage{
		Events: int64(len(payloads)),
		Bytes:  size + int64(len(payloads))*fleetQueueRowAllowance,
	})
}

// MarkCollectionSampleBackfill is only called for freshly inserted pure Samples
// with a validated local-and-center mapping, inside their original transaction.
func MarkCollectionSampleBackfill(tx *gorm.DB, policy CollectionStoragePolicy, keys any) error {
	if policy.Mode != "both" || policy.CenterID == "" || policy.TargetCollectionID == "" {
		return ErrStorageDefinitionPending
	}
	raw, err := json.Marshal(policy)
	if err != nil {
		return err
	}
	id := uuid.NewSHA1(uuid.NameSpaceOID, append([]byte("collection-sample-binding/"), raw...)).String()
	return markCollectionSampleBackfill(tx, policy.CollectionID, id, raw, keys)
}

// MarkCollectorSampleBackfill accepts fresh Sample identities before the
// center definition is available. The connection epoch identifies this
// binding throughout mapping discovery and subsequent upload.
func MarkCollectorSampleBackfill(tx *gorm.DB, policy CollectionStoragePolicy, keys any) error {
	id, raw, err := collectorSampleBinding(policy)
	if err != nil {
		return err
	}
	return markCollectionSampleBackfill(tx, policy.CollectionID, id, raw, keys)
}

func collectorSampleBinding(policy CollectionStoragePolicy) (string, []byte, error) {
	if policy.Mode != "both" || policy.CenterID == "" || policy.CollectionID == "" {
		return "", nil, ErrStorageDefinitionPending
	}
	raw, err := json.Marshal(policy)
	if err != nil {
		return "", nil, err
	}
	epoch := policy
	epoch.TargetCollectionID = ""
	epoch.UpdatedAt = 0
	identity, err := json.Marshal(epoch)
	if err != nil {
		return "", nil, err
	}
	id := uuid.NewSHA1(uuid.NameSpaceOID, append([]byte("collector-sample-binding/"), identity...)).String()
	return id, raw, nil
}

func InsertCollectorSamplesWithBackfill(tx *gorm.DB, policy CollectionStoragePolicy, samples []UnsSample) (map[SampleKey]bool, error) {
	if tx == nil || tx.Statement == nil {
		return nil, ErrInvalidArgument
	}
	if _, ok := tx.Statement.ConnPool.(gorm.TxCommitter); !ok {
		return nil, ErrInvalidArgument
	}
	id, raw, err := collectorSampleBinding(policy)
	if err != nil {
		return nil, err
	}
	if len(samples) == 0 {
		return nil, nil
	}
	for _, sample := range samples {
		if sample.CollectionID != policy.CollectionID {
			return nil, ErrInvalidArgument
		}
	}
	if err := ensureSampleBackfillBinding(tx, id, raw); err != nil {
		return nil, err
	}
	started := time.Now()
	insertedRows, handled, err := insertCollectorSampleBatch(tx, samples, id)
	var inserted map[SampleKey]bool
	if !handled && err == nil {
		inserted, err = insertSamplesWithStorageBindingFallback(tx, samples, id)
	}
	streamexec.ObservePhase(tx.Statement.Context, "collector-fleet-sample-copy", started, len(samples))
	if err != nil {
		return nil, err
	}
	if handled {
		expected := len(insertedRows)
		started = time.Now()
		err = StageCollectorSampleBackfillBatch(tx, id, policy.CollectionID, insertedRows)
		streamexec.ObservePhase(tx.Statement.Context, "collector-fleet-backfill-insert", started, expected)
		if err != nil {
			return nil, err
		}
		if expected == len(samples) {
			return nil, nil
		}
		keys := make(map[SampleKey]bool, expected)
		for _, row := range insertedRows {
			keys[SampleKey{policy.CollectionID, row.RecordID, row.Millis}] = true
		}
		return keys, nil
	}
	type sampleIdentity struct {
		RecordID string `json:"recordId"`
		Time     int64  `json:"time"`
	}
	identities := make([]sampleIdentity, 0, len(samples))
	seen := make(map[SampleKey]bool, len(samples))
	var firstMillis, lastMillis int64
	for _, sample := range samples {
		key := sample.Key()
		if seen[key] || inserted != nil && !inserted[key] {
			continue
		}
		seen[key] = true
		if len(identities) == 0 {
			firstMillis, lastMillis = key.Millis, key.Millis
		} else {
			firstMillis, lastMillis = min(firstMillis, key.Millis), max(lastMillis, key.Millis)
		}
		identities = append(identities, sampleIdentity{RecordID: sample.RecordID, Time: key.Millis})
	}
	if len(identities) == 0 {
		return inserted, nil
	}
	input, err := json.Marshal(identities)
	if err != nil {
		return nil, err
	}
	var result struct{ Expected, Matched int64 }
	started = time.Now()
	err = tx.Raw(`WITH keys AS MATERIALIZED (
		SELECT DISTINCT "recordId","time" FROM jsonb_to_recordset(?::jsonb) AS k("recordId" text,"time" bigint)
	), matched AS MATERIALIZED (
		SELECT s.edge_storage_binding_id,s.collection_id,s.record_id,s.time,s.edge_retention_generation
		FROM public.uns_sample s JOIN keys k ON s.record_id=k."recordId"
		 AND s.time=TIMESTAMPTZ 'epoch'+k."time"*interval '1 millisecond'
		WHERE s.collection_id=? AND s.edge_storage_binding_id=?::uuid
		 AND s.time>=? AND s.time<=? AND s.edge_retention_generation=pg_current_xact_id()
	), written AS (
		INSERT INTO public.uns_collection_storage_sample_backfill
         (binding_id,collection_id,record_id,sample_time,generation,release_at_ms,upload_policy_revision)
        SELECT edge_storage_binding_id,collection_id,record_id,time,edge_retention_generation,release_at_ms,upload_policy_revision
        FROM matched CROSS JOIN (`+collectionStorageAdmissionSQL+`) admission
		ON CONFLICT DO NOTHING RETURNING 1
	) SELECT (SELECT count(*) FROM keys) AS expected,(SELECT count(*) FROM matched) AS matched,
	 (SELECT count(*) FROM written) AS written`, string(input), policy.CollectionID, id, time.UnixMilli(firstMillis), time.UnixMilli(lastMillis), defaultStorageUploadIntervalMS).Scan(&result).Error
	streamexec.ObservePhase(tx.Statement.Context, "collector-fleet-backfill-insert", started, len(identities))
	if err != nil {
		return nil, err
	}
	if result.Expected != int64(len(identities)) || result.Matched != result.Expected {
		return nil, ErrConflict
	}
	return inserted, nil
}

func ensureSampleBackfillBinding(tx *gorm.DB, id string, policy []byte) error {
	started := time.Now()
	created := tx.Exec(`INSERT INTO public.uns_collection_storage_sample_binding(id,policy)
		SELECT ?::uuid,?::jsonb WHERE NOT EXISTS (
			SELECT 1 FROM public.uns_collection_storage_sample_binding WHERE id=?::uuid
		) ON CONFLICT DO NOTHING`, id, string(policy), id)
	streamexec.ObservePhase(tx.Statement.Context, "collector-fleet-binding", started, 1)
	return created.Error
}

func markCollectionSampleBackfill(tx *gorm.DB, collectionID, id string, policy []byte, keys any) error {
	if err := ensureSampleBackfillBinding(tx, id, policy); err != nil {
		return err
	}
	input, err := json.Marshal(keys)
	if err != nil {
		return err
	}
	var result struct {
		Expected int64
		Marked   int64
		Written  int64
	}
	started := time.Now()
	err = tx.Raw(`WITH keys AS MATERIALIZED (
		SELECT DISTINCT "recordId","time" FROM jsonb_to_recordset(?::jsonb) AS k("recordId" text,"time" bigint)
	), marked AS (
		UPDATE public.uns_sample s SET edge_storage_binding_id=?::uuid FROM keys k
		WHERE s.collection_id=? AND s.record_id=k."recordId"
		 AND s.time=TIMESTAMPTZ 'epoch'+k."time"*interval '1 millisecond'
		 AND s.edge_retention_generation=pg_current_xact_id()
		 AND (s.edge_storage_binding_id IS NULL OR s.edge_storage_binding_id=?::uuid)
		RETURNING s.edge_storage_binding_id,s.collection_id,s.record_id,s.time,s.edge_retention_generation
	), written AS (
		INSERT INTO public.uns_collection_storage_sample_backfill
         (binding_id,collection_id,record_id,sample_time,generation,release_at_ms,upload_policy_revision)
        SELECT edge_storage_binding_id,collection_id,record_id,time,edge_retention_generation,release_at_ms,upload_policy_revision
        FROM marked CROSS JOIN (`+collectionStorageAdmissionSQL+`) admission
		ON CONFLICT DO NOTHING RETURNING 1
	) SELECT (SELECT count(*) FROM keys) AS expected,(SELECT count(*) FROM marked) AS marked,
	 (SELECT count(*) FROM written) AS written`, string(input), id, collectionID, id, defaultStorageUploadIntervalMS).Scan(&result).Error
	streamexec.ObservePhase(tx.Statement.Context, "collector-fleet-mark-samples", started, int(result.Expected))
	if err != nil {
		return err
	}
	// Every marked row was inserted or collided with the exact same durable
	// primary key. A missing/wrong-generation source must never look accepted.
	if result.Expected == 0 || result.Expected != result.Marked {
		return ErrConflict
	}
	return nil
}

type CollectionSampleBackfillBinding struct {
	ID         string
	Policy     json.RawMessage
	HasMarkers bool
	HasBatches bool
}

// ClaimCollectionSampleBackfill rotates bindings, including unavailable ones.
// Holding a binding row coordinates workers, never the Sample writer.
func ClaimCollectionSampleBackfill(tx *gorm.DB) (CollectionSampleBackfillBinding, error) {
	var binding CollectionSampleBackfillBinding
	err := tx.Raw(`SELECT id,policy FROM public.uns_collection_storage_sample_binding b
		WHERE EXISTS (SELECT 1 FROM public.uns_collection_storage_sample_backfill k WHERE k.binding_id=b.id AND k.status='pending')
		ORDER BY last_scan_at,id LIMIT 1 FOR NO KEY UPDATE OF b SKIP LOCKED`).Scan(&binding).Error
	if err != nil || binding.ID == "" {
		return binding, err
	}
	err = tx.Exec(`UPDATE public.uns_collection_storage_sample_binding SET last_scan_at=clock_timestamp() WHERE id=?::uuid`, binding.ID).Error
	return binding, err
}

type CollectionSampleBackfillRow struct {
	RecordID   string          `json:"recordId"`
	Time       time.Time       `json:"-"`
	Data       json.RawMessage `json:"-"`
	Quality    string          `json:"quality,omitempty"`
	Registered bool            `json:"-"`
}

type CollectionSampleReplayKey struct {
	RecordID string `json:"recordId"`
	Time     int64  `json:"time"`
	EventID  string `json:"eventId"`
}

func StoredCollectionSamples(tx *gorm.DB, collection string, keys any) ([]CollectionSampleBackfillRow, error) {
	var rows []CollectionSampleBackfillRow
	raw, err := json.Marshal(keys)
	if err != nil {
		return nil, err
	}
	err = tx.Raw(`SELECT s.record_id,s.time,s.data,s.quality,
		((s.edge_storage_binding_id IS NOT NULL AND EXISTS (
		   SELECT 1 FROM public.uns_collection_storage_sample_backfill b
		    WHERE b.binding_id=s.edge_storage_binding_id AND b.collection_id=s.collection_id
		      AND b.record_id=s.record_id AND b.sample_time=s.time AND b.generation=s.edge_retention_generation))
		 OR EXISTS(SELECT 1 FROM public.uns_collection_storage_sample_backfill_batch b
		   WHERE b.binding_id=s.edge_storage_binding_id AND b.collection_id=s.collection_id
		     AND b.generation=s.edge_retention_generation
		     AND b.identities @> jsonb_build_array(jsonb_build_object('recordId',k."recordId",'time',k."time")))
		 OR EXISTS(SELECT 1 FROM public.uns_collection_storage_outbox o WHERE o.event_id=k."eventId")
		 OR EXISTS(SELECT 1 FROM public.uns_edge_sample_retention_delivery d WHERE d.event_id=k."eventId")
		 OR EXISTS(SELECT 1 FROM public.uns_collection_storage_window w WHERE w.collection_id=s.collection_id
		   AND (w.status='pending' OR EXISTS(SELECT 1 FROM public.uns_collection_storage_window_page p WHERE p.window_id=w.id))
		   AND w.payload->'samples' @> jsonb_build_array(jsonb_build_object('recordId',k."recordId",'time',k."time")))) AS registered
		FROM public.uns_sample s
		JOIN jsonb_to_recordset(?::jsonb) AS k("recordId" text,"time" bigint,"eventId" text)
		 ON s.record_id=k."recordId" AND s.time=TIMESTAMPTZ 'epoch'+k."time"*interval '1 millisecond'
		WHERE s.collection_id=?`, string(raw), collection).Scan(&rows).Error
	return rows, err
}

// BindStoredEdgeSampleRetentionDeliveries is for durable intents which read a
// previously committed Sample. The exact payload and optional original write
// generation must match before a worker can associate a cleanup receipt.
func BindStoredEdgeSampleRetentionDeliveries(ctx context.Context, tx *gorm.DB, eventIDs []string, generation string) error {
	if len(eventIDs) == 0 || generation == "" {
		return nil
	}
	return recordStoredSampleRetention(ctx, tx, eventIDs, generation, "")
}

// Expand the bounded identities once and drive an indexed lookup per identity.
// A generic plan for IN (SELECT jsonb_array_elements_text(...)) can rescan the
// entire JSON set for each retention row as the replay page grows.
const storedSampleRetentionCandidates = `WITH requested AS MATERIALIZED (
		SELECT jsonb_array_elements_text(?::jsonb) AS event_id
	), candidates AS MATERIALIZED (
		SELECT o.event_id,s.collection_id,s.record_id,s.time AS sample_time,s.edge_retention_generation AS generation,
		 public.edge_sample_retention_digest(s.data,s.quality) AS digest,s.received_at,
		 public.edge_sample_retention_digest(o.payload #> '{value,sample}',COALESCE(o.payload #>> '{value,quality}','')) AS payload_digest
		FROM requested r CROSS JOIN LATERAL (
		 SELECT event_id,payload FROM public.uns_collection_storage_outbox
		 WHERE event_id=r.event_id AND event_type='collection.storage.deliver' AND payload #>> '{policy,mode}'='both'
		 LIMIT 1
		) o JOIN public.uns_sample s
		 ON s.collection_id=o.payload #>> '{policy,collectionId}' AND s.record_id=o.payload #>> '{value,recordId}'
		 AND s.time=TIMESTAMPTZ 'epoch'+((o.payload #>> '{value,time}')::bigint*interval '1 millisecond')
		WHERE s.edge_retention_generation IS NOT NULL
		 AND (?='' OR s.edge_retention_generation::text=?)
		 AND (?='' OR s.edge_storage_binding_id::text=?)
	)`

const insertStoredSampleRetention = `
	INSERT INTO public.uns_edge_sample_retention_delivery
		(event_id,collection_id,record_id,sample_time,generation,digest,admitted_at)
		SELECT event_id,collection_id,record_id,sample_time,generation,digest,received_at
		FROM candidates WHERE payload_digest=digest
		ON CONFLICT (event_id) DO NOTHING`

func recordStoredSampleRetention(ctx context.Context, tx *gorm.DB, ids []string, generation, binding string) error {
	return tx.WithContext(ctx).Exec(storedSampleRetentionCandidates+insertStoredSampleRetention,
		outboxEventIDsJSON(ids), generation, generation, binding, binding).Error
}

type CollectionSampleBackfillKey struct {
	CollectionID string    `json:"collectionId"`
	RecordID     string    `json:"recordId"`
	Time         time.Time `json:"time"`
	Generation   string    `json:"generation"`
}

type CollectionSampleBackfillPage struct {
	Rows []CollectionSampleBackfillRow
	Keys []CollectionSampleBackfillKey
}

func CollectionSampleBackfillRows(tx *gorm.DB, bindingID string, limit int) (CollectionSampleBackfillPage, error) {
	var result CollectionSampleBackfillPage
	if limit <= 0 || limit > MaxCollectionSampleBackfillRows {
		return result, ErrInvalidArgument
	}
	var rows []struct {
		CollectionSampleBackfillRow
		CollectionID string
		Generation   string
	}
	// Look up payloads only for the selected page. The allowance covers the wire
	// envelope; the caller rotates inspected markers that were not transferred.
	err := tx.Raw(`WITH cutoff AS MATERIALIZED (
		SELECT (SELECT min(registered_at) FROM public.uns_collection_storage_sample_backfill
		 WHERE binding_id=?::uuid AND status='pending') AS marker_at,
		 (SELECT min(registered_at) FROM public.uns_collection_storage_sample_backfill_batch
		 WHERE binding_id=?::uuid AND status='pending') AS batch_at
	), candidates AS MATERIALIZED (
		SELECT k.* FROM public.uns_collection_storage_sample_backfill k CROSS JOIN cutoff c
		WHERE k.binding_id=?::uuid AND k.status='pending'
		AND (c.batch_at IS NULL OR c.marker_at>c.batch_at OR k.registered_at<=c.batch_at)
		AND NOT EXISTS (SELECT 1 FROM public.uns_collection_storage_sample_backfill_batch b
		 WHERE b.collection_id=k.collection_id AND b.status='pending' AND b.registered_at<k.registered_at
		 AND (b.record_hashes IS NULL OR b.record_hashes @> ARRAY[k.record_hash])
		 AND b.identities @> jsonb_build_array(jsonb_build_object('recordId',k.record_id)))
		ORDER BY k.last_scan_at,k.sample_time,k.collection_id,k.record_id LIMIT ? FOR UPDATE OF k SKIP LOCKED
	), page AS MATERIALIZED (
        -- Never delay a due marker by merging it into a later policy window.
        SELECT * FROM candidates WHERE release_at_ms=(SELECT release_at_ms FROM candidates
            ORDER BY last_scan_at,sample_time,collection_id,record_id LIMIT 1)
    ), observed AS MATERIALIZED (
        SELECT k.*,s.data,s.quality,s.record_id IS NOT NULL AS present,octet_length(s.data::text)+2048 AS bytes
		FROM page k LEFT JOIN public.uns_sample s
		 ON s.collection_id=k.collection_id AND s.record_id=k.record_id AND s.time=k.sample_time
		 AND s.edge_retention_generation=k.generation AND s.edge_storage_binding_id=k.binding_id
	), classified AS (
		UPDATE public.uns_collection_storage_sample_backfill k SET last_scan_at=clock_timestamp(),
		 status=CASE WHEN NOT o.present THEN 'missing' WHEN o.bytes>? THEN 'oversized' ELSE 'pending' END,
		 last_error=CASE WHEN NOT o.present THEN 'SOURCE_SAMPLE_MISSING' WHEN o.bytes>? THEN 'SOURCE_SAMPLE_EXCEEDS_REPLAY_LIMIT' ELSE '' END
		FROM observed o WHERE k.binding_id=o.binding_id AND k.collection_id=o.collection_id
		 AND k.record_id=o.record_id AND k.sample_time=o.sample_time AND k.generation=o.generation
		 AND (NOT o.present OR o.bytes>?)
	), sized AS MATERIALIZED (
		SELECT o.*,sum(CASE WHEN o.bytes<=? THEN o.bytes ELSE 0 END) OVER (ORDER BY o.last_scan_at,o.sample_time,o.collection_id,o.record_id) AS total_bytes
		FROM observed o
	), selected AS MATERIALIZED (
		SELECT k.*,k.present AND k.bytes<=? AND k.total_bytes<=? AS accepted
		FROM sized k
	)
	SELECT k.collection_id,k.record_id,k.sample_time AS time,k.generation::text,
		CASE WHEN k.accepted THEN k.data ELSE NULL END AS data,
		CASE WHEN k.accepted THEN k.quality ELSE NULL END AS quality
	FROM selected k
	ORDER BY k.last_scan_at,k.sample_time,k.collection_id,k.record_id`, bindingID, bindingID, bindingID, limit,
		maxCollectionSampleBackfillItemBytes,
		maxCollectionSampleBackfillItemBytes, maxCollectionSampleBackfillItemBytes,
		maxCollectionSampleBackfillItemBytes, maxCollectionSampleBackfillItemBytes,
		MaxCollectionSampleBackfillBytes).Scan(&rows).Error
	if err != nil {
		return result, err
	}
	result.Keys = make([]CollectionSampleBackfillKey, 0, len(rows))
	result.Rows = make([]CollectionSampleBackfillRow, 0, len(rows))
	for _, row := range rows {
		result.Keys = append(result.Keys, CollectionSampleBackfillKey{
			CollectionID: row.CollectionID, RecordID: row.RecordID, Time: row.Time, Generation: row.Generation,
		})
		if len(row.Data) > 0 {
			result.Rows = append(result.Rows, row.CollectionSampleBackfillRow)
		}
	}
	return result, nil
}

// RotateCollectionSampleBackfill only writes markers which did not hand their
// exact original generation to outbox. This includes byte-limited suffixes and
// busy parents, so they yield to the next page just as before.
func RotateCollectionSampleBackfill(tx *gorm.DB, bindingID string, keys []CollectionSampleBackfillKey) (int, error) {
	if len(keys) == 0 {
		return 0, nil
	}
	input, err := json.Marshal(keys)
	if err != nil {
		return 0, err
	}
	result := tx.Exec(`UPDATE public.uns_collection_storage_sample_backfill k SET last_scan_at=clock_timestamp()
		FROM jsonb_to_recordset(?::jsonb) AS v("collectionId" text,"recordId" text,"time" timestamptz,"generation" text)
		WHERE k.binding_id=?::uuid AND k.status='pending' AND k.collection_id=v."collectionId"
		 AND k.record_id=v."recordId" AND k.sample_time=v."time" AND k.generation=v."generation"::xid8`, string(input), bindingID)
	return int(result.RowsAffected), result.Error
}

// Preserve the original key and generation for values which cannot fit the
// existing delivery protocol after JSONB normalization. They are not ACKed,
// and must not repeatedly roll back the healthy members of a replay page.
func MarkCollectionSampleBackfillOversized(tx *gorm.DB, bindingID string, rows []CollectionSampleBackfillRow) error {
	if len(rows) == 0 {
		return nil
	}
	keys := make([]CollectionSampleReplayKey, 0, len(rows))
	for _, row := range rows {
		keys = append(keys, CollectionSampleReplayKey{RecordID: row.RecordID, Time: row.Time.UnixMilli()})
	}
	input, err := json.Marshal(keys)
	if err != nil {
		return err
	}
	result := tx.Exec(`UPDATE public.uns_collection_storage_sample_backfill k
		SET status='oversized',last_error='SOURCE_SAMPLE_EXCEEDS_REPLAY_LIMIT'
		FROM jsonb_to_recordset(?::jsonb) AS v("recordId" text,"time" bigint),public.uns_sample s
		WHERE k.binding_id=?::uuid AND k.status='pending' AND k.record_id=v."recordId"
		 AND k.sample_time=TIMESTAMPTZ 'epoch'+v."time"*interval '1 millisecond'
		 AND s.collection_id=k.collection_id AND s.record_id=k.record_id AND s.time=k.sample_time
		 AND s.edge_storage_binding_id=k.binding_id AND s.edge_retention_generation=k.generation`, string(input), bindingID)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != int64(len(rows)) {
		return ErrConflict
	}
	return nil
}

// CompleteCollectionSampleBackfill binds receipt evidence to the original row
// generation, not this worker transaction. The caller already holds Record locks.
func CompleteCollectionSampleBackfill(ctx context.Context, tx *gorm.DB, bindingID, collection string, eventIDs []string, first, last time.Time) (int, error) {
	if len(eventIDs) == 0 {
		return 0, nil
	}
	started := time.Now()
	err := recordStoredSampleRetention(ctx, tx, eventIDs, "", bindingID)
	streamexec.ObservePhase(ctx, "collection-backfill-ledger", started, len(eventIDs))
	if err != nil {
		return 0, err
	}
	// Time bounds prune unrelated chunks. The durable marker protects its Sample
	// until the corresponding outbox and exact source-generation proof exist.
	var cleared int
	err = tx.WithContext(ctx).Raw(`WITH requested AS MATERIALIZED (
		SELECT jsonb_array_elements_text(?::jsonb) AS event_id
	), expected AS MATERIALIZED (
		SELECT d.record_id,d.sample_time,d.generation,d.digest
		FROM requested r CROSS JOIN LATERAL (
		 SELECT record_id,sample_time,generation,digest FROM public.uns_edge_sample_retention_delivery
		 WHERE event_id=r.event_id AND collection_id=? AND sample_time BETWEEN ? AND ?
		 LIMIT 1
		) d
	), verified AS MATERIALIZED (
		SELECT e.record_id,e.sample_time,e.generation FROM expected e CROSS JOIN LATERAL (
		 SELECT s.edge_retention_generation,s.data,s.quality FROM public.uns_sample s
		 WHERE s.edge_storage_binding_id=?::uuid AND s.collection_id=? AND s.time BETWEEN ? AND ?
		   AND s.record_id=e.record_id AND s.time=e.sample_time
		 LIMIT 1
		) s WHERE s.edge_retention_generation=e.generation
		 AND public.edge_sample_retention_digest(s.data,s.quality)=e.digest
	), removed AS (
		DELETE FROM public.uns_collection_storage_sample_backfill k USING verified v
		WHERE k.binding_id=?::uuid AND k.collection_id=? AND k.record_id=v.record_id
		  AND k.sample_time=v.sample_time AND k.generation=v.generation
		RETURNING 1
	) SELECT count(*) FROM removed`, outboxEventIDsJSON(eventIDs), collection, first, last,
		bindingID, collection, first, last, bindingID, collection).Scan(&cleared).Error
	return cleared, err
}

// TryLockCollectionSampleBackfillRecords follows the ordinary Record lock order,
// skipping busy parents so replay cannot deadlock or block live Sample ingestion.
func TryLockCollectionSampleBackfillRecords(tx *gorm.DB, collection string, rows []CollectionSampleBackfillRow) ([]CollectionSampleBackfillRow, error) {
	input, err := json.Marshal(rows)
	if err != nil {
		return nil, err
	}
	var records []string
	err = tx.Raw(`WITH identities AS MATERIALIZED (
		SELECT DISTINCT hashtextextended(?||'/'||"recordId",814206109) AS key,"recordId" AS record_id
		FROM jsonb_to_recordset(?::jsonb) AS k("recordId" text)
	), locks AS MATERIALIZED (
		SELECT key,record_id,pg_try_advisory_xact_lock(key) AS acquired FROM identities ORDER BY key
	) SELECT record_id FROM locks WHERE acquired`, collection, string(input)).Scan(&records).Error
	if err != nil {
		return nil, err
	}
	locked := make(map[string]bool, len(records))
	for _, record := range records {
		locked[record] = true
	}
	result := rows[:0]
	for _, row := range rows {
		if locked[row.RecordID] {
			result = append(result, row)
		}
	}
	return result, nil
}
