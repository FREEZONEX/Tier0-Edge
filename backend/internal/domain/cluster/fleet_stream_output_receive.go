package cluster

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math"
	"strings"
	"time"

	"backend/internal/domain/license"
	"backend/internal/domain/unsmeta"
	"backend/internal/domain/unsv2"
	"backend/internal/repo"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const StreamOutputConsumerID = streamOutputConsumer

// FleetStreamOutputRequest is separate from Collection replication: a Stream
// writes an existing center-owned Collection without creating a mirror binding.
type FleetStreamOutputRequest struct {
	Action     string                      `json:"action"`
	Deliveries []repo.ProgramCloudDelivery `json:"deliveries,omitempty"`
}

// StreamOutputError exposes only a stable transport reason, never SQL or data.
type StreamOutputError struct {
	Status int
	Code   string
}

func (e *StreamOutputError) Error() string { return e.Code }

func streamOutputFailure(err error) error {
	var known *StreamOutputError
	if errors.As(err, &known) {
		return err
	}
	code, status := "STREAM_OUTPUT_UNAVAILABLE", 503
	var postgres *pgconn.PgError
	switch {
	case errors.Is(err, repo.ErrConflict), errors.Is(err, repo.ErrDuplicate), errors.Is(err, unsmeta.ErrRecordLocked), errors.Is(err, unsmeta.ErrReferenced),
		errors.As(err, &postgres) && (postgres.Code == "23505" || postgres.Code == "23503" || postgres.Code == "23514"):
		code, status = "STREAM_OUTPUT_CONFLICT", 409
	case errors.Is(err, repo.ErrNotFound), errors.Is(err, unsmeta.ErrPurgeChanged):
		code, status = "STREAM_OUTPUT_TARGET_UNAVAILABLE", 409
	case errors.Is(err, unsmeta.ErrData), errors.Is(err, unsmeta.ErrSchema), errors.Is(err, unsmeta.ErrInvalid):
		code, status = "STREAM_OUTPUT_SCHEMA_MISMATCH", 422
	}
	return &StreamOutputError{Status: status, Code: code}
}

// The common-DB row locks remain held through the sink commit, including when
// common and UNS use different databases. Removal/re-enrollment cannot finish
// while a previously authenticated installation is still committing its batch.
func (s *Service) lockStreamOutputNode(ctx context.Context, tx *gorm.DB, nodeID, installationID string) (repo.FleetCollaborationNode, error) {
	var node repo.FleetCollaborationNode
	if !s.CollaborationEnabled() || !license.Default().IsHost() || nodeID == "" {
		return node, &StreamOutputError{Status: 403, Code: "STREAM_OUTPUT_NODE_DENIED"}
	}
	err := tx.WithContext(ctx).Table("fleet_collaboration_node AS c").Select("c.*").
		Joins("JOIN fleet_node AS n ON n.fleet_node_id=c.node_id").
		Where("c.node_id=? AND c.registration_status='registered' AND c.installation_id<>'' AND c.public_key<>'' AND n.status<>?", nodeID, repo.FleetNodeStatusDeleted).
		Clauses(clause.Locking{Strength: "SHARE"}).Take(&node).Error
	if errors.Is(err, gorm.ErrRecordNotFound) || err == nil && installationID != "" && node.InstallationID != installationID {
		return node, &StreamOutputError{Status: 403, Code: "STREAM_OUTPUT_NODE_DENIED"}
	}
	return node, err
}

