package unsmeta

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"time"

	"backend/internal/repo"

	"gorm.io/gorm"
)

// The transaction already holds the metadata gate and every target Record
// lock. Validate successive after-images in input order. An OPC UA server can
// deliver several queued samples for one monitored item in a single Publish.
func writeSourceRecordSamples(ctx context.Context, tx *gorm.DB, docs map[string]Document, writes []ProgramWrite, samples []repo.UnsSample, events []repo.MetadataResourceEvent, policies map[string]repo.CollectionStoragePolicy, hasMirrors, ordered bool) error {
	occurrences := make(map[repo.UnsRecordLock]int)
	ids := make(map[string][]string)
	overwritten := []string{}
	compare := hasMirrors
	for i, w := range writes {
		if len(w.Unset) > 0 || len(w.Value.Record) == 0 {
			compare = true
		}
		key := repo.UnsRecordLock{CollectionID: w.CollectionID, RecordID: w.Value.RecordID}
		if _, seen := occurrences[key]; seen {
			continue
		}
		ids[w.CollectionID] = append(ids[w.CollectionID], w.Value.RecordID)
		occurrences[key] = 0
		// Only the first patch for an identity applies to the stored row. Its
		// overwritten fields are unnecessary when reconstructing the after-image.
		if i == 0 {
			for field := range w.Value.Record {
				overwritten = append(overwritten, field)
			}
			continue
		}
		common := overwritten[:0]
		for _, field := range overwritten {
			if _, present := w.Value.Record[field]; present {
				common = append(common, field)
			}
		}
		overwritten = common
	}
	// Static point collectors can avoid submitting an UPDATE altogether. For
	// their comparison keep the fields that the patch sets as well.
	if compare {
		overwritten = nil
	}
	existing, err := repo.LoadProgramRecordParents(tx, ids, overwritten)
	if err != nil {
		return err
	}
	parents := make(map[repo.UnsRecordLock]repo.ProgramRecordParent, len(existing))
	for _, row := range existing {
		if row.DeletedAt.Valid {
			return ErrInvalid // Restore tombstones with the normal lease/revision path.
		}
		parents[repo.UnsRecordLock{CollectionID: row.CollectionID, RecordID: row.ID}] = row
	}
	type recordUpdates struct{ creates, updates []repo.UnsRecord }
	var rounds []recordUpdates
	schemas := make(map[string]*Schema)
	schemaFor := func(doc Document, declared json.RawMessage) (*Schema, error) {
		if len(declared) == 0 {
			return doc.SampleSchema, nil
		}
		if cached := schemas[string(declared)]; cached != nil {
			return cached, nil
		}
		schema, err := doc.EffectiveSampleSchema(map[string]any{"sampleSchema": declared})
		if err == nil {
			schemas[string(declared)] = schema
		}
		return schema, err
	}
	now := time.Now().UnixMilli()
	snapshots := make(map[string][]collectorRecordSnapshot)
	for i, write := range writes {
		key := repo.UnsRecordLock{CollectionID: write.CollectionID, RecordID: write.Value.RecordID}
		old := parents[key]
		n := occurrences[key]
		occurrences[key]++
		after, changed, err := resolveProgramRecordPatch(write, old.UnsRecord, compare)
		if err != nil {
			return err
		}
		doc := docs[write.CollectionID]
		data := mustJSON(after)
		if len(data) > 256*1024 || !doc.RecordSchema.accepts(after) {
			return ErrData
		}
		var declared json.RawMessage
		if doc.SampleSchemaMode == RecordSampleSchemaMode {
			if field, ok := after["sampleSchema"]; ok {
				declared = mustJSON(field)
			}
			schema, err := schemaFor(doc, declared)
			if err != nil {
				return err
			}
			if err := validateSampleWithQuality(schema, write.Value.Sample, write.Value.Quality); err != nil {
				return err
			}
			if old.ID != "" {
				prior, err := schemaFor(doc, old.Declared)
				if err != nil {
					return err
				}
				if err := validateSchemaTransition(tx, old.UnsRecord, prior, schema, n != 0); err != nil {
					return err
				}
			}
		}
		row := repo.UnsRecord{CollectionID: write.CollectionID, ID: write.Value.RecordID, Revision: 1, Data: data, CreatedAt: now, UpdatedAt: now}
		if ordered {
			// Unique fields can depend on an earlier write to a different
			// Record, so retain input ordering even with a mirrored target.
			if old.ID == "" || changed {
				if err := setCollectorStorageScope(tx, policies[write.CollectionID]); err != nil {
					return err
				}
				var creates, updates []repo.UnsRecord
				if old.ID == "" {
					creates = []repo.UnsRecord{row}
				} else {
					updates = []repo.UnsRecord{row}
				}
				if err := repo.WriteProgramRecords(tx, creates, updates, now); err != nil {
					return err
				}
			}
		} else {
			if n == len(rounds) {
				rounds = append(rounds, recordUpdates{})
			}
			if old.ID == "" {
				rounds[n].creates = append(rounds[n].creates, row)
			} else if changed {
				rounds[n].updates = append(rounds[n].updates, row)
			}
		}
		if policies[write.CollectionID].Mode == "both" {
			value := IngestValue{RecordID: write.Value.RecordID, Record: after, Time: write.Value.Time}
			snapshots[write.CollectionID] = append(snapshots[write.CollectionID], collectorRecordSnapshot{
				Key: events[i].MessageID, Value: value, Changed: changed,
			})
		}
		parents[key] = repo.ProgramRecordParent{UnsRecord: row, Declared: declared}
		if changed {
			write.Value.Record = after
		} else {
			write.Value.Record = nil
		}
		events[i].Data = write.Value
	}
	for _, round := range rounds {
		if !hasMirrors {
			if err := repo.WriteProgramRecords(tx, round.creates, round.updates, now); err != nil {
				return err
			}
			continue
		}
		groups := make(map[string]*recordUpdates)
		group := func(id string) *recordUpdates {
			if groups[id] == nil {
				groups[id] = &recordUpdates{}
			}
			return groups[id]
		}
		for _, row := range round.creates {
			g := group(row.CollectionID)
			g.creates = append(g.creates, row)
		}
		for _, row := range round.updates {
			g := group(row.CollectionID)
			g.updates = append(g.updates, row)
		}
		for _, collection := range slices.Sorted(maps.Keys(groups)) {
			if err := setCollectorStorageScope(tx, policies[collection]); err != nil {
				return err
			}
			g := groups[collection]
			if err := repo.WriteProgramRecords(tx, g.creates, g.updates, now); err != nil {
				return err
			}
		}
	}
	for _, collection := range slices.Sorted(maps.Keys(snapshots)) {
		if err := stageCollectorRecordBackfill(ctx, tx, policies[collection], snapshots[collection]); err != nil {
			return err
		}
	}
	if !hasMirrors {
		policies = nil
	}
	return appendSourceRecordSamples(ctx, tx, docs, samples, events, policies)
}

