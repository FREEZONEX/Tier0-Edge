package repo

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"gorm.io/gorm"
)

const (
	EdgeSampleRetentionDisabled = "disabled"
	EdgeSampleRetentionPreview  = "preview"
	EdgeSampleRetentionEnabled  = "enabled"
	EdgeSampleRetentionRows     = "rows"

	EdgeSampleRetentionDefaultAgeDays = 7
	EdgeSampleRetentionMaxAgeDays     = 35
	EdgeSampleRetentionSweepLimit     = 256
	edgeSampleRetentionLock           = "tier0.uns.edge.sample-retention"
)

type EdgeSampleRetentionPolicy struct {
	Mode     string `json:"mode"`
	Strategy string `json:"strategy,omitempty"`
	// An empty list covers eligible history from local Edge-owned Collections.
	CollectionIDs            []string `json:"collectionIds"`
	MaxAgeDays               int      `json:"maxAgeDays"`
	ConfirmationGraceSeconds int64    `json:"confirmationGraceSeconds"`
	Revision                 int64    `json:"revision"`
	EffectiveAt              int64    `json:"effectiveAt"`
}

type EdgeSampleRetentionUpdate struct {
	Mode                     string   `json:"mode"`
	Strategy                 string   `json:"strategy,omitempty"`
	CollectionIDs            []string `json:"collectionIds,omitempty"`
	MaxAgeDays               int      `json:"maxAgeDays"`
	ConfirmationGraceSeconds *int64   `json:"confirmationGraceSeconds,omitempty"`
}

const edgeRetentionOwnedCollection = `c.kind='collection' AND c.deleted_at=0 AND c.mount_id IS NULL
	AND c.origin_node_id='' AND c.native_app_trash_revision=0
	AND NOT EXISTS (SELECT 1 FROM public.uns_storage_inbound_collection i WHERE i.target_collection_id=c.id)`

type EdgeSampleRetentionSweep struct {
	RunDate          string `json:"runDate,omitempty"`
	ScheduledAt      int64  `json:"scheduledAt,omitempty"`
	CompletedAt      int64  `json:"completedAt,omitempty"`
	PolicyRevision   int64  `json:"policyRevision"`
	CheckedAt        int64  `json:"checkedAt"`
	Supported        bool   `json:"supported"`
	ScannedSamples   int64  `json:"scannedSamples"`
	EligibleSamples  int64  `json:"eligibleSamples"`
	SkippedSamples   int64  `json:"skippedSamples"`
	DeletedSamples   int64  `json:"deletedSamples"`
	Reason           string `json:"reason,omitempty"`
	OldestEligibleAt int64  `json:"oldestEligibleAt,omitempty"`
	More             bool   `json:"more"`
	Error            string `json:"error,omitempty"`
}

func getEdgeSampleRetentionPolicy(db *gorm.DB) (EdgeSampleRetentionPolicy, bool, error) {
	var row struct {
		Mode                     string
		CollectionIDs            json.RawMessage
		MaxAgeDays               int
		ConfirmationGraceSeconds int64
		Revision                 int64
		EffectiveAtMS            int64
		Adopted                  bool
		RowTTLAdopted            bool
	}
	err := db.Table("public.uns_edge_sample_retention_policy").Where("singleton").Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return EdgeSampleRetentionPolicy{
			Mode: EdgeSampleRetentionDisabled, Strategy: EdgeSampleRetentionRows, CollectionIDs: []string{},
			MaxAgeDays: EdgeSampleRetentionDefaultAgeDays,
		}, false, nil
	}
	if err != nil {
		return EdgeSampleRetentionPolicy{}, false, err
	}
	policy := EdgeSampleRetentionPolicy{
		Mode: row.Mode, MaxAgeDays: row.MaxAgeDays,
		ConfirmationGraceSeconds: row.ConfirmationGraceSeconds, Revision: row.Revision, EffectiveAt: row.EffectiveAtMS,
	}
	if row.RowTTLAdopted {
		policy.Strategy = EdgeSampleRetentionRows
	}
	err = json.Unmarshal(row.CollectionIDs, &policy.CollectionIDs)
	return policy, row.Adopted, err
}

func GetEdgeSampleRetention(ctx context.Context) (EdgeSampleRetentionPolicy, error) {
	policy, _, err := getEdgeSampleRetentionPolicy(GetUnsConn(ctx).WithContext(ctx))
	return policy, err
}

