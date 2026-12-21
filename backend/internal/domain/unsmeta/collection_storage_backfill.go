package unsmeta

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"backend/internal/repo"
	"backend/internal/streamexec"
	"gorm.io/gorm"
)

// ReplayCollectionStorageSamples makes one bounded attempt for one original
// binding. Call it from the normal delivery worker, before claiming more work.
// It never performs network IO or changes the destination to today's selection.
func ReplayCollectionStorageSamples(ctx context.Context, limit int) (int, error) {
	if limit <= 0 || limit > repo.MaxCollectionSampleBackfillRows {
		return 0, repo.ErrInvalidArgument
	}
	count := 0
	err := repo.NewUnsMetaRepo(ctx).SampleWriteTransaction(ctx, func(tx *gorm.DB) (replayErr error) {
		if err := tx.Exec(`SELECT set_config('lock_timeout','100ms',true),set_config('statement_timeout','5s',true)`).Error; err != nil {
			return err
		}
		var metadata bool
		if err := tx.Raw(`SELECT pg_try_advisory_xact_lock_shared(814206108)`).Scan(&metadata).Error; err != nil {
			return err
		}
		if !metadata {
			return nil
		}
		binding, err := repo.ClaimCollectionSampleBackfill(tx)
		if err != nil || binding.ID == "" {
			return err
		}
		var policy repo.CollectionStoragePolicy
		if err := json.Unmarshal(binding.Policy, &policy); err != nil {
			return err
		}
		if policy.Mode != "both" || policy.CollectionID == "" || policy.CenterID == "" || policy.TargetCollectionID == "" {
			return repo.ErrStorageDefinitionPending
		}
		started := time.Now()
		page, err := repo.CollectionSampleBackfillRows(tx, binding.ID, limit)
		streamexec.ObservePhase(ctx, "collection-backfill-page", started, len(page.Keys))
		if err != nil {
			return err
		}
		cleared := 0
		defer func() {
			if replayErr == nil && cleared != len(page.Keys) {
				started := time.Now()
				var rotated int
				rotated, replayErr = repo.RotateCollectionSampleBackfill(tx, binding.ID, page.Keys)
				streamexec.ObservePhase(ctx, "collection-backfill-rotate", started, rotated)
			}
		}()
		started = time.Now()
		rows, err := repo.TryLockCollectionSampleBackfillRecords(tx, policy.CollectionID, page.Rows)
		if err != nil {
			streamexec.ObservePhase(ctx, "collection-backfill-prepare", started, 0)
			return err
		}
		events := make([]repo.OutboxEvent, 0, len(rows))
		ids := make([]string, 0, len(rows))
		times := make([]time.Time, 0, len(rows))
		oversized := make([]repo.CollectionSampleBackfillRow, 0)
		bytes := 0
		for _, row := range rows {
			event, err := collectionStorageSampleEventPrepared(policy, CollectionStorageWindowSample{
				RecordID: row.RecordID, Time: row.Time.UnixMilli(), Quality: row.Quality,
			}, row.Data)
			if err != nil {
				if errors.Is(err, ErrData) {
					oversized = append(oversized, row)
					continue
				}
				return err
			}
			if bytes+len(event.Payload) > repo.MaxCollectionSampleBackfillBytes {
				break
			}
			bytes += len(event.Payload)
			events = append(events, event)
			ids = append(ids, event.EventID)
			times = append(times, row.Time)
		}
		err = repo.MarkCollectionSampleBackfillOversized(tx, binding.ID, oversized)
		streamexec.ObservePhase(ctx, "collection-backfill-prepare", started, len(rows))
		if err != nil {
			return err
		}
		if len(events) == 0 {
			return nil
		}
		if err := authorizeCollectionStorageWrite(tx, policy); err != nil {
			return err
		}
		for {
			started = time.Now()
			err := enqueueCollectionStorageEvents(ctx, tx, policy, events, false)
			streamexec.ObservePhase(ctx, "collection-backfill-enqueue", started, len(events))
			if err == nil {
				break
			}
			if !errors.Is(err, repo.ErrFleetQueueFull) {
				return err
			}
			if len(events) == 1 {
				return nil
			}
			// A configured queue can be smaller than the replay page, or only
			// have partial headroom. Always allow a fitting prefix to progress.
			events = events[:len(events)/2]
			ids = ids[:len(events)]
		}
		started = time.Now()
		first, last := times[0], times[0]
		for _, at := range times[1:len(events)] {
			if at.Before(first) {
				first = at
			}
			if at.After(last) {
				last = at
			}
		}
		cleared, err = repo.CompleteCollectionSampleBackfill(ctx, tx, binding.ID, policy.CollectionID, ids, first, last)
		streamexec.ObservePhase(ctx, "collection-backfill-complete", started, len(events))
		if err != nil {
			return err
		}
		count = len(events)
		return nil
	})
	return count, err
}