// The database guard and retention generation apply to the active Collection.
// Empty scope also clears it before a local write in a mixed batch.
func setCollectorStorageScope(tx *gorm.DB, policy repo.CollectionStoragePolicy) error {
	if policy.Mode == "both" {
		return authorizeCollectionStorageWrite(tx, policy)
	}
	return tx.Exec("SELECT set_config('public.collection_storage_write','',true)").Error
}

func appendSourceRecordSamples(ctx context.Context, tx *gorm.DB, docs map[string]Document, samples []repo.UnsSample, events []repo.MetadataResourceEvent, policies map[string]repo.CollectionStoragePolicy) error {
	groups := make(map[string][]int)
	for i, sample := range samples {
		if !docs[sample.CollectionID].SamplePolicy.StoreHistory() {
			continue
		}
		collection := ""
		if policies[sample.CollectionID].Mode == "both" {
			collection = sample.CollectionID
		}
		groups[collection] = append(groups[collection], i)
	}
	created := make([]bool, len(samples))
	for _, collection := range slices.Sorted(maps.Keys(groups)) {
		policy := policies[collection]
		if policies != nil {
			if err := setCollectorStorageScope(tx, policy); err != nil {
				return err
			}
		}
		indexes := groups[collection]
		stored := make([]repo.UnsSample, len(indexes))
		for i, index := range indexes {
			stored[i] = samples[index]
		}
		var inserted map[repo.SampleKey]bool
		var err error
		if policy.Mode == "both" {
			inserted, err = repo.InsertCollectorSamplesWithBackfill(tx, policy, stored)
		} else {
			inserted, err = repo.InsertSamples(tx, stored)
		}
		if err != nil {
			return err
		}
		for i, row := range stored {
			key := row.Key()
			if inserted != nil && !inserted[key] {
				continue
			}
			delete(inserted, key)
			created[indexes[i]] = true
		}
	}
	published := events[:0]
	for i, event := range events {
		value := event.Data.(IngestValue)
		written := !docs[event.CollectionID].SamplePolicy.StoreHistory() || created[i]
		stageProgramSample(tx, event, !written, docs[event.CollectionID].SamplePolicy.PublishRealtime())
		if written {
			if value.Record != nil {
				event.Change = "record-sample"
			}
		} else {
			if value.Record == nil {
				continue
			}
			value.Sample = nil
			event.Data, event.Change = value, "record"
		}
		published = append(published, event)
	}
	return repo.StageProgramWindowEvents(ctx, tx, published)
}
