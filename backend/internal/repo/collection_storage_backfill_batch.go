package repo

import (
	"context"
	"encoding/json"
	"sync/atomic"

	"gorm.io/gorm"
)

type CollectorSampleBatchInserted struct {
	RecordID   string `json:"recordId"`
	Millis     int64  `json:"time"`
	BindingID  string `json:"bindingId"`
	Generation string `json:"generation"`
}

func StageCollectorSampleBackfillBatch(tx *gorm.DB, bindingID, collectionID string, rows []CollectorSampleBatchInserted) error {
	if tx == nil || tx.Statement == nil || bindingID == "" || collectionID == "" || len(rows) > MaxProgramSourceSampleBatch {
		return ErrInvalidArgument
	}
	if _, ok := tx.Statement.ConnPool.(gorm.TxCommitter); !ok {
		return ErrInvalidArgument
	}
	if rows == nil {
		rows = []CollectorSampleBatchInserted{}
	}
	payload, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	expected := len(rows)
	var result struct {
		Returned int64
		Valid    int64
		Written  int64
	}
	err = tx.Raw(`WITH expected AS MATERIALIZED (
		SELECT * FROM jsonb_to_recordset(?::jsonb) AS k("recordId" text,"time" bigint,"bindingId" uuid,"generation" xid8)
	), valid AS MATERIALIZED (
		SELECT * FROM expected
		WHERE "bindingId"=?::uuid AND generation=pg_current_xact_id()
		AND EXISTS (SELECT 1 FROM public.uns_collection_storage_sample_binding b
		            WHERE b.id=?::uuid AND b.policy->>'collectionId'=?)
	), written AS (
		INSERT INTO public.uns_collection_storage_sample_backfill_batch(binding_id,collection_id,generation,identities,release_at_ms,upload_policy_revision)
		SELECT ?::uuid,?,pg_current_xact_id(),
		 jsonb_agg(jsonb_build_object('recordId',"recordId",'time',"time")
		           ORDER BY "recordId","time"),max(release_at_ms),max(upload_policy_revision)
        FROM valid CROSS JOIN (`+collectionStorageAdmissionSQL+`) admission HAVING count(*)=? AND count(*)>0 RETURNING 1
	) SELECT (SELECT count(*) FROM expected) AS returned,
		(SELECT count(*) FROM valid) AS valid,(SELECT count(*) FROM written) AS written`,
		string(payload), bindingID, bindingID, collectionID, bindingID, collectionID, defaultStorageUploadIntervalMS, expected).Scan(&result).Error
	if err != nil {
		return err
	}
	if result.Returned != int64(expected) || result.Valid != result.Returned ||
		(expected > 0 && result.Written != 1) || (expected == 0 && result.Written != 0) {
		return ErrConflict
	}
	return nil
}

const backfillBatchSelectionHorizon = 32

type CollectionSampleBackfillBatch struct {
	ID           int64
	BindingID    string
	CollectionID string
	Generation   string
	Identities   json.RawMessage
}

func LockCollectionSampleBackfillBatch(tx *gorm.DB, bindingID string) (CollectionSampleBackfillBatch, error) {
	var batch CollectionSampleBackfillBatch
	if tx == nil || tx.Statement == nil || bindingID == "" {
		return batch, ErrInvalidArgument
	}
	if _, ok := tx.Statement.ConnPool.(gorm.TxCommitter); !ok {
		return batch, ErrInvalidArgument
	}
	err := tx.Raw(`WITH earliest AS MATERIALIZED (
		SELECT id FROM public.uns_collection_storage_sample_backfill_batch
		WHERE binding_id=?::uuid AND status='pending' ORDER BY id LIMIT ?
	) SELECT b.id,b.binding_id::text,b.collection_id,b.generation::text,b.identities
		FROM public.uns_collection_storage_sample_backfill_batch b JOIN earliest e ON e.id=b.id
		ORDER BY b.last_scan_at,b.id LIMIT 1 FOR UPDATE OF b SKIP LOCKED`, bindingID, backfillBatchSelectionHorizon).Scan(&batch).Error
	return batch, err
}

