package unsmeta

import (
	"context"
	"encoding/json"
	"time"

	"backend/internal/repo"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type FleetRecordInput struct {
	ID     string
	Create bool
	Data   map[string]any
}

type FleetRecordStep struct {
	ID       string
	Mutation bool
	Create   bool
}
type fleetRecordSequenceKey struct{}
type fleetRecordSequence struct {
	connection   gorm.ConnPool
	collectionID string
	doc          Document
	records      map[string]repo.UnsRecord
}

// PrepareFleetRecordSequence snapshots all locked parents once for a fixed
// Collection schema. Samples must already have a parent at their original
// input position; delaying their physical COPY cannot make a future create
// retroactively authorize them. Record UPDATEs still execute at every layer.
func PrepareFleetRecordSequence(ctx context.Context, collectionID string, steps []FleetRecordStep) (context.Context, bool, error) {
	tx := repo.GetUnsConn(ctx)
	scope := scopedRecordWriter(ctx, tx)
	if scope == nil {
		return ctx, false, nil
	}
	if err := repo.RequireLocalCollectionStorage(tx, collectionID); err != nil {
		return ctx, true, err
	}
	_, doc, err := writableCollection(ctx, tx, collectionID)
	if err != nil {
		return ctx, true, err
	}
	if doc.SampleSchemaMode == RecordSampleSchemaMode {
		return ctx, false, nil
	}
	for _, index := range doc.Indexes {
		if index.Unique {
			return ctx, false, nil
		}
	}
	ids := make([]string, 0, len(steps))
	seen := map[string]bool{}
	for _, step := range steps {
		if !scope.locked[repo.UnsRecordLock{CollectionID: collectionID, RecordID: step.ID}] {
			return ctx, false, nil
		}
		if !seen[step.ID] {
			ids = append(ids, step.ID)
			seen[step.ID] = true
		}
	}
	var rows []repo.UnsRecord
	if err := tx.Unscoped().Clauses(clause.Locking{Strength: "UPDATE"}).Where("collection_id=? AND id IN ?", collectionID, ids).Find(&rows).Error; err != nil {
		return ctx, true, err
	}
	state := &fleetRecordSequence{connection: tx.Statement.ConnPool, collectionID: collectionID, doc: doc, records: make(map[string]repo.UnsRecord, len(rows))}
	exists := make(map[string]bool, len(rows))
	for _, row := range rows {
		// Keep leases, acquisition ownership and recycled Records on the
		// existing path, which supplies their established item error semantics.
		if row.DeletedAt.Valid || row.SourceID != nil || CheckRecordLease(ctx, row) != nil {
			return ctx, false, nil
		}
		state.records[row.ID] = row
		exists[row.ID] = true
	}
	for _, step := range steps {
		if step.Mutation {
			if step.Create && exists[step.ID] {
				return ctx, true, repo.ErrConflict
			}
			exists[step.ID] = true
		} else if !exists[step.ID] {
			return ctx, true, repo.ErrNotFound
		}
	}
	return context.WithValue(ctx, fleetRecordSequenceKey{}, state), true, nil
}

// SaveFleetRecords batches independent after-images for the authenticated
// Center writer. A false result delegates shared unique constraints to the
// ordinary ordered business path. Per-Record schema transitions still use the
// same history/reference guard as SaveRecord under the caller's identity locks.
// Business rows, Sample writes and delivery receipts belong to the caller's
// enclosing MetadataEventTransaction.
func (s *Service) SaveFleetRecords(ctx context.Context, collectionID string, inputs []FleetRecordInput) (bool, error) {
	tx := repo.GetUnsConn(ctx)
	if len(inputs) == 0 || scopedRecordWriter(ctx, tx) == nil {
		return false, nil
	}
	if credential, _ := ctx.Value(recordLeaseKey{}).(recordLeaseCredential); credential.Token != "" || credential.Release {
		return false, nil
	}
	prepared, _ := ctx.Value(fleetRecordSequenceKey{}).(*fleetRecordSequence)
	if prepared != nil && (prepared.connection != tx.Statement.ConnPool || prepared.collectionID != collectionID) {
		prepared = nil
	}
	var doc Document
	var err error
	if prepared != nil {
		doc = prepared.doc
	} else {
		if err := repo.RequireLocalCollectionStorage(tx, collectionID); err != nil {
			return true, err
		}
		_, doc, err = writableCollection(ctx, tx, collectionID)
		if err != nil {
			return true, err
		}
	}
	for _, index := range doc.Indexes {
		if index.Unique {
			return false, nil
		}
	}
	ids := make([]string, 0, len(inputs))
	seen := make(map[string]bool, len(inputs))
	for _, input := range inputs {
		if seen[input.ID] || !scopedRecordWriter(ctx, tx).locked[repo.UnsRecordLock{CollectionID: collectionID, RecordID: input.ID}] {
			return false, nil
		}
		seen[input.ID] = true
		ids = append(ids, input.ID)
	}
	write := func(tx *gorm.DB) error {
		var old map[string]repo.UnsRecord
		if prepared != nil {
			old = prepared.records
		} else {
			var prior []repo.UnsRecord
			if err := tx.Unscoped().Clauses(clause.Locking{Strength: "UPDATE"}).Where("collection_id=? AND id IN ?", collectionID, ids).Find(&prior).Error; err != nil {
				return err
			}
			old = make(map[string]repo.UnsRecord, len(prior))
			for _, row := range prior {
				old[row.ID] = row
			}
		}
		creates := make([]repo.UnsRecord, 0, len(inputs))
		updates := make([]repo.UnsRecord, 0, len(inputs))
		events := make([]repo.MetadataResourceEvent, 0, len(inputs))
		now := time.Now().UnixMilli()
		for _, input := range inputs {
			if !ValidID(input.ID) {
				return ErrInvalid
			}
			if input.Data == nil {
				return ErrData
			}
			raw, err := json.Marshal(input.Data)
			if err != nil || len(raw) > repo.MaxCollectionStorageValueBytes {
				return ErrInvalid
			}
			var value map[string]any
			if decodeNumbers(raw, &value) != nil {
				return ErrInvalid
			}
			if _, exists := value["_id"]; exists {
				return ErrData
			}
			if _, exists := value["_meta"]; exists {
				return ErrData
			}
			if doc.RecordSchema == nil || !doc.RecordSchema.accepts(value) {
				return ErrData
			}
			row, exists := old[input.ID]
			if row.DeletedAt.Valid || input.Create && exists {
				return repo.ErrConflict
			}
			if err := CheckRecordLease(ctx, row); err != nil {
				return err
			}
			if row.SourceID != nil {
				return ErrReferenced
			}
			if doc.SampleSchemaMode == RecordSampleSchemaMode {
				if err := doc.validateRecordSamples(tx, row, value, nil, "", false); err != nil {
					return err
				}
			}
			if exists {
				var before any
				if err := decodeNumbers(row.Data, &before); err != nil {
					return err
				}
				if equalJSONValues(before, value) {
					continue
				}
			} else {
				row.CollectionID, row.ID, row.CreatedAt = collectionID, input.ID, now
			}
			row.Data, row.UpdatedAt, row.Revision = raw, now, row.Revision+1
			if exists {
				updates = append(updates, row)
			} else {
				creates = append(creates, row)
			}
			events = append(events, repo.MetadataResourceEvent{
				MessageID:    programOutputID("record", int(row.Revision), collectionID, row.ID),
				CollectionID: collectionID, RecordID: row.ID, ReceivedAt: now,
				Data: IngestValue{RecordID: row.ID, Record: value, Time: now}, Change: "record",
			})
		}
		if err := repo.WriteProgramRecords(tx, creates, updates, now); err != nil {
			return err
		}
		if err := repo.EnqueueCollectionEventBatch(ctx, tx, collectionID, events); err != nil {
			return err
		}
		if prepared != nil {
			for _, row := range creates {
				old[row.ID] = row
			}
			for _, row := range updates {
				old[row.ID] = row
			}
		}
		return nil
	}
	if prepared != nil {
		err = write(tx)
	} else {
		err = repo.NewUnsMetaRepo(ctx).Transaction(ctx, write)
	}
	return true, err
}
