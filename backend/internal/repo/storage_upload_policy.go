package repo

import (
	"context"
	"errors"

	"gorm.io/gorm"
)

const (
	StorageUploadImmediate               = "immediate"
	StorageUploadPeriodic                = "periodic"
	defaultStorageUploadIntervalMS int64 = 5000
)

// StorageUploadConfig controls when newly admitted Collection replication can
// start. Stream cloud output has an independent delivery policy.
type StorageUploadConfig struct {
	Mode            string `gorm:"column:mode" json:"mode"`
	FlushIntervalMS *int64 `gorm:"column:flush_interval_ms" json:"flushIntervalMs,omitempty"`
}

type StorageUploadPolicy struct {
	StorageUploadConfig
	Revision    int64 `gorm:"column:revision"`
	EffectiveAt int64 `gorm:"column:effective_at_ms"`
}

func GetStorageUploadPolicy(ctx context.Context) (StorageUploadPolicy, error) {
	var policy StorageUploadPolicy
	err := GetUnsConn(ctx).WithContext(ctx).Table("uns_storage_policy").Select("upload_mode AS mode, flush_interval_ms, upload_revision AS revision, upload_effective_at_ms AS effective_at_ms").
		Where("id='edge' AND upload_revision IS NOT NULL").Take(&policy).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		interval := defaultStorageUploadIntervalMS
		return StorageUploadPolicy{StorageUploadConfig: StorageUploadConfig{Mode: StorageUploadPeriodic, FlushIntervalMS: &interval}}, nil
	}
	return policy, err
}

// The INSERT conflict path fills only an unset upload policy. UPDATE matches
// the caller's exact revision. A concurrent first save cannot reuse revision 0.
func SaveStorageUploadPolicy(ctx context.Context, expectedRevision int64, config StorageUploadConfig) (StorageUploadPolicy, bool, error) {
	switch config.Mode {
	case StorageUploadImmediate:
		if config.FlushIntervalMS != nil {
			return StorageUploadPolicy{}, false, ErrInvalidArgument
		}
	case StorageUploadPeriodic:
		if config.FlushIntervalMS == nil || *config.FlushIntervalMS < 1000 || *config.FlushIntervalMS > 3600000 {
			return StorageUploadPolicy{}, false, ErrInvalidArgument
		}
	default:
		return StorageUploadPolicy{}, false, ErrInvalidArgument
	}
	if expectedRevision < 0 {
		return StorageUploadPolicy{}, false, ErrInvalidArgument
	}
	db := GetUnsConn(ctx).WithContext(ctx)
	var saved StorageUploadPolicy
	const now = "floor(extract(epoch FROM statement_timestamp()) * 1000)::bigint"
	var result *gorm.DB
	if expectedRevision == 0 {
		result = db.Raw(`
INSERT INTO uns_storage_policy (id, upload_mode, flush_interval_ms, upload_revision, upload_effective_at_ms)
VALUES ('edge', ?, ?, 1, `+now+`)
ON CONFLICT (id) DO UPDATE SET upload_mode=EXCLUDED.upload_mode, flush_interval_ms=EXCLUDED.flush_interval_ms,
    upload_revision=EXCLUDED.upload_revision, upload_effective_at_ms=EXCLUDED.upload_effective_at_ms
WHERE uns_storage_policy.upload_revision IS NULL
RETURNING upload_mode AS mode, flush_interval_ms, upload_revision AS revision, upload_effective_at_ms AS effective_at_ms`, config.Mode, config.FlushIntervalMS).Scan(&saved)
	} else {
		result = db.Raw(`
UPDATE uns_storage_policy
SET upload_mode=?, flush_interval_ms=?, upload_revision=upload_revision+1, upload_effective_at_ms=`+now+`
WHERE id='edge' AND upload_revision=?
RETURNING upload_mode AS mode, flush_interval_ms, upload_revision AS revision, upload_effective_at_ms AS effective_at_ms`, config.Mode, config.FlushIntervalMS, expectedRevision).Scan(&saved)
	}
	if result.Error != nil || result.RowsAffected > 0 {
		return saved, result.RowsAffected > 0, result.Error
	}
	policy, err := GetStorageUploadPolicy(ctx)
	return policy, false, err
}