func checkStreamOutputCollection(ctx context.Context, tx *gorm.DB, target string) error {
	if !unsmeta.ValidID(target) || strings.HasPrefix(target, "legacy.collection.") {
		return &StreamOutputError{Status: 403, Code: "STREAM_OUTPUT_TARGET_DENIED"}
	}
	row, err := repo.NewUnsMetaRepo(tx).Get(ctx, target, false, "collection")
	if err != nil {
		return err
	}
	if row.MountID != nil || row.OriginNodeID != "" {
		return &StreamOutputError{Status: 403, Code: "STREAM_OUTPUT_TARGET_DENIED"}
	}
	var inbound int64
	if err := tx.Model(&repo.StorageInboundCollection{}).Where("target_collection_id=?", target).Count(&inbound).Error; err != nil {
		return err
	}
	if inbound != 0 {
		return &StreamOutputError{Status: 403, Code: "STREAM_OUTPUT_TARGET_DENIED"}
	}
	if err := repo.RequireLocalCollection(tx, target); err != nil {
		if errors.Is(err, repo.ErrStorageOperation) {
			return &StreamOutputError{Status: 403, Code: "STREAM_OUTPUT_TARGET_DENIED"}
		}
		return err
	}
	doc, err := unsmeta.RecordDefinition(repo.WithUnsTransaction(ctx, tx), target)
	if err != nil {
		return err
	}
	if doc.PurgeJobID != "" {
		return &StreamOutputError{Status: 409, Code: "STREAM_OUTPUT_TARGET_UNAVAILABLE"}
	}
	if doc.RecordSchema == nil {
		return &StreamOutputError{Status: 422, Code: "STREAM_OUTPUT_SCHEMA_MISMATCH"}
	}
	return nil
}

