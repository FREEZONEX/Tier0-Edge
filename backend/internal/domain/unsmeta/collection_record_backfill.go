package unsmeta

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"

	"backend/internal/repo"

	"gorm.io/gorm"
)

type collectorRecordSnapshot struct {
	Key     string
	Value   IngestValue
	Changed bool
}

func stageCollectorRecordBackfill(ctx context.Context, tx *gorm.DB, policy repo.CollectionStoragePolicy, snapshots []collectorRecordSnapshot) error {
	if len(snapshots) == 0 {
		return nil
	}
	encodedPolicy, err := json.Marshal(policy)
	if err != nil {
		return err
	}
	ids := make([]string, 0, len(snapshots))
	seen := make(map[string]bool, len(snapshots))
	for _, snapshot := range snapshots {
		id := snapshot.Value.RecordID
		if !seen[id] {
			ids = append(ids, id)
			seen[id] = true
		}
	}
	hashes, err := repo.RecordBackfillLatest(tx.WithContext(ctx), policy, ids)
	if err != nil {
		return err
	}
	rows := make([]repo.CollectionRecordBackfill, 0, len(snapshots))
	changed := make(map[string]bool, len(ids))
	for _, snapshot := range snapshots {
		value := snapshot.Value
		record, err := json.Marshal(value.Record)
		if err != nil {
			return err
		}
		digest := sha256.Sum256(record)
		hash := hex.EncodeToString(digest[:])
		if !snapshot.Changed && hashes[value.RecordID] == hash {
			continue
		}
		hashes[value.RecordID], changed[value.RecordID] = hash, true
		value.Sample, value.Quality = nil, ""
		body, err := json.Marshal(value)
		if err != nil {
			return err
		}
		rows = append(rows, repo.CollectionRecordBackfill{
			CenterID: policy.CenterID, CollectionID: policy.CollectionID, DestinationRevision: policy.Revision,
			TargetCollectionID: policy.TargetCollectionID, RecordID: value.RecordID, EventID: collectionStorageEventID(policy.CollectionID, snapshot.Key),
			ReceivePolicy: encodedPolicy, Value: body,
		})
	}
	latest := make([]repo.CollectionRecordBackfillLatest, 0, len(changed))
	for _, id := range ids {
		if changed[id] {
			latest = append(latest, repo.CollectionRecordBackfillLatest{
				CenterID: policy.CenterID, CollectionID: policy.CollectionID, DestinationRevision: policy.Revision, RecordID: id, RecordHash: hashes[id],
			})
		}
	}
	return repo.SaveCollectionRecordBackfill(tx.WithContext(ctx), rows, latest)
}

// StageCollectionStorageRecordBackfill admits consecutive snapshots into the
// existing Fleet queue. Deleting the durable origin and enqueueing share a
// transaction so a restart observes either the snapshots or the outbox.
func StageCollectionStorageRecordBackfill(ctx context.Context, destination repo.CollectionRecordBackfillDestination, limit int) (int, error) {
	if destination.ID <= 0 || destination.TargetCollectionID == "" || limit <= 0 || limit > repo.MaxProgramSourceSampleBatch {
		return 0, repo.ErrInvalidArgument
	}
	staged := 0
	err := repo.GetUnsConn(ctx).WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL lock_timeout='500ms'").Error; err != nil {
			return err
		}
		if err := lockMetadata(tx, true); err != nil {
			return err
		}
		locked, err := repo.LockCollectionRecordBackfillWorker(tx)
		if err != nil || !locked {
			return err
		}
		rows, err := repo.CollectionRecordBackfillPage(tx, destination, limit)
		if err != nil || len(rows) == 0 {
			return err
		}
		var original repo.CollectionStoragePolicy
		if err := json.Unmarshal(rows[0].ReceivePolicy, &original); err != nil {
			return err
		}
		resolved, err := repo.ResolveCollectorStoragePolicy(tx, original)
		if errors.Is(err, repo.ErrStorageDefinitionPending) || err == nil && resolved.TargetCollectionID != destination.TargetCollectionID {
			return nil
		}
		if err != nil {
			return err
		}
		store := repo.NewStorageOutboxRepo(tx)
		events := make([]repo.OutboxEvent, 0, len(rows))
		ids := make([]string, 0, len(rows))
		for _, row := range rows {
			if row.TargetCollectionID != rows[0].TargetCollectionID {
				break // resolve each pinned or unresolved prefix independently
			}
			var value IngestValue
			if err := decodeNumbers(row.Value, &value); err != nil {
				return err
			}
			body, err := json.Marshal(value)
			if err != nil {
				return err
			}
			if len(body) > repo.MaxCollectionStorageValueBytes {
				if err := repo.MarkCollectionRecordBackfillOversized(tx, row.ID); err != nil {
					return err
				}
				break
			}
			payload, err := json.Marshal(repo.CollectionStorageDelivery{EventID: row.EventID, Policy: resolved, Kind: "upsert", Value: body})
			if err != nil {
				return err
			}
			events = append(events, repo.OutboxEvent{
				EventID: row.EventID, EventType: repo.CollectionStorageEvent, AggregateType: "collection",
				AggregateID: collectionStorageOrderID(resolved), Payload: payload,
			})
			ids = append(ids, row.EventID)
		}
		if len(events) == 0 {
			return nil
		}
		prior, err := store.GetOutboxPayloads(ctx, ids)
		if err != nil {
			return err
		}
		type entry struct {
			event repo.OutboxEvent
			id    int64
		}
		pending := make([]entry, 0, len(events))
		payloads := make([]json.RawMessage, 0, len(events))
		done := make([]int64, 0, len(events))
		for i, event := range events {
			if old, ok := prior[event.EventID]; ok {
				same, err := sameCollectionStoragePayloadWithProof(ctx, tx, event.EventID, old, event.Payload)
				if err != nil {
					return err
				}
				if !same {
					return repo.ErrConflict
				}
				done = append(done, rows[i].ID)
				continue
			}
			pending = append(pending, entry{event: event, id: rows[i].ID})
			payloads = append(payloads, event.Payload)
		}
		for n := len(pending); n > 0; n /= 2 {
			err := repo.CheckCollectionStorageBatchAdmission(tx, payloads[:n])
			if errors.Is(err, repo.ErrFleetQueueFull) {
				continue
			}
			if err != nil {
				return err
			}
			emit := make([]repo.OutboxEvent, 0, n)
			for _, row := range pending[:n] {
				emit = append(emit, row.event)
				done = append(done, row.id)
			}
			if err := store.EnqueueRecordBackfill(ctx, emit, rows); err != nil {
				return err
			}
			break
		}
		if len(done) == 0 {
			return nil
		}
		if err := repo.CompleteCollectionRecordBackfill(tx, done); err != nil {
			return err
		}
		staged = len(done)
		return nil
	})
	return staged, err
}
