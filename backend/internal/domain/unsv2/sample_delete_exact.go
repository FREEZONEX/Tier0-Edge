package unsv2

import (
	"context"
	"encoding/json"
	"time"

	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"gorm.io/gorm"
)

type sampleDeleteTarget struct {
	RecordID string `json:"recordId"`
	// ID is optional. Cloud addresses a Sample by {recordId,id,time}; here the ID
	// derives from time, so any other value names a Sample that does not exist.
	ID   string `json:"id,omitempty"`
	Time int64  `json:"time"`
}

type sampleDeleteExactRequest struct {
	CollectionID   string               `json:"collectionId"`
	Samples        []sampleDeleteTarget `json:"samples"`
	DryRun         bool                 `json:"dryRun"`
	IdempotencyKey string               `json:"idempotencyKey,omitempty"`
}

// deleteExactSamples 只处理调用者显式列出的完整样本身份，不推导去重或时间范围。
func (s *Service) deleteExactSamples(ctx context.Context, raw []byte) (any, error) {
	op, ok := FindResourceOperation("sampleDeleteExact")
	if !ok || !ResourceAllowed(ctx, op) {
		return nil, (problem("FORBIDDEN", "sample deletion permission is required"))
	}
	if _, err := validateResourceRequest(op, raw); err != nil {
		return nil, (err)
	}
	var request sampleDeleteExactRequest
	if err := Decode(raw, &request); err != nil {
		return nil, (err)
	}
	if !unsmeta.ValidID(request.CollectionID) || len(request.Samples) == 0 || len(request.Samples) > SyncItems {
		return nil, (invalid("samples", "valid Collection and 1 to 200 explicit Sample identities required"))
	}
	seen := make(map[sampleDeleteTarget]bool, len(request.Samples))
	locks := make([]repo.UnsRecordLock, 0, len(request.Samples))
	identities := make([][]any, 0, len(request.Samples))
	for _, sample := range request.Samples {
		// One Sample exists per Record and time, with or without its ID.
		identity := sampleDeleteTarget{RecordID: sample.RecordID, Time: sample.Time}
		if !unsmeta.ValidID(sample.RecordID) || sample.Time <= 0 || sample.Time > 253402300799999 || seen[identity] {
			return nil, (invalid("samples", "unique valid Record ID and Unix millisecond time tuples required"))
		}
		seen[identity] = true
		locks = append(locks, repo.UnsRecordLock{CollectionID: request.CollectionID, RecordID: sample.RecordID})
		if sample.ID == "" || sample.ID == unsmeta.SampleID(sample.Time) {
			identities = append(identities, []any{sample.RecordID, time.UnixMilli(sample.Time).UTC()})
		}
	}
	// 固定缺省 dryRun，省略与显式 false 共享同一请求回执。
	canonical, err := json.Marshal(request)
	if err != nil {
		return nil, (err)
	}
	value, err := s.dataMutation(ctx, op.Name, request.CollectionID, "delete", request.IdempotencyKey, canonical, request.DryRun, func(bound context.Context, tx *gorm.DB) (map[string]any, error) {
		doc, err := definition(bound, request.CollectionID)
		if err != nil {
			return nil, err
		}
		if doc.SampleSchema == nil {
			return nil, invalid("collectionId", "Collection has no Sample schema")
		}
		collection, err := meta(bound, "collection", request.CollectionID, false)
		if err != nil {
			return nil, err
		}
		if collection.MountID != nil {
			return nil, problem("FORBIDDEN", "mounted Samples are read-only")
		}
		if err := repo.LockUnsRecords(tx, locks...); err != nil {
			return nil, err
		}
		query := tx.Where("collection_id=? AND (record_id,time) IN ?", request.CollectionID, identities)
		var deleted int64
		if len(identities) == 0 {
			// Every listed ID contradicts its time: nothing can match.
		} else if request.DryRun {
			if err := query.Model(&repo.UnsSample{}).Count(&deleted).Error; err != nil {
				return nil, err
			}
		} else {
			result := query.Delete(&repo.UnsSample{})
			if result.Error != nil {
				return nil, result.Error
			}
			deleted = result.RowsAffected
		}
		return map[string]any{"deletedCount": deleted, "missingCount": int64(len(request.Samples)) - deleted, "dryRun": request.DryRun}, nil
	})
	if err != nil {
		return nil, err
	}
	// 通用回执执行器会回滚预览事务；此操作保留预览时匹配与缺失的数量。
	return value, nil
}
