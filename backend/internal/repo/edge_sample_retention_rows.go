package repo

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

var ErrEdgeSampleRetentionBusy = errors.New("Edge Sample retention sweep is busy")

// EdgeSampleRetentionSlot identifies one scheduled daily run in the site timezone.
// Page continuations must use the same date and schedule instant.
type EdgeSampleRetentionSlot struct {
	Date        string
	ScheduledAt time.Time
}

type edgeSampleRetentionKey struct {
	SampleTime   time.Time `json:"sample_time"`
	CollectionID string    `json:"collection_id"`
	RecordID     string    `json:"record_id"`
}

type edgeSampleRetentionState struct {
	EdgeSampleRetentionSweep
	Cursor *edgeSampleRetentionKey `json:"rowCursor,omitempty"`
}

func SweepEdgeSampleRetention(ctx context.Context, slot EdgeSampleRetentionSlot, limit int) (EdgeSampleRetentionSweep, error) {
	var state edgeSampleRetentionState
	if _, err := time.Parse(time.DateOnly, slot.Date); err != nil || slot.ScheduledAt.IsZero() ||
		limit <= 0 || limit > EdgeSampleRetentionSweepLimit {
		return state.EdgeSampleRetentionSweep, ErrInvalidArgument
	}
	slotMS := slot.ScheduledAt.UnixMilli()
	var pageErr error
	err := GetUnsConn(ctx).WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := edgeSampleRetentionTimeouts(tx); err != nil {
			return err
		}
		var leader bool
		if err := tx.Raw(`SELECT pg_try_advisory_xact_lock(hashtext(?))`, edgeSampleRetentionLock).Scan(&leader).Error; err != nil {
			return err
		}
		if !leader {
			return ErrEdgeSampleRetentionBusy
		}
		policy, _, err := getEdgeSampleRetentionPolicy(tx)
		if err != nil || policy.Mode == EdgeSampleRetentionDisabled || policy.Strategy != EdgeSampleRetentionRows {
			return err
		}
		if policy.EffectiveAt > slotMS {
			return nil
		}
		var now time.Time
		if err := tx.Raw(`SELECT statement_timestamp()`).Scan(&now).Error; err != nil || now.UnixMilli() < slotMS {
			return err
		}
		state, err = getEdgeSampleRetentionStatus(tx)
		if err != nil {
			return err
		}
		if state.RunDate > slot.Date || state.RunDate == slot.Date &&
			(state.CompletedAt != 0 || state.PolicyRevision != policy.Revision || state.ScheduledAt != slotMS) {
			return nil
		}
		if state.RunDate != slot.Date {
			state = edgeSampleRetentionState{EdgeSampleRetentionSweep: EdgeSampleRetentionSweep{
				RunDate: slot.Date, ScheduledAt: slotMS, PolicyRevision: policy.Revision, Supported: true,
			}}
		}
		state.CheckedAt, state.Error = now.UnixMilli(), ""
		progress := state
		pageErr = tx.Transaction(func(page *gorm.DB) error {
			return applyEdgeSampleRetentionPage(page, policy, slot.ScheduledAt.UTC().AddDate(0, 0, -policy.MaxAgeDays), now, limit, &progress)
		})
		if pageErr == nil {
			state = progress
		} else {
			state.More, state.Error = true, "SAMPLE_RETENTION_SWEEP_FAILED"
		}
		return saveEdgeSampleRetentionStatus(tx, state)
	})
	return state.EdgeSampleRetentionSweep, errors.Join(err, pageErr)
}

