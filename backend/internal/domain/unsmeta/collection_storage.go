package unsmeta

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"backend/internal/repo"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

type CollectionStorageDefinition struct {
	CheckRevision int64    `json:"checkRevision,omitempty"`
	CollectionID  string   `json:"collectionId"`
	Revision      int64    `json:"revision"`
	Document      Document `json:"document"`
}

var ErrCollectionStorageReplayUnverifiable = errors.New("COLLECTION_STORAGE_REPLAY_UNVERIFIABLE")

type initialCollectionStorageKey struct{}

// WithInitialCollectionStorage pins the destination only for record creates
// in the transaction creating this Collection. The mapping itself is written
// exclusively by Fleet after the Center confirms the definition.
func WithInitialCollectionStorage(ctx context.Context, id string, target func(string, string) (string, error)) (context.Context, error) {
	policy, err := repo.CollectionStorage(ctx, id)
	if err != nil || policy.Mode != "both" || policy.TargetCollectionID != "" {
		return ctx, err
	}
	if target == nil {
		return ctx, repo.ErrStorageDefinitionPending
	}
	policy.TargetCollectionID, err = target(policy.CenterID, id)
	if err != nil {
		return ctx, err
	}
	if !ValidID(policy.TargetCollectionID) {
		return ctx, repo.ErrStorageDefinitionPending
	}
	// The worker may run after a restart or a change of Fleet connection. Keep
	// the exact committed definition and original destination in the same FIFO.
	row, err := repo.NewUnsMetaRepo(ctx).Get(ctx, id, false, "collection")
	if err != nil {
		return ctx, err
	}
	def := CollectionStorageDefinition{CollectionID: id, Revision: row.Revision}
	if err := json.Unmarshal(row.Data, &def.Document); err != nil {
		return ctx, err
	}
	definition, err := json.Marshal(def)
	if err != nil {
		return ctx, err
	}
	eventID := uuid.NewString()
	body, err := json.Marshal(repo.CollectionStorageDelivery{EventID: eventID, Policy: policy, Kind: "definition", Value: definition})
	if err != nil {
		return ctx, err
	}
	tx := repo.GetUnsConn(ctx)
	if err := repo.CheckCollectionStorageAdmission(tx, int64(len(body))); err != nil {
		return ctx, err
	}
	if err := repo.NewStorageOutboxRepo(tx).EnqueueOutbox(ctx, repo.OutboxEvent{EventID: eventID, EventType: repo.CollectionStorageEvent,
		AggregateType: repo.CollectionStorageDefinitionAggregate, AggregateID: collectionStorageOrderID(policy), Payload: body}); err != nil {
		return ctx, err
	}
	return context.WithValue(ctx, initialCollectionStorageKey{}, policy), nil
}

// 校验完成后入队，与调用方的业务写入/检查点使用同一事务。
func RouteCollectionWrite(ctx context.Context, tx *gorm.DB, id, key, kind string, value IngestValue) (bool, error) {
	p, err := repo.CollectionStorage(tx, id)
	if err != nil || p.Mode == "local" {
		return false, err
	}
	if p.TargetCollectionID == "" || p.CenterID == "" {
		pinned, ok := ctx.Value(initialCollectionStorageKey{}).(repo.CollectionStoragePolicy)
		if !ok || kind != "create" || p.Mode != "both" || pinned.CollectionID != id || pinned.CenterID != p.CenterID || pinned.Revision != p.Revision {
			return false, repo.ErrStorageDefinitionPending
		}
		p.TargetCollectionID = pinned.TargetCollectionID
	}
	event, err := collectionStorageEvent(p, key, kind, value)
	if err != nil {
		return false, err
	}
	// 同一写入重试不能改变载荷或原目的地。
	store := repo.NewStorageOutboxRepo(tx)
	prior, err := store.GetOutboxEvent(ctx, event.EventID)
	if err == nil {
		same, err := sameCollectionStoragePayloadWithProof(ctx, tx, event.EventID, prior.Payload, event.Payload)
		if err != nil {
			return false, err
		}
		if !same {
			return false, repo.ErrConflict
		}
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return false, err
	} else {
		if p.Mode == "both" && value.Record != nil {
			pending, err := repo.EarlierCollectionRecordBackfill(tx, p, value.RecordID)
			if err != nil {
				return false, err
			}
			if pending {
				return false, repo.ErrFleetQueueFull
			}
		}
		if err := repo.CheckCollectionStorageAdmission(tx, int64(len(event.Payload))); err != nil {
			return false, err
		}
		if err := store.EnqueueOutbox(ctx, event); err != nil {
			return false, err
		}
		if p.Mode == "both" && value.Sample != nil {
			if err := repo.RecordEdgeSampleRetentionDeliveries(ctx, tx, []string{event.EventID}); err != nil {
				return false, err
			}
		}
	}
	repo.RecordCollectionDelivery(ctx, repo.CollectionStorageDelivery{EventID: event.EventID, Policy: p})
	return p.Mode == "center", authorizeCollectionStorageWrite(tx, p)
}