func RotateCollectionSampleBackfillBatch(tx *gorm.DB, bindingID string, id int64) error {
	if tx == nil || tx.Statement == nil || bindingID == "" || id <= 0 {
		return ErrInvalidArgument
	}
	if _, ok := tx.Statement.ConnPool.(gorm.TxCommitter); !ok {
		return ErrInvalidArgument
	}
	result := tx.Exec(`UPDATE public.uns_collection_storage_sample_backfill_batch SET last_scan_at=clock_timestamp()
		WHERE id=? AND binding_id=?::uuid AND status='pending'`, id, bindingID)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrConflict
	}
	return nil
}

func ExpandCollectionSampleBackfillBatch(tx *gorm.DB, bindingID string, id int64) error {
	if tx == nil || tx.Statement == nil || bindingID == "" || id <= 0 {
		return ErrInvalidArgument
	}
	if _, ok := tx.Statement.ConnPool.(gorm.TxCommitter); !ok {
		return ErrInvalidArgument
	}
	var removed int64
	err := tx.Raw(`WITH batch AS MATERIALIZED (
		SELECT * FROM public.uns_collection_storage_sample_backfill_batch
		WHERE id=? AND binding_id=?::uuid AND status='pending' FOR UPDATE
	), keys AS MATERIALIZED (
		SELECT b.binding_id,b.collection_id,b.generation,b.release_at_ms,b.upload_policy_revision,b.registered_at,k."recordId" AS record_id,k."time" AS millis
		FROM batch b CROSS JOIN LATERAL jsonb_to_recordset(b.identities) AS k("recordId" text,"time" bigint)
	), valid AS MATERIALIZED (
		SELECT DISTINCT binding_id,collection_id,generation,record_id,millis,release_at_ms,upload_policy_revision,registered_at FROM keys
		WHERE record_id<>'' AND char_length(record_id)<=128 AND millis>0 AND millis<=253402300799999
	), written AS (
		INSERT INTO public.uns_collection_storage_sample_backfill(binding_id,collection_id,record_id,sample_time,generation,release_at_ms,upload_policy_revision,registered_at)
		SELECT binding_id,collection_id,record_id,TIMESTAMPTZ 'epoch'+millis*interval '1 millisecond',generation,release_at_ms,upload_policy_revision,registered_at
		FROM valid WHERE (SELECT count(*) FROM valid)=(SELECT jsonb_array_length(identities) FROM batch)
		ON CONFLICT DO NOTHING RETURNING 1
	), deleted AS (
		DELETE FROM public.uns_collection_storage_sample_backfill_batch b USING batch source
		WHERE b.id=source.id AND (SELECT count(*) FROM valid)=jsonb_array_length(source.identities)
		AND (SELECT count(*) FROM written)>=0 RETURNING 1
	) SELECT count(*) FROM deleted`, id, bindingID).Scan(&removed).Error
	if err != nil {
		return err
	}
	if removed != 1 {
		return ErrConflict
	}
	return nil
}

type CollectionSampleBackfillBatchRow struct {
	CollectionSampleBackfillRow
	Generation string
	Oversized  bool
}

