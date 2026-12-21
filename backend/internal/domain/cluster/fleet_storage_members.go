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

// Bound the additional database work for a dense batch of invalid inputs. One
// isolated bad item in a large batch costs logarithmically many attempts; an
// adversarial batch leaves its unattempted members durably retryable on Edge.
const storageMemberMaxAttempts = 64

var errStorageOrderedRecords = errors.New("Fleet Record batch requires ordered writes")
var errStorageSharedRecordConstraints = errors.New("Fleet Records share Collection constraints")

type storageMemberReceiver struct {
	service           *Service
	ctx               context.Context
	claims            FleetServiceClaims
	receipts          []map[string]any
	attempts          int
	blockedRecords    map[string]string
	blockedCollection string
}

// acceptCollectionStorageMembers preserves input dependency order while
// acknowledging only actual commits. Edge persists rejected Record barriers,
// so a later batch cannot bypass an unresolved earlier Record/schema write.
func (s *Service) acceptCollectionStorageMembers(ctx context.Context, claims FleetServiceClaims, deliveries []repo.CollectionStorageDelivery) (any, error) {
	limits := s.storageBatches()
	if len(deliveries) == 0 || len(deliveries) > limits.Record {
		return nil, ErrInvalid
	}
	receiver := storageMemberReceiver{service: s, ctx: ctx, claims: claims,
		receipts: make([]map[string]any, len(deliveries)), blockedRecords: map[string]string{}}
	ids := make(map[string]bool, len(deliveries))
	for i, d := range deliveries {
		if ids[d.EventID] {
			return nil, ErrInvalid
		}
		ids[d.EventID] = true
		receiver.receipts[i] = map[string]any{"eventId": d.EventID, "committed": false, "status": "deferred", "errorCode": "RETRY"}
	}
	// Record-only requests batch each identity at most once per commit.
	for start := 0; start < len(deliveries); {
		end := start + 1
		seen := map[string]bool{storageMemberRecordID(deliveries[start]): true}
		for end < len(deliveries) {
			id := storageMemberRecordID(deliveries[end])
			if seen[id] {
				break
			}
			seen[id] = true
			end++
		}
		indices := make([]int, end-start)
		for i := range indices {
			indices[i] = start + i
		}
		if err := receiver.commit(deliveries, indices, false); err != nil {
			return nil, err
		}
		start = end
	}
	return map[string]any{"receiptMode": storageMemberMode, "receipts": receiver.receipts, "limits": limits}, nil
}

