package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"time"

	"backend/internal/domain/unsmeta"
	"backend/internal/repo"

	"gorm.io/gorm"
)

const storageRecordProjectionAction = "commitRecordProjection"

// An old outbox may contain one Record event with an attached Sample. Its
// projected Record uses a separate receipt, so acknowledging that half cannot
// acknowledge the Sample half or masquerade as the old atomic event.
type storageRecordProjection struct {
	Record     repo.CollectionStorageDelivery `json:"record"`
	LegacyHash string                         `json:"legacyHash"`
}

func projectedStorageRecordID(legacy string) string {
	return repo.FleetProjectedRecordEventID(legacy)
}

func splitStoredRecordProjection(delivery repo.CollectionStorageDelivery) (storageSampleAppendRow, *storageRecordProjection, error) {
	var sample storageSampleAppendRow
	if err := json.Unmarshal(delivery.Value, &sample); err != nil {
		return sample, nil, ErrInvalid
	}
	if len(sample.Sample) == 0 || bytes.Equal(sample.Sample, []byte("null")) {
		return sample, nil, nil
	}
	legacyHash := storageDeliveryHash(delivery)
	var record map[string]json.RawMessage
	if err := json.Unmarshal(delivery.Value, &record); err != nil {
		return sample, nil, ErrInvalid
	}
	delete(record, "sample")
	delete(record, "quality")
	var err error
	delivery.Value, err = json.Marshal(record)
	if err != nil {
		return sample, nil, err
	}
	sample.LegacyEventID, sample.LegacyHash = delivery.EventID, legacyHash
	return sample, &storageRecordProjection{Record: delivery, LegacyHash: legacyHash}, nil
}

func (s *Service) deliverStoredRecordProjection(ctx context.Context, conn storageConnection, projection storageRecordProjection, sample storageSampleAppendRow, blockedScope string) error {
	target, source := projection.Record.Policy.TargetCollectionID, projection.Record.Policy.CollectionID
	type sampleResult struct {
		ack storageSampleAppendAck
		err error
	}
	done := make(chan sampleResult, 1)
	go func() {
		result := sampleResult{err: ErrInvalid}
		defer func() {
			if recover() != nil {
				result.err = ErrInvalid
			}
			done <- result
		}()
		result.ack, result.err = s.sendStorageSampleAppend(ctx, conn, target, source, "", []storageSampleAppendRow{sample})
	}()
	var raw json.RawMessage
	var recordErr error
	if blockedScope == "" {
		raw, recordErr = s.callStorageConsumer(ctx, conn, "storage.target", target, "", map[string]any{
			"action": storageRecordProjectionAction, "recordProjection": projection,
		})
	}
	result := <-done
	if blockedScope != "" {
		if result.err != nil {
			return result.err
		}
		return repo.CollectionMemberFailure{Status: "blocked", Code: "DEPENDENCY_REJECTED", Scope: blockedScope}
	}
	if recordErr != nil {
		return recordErr
	}
	record := projection.Record
	record.EventID = projectedStorageRecordID(record.EventID)
	var response storageMemberResponse
	if json.Unmarshal(raw, &response) != nil {
		return errStorageBatchReceipt
	}
	members, err := response.members([]repo.CollectionStorageDelivery{record})
	if err != nil {
		return err
	}
	if item := members[record.EventID]; item.Status != "committed" {
		if item.Status == "rejected" || item.Status == "deferred" && item.ErrorCode == "DEPENDENCY_REJECTED" {
			status := item.Status
			if status == "deferred" {
				status = "blocked"
			}
			return repo.CollectionMemberFailure{Status: status, Code: item.ErrorCode, Scope: item.BlockingScope}
		}
		return errStorageBatchReceipt
	}
	if result.err != nil {
		return result.err
	}
	if len(result.ack.Failures) != 0 {
		return repo.CollectionMemberFailure{Status: "rejected", Code: result.ack.Failures[0].Code}
	}
	if projection.Record.Policy.Mode == "both" {
		return repo.RecordCollectionLegacySampleBatchAck(ctx, result.ack.BatchID, []string{projection.Record.EventID})
	}
	return nil
}

func (s *Service) acceptStorageRecordProjection(ctx context.Context, claims FleetServiceClaims, projection *storageRecordProjection) (any, error) {
	if projection == nil || len(projection.LegacyHash) != 64 || strings.Trim(projection.LegacyHash, "0123456789abcdef") != "" {
		return nil, ErrInvalid
	}
	record := projection.Record
	var value struct {
		RecordID string          `json:"recordId"`
		Sample   json.RawMessage `json:"sample"`
	}
	if record.Kind != "create" && record.Kind != "upsert" || json.Unmarshal(record.Value, &value) != nil ||
		!unsmeta.ValidID(value.RecordID) || len(value.Sample) != 0 {
		return nil, ErrInvalid
	}
	identity, err := s.fleetIdentity()
	if err != nil || !validStorageDelivery(record, claims.ResourceID, identity.InstallationID) {
		return nil, ErrInvalid
	}
	legacyID := record.EventID
	record.EventID = projectedStorageRecordID(legacyID)
	var result any
	err = repo.MetadataEventTransaction(ctx, repo.GetUnsConn(ctx), func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT pg_advisory_xact_lock_shared(814206108)").Error; err != nil {
			return err
		}
		if err := repo.LockUnsRecords(tx, repo.UnsRecordLock{CollectionID: claims.ResourceID, RecordID: value.RecordID}); err != nil {
			return err
		}
		var hash string
		if err := tx.Table("public.uns_collection_storage_receipt").Select("payload_hash").
			Where("event_id=?", claims.Subject+"/"+legacyID).Scan(&hash).Error; err != nil {
			return err
		}
		if hash != "" {
			if hash != projection.LegacyHash {
				return repo.ErrConflict
			}
			result = map[string]any{"receiptMode": storageMemberMode, "receipts": []map[string]any{
				{"eventId": record.EventID, "status": "committed", "committed": true},
			}}
			return nil
		}
		var writeErr error
		result, writeErr = s.acceptCollectionStorageMembers(repo.WithUnsTransaction(tx.Statement.Context, tx), claims, []repo.CollectionStorageDelivery{record})
		if writeErr != nil {
			return writeErr
		}
		var response storageMemberResponse
		if json.Unmarshal(storageJSON(result), &response) != nil {
			return errStorageBatchReceipt
		}
		members, err := response.members([]repo.CollectionStorageDelivery{record})
		if err != nil {
			return err
		}
		if members[record.EventID].Status != "committed" {
			return nil
		}
		proofID := repo.FleetProjectedRecordProofID(claims.Subject, legacyID, claims.ResourceID, value.RecordID)
		if err := tx.Exec(`INSERT INTO public.uns_collection_storage_receipt(event_id,payload_hash,committed_at)
			VALUES(?,?,?) ON CONFLICT(event_id) DO NOTHING`, proofID, projection.LegacyHash, time.Now().UnixMilli()).Error; err != nil {
			return err
		}
		var saved string
		if err := tx.Table("public.uns_collection_storage_receipt").Select("payload_hash").Where("event_id=?", proofID).Scan(&saved).Error; err != nil {
			return err
		}
		if saved != projection.LegacyHash {
			return repo.ErrConflict
		}
		return nil
	})
	return result, err
}