func CollectionSampleBackfillBatchRows(tx *gorm.DB, batch CollectionSampleBackfillBatch) ([]CollectionSampleBackfillBatchRow, error) {
	if tx == nil || tx.Statement == nil || batch.ID <= 0 || batch.BindingID == "" || batch.CollectionID == "" || batch.Generation == "" || len(batch.Identities) == 0 {
		return nil, ErrInvalidArgument
	}
	if _, ok := tx.Statement.ConnPool.(gorm.TxCommitter); !ok {
		return nil, ErrInvalidArgument
	}
	var rows []CollectionSampleBackfillBatchRow
	err := tx.Raw(`WITH batch AS MATERIALIZED (
		SELECT * FROM public.uns_collection_storage_sample_backfill_batch
		WHERE id=? AND binding_id=?::uuid AND collection_id=? AND generation=?::xid8
		AND identities=?::jsonb AND status='pending' FOR UPDATE
	), members AS MATERIALIZED (
		SELECT b.binding_id,b.collection_id,b.generation,x.ordinality,
		 x.value->>'recordId' AS record_id,(x.value->>'time')::bigint AS millis
		FROM batch b CROSS JOIN LATERAL jsonb_array_elements(b.identities) WITH ORDINALITY x(value,ordinality)
	), fetched AS MATERIALIZED (
		SELECT m.*,s.data,s.quality,octet_length(s.data::text) AS bytes
		FROM members m LEFT JOIN LATERAL (
		 SELECT data,quality FROM public.uns_sample s
		 WHERE s.collection_id=m.collection_id AND s.record_id=m.record_id
		 AND s.time=TIMESTAMPTZ 'epoch'+m.millis*interval '1 millisecond'
		 AND s.edge_retention_generation=m.generation AND s.edge_storage_binding_id=m.binding_id LIMIT 1
		) s ON true
	), sized AS MATERIALIZED (
		SELECT f.*,
		 sum(CASE WHEN f.bytes<=? THEN f.bytes ELSE 0 END) OVER (ORDER BY f.ordinality) AS total_bytes
		FROM fetched f
	) SELECT record_id,TIMESTAMPTZ 'epoch'+millis*interval '1 millisecond' AS time,
		generation::text,
		CASE WHEN bytes<=? AND total_bytes<=? THEN data ELSE NULL END AS data,
		COALESCE(quality,'') AS quality,
		COALESCE(bytes>?,false) AS oversized
		FROM sized ORDER BY ordinality`, batch.ID, batch.BindingID, batch.CollectionID, batch.Generation,
		string(batch.Identities), maxCollectionSampleBackfillItemBytes, maxCollectionSampleBackfillItemBytes,
		MaxCollectionSampleBackfillBytes, maxCollectionSampleBackfillItemBytes).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	var identities []json.RawMessage
	if err := json.Unmarshal(batch.Identities, &identities); err != nil || len(identities) == 0 || len(identities) > MaxProgramSourceSampleBatch || len(rows) != len(identities) {
		return nil, ErrConflict
	}
	return rows, nil
}