func collectionStorageEventID(collectionID, key string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("collection-storage/"+collectionID+"/"+key)).String()
}

func collectionStorageOrderID(p repo.CollectionStoragePolicy) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("storage-order/"+p.CenterID+"/"+p.TargetCollectionID)).String()
}

func collectionStorageEvent(p repo.CollectionStoragePolicy, key, kind string, value IngestValue) (repo.OutboxEvent, error) {
	eventID := collectionStorageEventID(p.CollectionID, key)
	data, err := json.Marshal(value)
	if err != nil {
		return repo.OutboxEvent{}, err
	}
	if len(data) > repo.MaxCollectionStorageValueBytes {
		return repo.OutboxEvent{}, ErrData
	}
	body, err := json.Marshal(repo.CollectionStorageDelivery{EventID: eventID, Policy: p, Kind: kind, Value: data})
	if err != nil {
		return repo.OutboxEvent{}, err
	}
	return repo.OutboxEvent{EventID: eventID, EventType: repo.CollectionStorageEvent, AggregateType: "collection",
		AggregateID: collectionStorageOrderID(p), Payload: body}, nil
}

func sameCollectionStoragePayload(stored, submitted json.RawMessage) bool {
	var a, b any
	if decodeNumbers(stored, &a) != nil || decodeNumbers(submitted, &b) != nil {
		return false
	}
	if compacted, ok := a.(map[string]any); ok {
		if value, exists := compacted[repo.EdgeRetainedPayloadDigestV2Key]; exists {
			digest, ok := value.(string)
			if !ok {
				return false
			}
			submittedDigest, err := repo.EdgeRetainedPayloadDigestV2(submitted)
			return err == nil && submittedDigest == digest
		}
		if digest, ok := compacted[repo.EdgeRetainedPayloadDigestKey].(string); ok {
			var legacy any
			if json.Unmarshal(submitted, &legacy) != nil {
				return false
			}
			submittedDigest, err := repo.EdgeRetainedPayloadDigest(legacy)
			return err == nil && submittedDigest == digest
		}
	}
	return equalJSONValues(a, b)
}

