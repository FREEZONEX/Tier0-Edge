package unsmeta

import (
	"context"
	"time"

	"backend/internal/repo"
	"backend/internal/streamexec"
	"gorm.io/gorm"
)

// validateCollectionSamples is shared by ordinary writes and the authenticated
// prelocked Center path. Parent-specific schemas are checked under the locks.
func validateCollectionSamples(doc Document, samples []SampleInput) error {
	for _, sample := range samples {
		if !ValidID(sample.RecordID) || sample.Time <= 0 || sample.Time > 253402300799999 ||
			len(sample.Quality) > 64 || sample.Data == nil ||
			(doc.SampleSchemaMode != RecordSampleSchemaMode && validateSampleWithQuality(doc.SampleSchema, sample.Data, sample.Quality) != nil) {
			return ErrData
		}
	}
	return nil
}

type sampleParentRow struct {
	ID       string
	Data     []byte
	Revision int64
	Instance string
}

// writeCollectionSampleRows keeps persistence, replay validation, inserted keys,
// mirror routing and notifications identical for both ordinary and Fleet writes.
func (s *Service) writeCollectionSampleRows(ctx context.Context, tx *gorm.DB, collectionID string, doc Document, samples []SampleInput, policy repo.CollectionStoragePolicy, insertedKeys map[repo.SampleKey]struct{}) (int, error) {
	return s.writeCollectionSampleRowsWithParents(ctx, tx, collectionID, doc, samples, policy, insertedKeys, nil)
}

func (s *Service) writeCollectionSampleRowsWithParents(ctx context.Context, tx *gorm.DB, collectionID string, doc Document, samples []SampleInput, policy repo.CollectionStoragePolicy, insertedKeys map[repo.SampleKey]struct{}, parentRows []sampleParentRow) (int, error) {
	if !doc.SamplePolicy.StoreHistory() && insertedKeys != nil {
		return 0, ErrSampleHistoryDisabled
	}
	started := time.Now()
	now := time.Now().UTC()
	rows := make([]repo.UnsSample, 0, len(samples))
	events := make([]repo.MetadataResourceEvent, 0, len(samples))
	parents := make(map[string]*Schema)
	ids := make([]string, 0, len(samples))
	seen := make(map[string]bool, len(samples))
	for _, sample := range samples {
		if !seen[sample.RecordID] {
			seen[sample.RecordID] = true
			ids = append(ids, sample.RecordID)
		}
	}
	if parentRows == nil {
		columns := "id"
		if insertedKeys == nil && doc.SamplePolicy.PublishRealtime() {
			columns += ", revision, COALESCE(realtime_instance::text, 'legacy') AS instance"
		}
		if doc.SampleSchemaMode == RecordSampleSchemaMode {
			columns += ", CASE WHEN data->'sampleSchema' IS NULL THEN '{}'::jsonb ELSE jsonb_build_object('sampleSchema',data->'sampleSchema') END AS data"
		}
		if err := tx.Model(&repo.UnsRecord{}).Select(columns).Where("collection_id=? AND id IN ?", collectionID, ids).Find(&parentRows).Error; err != nil {
			return 0, err
		}
	}
	if len(parentRows) != len(ids) {
		return 0, repo.ErrNotFound
	}
	for _, row := range parentRows {
		if insertedKeys == nil && doc.SamplePolicy.PublishRealtime() {
			repo.StageRealtimeRecordVersion(tx, collectionID, row.ID, row.Revision, row.Instance)
		}
		schema, err := doc.RecordSampleSchema(row.Data)
		if err != nil {
			return 0, err
		}
		parents[row.ID] = schema
	}
	for _, sample := range samples {
		schema := parents[sample.RecordID]
		if doc.SampleSchemaMode == RecordSampleSchemaMode {
			if err := validateSampleWithQuality(schema, sample.Data, sample.Quality); err != nil {
				return 0, err
			}
		}
		rows = append(rows, sampleRow(collectionID, sample, now))
		events = append(events, sampleEvent(collectionID, sample, now))
	}
	if insertedKeys != nil {
		streamexec.ObservePhase(ctx, "fleet-center-schema", started, len(samples))
	}
	if !doc.SamplePolicy.StoreHistory() {
		for _, event := range events {
			stageRealtimeSampleEvent(tx, event, doc.SamplePolicy.PublishRealtime())
		}
		return 0, repo.EnqueueCollectionEventBatch(ctx, tx, collectionID, events)
	}
	started = time.Now()
	var keys map[repo.SampleKey]bool
	var err error
	if center, _ := ctx.Value(fleetSampleRowsKey{}).(bool); center {
		keys, err = repo.InsertFleetSamples(tx, rows)
	} else {
		keys, err = repo.InsertSamples(tx, rows)
	}
	if insertedKeys != nil {
		streamexec.ObservePhase(ctx, "fleet-center-sample-copy", started, len(rows))
	}
	if err != nil {
		return 0, err
	}
	if policy.Mode == "both" {
		if err := validateCollectionSampleReplays(ctx, tx, policy, samples, keys); err != nil {
			return 0, err
		}
	}
	if insertedKeys != nil {
		for _, row := range rows {
			key := row.Key()
			if keys == nil || keys[key] {
				insertedKeys[key] = struct{}{}
			}
		}
	}
	created := sampleEventsForInsert(rows, events, keys)
	if policy.Mode == "both" && len(created) != len(samples) {
		// A retention tombstone can suppress the local row without surfacing an
		// insert error. Still validate the original delivery/proof before
		// reporting a replay as accepted.
		if _, err := partitionCollectionStorageReplays(ctx, tx, policy, samples); err != nil {
			return 0, err
		}
	}
	for _, event := range created {
		stageRealtimeSampleEvent(tx, event, doc.SamplePolicy.PublishRealtime())
	}
	inserted := len(created)
	if len(created) > 0 {
		if policy.Mode == "both" {
			deliveries := make([]SampleInput, 0, len(created))
			for _, event := range created {
				value := event.Data.(IngestValue)
				deliveries = append(deliveries, SampleInput{RecordID: value.RecordID, Time: value.Time, Quality: value.Quality, Data: value.Sample})
			}
			if err := routeCollectionSamples(ctx, tx, policy, deliveries); err != nil {
				return 0, err
			}
		}
		started = time.Now()
		err := repo.EnqueueCollectionEventBatch(ctx, tx, collectionID, created)
		if insertedKeys != nil {
			streamexec.ObservePhase(ctx, "fleet-center-notifications", started, len(created))
		}
		return inserted, err
	}
	return inserted, nil
}

func stageRealtimeSampleEvent(tx *gorm.DB, event repo.MetadataResourceEvent, enabled bool) {
	if !enabled {
		return
	}
	value, ok := event.Data.(IngestValue)
	if !ok || value.Sample == nil {
		return
	}
	repo.StageRealtimeSample(tx, repo.CommittedProgramSample{CollectionID: event.CollectionID, RecordID: event.RecordID,
		Values: value.Sample, SampleTimeMS: value.Time, ReceivedAt: event.ReceivedAt, Quality: value.Quality, RealtimeEnabled: true})
}
