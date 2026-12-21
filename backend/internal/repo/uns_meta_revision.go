package repo

import (
	"context"
	"encoding/json"
	"errors"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type UnsMetaRevision struct {
	Kind         string          `gorm:"column:kind;primaryKey" json:"kind"`
	MetaID       string          `gorm:"column:meta_id;primaryKey" json:"metaId"`
	Revision     int64           `gorm:"column:revision;primaryKey" json:"revision"`
	Action       string          `gorm:"column:action" json:"action"`
	DeletedAt    int64           `gorm:"column:deleted_at" json:"deletedAt"`
	Document     json.RawMessage `gorm:"column:document;type:jsonb" json:"document"`
	Summary      json.RawMessage `gorm:"column:summary;type:jsonb" json:"summary"`
	OperatorID   string          `gorm:"column:operator_id" json:"operatorId"`
	OperatorName string          `gorm:"column:operator_name" json:"operatorName"`
	ChangeReason string          `gorm:"column:change_reason" json:"changeReason"`
	CreatedAt    int64           `gorm:"column:created_at" json:"createdAt"`
}

func (UnsMetaRevision) TableName() string { return "public.uns_meta_revision" }

type UnsMetaRevisionRepo struct{ db *gorm.DB }

func NewUnsMetaRevisionRepo(in any) *UnsMetaRevisionRepo {
	return &UnsMetaRevisionRepo{db: GetUnsConn(in)}
}

func canonicalMetaKind(kind string) string {
	if kind == "folder" {
		return "directory"
	}
	return kind
}

// Append inserts a single immutable revision snapshot, ignoring duplicates if a
// backfill row for the same (kind, meta_id, revision) already exists.
func (r *UnsMetaRevisionRepo) Append(ctx context.Context, row UnsMetaRevision) error {
	row.Kind = canonicalMetaKind(row.Kind)
	if len(row.Summary) == 0 {
		row.Summary = json.RawMessage(`{}`)
	}
	return normalizeDBError(r.db.WithContext(ctx).
		Clauses(clause.OnConflict{DoNothing: true}).
		Create(&row).Error)
}

func (r *UnsMetaRevisionRepo) Get(ctx context.Context, kind, metaID string, revision int64) (UnsMetaRevision, error) {
	var row UnsMetaRevision
	err := r.db.WithContext(ctx).
		Where("kind = ? AND meta_id = ? AND revision = ?", canonicalMetaKind(kind), metaID, revision).
		Take(&row).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return row, ErrNotFound
		}
		return row, normalizeDBError(err)
	}
	return row, nil
}

func (r *UnsMetaRevisionRepo) List(ctx context.Context, kind, metaID string, page, size int) ([]UnsMetaRevision, int64, error) {
	q := r.db.WithContext(ctx).Model(&UnsMetaRevision{}).
		Where("kind = ? AND meta_id = ?", canonicalMetaKind(kind), metaID)
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, normalizeDBError(err)
	}
	rows := []UnsMetaRevision{}
	if err := q.Order("revision DESC").Offset((page - 1) * size).Limit(size).Find(&rows).Error; err != nil {
		return nil, 0, normalizeDBError(err)
	}
	return rows, total, nil
}
