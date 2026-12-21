package repo

import (
	"context"
	"errors"

	"gorm.io/gorm"
)

var ErrFleetNodeQuotaExceeded = errors.New("fleet node quota exceeded")

type FleetRepo struct{ db *gorm.DB }

func NewFleetRepo(in any) *FleetRepo { return &FleetRepo{db: GetCommonConn(in)} }

// ClaimManagementOperation commits before execution. A crash after the claim
// is an unknown outcome. Never steal such a claim to repeat a physical action.
func (r *FleetRepo) ClaimManagementOperation(ctx context.Context, center, installation, id, digest string, expires int64) (bool, []byte, error) {
	db := r.db.WithContext(ctx)
	result := db.Exec(`INSERT INTO fleet_management_receipt(center_id,installation_id,operation_id,digest,expires_at)
 VALUES(?,?,?,?,?) ON CONFLICT DO NOTHING`, center, installation, id, digest, expires)
	if result.Error != nil || result.RowsAffected == 1 {
		return result.Error == nil, nil, result.Error
	}
	stored, err := r.ManagementReceipt(ctx, center, installation, id, digest)
	return false, stored, err
}

// ManagementReceipt only reads. A reconciliation request must never create
// an operation, even when the original packet was lost before acceptance.
func (r *FleetRepo) ManagementReceipt(ctx context.Context, center, installation, id, digest string) ([]byte, error) {
	db := r.db.WithContext(ctx)
	var row struct {
		Digest   string
		Response []byte
	}
	err := db.Table("fleet_management_receipt").Where("center_id=? AND installation_id=? AND operation_id=?", center, installation, id).Take(&row).Error
	if err != nil {
		return nil, err
	}
	if row.Digest != digest {
		return nil, ErrConflict
	}
	return row.Response, nil
}

func (r *FleetRepo) CompleteManagementOperation(ctx context.Context, center, installation, id, digest string, response []byte) error {
	result := r.db.WithContext(ctx).Exec(`UPDATE fleet_management_receipt SET response=?
 WHERE center_id=? AND installation_id=? AND operation_id=? AND digest=? AND response IS NULL`,
		response, center, installation, id, digest)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrConflict
	}
	return nil
}

func (r *FleetRepo) ExpireManagementOperations(ctx context.Context, now int64) error {
	return r.db.WithContext(ctx).Exec("DELETE FROM fleet_management_receipt WHERE expires_at < ?", now).Error
}