func TransferCollectionSampleBackfillBatch(tx *gorm.DB, batch CollectionSampleBackfillBatch, windowID, pageID string, intent, payload []byte) error {
	if tx == nil || tx.Statement == nil || batch.ID <= 0 || batch.BindingID == "" || batch.CollectionID == "" || batch.Generation == "" || len(batch.Identities) == 0 || windowID == "" || pageID == "" {
		return ErrInvalidArgument
	}
	if _, ok := tx.Statement.ConnPool.(gorm.TxCommitter); !ok {
		return ErrInvalidArgument
	}
	var identities, samples []json.RawMessage
	var manifest struct {
		Samples []json.RawMessage `json:"samples"`
	}
	if json.Unmarshal(batch.Identities, &identities) != nil || json.Unmarshal(intent, &manifest) != nil || json.Unmarshal(payload, &samples) != nil ||
		len(identities) == 0 || len(identities) > MaxProgramSourceSampleBatch || len(manifest.Samples) != len(identities) || len(samples) != len(identities) {
		return ErrInvalidArgument
	}
	var matched struct{ Rows, UniqueMembers int64 }
	err := tx.Raw(`WITH batch AS MATERIALIZED (
		SELECT b.* FROM public.uns_collection_storage_sample_backfill_batch b
		JOIN public.uns_collection_storage_sample_binding binding ON binding.id=b.binding_id
		WHERE b.id=? AND b.binding_id=?::uuid AND b.collection_id=? AND b.generation=?::xid8
		 AND b.identities=?::jsonb AND b.status='pending' AND binding.policy=?::jsonb->'policy'
		 AND ?::jsonb->>'sourceBinding'=b.binding_id::text
		 AND ?::jsonb->>'generation'=b.generation::text FOR UPDATE OF b
	), members AS MATERIALIZED (
		SELECT b.binding_id,b.collection_id,b.generation,x.value,x.ordinality
		FROM batch b CROSS JOIN LATERAL jsonb_array_elements(b.identities) WITH ORDINALITY x(value,ordinality)
	), documents AS MATERIALIZED (
		SELECT ?::jsonb->'samples' AS intents,?::jsonb AS pages
	) SELECT count(*) AS rows,count(DISTINCT (m.value->>'recordId',m.value->>'time')) AS unique_members
	 FROM members m CROSS JOIN documents d
	 CROSS JOIN LATERAL (SELECT d.intents->((m.ordinality-1)::int) AS value) i
	 CROSS JOIN LATERAL (SELECT d.pages->((m.ordinality-1)::int) AS value) p
	 JOIN LATERAL (SELECT data,quality FROM public.uns_sample s
		WHERE s.collection_id=m.collection_id AND s.record_id=m.value->>'recordId'
		 AND s.time=TIMESTAMPTZ 'epoch'+(m.value->>'time')::bigint*interval '1 millisecond'
		 AND s.edge_retention_generation=m.generation AND s.edge_storage_binding_id=m.binding_id LIMIT 1) s ON true
	 WHERE i.value->>'recordId'=m.value->>'recordId' AND i.value->'time'=m.value->'time'
	 AND p.value->>'recordId'=m.value->>'recordId' AND p.value->'time'=m.value->'time'
	 AND COALESCE(i.value->>'generation',m.generation::text)=m.generation::text
	 AND COALESCE(i.value->>'quality','')=s.quality AND COALESCE(p.value->>'quality','')=s.quality
	 AND p.value->'sample'=s.data`, batch.ID, batch.BindingID, batch.CollectionID, batch.Generation,
		string(batch.Identities), string(intent), string(intent), string(intent), string(intent), string(payload)).Scan(&matched).Error
	if err != nil {
		return err
	}
	if matched.Rows != int64(len(identities)) || matched.UniqueMembers != matched.Rows {
		return ErrConflict
	}
	return stageTransferredCollectionSampleBackfillBatch(tx, batch, windowID, pageID, intent, payload, len(samples))
}

