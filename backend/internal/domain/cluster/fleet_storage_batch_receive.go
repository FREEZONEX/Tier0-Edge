package cluster

import (
	"context"
	"errors"
	"time"

	"backend/internal/domain/unsmeta"
	"backend/internal/domain/unsv2"
	"backend/internal/repo"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func (s *Service) acceptCollectionStorageBatch(ctx context.Context, claims FleetServiceClaims, deliveries []repo.CollectionStorageDelivery) (any, error) {
	limits := s.storageBatches()
	if len(deliveries) == 0 || len(deliveries) > limits.Record {
		return nil, ErrInvalid
	}
	ids := make(map[string]bool, len(deliveries))
	for _, d := range deliveries {
		if ids[d.EventID] {
			return nil, ErrInvalid
		}
		ids[d.EventID] = true
	}
	accepted, itemErr, err := s.commitCollectionPrefix(ctx, claims, deliveries)
	if err != nil {
		return nil, err
	}
	receipts := make([]map[string]any, 0, len(deliveries))
	for i, d := range deliveries {
		receipts = append(receipts, map[string]any{"eventId": d.EventID, "committed": i < accepted})
	}
	result := map[string]any{"receipts": receipts, "limits": limits}
	if itemErr != nil && accepted < len(deliveries) {
		result["failedEventId"], result["errorCode"] = deliveries[accepted].EventID, storageBatchItemCode(itemErr)
	}
	return result, nil
}

type storageRecordDelivery struct {
	delivery repo.CollectionStorageDelivery
	value    unsmeta.IngestValue
	key      string
	hash     string
}

// commitCollectionPrefix shares mapping, identity locks and receipt reads in
// one transaction. Each Record has a savepoint so a definite rejection
// can commit exactly its predecessors.
// Database, context and commit errors roll back the entire batch and escape to
// the transport; no receipt is inferred from an ambiguous transaction outcome.
func (s *Service) commitCollectionPrefix(ctx context.Context, claims FleetServiceClaims, deliveries []repo.CollectionStorageDelivery) (int, error, error) {
	identity, err := s.fleetIdentity()
	if err != nil {
		return 0, nil, err
	}
	target := claims.ResourceID
	items := make([]storageRecordDelivery, 0, len(deliveries))
	locks := make([]repo.UnsRecordLock, 0, len(deliveries))
	keys := make([]string, 0, len(deliveries))
	var itemErr error
	for _, d := range deliveries {
		var value unsmeta.IngestValue
		if !validStorageDelivery(d, target, identity.InstallationID) || unsv2.Decode(d.Value, &value) != nil ||
			!unsmeta.ValidID(value.RecordID) || (d.Kind != "create" && d.Kind != "upsert") || value.Sample != nil {
			itemErr = ErrInvalid
			break
		}
		key := claims.Subject + "/" + d.EventID
		items = append(items, storageRecordDelivery{d, value, key, storageDeliveryHash(d)})
		keys = append(keys, key)
		locks = append(locks, repo.UnsRecordLock{CollectionID: target, RecordID: value.RecordID})
	}
	accepted := 0
	err = repo.NewUnsMetaRepo(ctx).SampleWriteTransaction(ctx, func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT pg_advisory_xact_lock_shared(814206108)").Error; err != nil {
			return err
		}
		if err := repo.RequireLocalCollectionStorage(tx, target); err != nil {
			return err
		}
		if err := repo.LockUnsRecords(tx, locks...); err != nil {
			return err
		}
		var prior []struct{ EventID, PayloadHash string }
		if len(keys) > 0 {
			if err := tx.Table("uns_collection_storage_receipt").Select("event_id", "payload_hash").Where("event_id IN ?", keys).Scan(&prior).Error; err != nil {
				return err
			}
		}
		known := make(map[string]string, len(items))
		for _, p := range prior {
			known[p.EventID] = p.PayloadHash
		}
		recordIDs := make([]string, 0, len(items))
		for _, item := range items {
			recordIDs = append(recordIDs, item.value.RecordID)
		}
		var records []repo.UnsRecord
		if len(recordIDs) > 0 {
			if err := tx.Select("id", "revision").Where("collection_id=? AND id IN ?", target, recordIDs).Find(&records).Error; err != nil {
				return err
			}
		}
		revisions := make(map[string]int64, len(records))
		for _, row := range records {
			revisions[row.ID] = row.Revision
		}
		var origin repo.StorageInboundCollection
		bound := unsmeta.WithPrelockedRecords(repo.WithUnsTransaction(ctx, tx), tx, locks)
		receipts := make([]map[string]any, 0, len(items))
		for _, item := range items {
			if hash, exists := known[item.key]; exists {
				if hash != item.hash {
					itemErr = repo.ErrConflict
					break
				}
				accepted++
				continue
			}
			if origin.TargetCollectionID == "" {
				err := tx.Clauses(clause.Locking{Strength: "SHARE"}).Where("node_id=? AND collection_id=? AND target_collection_id=?", claims.Subject, item.delivery.Policy.CollectionID, target).Take(&origin).Error
				if errors.Is(err, gorm.ErrRecordNotFound) {
					itemErr = ErrUnauthorized
					break
				}
				if err != nil {
					return err
				}
				bound = repo.WithCollectionReplicaWriter(bound, origin)
			}
			if origin.CollectionID != item.delivery.Policy.CollectionID {
				itemErr = ErrUnauthorized
				break
			}
			receipt := map[string]any{"event_id": item.key, "payload_hash": item.hash, "committed_at": time.Now().UnixMilli(),
				"sample_collection_id": nil, "sample_record_id": nil, "sample_time": nil}
			var saved repo.UnsRecord
			err := repo.MetadataEventTransaction(bound, tx, func(itemTx *gorm.DB) error {
				itemCtx := repo.WithUnsTransaction(bound, itemTx)
				revision, exists := revisions[item.value.RecordID]
				if exists && item.delivery.Kind == "create" {
					return repo.ErrConflict
				}
				var err error
				saved, err = unsmeta.New().SaveRecord(itemCtx, target, item.value.RecordID, revision, item.value.Record)
				if err != nil {
					return err
				}
				return nil
			})
			if err != nil {
				if storageBatchItemCode(err) == "" {
					return err
				}
				itemErr = err
				break
			}
			known[item.key] = item.hash
			revisions[item.value.RecordID] = saved.Revision
			receipts = append(receipts, receipt)
			accepted++
		}
		if len(receipts) > 0 {
			return tx.Table("uns_collection_storage_receipt").Create(&receipts).Error
		}
		return nil
	})
	if err != nil {
		return 0, nil, err
	}
	return accepted, itemErr, nil
}

func storageBatchItemCode(err error) string {
	switch {
	case errors.Is(err, ErrInvalid), errors.Is(err, unsmeta.ErrInvalid), errors.Is(err, repo.ErrInvalidArgument):
		return "INVALID_REQUEST"
	case errors.Is(err, ErrUnauthorized), errors.Is(err, repo.ErrReplicaDataReadOnly):
		return "FORBIDDEN"
	case errors.Is(err, unsmeta.ErrData), errors.Is(err, unsmeta.ErrSchema):
		return "SCHEMA_MISMATCH"
	case errors.Is(err, repo.ErrConflict), errors.Is(err, unsmeta.ErrReferenced):
		return "CONFLICT"
	case errors.Is(err, unsmeta.ErrRecordLocked):
		return "RECORD_LOCKED"
	case errors.Is(err, repo.ErrNotFound):
		return "NOT_FOUND"
	default:
		return ""
	}
}