func sameCollectionStoragePayloadWithProof(ctx context.Context, tx *gorm.DB, eventID string, stored, submitted json.RawMessage) (bool, error) {
	if !sameCollectionStoragePayload(stored, submitted) {
		return false, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(stored, &fields); err != nil {
		return false, err
	}
	if _, legacy := fields[repo.EdgeRetainedPayloadDigestKey]; !legacy {
		return true, nil
	}
	if _, exact := fields[repo.EdgeRetainedPayloadDigestV2Key]; exact {
		return true, nil
	}
	var same sql.NullBool
	err := tx.WithContext(ctx).Raw(`SELECT (
		SELECT digest=public.edge_sample_retention_digest(?::jsonb #> '{value,sample}',
		 COALESCE(?::jsonb #>> '{value,quality}', ''))
		FROM public.uns_edge_sample_retention_delivery WHERE event_id=?
	)`, string(submitted), string(submitted), eventID).Scan(&same).Error
	if err != nil {
		return false, err
	}
	if !same.Valid {
		return false, ErrCollectionStorageReplayUnverifiable
	}
	return same.Bool, nil
}

func authorizeCollectionStorageWrite(tx *gorm.DB, p repo.CollectionStoragePolicy) error {
	if p.Mode == "both" {
		return tx.Exec("SELECT set_config('public.collection_storage_write',?,true)", p.CollectionID).Error
	}
	return nil
}

// Window staging bypasses the ordinary outbox enqueue path. Validate any
// already-known event identities first so compacted legacy payloads cannot be
// replayed around their retention proof or conflict checks.
func partitionCollectionStorageReplays(ctx context.Context, tx *gorm.DB, p repo.CollectionStoragePolicy, samples []SampleInput) ([]SampleInput, error) {
	events := make([]repo.OutboxEvent, len(samples))
	ids := make([]string, len(samples))
	for i, sample := range samples {
		key := "sample/" + sample.RecordID + "/" + strconv.FormatInt(sample.Time, 10)
		event, err := collectionStorageEvent(p, key, "sample", IngestValue{RecordID: sample.RecordID, Sample: sample.Data, Time: sample.Time, Quality: sample.Quality})
		if err != nil {
			return nil, err
		}
		events[i], ids[i] = event, event.EventID
	}
	priors, err := repo.NewStorageOutboxRepo(tx).GetOutboxPayloads(ctx, ids)
	if err != nil || len(priors) == 0 {
		return samples, err
	}
	fresh := make([]SampleInput, 0, len(samples))
	for i, event := range events {
		stored, exists := priors[event.EventID]
		if !exists {
			fresh = append(fresh, samples[i])
			continue
		}
		same, err := sameCollectionStoragePayloadWithProof(ctx, tx, event.EventID, stored, event.Payload)
		if err != nil {
			return nil, err
		}
		if !same {
			return nil, repo.ErrConflict
		}
	}
	return fresh, nil
}

func routeCollectionSamples(ctx context.Context, tx *gorm.DB, p repo.CollectionStoragePolicy, samples []SampleInput) error {
	if p.TargetCollectionID == "" || p.CenterID == "" {
		return repo.ErrStorageDefinitionPending
	}
	if mirrorWindowEnabled(p.CenterID) && p.Mode == "both" {
		fresh, err := partitionCollectionStorageReplays(ctx, tx, p, samples)
		if err != nil {
			return err
		}
		for _, sample := range fresh {
			value, err := json.Marshal(IngestValue{RecordID: sample.RecordID, Sample: sample.Data, Time: sample.Time, Quality: sample.Quality})
			if err != nil {
				return err
			}
			if len(value) > repo.MaxCollectionStorageValueBytes {
				return ErrData
			}
		}
		if len(fresh) == 0 {
			return nil
		}
		err = stageCollectionStorageWindow(ctx, tx, p, fresh)
		if errors.Is(err, repo.ErrFleetQueueFull) {
			return markCollectionSampleBackfill(tx, p, fresh)
		}
		return err
	}
	events := make([]repo.OutboxEvent, 0, len(samples))
	for _, sample := range samples {
		key := "sample/" + sample.RecordID + "/" + strconv.FormatInt(sample.Time, 10)
		event, err := collectionStorageEvent(p, key, "sample", IngestValue{RecordID: sample.RecordID, Sample: sample.Data, Time: sample.Time, Quality: sample.Quality})
		if err != nil {
			return err
		}
		events = append(events, event)
	}
	err := enqueueCollectionStorageEvents(ctx, tx, p, events)
	if errors.Is(err, repo.ErrFleetQueueFull) && p.Mode == "both" {
		return markCollectionSampleBackfill(tx, p, samples)
	}
	return err
}

func markCollectionSampleBackfill(tx *gorm.DB, p repo.CollectionStoragePolicy, samples []SampleInput) error {
	keys := make([]CollectionStorageWindowSample, 0, len(samples))
	for _, sample := range samples {
		keys = append(keys, CollectionStorageWindowSample{RecordID: sample.RecordID, Time: sample.Time})
	}
	return repo.MarkCollectionSampleBackfill(tx, p, keys)
}

// Preserve the mirrored API's existing payload-conflict contract without
// enrolling pre-existing local Samples when selection was enabled later.
func validateCollectionSampleReplays(ctx context.Context, tx *gorm.DB, p repo.CollectionStoragePolicy, samples []SampleInput, inserted map[repo.SampleKey]bool) error {
	if inserted == nil {
		return nil
	} // COPY inserted every input; no second lookup or encoding.
	wanted := make(map[repo.SampleKey]SampleInput, len(samples))
	keys := make([]repo.CollectionSampleReplayKey, 0)
	for _, sample := range samples {
		key := repo.SampleKey{CollectionID: p.CollectionID, RecordID: sample.RecordID, Millis: sample.Time}
		if prior, ok := wanted[key]; ok {
			if prior.Quality != sample.Quality || !equalJSONValues(prior.Data, sample.Data) {
				return repo.ErrConflict
			}
			continue
		}
		wanted[key] = sample
		if !inserted[key] {
			keys = append(keys, repo.CollectionSampleReplayKey{RecordID: sample.RecordID, Time: sample.Time, EventID: collectionStorageEventID(p.CollectionID, "sample/"+sample.RecordID+"/"+strconv.FormatInt(sample.Time, 10))})
		}
	}
	if len(keys) == 0 {
		return nil
	}
	rows, err := repo.StoredCollectionSamples(tx, p.CollectionID, keys)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if !row.Registered {
			continue
		}
		key := repo.SampleKey{CollectionID: p.CollectionID, RecordID: row.RecordID, Millis: row.Time.UnixMilli()}
		expected := wanted[key]
		var data map[string]any
		if err := decodeNumbers(row.Data, &data); err != nil {
			return err
		}
		if row.Quality != expected.Quality || !equalJSONValues(data, expected.Data) {
			return repo.ErrConflict
		}
	}
	return nil
}