func (r *storageMemberReceiver) commit(deliveries []repo.CollectionStorageDelivery, indices []int, isolating bool) error {
	batch, pending := make([]repo.CollectionStorageDelivery, 0, len(indices)), make([]int, 0, len(indices))
	for _, index := range indices {
		d := deliveries[index]
		blocked := r.blockedCollection
		if blocked == "" && len(r.blockedRecords) > 0 {
			blocked = r.blockedRecords[storageMemberRecordID(d)]
		}
		if blocked != "" {
			r.receipts[index]["errorCode"] = blocked
			if blocked == "DEPENDENCY_PENDING" {
				// This skipped Record could have released a shared unique value.
				// Its constraints have not been validated, so successors cannot
				// safely infer an independent permanent conflict.
				r.blockedCollection = blocked
			}
			continue
		}
		batch, pending = append(batch, d), append(pending, index)
	}
	if len(batch) == 0 {
		return nil
	}
	if isolating && !r.claimIsolationAttempt() {
		for _, index := range pending {
			// An unattempted Record can still affect shared constraints.
			r.markPending(deliveries[index], index, "RETRY", true)
		}
		return nil
	}
	err := r.service.commitCollectionRecordBatch(r.ctx, r.claims, batch)
	if errors.Is(err, repo.ErrResourceNotificationCapacity) {
		if len(pending) == 1 {
			return err
		}
		middle := len(pending) / 2
		if err := r.commit(deliveries, pending[:middle], false); err != nil {
			return err
		}
		return r.commit(deliveries, pending[middle:], false)
	}
	if errors.Is(err, errStorageOrderedRecords) {
		sharedConstraints := errors.Is(err, errStorageSharedRecordConstraints)
		for _, index := range pending {
			if r.blockedCollection != "" || r.blockedRecords[storageMemberRecordID(deliveries[index])] != "" {
				if err := r.commit(deliveries, []int{index}, false); err != nil {
					return err
				}
				continue
			}
			accepted, itemErr, txErr := r.service.commitCollectionPrefix(r.ctx, r.claims, deliveries[index:index+1])
			if txErr != nil {
				itemErr = txErr
			}
			if accepted == 1 && txErr == nil {
				r.markCommitted(index)
			} else if err := r.markFailure(deliveries[index], index, itemErr, sharedConstraints); err != nil {
				return err
			}
		}
		return nil
	}
	if err == nil {
		for _, index := range pending {
			r.markCommitted(index)
		}
		return nil
	}
	code := storageMemberErrorCode(err)
	if code == "" {
		return err // unknown commit/infrastructure failure: replay original IDs
	}
	// Binding failures affect the destination, not individual payloads. They
	// must neither fan out into retries nor become permanent data rejections.
	if code == "FORBIDDEN" {
		r.blockedCollection = code
		for _, index := range pending {
			r.receipts[index]["errorCode"] = code
		}
		return nil
	}
	if len(pending) == 1 {
		return r.markFailure(batch[0], pending[0], err, false)
	}
	middle := len(pending) / 2
	if err := r.commit(deliveries, pending[:middle], true); err != nil {
		return err
	}
	return r.commit(deliveries, pending[middle:], true)
}

func (r *storageMemberReceiver) claimIsolationAttempt() bool {
	if r.attempts >= storageMemberMaxAttempts {
		return false
	}
	r.attempts++
	return true
}

func (r *storageMemberReceiver) markCommitted(index int) {
	r.receipts[index]["committed"], r.receipts[index]["status"] = true, "committed"
	delete(r.receipts[index], "errorCode")
}

func (r *storageMemberReceiver) markPending(d repo.CollectionStorageDelivery, index int, code string, collection bool) {
	r.receipts[index]["errorCode"] = code
	recordID := storageMemberRecordID(d)
	if collection || !unsmeta.ValidID(recordID) {
		r.blockedCollection = "DEPENDENCY_PENDING"
	} else {
		r.blockedRecords[recordID] = "DEPENDENCY_PENDING"
	}
}

func storageMemberErrorCode(err error) string {
	if errors.Is(err, unsmeta.ErrSchemaInUse) {
		return "SCHEMA_MISMATCH"
	}
	if errors.Is(err, repo.ErrMountedReadOnly) || errors.Is(err, repo.ErrStorageOperation) {
		return "FORBIDDEN"
	}
	if errors.Is(err, repo.ErrDuplicate) {
		return "CONFLICT"
	}
	return storageBatchItemCode(err)
}

func (r *storageMemberReceiver) markFailure(d repo.CollectionStorageDelivery, index int, err error, sharedConstraints bool) error {
	code := storageMemberErrorCode(err)
	if code == "" {
		return err
	}
	receipt := r.receipts[index]
	receipt["errorCode"] = code
	if code == "FORBIDDEN" || code == "RECORD_LOCKED" || code == "NOT_FOUND" {
		if code == "FORBIDDEN" {
			r.blockedCollection = code
		} else {
			r.markPending(d, index, code, sharedConstraints)
		}
		return nil
	}
	receipt["status"] = "rejected"
	scope, recordID := "record", storageMemberRecordID(d)
	if !unsmeta.ValidID(recordID) || sharedConstraints || code == "INVALID_REQUEST" || errors.Is(err, repo.ErrDuplicate) {
		scope = "collection"
		r.blockedCollection = "DEPENDENCY_REJECTED"
	} else {
		r.blockedRecords[recordID] = "DEPENDENCY_REJECTED"
	}
	receipt["blockingScope"] = scope
	return nil
}