func applyEdgeSampleRetentionPage(tx *gorm.DB, policy EdgeSampleRetentionPolicy, cutoff, now time.Time, limit int, state *edgeSampleRetentionState) error {
	var metadata bool
	if err := tx.Raw(`SELECT pg_try_advisory_xact_lock_shared(814206108)`).Scan(&metadata).Error; err != nil {
		return err
	}
	if !metadata {
		state.More = true
		return nil
	}
	var keys []edgeSampleRetentionKey
	query := `SELECT DISTINCT sample_time,collection_id,record_id
		FROM public.uns_edge_sample_retention_delivery
		WHERE confirmed_at IS NOT NULL AND removed_at IS NULL AND sample_time<?`
	params := []any{cutoff}
	if state.Cursor != nil {
		query += ` AND (sample_time,collection_id,record_id)>(?,?,?)`
		params = append(params, state.Cursor.SampleTime, state.Cursor.CollectionID, state.Cursor.RecordID)
	}
	query += ` ORDER BY sample_time,collection_id,record_id LIMIT ?`
	params = append(params, limit+1)
	windowQuery := `SELECT s.time AS sample_time,s.collection_id,s.record_id FROM public.uns_sample s
	 WHERE s.time<? AND s.edge_retention_generation IS NOT NULL
	 AND EXISTS(SELECT 1 FROM public.uns_collection_storage_window w
	  WHERE w.collection_id=s.collection_id AND w.source_generations @> ARRAY[s.edge_retention_generation]
	   AND w.status IN ('done','rejected') AND EXISTS(SELECT 1 FROM public.uns_collection_storage_window_page p
	    WHERE p.window_id=w.id AND p.confirmed_at IS NOT NULL AND p.status IN ('done','rejected')))`
	windowParams := []any{cutoff}
	if state.Cursor != nil {
		windowQuery += ` AND (s.time,s.collection_id,s.record_id)>(?,?,?)`
		windowParams = append(windowParams, state.Cursor.SampleTime, state.Cursor.CollectionID, state.Cursor.RecordID)
	}
	windowQuery += ` ORDER BY s.time,s.collection_id,s.record_id LIMIT ?`
	windowParams = append(windowParams, limit+1)
	allParams := append(params, windowParams...)
	allParams = append(allParams, limit+1)
	if err := tx.Raw(`WITH legacy AS (`+query+`), windows AS (`+windowQuery+`)
	 SELECT sample_time,collection_id,record_id FROM (SELECT * FROM legacy UNION SELECT * FROM windows) candidates
	 ORDER BY sample_time,collection_id,record_id LIMIT ?`, allParams...).Scan(&keys).Error; err != nil {
		return err
	}
	state.More = len(keys) > limit
	keys = keys[:min(limit, len(keys))]
	state.ScannedSamples += int64(len(keys))
	if state.More {
		state.Cursor = &keys[len(keys)-1]
	} else {
		state.CompletedAt, state.Cursor = now.UnixMilli(), nil
	}

	// The keyset advances across protected candidates, including busy Records.
	// A later run revisits them without delaying other expired history.
	groups := make(map[string][]edgeSampleRetentionKey)
	for _, key := range keys {
		if len(policy.CollectionIDs) == 0 || slices.Contains(policy.CollectionIDs, key.CollectionID) {
			groups[key.CollectionID] = append(groups[key.CollectionID], key)
		}
	}
	var eligible int64
	for collection, group := range groups {
		var outcome edgeSampleRetentionOutcome
		err := tx.Transaction(func(attempt *gorm.DB) error {
			var err error
			outcome, err = processEdgeSampleRetentionCollection(attempt, policy, collection, group, now)
			return err
		})
		if err != nil {
			var lockErr *pgconn.PgError
			if errors.As(err, &lockErr) && lockErr.Code == "55P03" {
				continue
			}
			return err
		}
		eligible += outcome.Eligible
		state.DeletedSamples += outcome.Deleted
		if outcome.Oldest != nil && (state.OldestEligibleAt == 0 || outcome.Oldest.UnixMilli() < state.OldestEligibleAt) {
			state.OldestEligibleAt = outcome.Oldest.UnixMilli()
		}
	}
	state.EligibleSamples += eligible
	state.SkippedSamples += int64(len(keys)) - eligible
	return nil
}

type edgeSampleRetentionOutcome struct {
	Eligible int64
	Deleted  int64
	Oldest   *time.Time
	EventIDs json.RawMessage
}