// enqueueCollectionStorageEvents admits and stages prepared deliveries, then binds
// their identities for the caller's post-commit bookkeeping.
func enqueueCollectionStorageEvents(ctx context.Context, tx *gorm.DB, p repo.CollectionStoragePolicy, events []repo.OutboxEvent, bindRetention ...bool) error {
	ids := make([]string, 0, len(events))
	for _, event := range events {
		ids = append(ids, event.EventID)
	}
	store := repo.NewStorageOutboxRepo(tx)
	prior, err := store.GetOutboxPayloads(ctx, ids)
	if err != nil {
		return err
	}
	pending := make([]repo.OutboxEvent, 0, len(events))
	payloads := make([]json.RawMessage, 0, len(events))
	for _, event := range events {
		if old, ok := prior[event.EventID]; ok {
			same, err := sameCollectionStoragePayloadWithProof(ctx, tx, event.EventID, old, event.Payload)
			if err != nil {
				return err
			}
			if !same {
				return repo.ErrConflict
			}
			continue
		}
		prior[event.EventID] = event.Payload
		pending = append(pending, event)
		payloads = append(payloads, event.Payload)
	}
	if len(pending) > 0 {
		var err error
		if p.Mode == "both" {
			err = repo.CheckCollectionSampleAdmission(tx, payloads)
		} else if len(pending) == 1 {
			err = repo.CheckCollectionStorageAdmission(tx, int64(len(payloads[0])))
		} else {
			err = repo.CheckCollectionStorageBatchAdmission(tx, payloads)
		}
		if err != nil {
			return err
		}
		if err := store.EnqueueSampleStorageOutboxBatch(ctx, pending); err != nil {
			return err
		}
		if p.Mode == "both" && (len(bindRetention) == 0 || bindRetention[0]) {
			pendingIDs := make([]string, 0, len(pending))
			for _, event := range pending {
				pendingIDs = append(pendingIDs, event.EventID)
			}
			if err := repo.RecordEdgeSampleRetentionDeliveries(ctx, tx, pendingIDs); err != nil {
				return err
			}
		}
	}
	for _, event := range events {
		repo.RecordCollectionDelivery(ctx, repo.CollectionStorageDelivery{EventID: event.EventID, Policy: p})
	}
	return nil
}
func storageRecord(ctx context.Context, tx *gorm.DB, id, rid string, revision int64, value map[string]any) (repo.UnsRecord, bool, error) {
	p, err := repo.CollectionStorage(tx, id)
	if err != nil || p.Mode == "local" {
		return repo.UnsRecord{}, false, err
	}
	if revision != 0 {
		return repo.UnsRecord{}, false, repo.ErrStorageOperation
	}
	now := time.Now().UnixMilli()
	only, err := RouteCollectionWrite(ctx, tx, id, uuid.NewString(), "create", IngestValue{RecordID: rid, Record: value, Time: now})
	return repo.UnsRecord{CollectionID: id, ID: rid, Data: mustJSON(value), UpdatedAt: now, DeliveryState: "pendingUpload"}, only, err
}
func remoteStorageMap(ctx context.Context, id, op string, body any) (map[string]any, bool, error) {
	raw, routed, err := repo.ReadCollectionStorage(ctx, id, op, body)
	if err != nil || !routed {
		return nil, routed, err
	}
	var out map[string]any
	err = decodeNumbers(raw, &out)
	return out, true, err
}

func StorageSchemaCompatible(source, target *Schema) bool { return compatibleSchema(source, target) }
