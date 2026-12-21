package unsmeta

import (
	"context"
	"encoding/json"
	"errors"

	"backend/internal/repo"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// StageCollectionStorageBackfillWindow transfers a bounded exact marker page
// into one frozen retry page. Network discovery must precede this transaction.
func StageCollectionStorageBackfillWindow(ctx context.Context, bindingID string, limit, maxBytes int) (int, error) {
	if limit <= 0 || limit > repo.MaxCollectionSampleBackfillRows || maxBytes <= 2048 {
		return 0, repo.ErrInvalidArgument
	}
	count := 0
	err := repo.NewUnsMetaRepo(ctx).SampleWriteTransaction(ctx, func(tx *gorm.DB) (stageErr error) {
		if err := tx.Exec(`SELECT set_config('lock_timeout','100ms',true),set_config('statement_timeout','5s',true)`).Error; err != nil {
			return err
		}
		var metadata bool
		if err := tx.Raw(`SELECT pg_try_advisory_xact_lock_shared(814206108)`).Scan(&metadata).Error; err != nil {
			return err
		}
		if !metadata {
			return repo.ErrStorageBackfillBusy
		}
		binding, err := repo.LockCollectionSampleBackfillBinding(tx, bindingID)
		if err != nil || binding.ID == "" {
			return err
		}
		var policy repo.CollectionStoragePolicy
		if err := json.Unmarshal(binding.Policy, &policy); err != nil {
			return err
		}
		if policy.TargetCollectionID == "" {
			policy, err = repo.ResolveCollectorStoragePolicy(tx, policy)
			if errors.Is(err, repo.ErrStorageDefinitionPending) {
				return nil
			}
			if err != nil {
				return err
			}
			if err := repo.PinCollectionSampleBackfillTarget(tx, binding.ID, policy.TargetCollectionID); err != nil {
				return err
			}
		} else if policy.Mode != "both" || policy.CenterID == "" {
			return repo.ErrStorageDefinitionPending
		}
		// Stop before taking any Record locks when even one Sample cannot
		// enter the send queue. Final admission checks the actual frozen page.
		err = repo.WindowStorageHeadroom(tx, repo.FleetQueueUsage{Events: 1, Bytes: repo.CollectionStorageRowAllowance})
		if errors.Is(err, repo.ErrFleetQueueFull) {
			return nil
		}
		if err != nil {
			return err
		}
		page, err := repo.CollectionSampleBackfillRows(tx, binding.ID, limit)
		if err != nil {
			return err
		}
		defer func() {
			if stageErr == nil {
				_, stageErr = repo.RotateCollectionSampleBackfill(tx, binding.ID, page.Keys)
			}
		}()
		rows, err := repo.TryLockCollectionSampleBackfillRecords(tx, policy.CollectionID, page.Rows)
		if err != nil {
			return err
		}
		byKey := make(map[repo.SampleKey]repo.CollectionSampleBackfillKey, len(page.Keys))
		for _, key := range page.Keys {
			byKey[repo.SampleKey{CollectionID: key.CollectionID, RecordID: key.RecordID, Millis: key.Time.UnixMilli()}] = key
		}
		type appendRow struct {
			RecordID string          `json:"recordId"`
			Time     int64           `json:"time"`
			Quality  string          `json:"quality,omitempty"`
			Sample   json.RawMessage `json:"sample"`
		}
		output := make([]appendRow, 0, len(rows))
		keys := make([]repo.CollectionSampleBackfillKey, 0, len(rows))
		intent := CollectionStorageWindow{Policy: policy, SourceBinding: binding.ID}
		oversized := make([]repo.CollectionSampleBackfillRow, 0)
		bytes := 2048 + len(policy.CollectionID) + len(policy.TargetCollectionID)
		for _, row := range rows {
			value := appendRow{RecordID: row.RecordID, Time: row.Time.UnixMilli(), Quality: row.Quality, Sample: row.Data}
			encoded, err := json.Marshal(value)
			if err != nil {
				return err
			}
			if len(encoded) > repo.MaxCollectionStorageValueBytes {
				oversized = append(oversized, row)
				continue
			}
			if bytes+len(encoded)+1 > maxBytes {
				break
			}
			key := byKey[repo.SampleKey{CollectionID: policy.CollectionID, RecordID: row.RecordID, Millis: row.Time.UnixMilli()}]
			keys = append(keys, key)
			intent.Samples = append(intent.Samples, CollectionStorageWindowSample{RecordID: row.RecordID, Time: row.Time.UnixMilli(), Quality: row.Quality, Generation: key.Generation})
			output = append(output, value)
			bytes += len(encoded) + 1
		}
		if err := repo.MarkCollectionSampleBackfillOversized(tx, binding.ID, oversized); err != nil {
			return err
		}
		if len(output) == 0 {
			return nil
		}
		for {
			intentJSON, err := json.Marshal(intent)
			if err != nil {
				return err
			}
			payload, err := json.Marshal(output)
			if err != nil {
				return err
			}
			err = repo.StageCollectionStorageBackfillWindow(tx, binding.ID, policy.CollectionID, uuid.NewString(), uuid.NewString(), intentJSON, payload, keys)
			if err == nil {
				break
			}
			if !errors.Is(err, repo.ErrFleetQueueFull) {
				return err
			}
			if len(output) == 1 {
				return nil
			}
			// A configured budget may be smaller than one replay page. As with
			// legacy replay, admit a fitting prefix instead of stalling forever.
			output = output[:len(output)/2]
			keys = keys[:len(output)]
			intent.Samples = intent.Samples[:len(output)]
		}
		count = len(output)
		return nil
	})
	return count, err
}