// This performs a fresh eligibility read after taking the same Record locks as
// writers. Application enqueues for a Sample hold this lock even when routed
// only to Center. Legacy pending payloads have no ledger row in some cases.
func processEdgeSampleRetentionCollection(tx *gorm.DB, policy EdgeSampleRetentionPolicy, collection string, keys []edgeSampleRetentionKey, now time.Time) (edgeSampleRetentionOutcome, error) {
	var result edgeSampleRetentionOutcome
	input, err := json.Marshal(keys)
	if err != nil {
		return result, err
	}
	if policy.Mode == EdgeSampleRetentionEnabled {
		var collectionFence bool
		if err := tx.Raw(`SELECT pg_try_advisory_xact_lock(hashtextextended(?,814206121))`, collection).Scan(&collectionFence).Error; err != nil {
			return result, err
		}
		if !collectionFence {
			return result, nil // Busy replica COPY: revisit with the next daily keyset.
		}
		var locked []string
		if err := tx.Raw(`WITH identities AS MATERIALIZED (
			SELECT DISTINCT hashtextextended(collection_id||'/'||record_id,814206109) AS lock_key
			FROM jsonb_to_recordset(?::jsonb) AS r(collection_id text,record_id text)
		), locks AS MATERIALIZED (
			SELECT lock_key,pg_try_advisory_xact_lock(lock_key) AS acquired FROM identities ORDER BY lock_key
		)
		SELECT DISTINCT r.record_id FROM jsonb_to_recordset(?::jsonb) AS r(collection_id text,record_id text)
		JOIN locks l ON l.lock_key=hashtextextended(r.collection_id||'/'||r.record_id,814206109) AND l.acquired`, string(input), string(input)).Scan(&locked).Error; err != nil {
			return result, err
		}
		keys = slices.DeleteFunc(keys, func(key edgeSampleRetentionKey) bool { return !slices.Contains(locked, key.RecordID) })
		if len(keys) == 0 {
			return result, nil
		}
		input, err = json.Marshal(keys)
		if err != nil {
			return result, err
		}
		// This is the ordinary Collection storage write guard. The transaction
		// authorizes only the Collection whose Sample identities it rechecks.
		if err := tx.Exec(`SELECT set_config('public.collection_storage_write',?,true)`, collection).Error; err != nil {
			return result, err
		}
	}
	if err := adoptEdgeSampleWindowRetention(tx, collection, keys, now, policy.ConfirmationGraceSeconds); err != nil {
		return result, err
	}

	args := []any{string(input), keys[0].SampleTime, keys[len(keys)-1].SampleTime, now, policy.ConfirmationGraceSeconds}
	if policy.Mode == EdgeSampleRetentionPreview {
		err = tx.Raw(edgeSampleRetentionEligibilitySQL+`
			SELECT count(*) AS eligible,min(sample_time) AS oldest FROM eligible`, args...).Scan(&result).Error
		return result, err
	}
	err = tx.Raw(edgeSampleRetentionEligibilitySQL+`
		, removed AS (
			DELETE FROM public.uns_sample s USING eligible e
			WHERE s.collection_id=e.collection_id AND s.record_id=e.record_id AND s.time=e.sample_time
			  AND s.edge_retention_generation=e.generation AND s.time>=? AND s.time<=?
			RETURNING s.collection_id,s.record_id,s.time,s.edge_retention_generation
		), tombstones AS (
			UPDATE public.uns_edge_sample_retention_delivery d SET removed_at=statement_timestamp()
			FROM removed r
			WHERE d.collection_id=r.collection_id AND d.record_id=r.record_id AND d.sample_time=r.time
			  AND d.generation=r.edge_retention_generation AND d.removed_at IS NULL
			RETURNING d.event_id,d.confirmed_at
		)
		SELECT (SELECT count(*) FROM eligible) AS eligible,
			   (SELECT count(*) FROM removed) AS deleted, (SELECT min(sample_time) FROM eligible) AS oldest,
			   COALESCE(jsonb_agg(event_id) FILTER (WHERE confirmed_at IS NOT NULL),'[]'::jsonb) AS event_ids
		FROM tombstones`, append(args, keys[0].SampleTime, keys[len(keys)-1].SampleTime)...).Scan(&result).Error
	if err != nil {
		return result, err
	}
	var events []string
	if err := json.Unmarshal(result.EventIDs, &events); err != nil {
		return result, err
	}
	return result, CompactEdgeSampleStoragePayloads(tx, events)
}

