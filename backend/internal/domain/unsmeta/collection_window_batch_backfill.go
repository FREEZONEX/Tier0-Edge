package unsmeta

import (
	"context"
	"encoding/json"
	"errors"

	"backend/internal/repo"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

func StageCollectionStorageBackfillBatchWindow(ctx context.Context, bindingID string, limit, maxBytes int) (int, error) {
	if bindingID == "" || limit <= 0 || limit > repo.MaxCollectionSampleBackfillRows || maxBytes <= 2048 {
		return 0, repo.ErrInvalidArgument
	}
	count := 0
	err := repo.NewUnsMetaRepo(ctx).SampleWriteTransaction(ctx, func(tx *gorm.DB) error {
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
		binding, err := repo.LockPinnedCollectionSampleBackfillBinding(tx, bindingID)
		if err != nil {
			return err
		}
		if binding.ID == "" {
			binding, err = repo.LockCollectionSampleBackfillBinding(tx, bindingID)
		}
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
		batch, err := repo.LockCollectionSampleBackfillBatch(tx, binding.ID)
		if err != nil || batch.ID == 0 {
			return err
		}
		if batch.CollectionID != policy.CollectionID {
			return repo.ErrConflict
		}
		var identities []struct {
			RecordID string `json:"recordId"`
			Time     int64  `json:"time"`
		}
		if err := json.Unmarshal(batch.Identities, &identities); err != nil || len(identities) == 0 || len(identities) > repo.MaxProgramSourceSampleBatch {
			return repo.ErrConflict
		}
		if len(identities) > limit {
			return repo.ExpandCollectionSampleBackfillBatch(tx, binding.ID, batch.ID)
		}
		candidates := make([]repo.CollectionSampleBackfillRow, len(identities))
		for i, identity := range identities {
			if !ValidID(identity.RecordID) || identity.Time <= 0 || identity.Time > 253402300799999 {
				return repo.ErrConflict
			}
			candidates[i].RecordID = identity.RecordID
		}
		locked, err := repo.TryLockCollectionSampleBackfillRecords(tx, policy.CollectionID, candidates)
		if err != nil {
			return err
		}
		if len(locked) == 0 {
			return repo.RotateCollectionSampleBackfillBatch(tx, binding.ID, batch.ID)
		}
		lockedRecords := make(map[string]bool, len(locked))
		for _, row := range locked {
			lockedRecords[row.RecordID] = true
		}
		earlier, err := repo.CollectionSampleBackfillBatchHasEarlier(tx, batch)
		if err != nil {
			return err
		}
		if earlier {
			return repo.RotateCollectionSampleBackfillBatch(tx, binding.ID, batch.ID)
		}
		rows, err := repo.CollectionSampleBackfillBatchRows(tx, batch)
		if err != nil {
			return err
		}
		type appendRow struct {
			RecordID string          `json:"recordId"`
			Time     int64           `json:"time"`
			Quality  string          `json:"quality,omitempty"`
			Sample   json.RawMessage `json:"sample"`
		}
		intent := CollectionStorageWindow{Policy: policy, SourceBinding: binding.ID, Generation: batch.Generation}
		selected := make([]repo.CollectionSampleBackfillBatchRow, 0, len(rows))
		for _, row := range rows {
			if lockedRecords[row.RecordID] {
				selected = append(selected, row)
			}
		}
		if len(selected) == 0 {
			return repo.RotateCollectionSampleBackfillBatch(tx, binding.ID, batch.ID)
		}
		output := make([]appendRow, 0, len(selected))
		bytes := 2048 + len(policy.CollectionID) + len(policy.TargetCollectionID)
		for _, row := range selected {
			if row.Oversized || len(row.Data) == 0 {
				return repo.ExpandCollectionSampleBackfillBatch(tx, binding.ID, batch.ID)
			}
			value := appendRow{RecordID: row.RecordID, Time: row.Time.UnixMilli(), Quality: row.Quality, Sample: row.Data}
			encoded, err := json.Marshal(value)
			if err != nil {
				return err
			}
			if len(encoded) > repo.MaxCollectionStorageValueBytes || bytes+len(encoded)+1 > maxBytes {
				return repo.ExpandCollectionSampleBackfillBatch(tx, binding.ID, batch.ID)
			}
			intent.Samples = append(intent.Samples, CollectionStorageWindowSample{RecordID: value.RecordID, Time: value.Time, Quality: value.Quality})
			output = append(output, value)
			bytes += len(encoded) + 1
		}
		intentJSON, err := json.Marshal(intent)
		if err != nil {
			return err
		}
		payload, err := json.Marshal(output)
		if err != nil {
			return err
		}
		remaining := make([]struct {
			RecordID string `json:"recordId"`
			Time     int64  `json:"time"`
		}, 0, len(identities)-len(selected))
		for _, identity := range identities {
			if !lockedRecords[identity.RecordID] {
				remaining = append(remaining, identity)
			}
		}
		if len(remaining) == 0 {
			err = repo.TransferCollectionSampleBackfillBatchPrepared(tx, batch, uuid.NewString(), uuid.NewString(), intentJSON, payload)
		} else {
			remainingJSON, marshalErr := json.Marshal(remaining)
			if marshalErr != nil {
				return marshalErr
			}
			err = repo.TransferCollectionSampleBackfillBatchPreparedSubset(tx, batch, remainingJSON, uuid.NewString(), uuid.NewString(), intentJSON, payload)
		}
		if errors.Is(err, repo.ErrFleetQueueFull) {
			return nil
		}
		if err != nil {
			return err
		}
		count = len(output)
		return nil
	})
	return count, err
}