// TransferCollectionSampleBackfillBatchPrepared stages a batch whose rows were
// already read and locked by CollectionSampleBackfillBatchRows in this
// transaction. The batch row must also come from LockCollectionSampleBackfillBatch.
// It avoids re-joining every Sample body against the immutable local row while
// preserving binding, ordering and budget fences.
func TransferCollectionSampleBackfillBatchPrepared(tx *gorm.DB, batch CollectionSampleBackfillBatch, windowID, pageID string, intent, payload []byte) error {
	if tx == nil || tx.Statement == nil || batch.ID <= 0 || batch.BindingID == "" || batch.CollectionID == "" || batch.Generation == "" || len(batch.Identities) == 0 || windowID == "" || pageID == "" {
		return ErrInvalidArgument
	}
	if _, ok := tx.Statement.ConnPool.(gorm.TxCommitter); !ok {
		return ErrInvalidArgument
	}
	var identities, samples []json.RawMessage
	var manifest struct {
		Samples       []json.RawMessage `json:"samples"`
		SourceBinding string            `json:"sourceBinding"`
		Generation    string            `json:"generation"`
	}
	if json.Unmarshal(batch.Identities, &identities) != nil || json.Unmarshal(intent, &manifest) != nil || json.Unmarshal(payload, &samples) != nil ||
		len(identities) == 0 || len(identities) > MaxProgramSourceSampleBatch || len(manifest.Samples) != len(identities) || len(samples) != len(identities) ||
		manifest.SourceBinding != batch.BindingID || manifest.Generation != batch.Generation {
		return ErrInvalidArgument
	}
	var bindingMatches bool
	if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM public.uns_collection_storage_sample_binding
		WHERE id=?::uuid AND policy=?::jsonb->'policy')`, batch.BindingID, string(intent)).Scan(&bindingMatches).Error; err != nil {
		return err
	}
	if !bindingMatches {
		return ErrConflict
	}
	return stageTransferredCollectionSampleBackfillBatch(tx, batch, windowID, pageID, intent, payload, len(samples))
}

func TransferCollectionSampleBackfillBatchPreparedSubset(tx *gorm.DB, batch CollectionSampleBackfillBatch, remaining []byte, windowID, pageID string, intent, payload []byte) error {
	if tx == nil || tx.Statement == nil || batch.ID <= 0 || batch.BindingID == "" || batch.CollectionID == "" || batch.Generation == "" || len(batch.Identities) == 0 || windowID == "" || pageID == "" {
		return ErrInvalidArgument
	}
	if _, ok := tx.Statement.ConnPool.(gorm.TxCommitter); !ok {
		return ErrInvalidArgument
	}
	var identities, remainingIdentities, samples []json.RawMessage
	var manifest struct {
		Samples       []json.RawMessage `json:"samples"`
		SourceBinding string            `json:"sourceBinding"`
		Generation    string            `json:"generation"`
	}
	if json.Unmarshal(batch.Identities, &identities) != nil || json.Unmarshal(remaining, &remainingIdentities) != nil ||
		json.Unmarshal(intent, &manifest) != nil || json.Unmarshal(payload, &samples) != nil ||
		len(identities) == 0 || len(identities) > MaxProgramSourceSampleBatch || len(remainingIdentities) == 0 || len(samples) == 0 ||
		len(samples)+len(remainingIdentities) != len(identities) || len(manifest.Samples) != len(samples) ||
		manifest.SourceBinding != batch.BindingID || manifest.Generation != batch.Generation {
		return ErrInvalidArgument
	}
	var bindingMatches bool
	if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM public.uns_collection_storage_sample_binding
		WHERE id=?::uuid AND policy=?::jsonb->'policy')`, batch.BindingID, string(intent)).Scan(&bindingMatches).Error; err != nil {
		return err
	}
	if !bindingMatches {
		return ErrConflict
	}
	usage := FleetQueueUsage{Events: int64(len(samples)), Bytes: int64(len(intent)+len(payload)) + int64(len(samples))*(CollectionStorageRowAllowance+2048)}
	if err := collectionBatchWindowHeadroom(tx, usage); err != nil {
		return err
	}
	var updated int64
	err := tx.Raw(`WITH staged AS (
		INSERT INTO public.uns_collection_storage_window(window_id,collection_id,payload,queued_events,queued_bytes,next_retry_time)
        SELECT ?::uuid,?,?::jsonb,?,?,b.release_at_ms
        FROM public.uns_collection_storage_sample_backfill_batch b WHERE b.id=? RETURNING id
	), page AS (
		INSERT INTO public.uns_collection_storage_window_page(window_id,offset_index,batch_id,sample_count,payload)
		SELECT id,0,?::uuid,?,?::jsonb FROM staged RETURNING window_id
	), updated AS (
		UPDATE public.uns_collection_storage_sample_backfill_batch b
		SET identities=?::jsonb
		WHERE b.id=? AND b.binding_id=?::uuid AND b.collection_id=? AND b.generation=?::xid8
		 AND b.identities=?::jsonb AND b.status='pending' AND EXISTS(SELECT 1 FROM page)
		RETURNING 1
	) SELECT count(*) FROM updated`, windowID, batch.CollectionID, string(intent), usage.Events, usage.Bytes, batch.ID,
		pageID, len(samples), string(payload), string(remaining), batch.ID, batch.BindingID, batch.CollectionID, batch.Generation, string(batch.Identities)).Scan(&updated).Error
	if err != nil {
		return err
	}
	if updated != 1 {
		return ErrConflict
	}
	return nil
}