const edgeSampleRetentionEligibilitySQL = `WITH requested AS MATERIALIZED (
	SELECT collection_id, record_id, sample_time
	FROM jsonb_to_recordset(?::jsonb) AS r(collection_id text,record_id text,sample_time timestamptz)
), eligible AS MATERIALIZED (
	SELECT s.collection_id,s.record_id,s.time AS sample_time,s.edge_retention_generation AS generation
	FROM requested r JOIN public.uns_sample s
	  ON s.collection_id=r.collection_id AND s.record_id=r.record_id AND s.time=r.sample_time
WHERE s.time>=? AND s.time<=?
  AND (s.edge_storage_binding_id IS NULL OR NOT EXISTS (
	SELECT 1 FROM public.uns_collection_storage_sample_backfill b
	WHERE b.binding_id=s.edge_storage_binding_id AND b.collection_id=s.collection_id
	  AND b.record_id=s.record_id AND b.sample_time=s.time AND b.generation=s.edge_retention_generation
  ))
	  AND NOT EXISTS (
	SELECT 1 FROM public.uns_collection_storage_sample_backfill_batch b
	WHERE b.binding_id=s.edge_storage_binding_id AND b.collection_id=s.collection_id
	  AND b.generation=s.edge_retention_generation
	  AND b.identities @> jsonb_build_array(jsonb_build_object('recordId',s.record_id,
	    'time',(extract(epoch FROM s.time)*1000)::bigint))
  )
	  AND NOT EXISTS (
		SELECT 1 FROM public.uns_collection_storage_window w
		WHERE w.collection_id=s.collection_id AND w.status IN ('pending','rejected')
		 AND w.payload->'samples' @> jsonb_build_array(jsonb_build_object('recordId',s.record_id,
		  'time',(extract(epoch FROM s.time)*1000)::bigint))
		 AND (w.status='pending' OR NOT EXISTS (
		  SELECT 1 FROM public.uns_edge_sample_retention_delivery wd
		  JOIN public.uns_collection_storage_window_page p
		   ON p.window_id=w.id AND p.batch_id::text=split_part(wd.event_id,'/',2)
		  WHERE wd.collection_id=s.collection_id AND wd.record_id=s.record_id AND wd.sample_time=s.time
		   AND wd.generation=s.edge_retention_generation AND wd.removed_at IS NULL AND wd.confirmed_at IS NOT NULL
		   AND wd.digest=public.edge_sample_retention_digest(s.data,s.quality)
		   AND wd.event_id LIKE 'sample-window/%'
		 ))
	  )
	  AND NOT EXISTS (
		SELECT 1 FROM public.uns_collection_storage_window w
		WHERE w.collection_id=s.collection_id AND w.status IN ('pending','rejected')
		 AND jsonb_typeof(w.payload->'samples') IS DISTINCT FROM 'array'
	  )
	  AND EXISTS (SELECT 1 FROM public.uns_meta c WHERE c.id=s.collection_id AND ` + edgeRetentionOwnedCollection + `)
	  AND EXISTS (
		SELECT 1 FROM public.uns_edge_sample_retention_delivery d
		WHERE d.collection_id=s.collection_id AND d.record_id=s.record_id AND d.sample_time=s.time
		  AND d.generation=s.edge_retention_generation AND d.removed_at IS NULL
		  AND d.confirmed_at<=?::timestamptz-make_interval(secs=>?)
		  AND d.digest=public.edge_sample_retention_digest(s.data,s.quality)
	  )
	  AND NOT EXISTS (
		SELECT 1 FROM public.uns_edge_sample_retention_delivery d
		JOIN public.uns_collection_storage_outbox o ON o.event_id=d.event_id AND o.status IN ('pending','rejected','blocked')
		WHERE d.collection_id=s.collection_id AND d.record_id=s.record_id AND d.sample_time=s.time
	  )
	  AND NOT EXISTS (
		SELECT 1 FROM public.uns_collection_storage_outbox o
		WHERE o.status='pending' AND o.event_type='collection.storage.deliver'
		  AND (o.payload->>'kind'='sample' OR jsonb_typeof(o.payload #> '{value,sample}')='object')
		  AND o.payload #>> '{policy,collectionId}'=s.collection_id
		  AND COALESCE(CASE WHEN jsonb_typeof(o.payload #> '{value,recordId}')='string' THEN o.payload #>> '{value,recordId}' END,'') IN (s.record_id,'')
		  AND COALESCE(CASE WHEN jsonb_typeof(o.payload #> '{value,time}')='number' THEN o.payload #> '{value,time}' END,'null'::jsonb)
		    IN (to_jsonb((extract(epoch FROM s.time)*1000)::bigint),'null'::jsonb)
	  )
	  AND EXISTS (
		SELECT 1 FROM public.uns_sample newer
		WHERE newer.collection_id=s.collection_id AND newer.record_id=s.record_id AND newer.time>s.time
	  )
	  AND NOT EXISTS (
		SELECT 1 FROM public.uns_collection_storage_outbox o
		WHERE o.status IN ('rejected','blocked') AND o.event_type='collection.storage.deliver'
		  AND o.payload #>> '{policy,collectionId}'=s.collection_id
		  AND (o.payload->>'kind'='sample' OR jsonb_typeof(o.payload #> '{value,sample}')='object')
		  AND (o.payload #>> '{value,recordId}' IS NULL OR o.payload #>> '{value,recordId}'=s.record_id)
		  AND (o.payload #>> '{value,time}' IS NULL OR o.payload #>> '{value,time}'=((extract(epoch FROM s.time)*1000)::bigint)::text)
	  )
)`
