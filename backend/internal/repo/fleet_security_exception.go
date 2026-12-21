package repo

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ErrFleetSecurityExceptionConflict = errors.New("the approval reference already identifies a different security exception")

type FleetSecurityExceptionScope struct {
	NodeID         string `json:"nodeId"`
	InstallationID string `json:"installationId"`
	Endpoint       string `json:"endpoint"`
	ConfigDigest   string `json:"configDigest"`
}

type FleetSecurityException struct {
	FleetSecurityExceptionScope `gorm:"embedded"`
	ID                          string `gorm:"primaryKey" json:"id"`
	ApprovalReference           string `json:"approvalReference"`
	ApprovingAuthority          string `json:"approvingAuthority"`
	FirstSecurePoint            string `json:"firstSecurePoint"`
	CompensatingMeasures        string `json:"compensatingMeasures"`
	ApprovedBy                  int64  `json:"approvedBy"`
	ApprovedAt                  int64  `json:"approvedAt"`
	ExpiresAt                   int64  `json:"expiresAt"`
	RevokedBy                   int64  `json:"revokedBy,omitempty"`
	RevokedAt                   int64  `json:"revokedAt,omitempty"`
}

func (FleetSecurityException) TableName() string { return "fleet_security_exception" }

func (s FleetSecurityExceptionScope) filter(db *gorm.DB) *gorm.DB {
	return db.Where("node_id = ? AND installation_id = ? AND endpoint = ? AND config_digest = ?",
		s.NodeID, s.InstallationID, s.Endpoint, s.ConfigDigest)
}

func (r *FleetRepo) ApproveSecurityException(ctx context.Context, exception FleetSecurityException) (FleetSecurityException, error) {
	exception.ID = uuid.NewString()
	db := r.db.WithContext(ctx)
	result := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&exception)
	if result.Error != nil {
		return FleetSecurityException{}, normalizeDBError(result.Error)
	}
	if result.RowsAffected != 0 {
		return exception, nil
	}
	var prior FleetSecurityException
	err := exception.FleetSecurityExceptionScope.filter(db).Where("approval_reference = ?", exception.ApprovalReference).Take(&prior).Error
	if err != nil {
		return FleetSecurityException{}, normalizeDBError(err)
	}
	if prior.ApprovedBy != exception.ApprovedBy || prior.ExpiresAt != exception.ExpiresAt ||
		prior.ApprovingAuthority != exception.ApprovingAuthority || prior.FirstSecurePoint != exception.FirstSecurePoint ||
		prior.CompensatingMeasures != exception.CompensatingMeasures {
		return FleetSecurityException{}, ErrFleetSecurityExceptionConflict
	}
	return prior, nil
}

func (r *FleetRepo) ListSecurityExceptions(ctx context.Context, nodeID string, page, size int) ([]FleetSecurityException, int64, error) {
	query := r.db.WithContext(ctx).Model(&FleetSecurityException{}).Where("node_id = ?", nodeID)
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, normalizeDBError(err)
	}
	list := make([]FleetSecurityException, 0)
	err := query.Order("approved_at DESC, id").Offset((page - 1) * size).Limit(size).Find(&list).Error
	return list, total, normalizeDBError(err)
}

func (r *FleetRepo) RevokeSecurityException(ctx context.Context, id string, actor, now int64) (FleetSecurityException, error) {
	var exception FleetSecurityException
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", id).Take(&exception).Error; err != nil {
			return err
		}
		if exception.RevokedAt != 0 {
			return nil
		}
		exception.RevokedBy, exception.RevokedAt = actor, now
		return tx.Model(&exception).Updates(map[string]any{"revoked_by": actor, "revoked_at": now}).Error
	})
	return exception, normalizeDBError(err)
}

// FindSecurityException prefers an active approval by another user. When all
// matching records are unusable, it returns the best match for the block reason.
func (r *FleetRepo) FindSecurityException(ctx context.Context, scope FleetSecurityExceptionScope, actor, now int64) (FleetSecurityException, error) {
	var exception FleetSecurityException
	err := scope.filter(r.db.WithContext(ctx)).Order(clause.OrderBy{Expression: clause.Expr{
		SQL: "CASE WHEN revoked_at = 0 AND expires_at > ? AND approved_by <> ? THEN 0 " +
			"WHEN revoked_at = 0 AND expires_at > ? THEN 1 WHEN revoked_at = 0 THEN 2 ELSE 3 END, approved_at DESC, id",
		Vars: []any{now, actor, now},
	}}).Take(&exception).Error
	return exception, normalizeDBError(err)
}
