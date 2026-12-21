package cluster

import (
	"context"
	"errors"

	"backend/internal/domain/license"
	"backend/internal/domain/unsmeta"
	"backend/internal/domain/unsv2"
	"backend/internal/repo"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ErrFleetCollectionRevisionChanged = errors.New("COLLECTION_REVISION_CONFLICT")

type FleetCollectionScopeRequest struct {
	ExpectedRevision           int64    `json:"expectedRevision"`
	ExpectedCollectionID       string   `json:"-"`
	ExpectedCollectionRevision *int64   `json:"-"`
	Mode                       string   `json:"mode"`
	CollectionIDs              []string `json:"collectionIds"`
}

// EdgeConfig dispatches only registered configuration sections. The UNS
// operation checks management authority before invoking it.
func (s *Service) EdgeConfig(ctx context.Context, req unsv2.EdgeConfigRequest) (any, error) {
	if license.Default().IsHost() {
		return nil, &unsv2.Fault{Code: "FORBIDDEN", Message: "Edge configuration requires an Edge target"}
	}
	switch req.Section {
	case "collectionSync":
		return s.edgeCollectionSyncConfig(ctx, req)
	case "uploadPolicy":
		return edgeUploadPolicyConfig(ctx, req)
	case "sampleRetention":
		if license.Default().IsHost() {
			return nil, &unsv2.Fault{Code: "FORBIDDEN", Message: "Sample retention requires an Edge target"}
		}
		return edgeSampleRetentionConfig(ctx, req)
	case "collectionSyncValidate":
		return s.validateCollectionSync(ctx, req.CollectionID)
	default:
		return nil, &unsv2.Fault{Code: "INVALID_REQUEST", Path: "section", Message: "unsupported Edge configuration section"}
	}
}

func (s *Service) edgeCollectionSyncConfig(ctx context.Context, req unsv2.EdgeConfigRequest) (any, error) {
	var scope repo.StorageSyncScope
	var err error
	if req.ExpectedRevision == nil {
		if req.CollectionID != "" || req.ExpectedCollectionRevision != nil {
			return nil, &unsv2.Fault{Code: "INVALID_REQUEST", Path: "expectedCollectionRevision", Message: "Collection revision guard requires an update"}
		}
		scope, err = repo.CollectionSyncScope(ctx)
	} else {
		var selection FleetCollectionScopeRequest
		if err := unsv2.Decode(req.Config, &selection); err != nil {
			return nil, err
		}
		selection.ExpectedRevision = *req.ExpectedRevision
		selection.ExpectedCollectionID = req.CollectionID
		selection.ExpectedCollectionRevision = req.ExpectedCollectionRevision
		scope, err = s.SaveCollectionSyncScope(ctx, selection)
	}
	if errors.Is(err, ErrInvalid) {
		return nil, &unsv2.Fault{Code: "INVALID_REQUEST", Path: "config", Message: "select valid local Collections for synchronization"}
	}
	if errors.Is(err, ErrFleetCollectionRevisionChanged) {
		return nil, &unsv2.Fault{Code: "COLLECTION_REVISION_CONFLICT", Path: "expectedCollectionRevision", Message: "Local Collection changed after preflight"}
	}
	var conflict *FleetRevisionConflict
	if errors.As(err, &conflict) {
		return nil, edgeConfigConflict(conflict.CurrentRevision)
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"section": req.Section, "revision": scope.Revision, "config": map[string]any{
		"mode": scope.Mode, "collectionIds": scope.CollectionIDs,
	}}, nil
}

func edgeConfigConflict(revision int64) error {
	return &unsv2.Fault{Code: "VERSION_CONFLICT", Message: "Edge configuration revision changed", Data: map[string]int64{"revision": revision}}
}

func edgeUploadPolicyConfig(ctx context.Context, req unsv2.EdgeConfigRequest) (any, error) {
	var policy repo.StorageUploadPolicy
	var err error
	if req.ExpectedRevision == nil {
		policy, err = repo.GetStorageUploadPolicy(ctx)
	} else {
		var config repo.StorageUploadConfig
		if err := unsv2.Decode(req.Config, &config); err != nil {
			return nil, err
		}
		var updated bool
		policy, updated, err = repo.SaveStorageUploadPolicy(ctx, *req.ExpectedRevision, config)
		if errors.Is(err, repo.ErrInvalidArgument) {
			return nil, &unsv2.Fault{Code: "INVALID_REQUEST", Path: "config", Message: "select immediate delivery or a periodic interval of 1000 to 3600000 milliseconds"}
		}
		if err == nil && !updated {
			return nil, edgeConfigConflict(policy.Revision)
		}
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"section": req.Section, "revision": policy.Revision, "config": policy.StorageUploadConfig, "effectiveAt": policy.EffectiveAt,
	}, nil
}

func edgeSampleRetentionConfig(ctx context.Context, req unsv2.EdgeConfigRequest) (any, error) {
	if req.CollectionID != "" || req.ExpectedCollectionRevision != nil {
		return nil, &unsv2.Fault{Code: "INVALID_REQUEST", Path: "section", Message: "Sample retention applies to the Edge"}
	}
	var policy repo.EdgeSampleRetentionPolicy
	var err error
	if req.ExpectedRevision == nil {
		policy, err = repo.GetEdgeSampleRetention(ctx)
	} else {
		var config repo.EdgeSampleRetentionUpdate
		if err := unsv2.Decode(req.Config, &config); err != nil {
			return nil, err
		}
		policy, err = repo.SetEdgeSampleRetention(ctx, *req.ExpectedRevision, config)
		if errors.Is(err, repo.ErrConflict) {
			return nil, edgeConfigConflict(policy.Revision)
		}
		if errors.Is(err, repo.ErrInvalidArgument) {
			return nil, &unsv2.Fault{Code: "INVALID_REQUEST", Path: "config", Message: "Select a retention mode and 1 to 35 days"}
		}
	}
	if err != nil {
		return nil, err
	}
	result := map[string]any{
		"section": req.Section, "revision": policy.Revision, "effectiveAt": policy.EffectiveAt,
		"config": map[string]any{"mode": policy.Mode, "strategy": repo.EdgeSampleRetentionRows, "maxAgeDays": policy.MaxAgeDays},
	}
	if policy.Mode == repo.EdgeSampleRetentionDisabled {
		return result, nil
	}
	status, err := repo.EdgeSampleRetentionStatus(ctx)
	if err != nil {
		return nil, err
	}
	if status.CheckedAt != 0 && status.PolicyRevision == policy.Revision {
		summary := map[string]any{
			"policyRevision": status.PolicyRevision, "checkedAt": status.CheckedAt,
			"supported":   status.Supported,
			"scheduledAt": status.ScheduledAt, "completedAt": status.CompletedAt,
			"scannedSamples": status.ScannedSamples, "eligibleSamples": status.EligibleSamples,
			"skippedSamples": status.SkippedSamples, "deletedSamples": status.DeletedSamples, "more": status.More,
		}
		if status.RunDate != "" {
			summary["runDate"] = status.RunDate
		}
		if status.Error != "" {
			summary["reason"] = status.Error
		} else if status.Reason != "" {
			summary["reason"] = status.Reason
		}
		result["status"] = summary
	}
	return result, nil
}

func (s *Service) SaveCollectionSyncScope(ctx context.Context, req FleetCollectionScopeRequest) (repo.StorageSyncScope, error) {
	var next repo.StorageSyncScope
	if license.Default().IsHost() {
		return next, ErrHostCannotConnect
	}
	if req.ExpectedRevision < 0 || (req.Mode != "all" && req.Mode != "selected") || len(req.CollectionIDs) > 2000 || (req.Mode == "all" && len(req.CollectionIDs) > 0) ||
		(req.ExpectedCollectionID == "") != (req.ExpectedCollectionRevision == nil) ||
		req.ExpectedCollectionRevision != nil && (*req.ExpectedCollectionRevision <= 0 || req.Mode != "selected") {
		return next, ErrInvalid
	}
	ids := []string{}
	seen := map[string]bool{}
	for _, id := range req.CollectionIDs {
		if !unsmeta.ValidID(id) || seen[id] {
			return next, ErrInvalid
		}
		seen[id] = true
		ids = append(ids, id)
	}
	if req.ExpectedCollectionRevision != nil && !seen[req.ExpectedCollectionID] {
		return next, ErrInvalid
	}
	err := repo.GetUnsConn(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT pg_advisory_xact_lock(814206108)").Error; err != nil {
			return err
		}
		old, err := repo.CollectionSyncScope(tx)
		if err != nil {
			return err
		}
		if old.Revision != req.ExpectedRevision {
			return &FleetRevisionConflict{CurrentRevision: old.Revision}
		}
		if req.ExpectedCollectionRevision != nil {
			var collection repo.UnsMeta
			err := repo.LocalStorageCollections(tx).Clauses(clause.Locking{Strength: "SHARE"}).
				Where("id=?", req.ExpectedCollectionID).Take(&collection).Error
			if errors.Is(err, gorm.ErrRecordNotFound) || err == nil && collection.Revision != *req.ExpectedCollectionRevision {
				return ErrFleetCollectionRevisionChanged
			}
			if err != nil {
				return err
			}
		}
		if len(ids) > 0 {
			var count int64
			if err := repo.LocalStorageCollections(tx).Where("id IN ?", ids).Count(&count).Error; err != nil {
				return err
			}
			if count != int64(len(ids)) {
				return ErrInvalid
			}
		}
		next = repo.StorageSyncScope{ID: "edge", Mode: req.Mode, CollectionIDs: ids, Revision: old.Revision + 1}
		return repo.SaveStorageSyncScope(tx, next)
	})
	return next, err
}