func stageTransferredCollectionSampleBackfillBatch(tx *gorm.DB, batch CollectionSampleBackfillBatch, windowID, pageID string, intent, payload []byte, sampleCount int) error {
	usage := FleetQueueUsage{Events: int64(sampleCount), Bytes: int64(len(intent)+len(payload)) + int64(sampleCount)*(CollectionStorageRowAllowance+2048)}
	if err := collectionBatchWindowHeadroom(tx, usage); err != nil {
		return err
	}
	var removed int64
	err := tx.Raw(`WITH staged AS (
		INSERT INTO public.uns_collection_storage_window(window_id,collection_id,payload,queued_events,queued_bytes,next_retry_time)
        SELECT ?::uuid,?,?::jsonb,?,?,b.release_at_ms
        FROM public.uns_collection_storage_sample_backfill_batch b WHERE b.id=? RETURNING id
	), page AS (
		INSERT INTO public.uns_collection_storage_window_page(window_id,offset_index,batch_id,sample_count,payload)
		SELECT id,0,?::uuid,?,?::jsonb FROM staged RETURNING window_id
	), removed AS (
		DELETE FROM public.uns_collection_storage_sample_backfill_batch b
		WHERE b.id=? AND b.binding_id=?::uuid AND b.collection_id=? AND b.generation=?::xid8
		 AND b.identities=?::jsonb AND b.status='pending' AND EXISTS(SELECT 1 FROM page)
		RETURNING 1
	) SELECT count(*) FROM removed`, windowID, batch.CollectionID, string(intent), usage.Events, usage.Bytes, batch.ID,
		pageID, sampleCount, string(payload), batch.ID, batch.BindingID, batch.CollectionID, batch.Generation, string(batch.Identities)).Scan(&removed).Error
	if err != nil {
		return err
	}
	if removed != 1 {
		return ErrConflict
	}
	return nil
}

func CollectionSampleBackfillBatchHasEarlier(tx *gorm.DB, batch CollectionSampleBackfillBatch) (bool, error) {
	if tx == nil || tx.Statement == nil || batch.ID <= 0 || batch.CollectionID == "" {
		return false, ErrInvalidArgument
	}
	if _, ok := tx.Statement.ConnPool.(gorm.TxCommitter); !ok {
		return false, ErrInvalidArgument
	}
	var earlier bool
	err := tx.Raw(`WITH current_batch AS MATERIALIZED (
		SELECT id,collection_id,registered_at,record_hashes
		FROM public.uns_collection_storage_sample_backfill_batch WHERE id=?
	) SELECT EXISTS (
		SELECT 1 FROM public.uns_collection_storage_sample_backfill_batch older, current_batch cb
		WHERE older.collection_id=cb.collection_id AND older.status='pending' AND older.id<cb.id
		 AND (older.record_hashes IS NULL OR cb.record_hashes IS NULL OR older.record_hashes && cb.record_hashes)
	) OR EXISTS (
		SELECT 1 FROM public.uns_collection_storage_sample_backfill k, current_batch cb
		WHERE k.collection_id=cb.collection_id AND k.status='pending'
		 AND k.registered_at<=cb.registered_at
		 AND (cb.record_hashes IS NULL OR k.record_hash = ANY(cb.record_hashes))
	)`, batch.ID).Scan(&earlier).Error
	return earlier, err
}

