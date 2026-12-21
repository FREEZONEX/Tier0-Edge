package cluster

import (
	"context"
	"encoding/json"

	"backend/internal/domain/unsmeta"
	"backend/internal/domain/unsv2"
	"backend/internal/repo"
)

type CollectionSyncValidation struct {
	CollectionID       string `json:"collectionId"`
	TargetCollectionID string `json:"targetCollectionId"`
	CenterID           string `json:"centerId"`
	SourceRevision     int64  `json:"sourceRevision"`
	TargetRevision     int64  `json:"targetRevision"`
}

func (s *Service) validateCollectionSync(ctx context.Context, collectionID string) (CollectionSyncValidation, error) {
	if !unsmeta.ValidID(collectionID) {
		return CollectionSyncValidation{}, ErrInvalid
	}
	policy, err := repo.CollectionStorage(ctx, collectionID)
	if err != nil {
		return CollectionSyncValidation{}, err
	}
	if policy.Mode != "both" || policy.CenterID == "" || policy.TargetCollectionID == "" {
		return CollectionSyncValidation{}, &unsv2.Fault{Code: "COLLECTION_DEFINITION_PENDING", Message: "The selected local Collection is not ready to synchronize"}
	}
	connection, err := s.storageConnection()
	if err != nil {
		return CollectionSyncValidation{}, err
	}
	if connection.CenterID != policy.CenterID {
		return CollectionSyncValidation{}, ErrUnauthorized
	}
	local, err := repo.NewUnsMetaRepo(ctx).Get(ctx, collectionID, false, "collection")
	if err != nil {
		return CollectionSyncValidation{}, err
	}
	var document unsmeta.Document
	if local.Revision <= 0 || json.Unmarshal(local.Data, &document) != nil {
		return CollectionSyncValidation{}, ErrInvalid
	}
	raw, err := s.callStorageConnection(ctx, connection, "storage.target", policy.TargetCollectionID, FleetStorageTargetRequest{
		Action: "validate", RecordSchema: document.RecordSchema, SampleSchemaMode: document.SampleSchemaMode, SampleSchema: document.SampleSchema,
		SourceCollectionID: collectionID, SourceRevision: local.Revision,
	})
	if err != nil {
		return CollectionSyncValidation{}, err
	}
	var confirmation struct {
		Compatible     bool  `json:"compatible"`
		TargetRevision int64 `json:"targetRevision"`
	}
	if json.Unmarshal(raw, &confirmation) != nil || !confirmation.Compatible || confirmation.TargetRevision <= 0 {
		return CollectionSyncValidation{}, &unsv2.Fault{Code: "COLLECTION_MAPPING_UNVERIFIED", Message: "The center did not confirm the current Collection mapping"}
	}
	return CollectionSyncValidation{
		CollectionID: collectionID, TargetCollectionID: policy.TargetCollectionID, CenterID: policy.CenterID,
		SourceRevision: local.Revision, TargetRevision: confirmation.TargetRevision,
	}, nil
}

// CheckStorageValidation compares a signed Edge readback against the local
// installation and authoritative center mapping at the time it is consumed.
func (s *Service) CheckStorageValidation(ctx context.Context, nodeID string, verified CollectionSyncValidation) (repo.StorageInboundCollection, error) {
	var inbound repo.StorageInboundCollection
	if nodeID == "" || !unsmeta.ValidID(verified.CollectionID) || !unsmeta.ValidID(verified.TargetCollectionID) ||
		verified.SourceRevision <= 0 || verified.TargetRevision <= 0 {
		return inbound, ErrInvalid
	}
	identity, err := s.fleetIdentity()
	if err != nil {
		return inbound, err
	}
	if identity.InstallationID != verified.CenterID {
		return inbound, ErrUnauthorized
	}
	err = repo.GetUnsConn(ctx).WithContext(ctx).
		Where("node_id=? AND collection_id=? AND target_collection_id=? AND source_revision=? AND target_revision=?",
			nodeID, verified.CollectionID, verified.TargetCollectionID, verified.SourceRevision, verified.TargetRevision).
		Take(&inbound).Error
	return inbound, err
}
