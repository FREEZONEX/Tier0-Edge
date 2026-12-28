package cluster

import (
	"context"
	"errors"

	"backend/internal/domain/license"
	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
)

func (s *Service) runCollectionStorageRecordBackfill(ctx context.Context) {
	if license.Default().IsHost() || ctx.Err() != nil {
		return
	}
	for ctx.Err() == nil {
		select {
		case <-s.closed:
			return
		default:
		}
		count, err := s.stageCollectionStorageRecordBackfill(ctx)
		if err != nil && ctx.Err() == nil {
			storageBackfillLog.Errorf(ctx, "Collection Record backfill failed: %v", err)
		}
		if count == 0 || err != nil {
			return
		}
	}
}

func (s *Service) stageCollectionStorageRecordBackfill(ctx context.Context) (int, error) {
	destination, err := repo.NextCollectionRecordBackfillDestination(ctx)
	if err != nil || destination.ID == 0 {
		return 0, err
	}
	if _, err := s.deliveryConnection(destination.CenterID, destination.TargetCollectionID, destination.CollectionID); err != nil {
		// An unavailable archived destination must not starve ready destinations.
		return 0, repo.DeferCollectionRecordBackfill(ctx, destination)
	}
	count, err := unsmeta.StageCollectionStorageRecordBackfill(ctx, destination, min(s.storageBatches().Record, repo.MaxProgramSourceSampleBatch))
	// A saturated queue or a busy metadata gate leaves a ready head.
	// Put it on the same bounded retry schedule as a failed admission.
	if (err != nil || count == 0) && ctx.Err() == nil {
		err = errors.Join(err, repo.DeferCollectionRecordBackfill(ctx, destination))
	}
	return count, err
}