func (s *Service) commitCollectionRecordBatch(ctx context.Context, claims FleetServiceClaims, deliveries []repo.CollectionStorageDelivery) error {
	identity, err := s.fleetIdentity()
	if err != nil {
		return err
	}
	target := claims.ResourceID
	items := make([]storageRecordDelivery, 0, len(deliveries))
	keys, locks := make([]string, 0, len(deliveries)), make([]repo.UnsRecordLock, 0, len(deliveries))
	for _, d := range deliveries {
		var value unsmeta.IngestValue
		if !validStorageDelivery(d, target, identity.InstallationID) || unsv2.Decode(d.Value, &value) != nil ||
			!unsmeta.ValidID(value.RecordID) || d.Kind != "create" && d.Kind != "upsert" || value.Sample != nil {
			return ErrInvalid
		}
		key := claims.Subject + "/" + d.EventID
		items = append(items, storageRecordDelivery{d, value, key, storageDeliveryHash(d)})
		keys = append(keys, key)
		locks = append(locks, repo.UnsRecordLock{CollectionID: target, RecordID: value.RecordID})

	}
	return repo.NewUnsMetaRepo(ctx).SampleWriteTransaction(ctx, func(tx *gorm.DB) error {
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
		if err := tx.Table("uns_collection_storage_receipt").Select("event_id", "payload_hash").Where("event_id IN ?", keys).Scan(&prior).Error; err != nil {
			return err
		}
		known := make(map[string]string, len(prior))
		for _, row := range prior {
			known[row.EventID] = row.PayloadHash
		}
		pending := items[:0]
		for _, item := range items {
			if hash, exists := known[item.key]; exists {
				if hash != item.hash {
					return repo.ErrConflict
				}
				continue
			}
			pending = append(pending, item)
		}
		if len(pending) == 0 {
			return nil
		}
		var origin repo.StorageInboundCollection
		err := tx.Clauses(clause.Locking{Strength: "SHARE"}).Where("node_id=? AND collection_id=? AND target_collection_id=?",
			claims.Subject, pending[0].delivery.Policy.CollectionID, target).Take(&origin).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrUnauthorized
		}
		if err != nil {
			return err
		}
		inputs := make([]unsmeta.FleetRecordInput, 0, len(pending))
		for _, item := range pending {
			if item.delivery.Policy.CollectionID != origin.CollectionID {
				return ErrUnauthorized
			}
			inputs = append(inputs, unsmeta.FleetRecordInput{ID: item.value.RecordID, Create: item.delivery.Kind == "create", Data: item.value.Record})

		}
		bound := repo.WithCollectionReplicaWriter(unsmeta.WithPrelockedRecords(repo.WithUnsTransaction(tx.Statement.Context, tx), tx, locks), origin)
		handled, err := unsmeta.New().SaveFleetRecords(bound, target, inputs)
		if err != nil {
			return err
		}
		if !handled {
			doc, err := unsmeta.RecordDefinition(bound, target)
			if err != nil {
				return err
			}
			for _, index := range doc.Indexes {
				if index.Unique {
					return errors.Join(errStorageOrderedRecords, errStorageSharedRecordConstraints)
				}
			}
			return errStorageOrderedRecords
		}
		receipts := make([]map[string]any, 0, len(pending))
		for _, item := range pending {
			receipt := map[string]any{"event_id": item.key, "payload_hash": item.hash, "committed_at": time.Now().UnixMilli(),
				"sample_collection_id": nil, "sample_record_id": nil, "sample_time": nil}
			receipts = append(receipts, receipt)
		}
		return tx.Table("uns_collection_storage_receipt").Create(&receipts).Error
	})
}
