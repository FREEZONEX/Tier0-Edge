package unsmeta

import (
	"context"
	"encoding/json"
	"strconv"
	"time"

	"backend/internal/repo"
	"gorm.io/gorm"
)

// PrelockedSampleAppend preserves each item's outcome and routed delivery IDs.
// A nil result leaves validation and diagnostics to the ordinary item writer.
type PrelockedSampleAppend struct {
	Written     []bool
	Mode        string
	DeliveryIDs [][]string
}

// AppendPrelockedSamples is only for an atomic batch whose complete parent lock
// set and ordinary Sample write gate have already been acquired by the caller.
func (s *Service) AppendPrelockedSamples(ctx context.Context, tx *gorm.DB, collectionID, recordID string, samples []SampleInput, individualSemantics bool) (*PrelockedSampleAppend, error) {
	scope := scopedRecordWriter(ctx, tx)
	if scope == nil || !scope.locked[repo.UnsRecordLock{CollectionID: collectionID, RecordID: recordID}] {
		return nil, nil
	}
	policy, err := repo.CollectionStorage(tx, collectionID)
	if err != nil {
		return nil, err
	}
	if policy.Mode != "local" && policy.Mode != "both" {
		return nil, nil
	}
	if individualSemantics && policy.Mode != "local" {
		return nil, nil // Remote delivery admission and backfill remain per item.
	}
	_, doc, err := writableCollection(ctx, tx, collectionID)
	if err != nil {
		if policy.Mode == "local" {
			return nil, err
		}
		return nil, nil
	}
	if doc.SampleSchema == nil || !doc.SamplePolicy.StoreHistory() {
		return nil, nil
	}
	parent, err := repo.NewUnsMetaRepo(tx).Record(ctx, collectionID, recordID)
	if err != nil {
		return nil, nil
	}
	schema, err := doc.RecordSampleSchema(parent.Data)
	if err != nil {
		if policy.Mode == "local" {
			return nil, err
		}
		return nil, nil
	}
	now := time.Now().UTC()
	rows := make([]repo.UnsSample, 0, len(samples))
	events := make([]repo.MetadataResourceEvent, 0, len(samples))
	var seen map[int64]bool
	if policy.Mode == "both" {
		seen = make(map[int64]bool, len(samples))
	}
	for _, sample := range samples {
		// Mirrored duplicate keys keep their sequential replay/value checks.
		if policy.Mode == "both" && seen[sample.Time] || sample.RecordID != recordID || sample.Time <= 0 || sample.Time > 253402300799999 ||
			len(sample.Quality) > 64 || sample.Data == nil {
			return nil, nil
		}
		// The item API checks the Collection schema even for empty non-Good values.
		if (individualSemantics || policy.Mode == "both") && doc.SampleSchemaMode != RecordSampleSchemaMode {
			if _, reason := doc.SampleSchema.Explain(sample.Data); reason != "" {
				return nil, nil
			}
		} else if validateSampleWithQuality(schema, sample.Data, sample.Quality) != nil {
			return nil, nil
		}
		if seen != nil {
			seen[sample.Time] = true
		}
		data, err := json.Marshal(sample.Data)
		if err != nil {
			return nil, nil
		}
		// JSON strings can grow to six bytes per input byte. The remaining
		// SampleInput fields and single-item framing fit within 128 bytes.
		// Encode the envelope only near the existing exact request limit.
		if len(data)+6*(len(recordID)+len(sample.Quality))+128 > maxMetadataInputBytes {
			envelope := sample
			envelope.Data = nil
			header, err := json.Marshal([1]SampleInput{envelope})
			if err != nil || len(header)-len("null")+len(data) > maxMetadataInputBytes {
				return nil, nil
			}
		}
		rows = append(rows, repo.UnsSample{CollectionID: collectionID, RecordID: recordID,
			Time: time.UnixMilli(sample.Time).UTC(), ReceivedAt: now, Quality: sample.Quality, Data: data})
		events = append(events, sampleEvent(collectionID, sample, now))
	}
	batchCtx, deliveries := repo.CaptureCollectionDelivery(ctx)
	result := &PrelockedSampleAppend{Mode: policy.Mode, Written: make([]bool, len(samples))}
	appendRows := func(write *gorm.DB) error {
		if err := authorizeCollectionStorageWrite(write, policy); err != nil {
			return err
		}
		inserted, err := repo.InsertPrelockedSampleBatch(write, rows)
		if err != nil {
			return err
		}
		if policy.Mode == "both" {
			if err := validateCollectionSampleReplays(batchCtx, write, policy, samples, inserted); err != nil {
				return err
			}
		}
		created := events[:0]
		var fresh []SampleInput
		if policy.Mode == "both" {
			fresh = make([]SampleInput, 0, len(samples))
		}
		for i, row := range rows {
			key := row.Key()
			if inserted == nil || inserted[key] {
				result.Written[i] = true
				stageRealtimeSampleEvent(write, events[i], doc.SamplePolicy.PublishRealtime())
				created = append(created, events[i])
				if fresh != nil {
					fresh = append(fresh, samples[i])
				}
				delete(inserted, key)
			}
		}
		if len(created) == 0 {
			return nil
		}
		if policy.Mode == "both" {
			if err := routeCollectionSamples(batchCtx, write, policy, fresh); err != nil {
				return err
			}
		}
		if individualSemantics {
			// A shared notification budget must not drop messages that could
			// fit in the original per-item transactions.
			return repo.StageProgramWindowEvents(batchCtx, write, created)
		}
		return repo.EnqueueCollectionEventBatch(batchCtx, write, collectionID, created)
	}
	if policy.Mode == "local" {
		// Keep the established local fast path and its direct error behavior.
		err = appendRows(tx)
	} else {
		// Speculative mirror work needs a real savepoint even when the atomic
		// writer disabled per-item savepoints. Restore Go notification buffers too,
		// so fallback retains the original item diagnostic without leaked events.
		// Preserve the pinned context so InsertSamples still uses binary COPY.
		nested := tx.Session(&gorm.Session{})
		nested.Config.DisableNestedTransaction = false
		err = repo.MetadataEventTransaction(tx.Statement.Context, nested, appendRows)
	}
	if err != nil {
		if policy.Mode == "local" {
			return nil, err
		}
		if rollback := tx.Exec("SELECT 1").Error; rollback != nil {
			return nil, err
		}
		return nil, nil
	}
	if len(*deliveries) == 0 {
		return result, nil
	}
	result.DeliveryIDs = make([][]string, len(samples))
	deliveryIDs := make(map[string][]string, len(*deliveries))
	for _, delivery := range *deliveries {
		deliveryIDs[delivery.EventID] = append(deliveryIDs[delivery.EventID], delivery.EventID)
	}
	for i, sample := range samples {
		id := collectionStorageEventID(collectionID, "sample/"+recordID+"/"+strconv.FormatInt(sample.Time, 10))
		result.DeliveryIDs[i] = deliveryIDs[id]
	}
	return result, nil
}