func (s *Service) AcceptProgramStreamOutput(ctx context.Context, claims FleetServiceClaims, req FleetStreamOutputRequest) (any, error) {
	if claims.Scope != "storage.target" || claims.GrantID != StreamOutputConsumerID || claims.GrantRevision != 0 || claims.InstallationID == "" {
		return nil, &StreamOutputError{Status: 403, Code: "STREAM_OUTPUT_TARGET_DENIED"}
	}
	if req.Action != "describeStreamOutput" && req.Action != "commitStreamOutputBatch" ||
		req.Action == "describeStreamOutput" && len(req.Deliveries) != 0 ||
		req.Action == "commitStreamOutputBatch" && (len(req.Deliveries) == 0 || len(req.Deliveries) > s.storageBatches().Stream) {
		return nil, &StreamOutputError{Status: 400, Code: "STREAM_OUTPUT_INVALID_REQUEST"}
	}
	values := make([]unsmeta.IngestValue, len(req.Deliveries))
	for i := range req.Deliveries {
		delivery := &req.Deliveries[i]
		value := &values[i]
		if unsv2.Decode(delivery.Value, value) != nil || !unsmeta.ValidID(delivery.EventID) || !unsmeta.ValidID(value.RecordID) || value.Record == nil ||
			value.Time <= 0 || value.Time > 253402300799999 || len(value.Quality) > 64 || len(delivery.Value) > repo.MaxCollectionStorageValueBytes {
			return nil, &StreamOutputError{Status: 400, Code: "STREAM_OUTPUT_INVALID_REQUEST"}
		}
		if delivery.Mode == "" {
			delivery.Mode = "replace"
		}
		if delivery.Mode != "replace" && delivery.Mode != "create" && delivery.Mode != "upsert" {
			return nil, &StreamOutputError{Status: 400, Code: "STREAM_OUTPUT_INVALID_REQUEST"}
		}
	}
	keys := make([]string, len(req.Deliveries))
	hashes := make([]string, len(req.Deliveries))
	for i, delivery := range req.Deliveries {
		identity := sha256.Sum256([]byte(claims.Subject + "/" + claims.ResourceID + "/" + delivery.EventID))
		keys[i] = "stream-output/" + hex.EncodeToString(identity[:])
		// Hash decoded objects so JSON key order does not affect replay.
		sum := sha256.Sum256(storageJSON(struct {
			EventID string              `json:"eventId"`
			Mode    string              `json:"mode"`
			Value   unsmeta.IngestValue `json:"value"`
		}{delivery.EventID, delivery.Mode, values[i]}))
		hashes[i] = hex.EncodeToString(sum[:])
	}
	receipts := make([]map[string]any, 0, len(req.Deliveries))
	err := repo.GetCommonConn(ctx).WithContext(ctx).Transaction(func(commonTx *gorm.DB) error {
		if _, err := s.lockStreamOutputNode(ctx, commonTx, claims.Subject, claims.InstallationID); err != nil {
			return err
		}
		return repo.MetadataEventTransaction(ctx, repo.GetUnsConn(ctx), func(tx *gorm.DB) error {
			if err := tx.Exec("SELECT pg_advisory_xact_lock_shared(814206108)").Error; err != nil {
				return err
			}
			if err := checkStreamOutputCollection(ctx, tx, claims.ResourceID); err != nil {
				return err
			}
			locks := make([]repo.UnsRecordLock, 0, len(values))
			for _, value := range values {
				locks = append(locks, repo.UnsRecordLock{CollectionID: claims.ResourceID, RecordID: value.RecordID})
			}
			if err := repo.LockUnsRecords(tx, locks...); err != nil {
				return err
			}
			if len(req.Deliveries) == 0 {
				return nil
			}
			type storageReceipt struct {
				EventID     string
				PayloadHash string
				CommittedAt int64
			}
			var prior []storageReceipt
			if err := tx.Table("uns_collection_storage_receipt").Select("event_id", "payload_hash").Where("event_id IN ?", keys).Find(&prior).Error; err != nil {
				return err
			}
			known := make(map[string]string, len(prior)+len(req.Deliveries))
			for _, receipt := range prior {
				known[receipt.EventID] = receipt.PayloadHash
			}
			recordIDs := make([]string, 0, len(values))
			for _, value := range values {
				recordIDs = append(recordIDs, value.RecordID)
			}
			var records []repo.UnsRecord
			if err := tx.Unscoped().Where("collection_id=? AND id IN ?", claims.ResourceID, recordIDs).Find(&records).Error; err != nil {
				return err
			}
			current := make(map[string]repo.UnsRecord, len(records)+len(values))
			for _, record := range records {
				current[record.ID] = record
			}
			pending := make([]storageReceipt, 0, len(req.Deliveries))
			tctx := unsmeta.WithPrelockedRecords(repo.WithUnsTransaction(ctx, tx), tx, locks)
			for i, delivery := range req.Deliveries {
				value := values[i]
				key, hash := keys[i], hashes[i]
				if previous, ok := known[key]; ok {
					if previous != hash {
						return &StreamOutputError{Status: 409, Code: "STREAM_OUTPUT_EVENT_CONFLICT"}
					}
				} else {
					old := current[value.RecordID]
					if old.DeletedAt.Valid || delivery.Mode == "create" && old.ID != "" || old.Revision == math.MaxInt64 {
						return &StreamOutputError{Status: 409, Code: "STREAM_OUTPUT_RECORD_CONFLICT"}
					}
					after := map[string]any{}
					if delivery.Mode == "upsert" && old.ID != "" {
						if err := unsv2.Decode(old.Data, &after); err != nil {
							return err
						}
					}
					for k, v := range value.Record {
						after[k] = v
					}
					saved, err := unsmeta.New().SaveRecord(tctx, claims.ResourceID, value.RecordID, old.Revision, after)
					if err != nil {
						return err
					}
					// Repeated Record IDs must observe the preceding write's actual
					// revision (including SaveRecord's unchanged-value no-op).
					current[value.RecordID] = saved
					if value.Sample != nil {
						if _, err := unsmeta.New().AppendSamples(tctx, claims.ResourceID, []unsmeta.SampleInput{{RecordID: value.RecordID, Time: value.Time, Quality: value.Quality, Data: value.Sample}}); err != nil {
							return err
						}
					}
					known[key] = hash
					pending = append(pending, storageReceipt{EventID: key, PayloadHash: hash, CommittedAt: time.Now().UnixMilli()})
				}
				receipts = append(receipts, map[string]any{"eventId": delivery.EventID, "committed": true})
			}
			if len(pending) == 0 {
				return nil
			}
			return tx.Table("uns_collection_storage_receipt").Create(&pending).Error
		})
	})
	if err != nil {
		return nil, streamOutputFailure(err)
	}
	if req.Action == "describeStreamOutput" {
		return map[string]any{"writable": true}, nil
	}
	return map[string]any{"receipts": receipts, "limits": s.storageBatches()}, nil
}