func LockPinnedCollectionSampleBackfillBinding(tx *gorm.DB, bindingID string) (CollectionSampleBackfillBinding, error) {
	var binding CollectionSampleBackfillBinding
	if tx == nil || tx.Statement == nil || bindingID == "" {
		return binding, ErrInvalidArgument
	}
	if _, ok := tx.Statement.ConnPool.(gorm.TxCommitter); !ok {
		return binding, ErrInvalidArgument
	}
	err := tx.Raw(`SELECT id,policy FROM public.uns_collection_storage_sample_binding
		WHERE id=?::uuid AND COALESCE(policy->>'targetCollectionId','')<>'' FOR KEY SHARE SKIP LOCKED`, bindingID).Scan(&binding).Error
	return binding, err
}

const (
	collectionStorageBatchAdmissionSlotsDefault = 4
	collectionStorageBatchAdmissionSlotsMax     = 32
)

var collectionStorageBatchAdmissionSlots = func() *atomic.Int32 {
	slots := new(atomic.Int32)
	slots.Store(collectionStorageBatchAdmissionSlotsDefault)
	return slots
}()

// SetCollectionStorageBatchAdmissionSlots aligns concurrent backfill reservations
// with the configured worker width. Invalid values keep the conservative default.
func SetCollectionStorageBatchAdmissionSlots(slots int) {
	if slots < 1 || slots > collectionStorageBatchAdmissionSlotsMax {
		slots = collectionStorageBatchAdmissionSlotsDefault
	}
	collectionStorageBatchAdmissionSlots.Store(int32(slots))
}

// Shared reservations are bounded across processes. Near the limit, an
// exclusive nonblocking recheck admits a single batch that still fits.
func collectionBatchWindowHeadroom(tx *gorm.DB, additional FleetQueueUsage) error {
	if additional.Events <= 0 || additional.Bytes <= 0 {
		return ErrInvalidArgument
	}
	acquired := false
	slots := int(collectionStorageBatchAdmissionSlots.Load())
	for slot := 0; slot < slots; slot++ {
		if err := tx.Raw(`SELECT pg_try_advisory_xact_lock(814206122,?)`, slot).Scan(&acquired).Error; err != nil {
			return err
		}
		if acquired {
			break
		}
	}
	if !acquired {
		return ErrFleetQueueFull
	}
	var budget FleetQueueBudget
	if err := tx.Raw(`SELECT * FROM public.uns_storage_queue_budget WHERE budget_id='collection-storage' FOR SHARE SKIP LOCKED`).Scan(&budget).Error; err != nil {
		return err
	}
	if budget.BudgetID == "" {
		var exists bool
		if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM public.uns_storage_queue_budget WHERE budget_id='collection-storage')`).Scan(&exists).Error; err != nil {
			return err
		}
		if !exists {
			return ErrNotFound
		}
		return ErrFleetQueueFull
	}
	usage, err := collectionStoragePendingUsage(tx)
	if err != nil {
		return err
	}
	slotCount := int64(slots)
	if !usage.exceeds(budget) && additional.Events <= (budget.MaxEvents-usage.Events)/slotCount &&
		additional.Bytes <= (budget.MaxBytes-usage.Bytes)/slotCount {
		return nil
	}
	return WindowStorageHeadroom(tx, additional)
}

func CollectionSampleBackfillBatchFirst(ctx context.Context, bindingID string) (bool, error) {
	if bindingID == "" {
		return false, ErrInvalidArgument
	}
	var first bool
	err := GetUnsConn(ctx).WithContext(ctx).Raw(`WITH earliest AS (
		SELECT (SELECT min(registered_at) FROM public.uns_collection_storage_sample_backfill
		 WHERE binding_id=?::uuid AND status='pending') AS marker,
		 (SELECT min(registered_at) FROM public.uns_collection_storage_sample_backfill_batch
		 WHERE binding_id=?::uuid AND status='pending') AS batch
	) SELECT batch IS NOT NULL AND (marker IS NULL OR batch<marker) FROM earliest`, bindingID, bindingID).Scan(&first).Error
	return first, err
}