func SetEdgeSampleRetention(ctx context.Context, expectedRevision int64, config EdgeSampleRetentionUpdate) (EdgeSampleRetentionPolicy, error) {
	var policy EdgeSampleRetentionPolicy
	if (config.Mode != EdgeSampleRetentionDisabled && config.Mode != EdgeSampleRetentionPreview && config.Mode != EdgeSampleRetentionEnabled) ||
		(config.Strategy != "" && config.Strategy != EdgeSampleRetentionRows) ||
		config.MaxAgeDays < 1 || config.MaxAgeDays > EdgeSampleRetentionMaxAgeDays || len(config.CollectionIDs) > 2000 ||
		(config.ConfirmationGraceSeconds != nil && (*config.ConfirmationGraceSeconds < 0 || *config.ConfirmationGraceSeconds > 604800)) {
		return policy, ErrInvalidArgument
	}
	ids := slices.Clone(config.CollectionIDs)
	slices.Sort(ids)
	for i, id := range ids {
		if strings.TrimSpace(id) == "" || (i > 0 && id == ids[i-1]) {
			return policy, ErrInvalidArgument
		}
	}
	db := GetUnsConn(ctx).WithContext(ctx)
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := edgeSampleRetentionTimeouts(tx); err != nil {
			return err
		}
		// Startup also takes the storage policy lock before creating any Timescale jobs.
		if err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtext(?)), pg_advisory_xact_lock(hashtext(?))`,
			"tier0.uns.sample.storage-policy", edgeSampleRetentionLock).Error; err != nil {
			return err
		}
		current, adopted, err := getEdgeSampleRetentionPolicy(tx)
		if err != nil {
			return err
		}
		if current.Revision != expectedRevision {
			policy = current
			return ErrConflict
		}
		policy = current
		policy.Mode, policy.MaxAgeDays = config.Mode, config.MaxAgeDays
		policy.Strategy = EdgeSampleRetentionRows
		if config.CollectionIDs != nil {
			policy.CollectionIDs = ids
		}
		if config.ConfirmationGraceSeconds != nil {
			policy.ConfirmationGraceSeconds = *config.ConfirmationGraceSeconds
		}
		if err := tx.Exec(`SELECT pg_advisory_xact_lock(814206108)`).Error; err != nil {
			return err
		}
		if policy.Mode != EdgeSampleRetentionDisabled && len(policy.CollectionIDs) > 0 {
			var selected int
			if err := tx.Raw(`SELECT count(*) FROM public.uns_meta c WHERE c.id IN ? AND `+edgeRetentionOwnedCollection, policy.CollectionIDs).Scan(&selected).Error; err != nil {
				return err
			}
			if selected != len(policy.CollectionIDs) {
				return ErrInvalidArgument
			}
		}
		adopted = adopted || policy.Mode == EdgeSampleRetentionEnabled
		if adopted {
			if err := tx.Exec(`SELECT public.disable_native_sample_retention()`).Error; err != nil {
				return err
			}
		}
		encodedIDs, err := json.Marshal(policy.CollectionIDs)
		if err != nil {
			return err
		}
		policy.Revision = current.Revision + 1
		if err := tx.Raw(`
			INSERT INTO public.uns_edge_sample_retention_policy
			(singleton,mode,collection_ids,max_age_days,confirmation_grace_seconds,revision,effective_at_ms,adopted,row_ttl_adopted)
			VALUES (true,?,?::jsonb,?,?,?,floor(extract(epoch FROM statement_timestamp())*1000)::bigint,?,?)
			ON CONFLICT (singleton) DO UPDATE SET mode=EXCLUDED.mode,collection_ids=EXCLUDED.collection_ids,
			  max_age_days=EXCLUDED.max_age_days,
			  confirmation_grace_seconds=EXCLUDED.confirmation_grace_seconds,revision=EXCLUDED.revision,
			  effective_at_ms=EXCLUDED.effective_at_ms,adopted=EXCLUDED.adopted,row_ttl_adopted=EXCLUDED.row_ttl_adopted
			RETURNING effective_at_ms`,
			policy.Mode, string(encodedIDs), policy.MaxAgeDays, policy.ConfirmationGraceSeconds, policy.Revision, adopted, policy.Strategy == EdgeSampleRetentionRows,
		).Scan(&policy.EffectiveAt).Error; err != nil {
			return err
		}
		return nil
	})
	return policy, err
}

// RecordEdgeSampleRetentionDeliveries binds newly enqueued dual-write events to
// the generation of the Sample inserted by this transaction. Old events and a
// pre-existing Sample can never manufacture a local retention association.
func RecordEdgeSampleRetentionDeliveries(ctx context.Context, tx *gorm.DB, eventIDs []string) error {
	if len(eventIDs) == 0 {
		return nil
	}
	return tx.WithContext(ctx).Exec(`
		INSERT INTO public.uns_edge_sample_retention_delivery
			(event_id,collection_id,record_id,sample_time,generation,digest,admitted_at)
		SELECT o.event_id,o.payload #>> '{policy,collectionId}',o.payload #>> '{value,recordId}',
			TIMESTAMPTZ 'epoch'+((o.payload #>> '{value,time}')::bigint*interval '1 millisecond'),
			pg_current_xact_id(),public.edge_sample_retention_digest(o.payload #> '{value,sample}',COALESCE(o.payload #>> '{value,quality}','')),
			o.created_time
		FROM public.uns_collection_storage_outbox o
		WHERE o.event_id IN ? AND o.event_type=? AND o.payload #>> '{policy,mode}'='both'
		  AND jsonb_typeof(o.payload #> '{value,sample}')='object'
		ON CONFLICT (event_id) DO NOTHING`, eventIDs, CollectionStorageEvent).Error
}

const edgeSampleVerifiedProofCTEs = `, bounds AS MATERIALIZED (
	SELECT min(sample_time) AS first_at,max(sample_time) AS last_at FROM expected
), verified AS MATERIALIZED (
	SELECT e.event_id FROM expected e JOIN public.uns_sample s
	 ON s.collection_id=e.collection_id AND s.record_id=e.record_id AND s.time=e.sample_time
	 AND s.edge_retention_generation=e.generation
	WHERE s.time >= (SELECT first_at FROM bounds) AND s.time <= (SELECT last_at FROM bounds)
	 AND public.edge_sample_retention_digest(s.data,s.quality)=e.digest
)`

const edgeSampleConfirmVerifiedProofSQL = `UPDATE public.uns_edge_sample_retention_delivery d SET confirmed_at=statement_timestamp()
	WHERE d.event_id IN (SELECT event_id FROM verified) AND d.confirmed_at IS NULL`

// SaveEdgeSampleRetentionProofs is called inside the transaction which also
// marks the covered current outbox leases done. The authenticated receiver has
// confirmed an exact or equal Sample for each flagged member.
func SaveEdgeSampleRetentionProofs(ctx context.Context, tx *gorm.DB, events []OutboxEvent) error {
	ids := make([]string, 0, len(events))
	for _, event := range events {
		if event.RetentionSampleConfirmed && event.EventType == CollectionStorageEvent {
			ids = append(ids, event.EventID)
		}
	}
	return saveEdgeSampleRetentionProofIDs(ctx, tx, ids)
}

func saveEdgeSampleRetentionProofIDs(ctx context.Context, tx *gorm.DB, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	// Read the bounded durable key set once. Its time bounds let Timescale
	// exclude unrelated chunks before joining Samples, instead of evaluating a
	// correlated Sample lookup independently for every acknowledged ledger row.
	// Generation and exact digest still have to match the current local value.
	return tx.WithContext(ctx).Exec(`WITH expected AS MATERIALIZED (
		SELECT event_id,collection_id,record_id,sample_time,generation,digest
		FROM public.uns_edge_sample_retention_delivery WHERE event_id IN (SELECT jsonb_array_elements_text(?::jsonb)) AND confirmed_at IS NULL
	)`+edgeSampleVerifiedProofCTEs+edgeSampleConfirmVerifiedProofSQL, outboxEventIDsJSON(ids)).Error
}

func EdgeSampleRetentionStatus(ctx context.Context) (EdgeSampleRetentionSweep, error) {
	state, err := getEdgeSampleRetentionStatus(GetUnsConn(ctx).WithContext(ctx))
	return state.EdgeSampleRetentionSweep, err
}

func getEdgeSampleRetentionStatus(db *gorm.DB) (edgeSampleRetentionState, error) {
	var row struct{ Data json.RawMessage }
	err := db.Table("public.uns_edge_sample_retention_status").Where("singleton").Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return edgeSampleRetentionState{}, nil
	}
	if err != nil {
		return edgeSampleRetentionState{}, err
	}
	var status edgeSampleRetentionState
	err = json.Unmarshal(row.Data, &status)
	return status, err
}

func saveEdgeSampleRetentionStatus(tx *gorm.DB, status edgeSampleRetentionState) error {
	raw, err := json.Marshal(status)
	if err != nil {
		return err
	}
	return tx.Exec(`INSERT INTO public.uns_edge_sample_retention_status (singleton,data)
		VALUES (true,?::jsonb) ON CONFLICT (singleton) DO UPDATE SET data=EXCLUDED.data`, string(raw)).Error
}

func edgeSampleRetentionTimeouts(tx *gorm.DB) error {
	return tx.Exec(`SELECT set_config('lock_timeout','750ms',true),set_config('statement_timeout','5s',true)`).Error
}
