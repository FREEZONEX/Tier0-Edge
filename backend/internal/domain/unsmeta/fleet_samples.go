package unsmeta

import (
	"context"
	"time"

	"backend/internal/repo"
	"backend/internal/streamexec"
)

type fleetSampleRowsKey struct{}

// AppendPrelockedFleetSamples is the Center-only entry for a batch whose caller
// already prepared Timescale chunks and holds the shared metadata gate and every
// parent identity lock. Persistence and notifications use the ordinary writer.
func (s *Service) AppendPrelockedFleetSamples(ctx context.Context, collectionID string, samples []SampleInput) (map[repo.SampleKey]struct{}, error) {
	started := time.Now()
	tx := repo.GetUnsConn(ctx)
	scope := scopedRecordWriter(ctx, tx)
	if scope == nil || !ValidID(collectionID) || len(samples) == 0 || len(samples) > repo.MaxCollectionStorageSampleBatch {
		return nil, ErrInvalid
	}
	for _, sample := range samples {
		if !scope.locked[repo.UnsRecordLock{CollectionID: collectionID, RecordID: sample.RecordID}] {
			return nil, ErrInvalid
		}
	}
	_, doc, err := writableCollection(ctx, tx, collectionID)
	if err != nil {
		return nil, err
	}
	if doc.SampleSchema == nil {
		return nil, ErrSchema
	}
	if err := validateCollectionSamples(doc, samples); err != nil {
		return nil, err
	}
	policy, err := repo.CollectionStorage(tx, collectionID)
	if err != nil {
		return nil, err
	}
	if policy.Mode != "local" {
		return nil, repo.ErrStorageOperation
	}
	keys := make(map[repo.SampleKey]struct{}, len(samples))
	streamexec.ObservePhase(ctx, "fleet-center-validation", started, len(samples))
	ctx = context.WithValue(ctx, fleetSampleRowsKey{}, true)
	_, err = s.writeCollectionSampleRows(ctx, tx, collectionID, doc, samples, policy, keys)
	return keys, err
}
