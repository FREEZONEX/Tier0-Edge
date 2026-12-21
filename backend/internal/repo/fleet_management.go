package repo

import (
	"context"
	"encoding/json"
	"time"
)

// Only a fresh authenticated register may bind a rotated infrastructure
// credential. The business installation, storage grants and pending batches
// remain independent. A non-empty mode cannot be changed by registration.
func (r *FleetRepo) BindManagementClient(ctx context.Context, node, key, mode, client string) error {
	if mode == "" || client == "" {
		return ErrInvalidArgument
	}
	result := r.db.WithContext(ctx).Exec(`UPDATE fleet_collaboration_node c SET
 management_transport=?, management_client_id=n.connect_client_id, endpoint='',tls_fingerprint=''
 FROM fleet_node n JOIN uns_connect_client a ON a.id=n.connect_client_id
 WHERE n.fleet_node_id=c.node_id AND c.node_id=? AND n.status<>? AND c.public_key=?
 AND c.registration_status='registered' AND c.management_transport IN ('',?)
 AND a.client_id=? AND a.auth_status=? AND a.deleted_time=0`, mode, node, FleetNodeStatusDeleted, key, mode, client, AuthStatusActive)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrConflict
	}
	return nil
}
func (r *FleetRepo) ManagementActive(ctx context.Context, node, installation, mode string, registered int64) (bool, error) {
	var ok bool
	err := r.db.WithContext(ctx).Raw(`SELECT EXISTS(SELECT 1 FROM fleet_collaboration_node c
 JOIN fleet_node n ON n.fleet_node_id=c.node_id AND n.connect_client_id=c.management_client_id
 JOIN uns_connect_client a ON a.id=n.connect_client_id
 WHERE c.node_id=? AND c.installation_id=? AND c.management_transport=? AND c.registered_at=?
 AND c.registration_status='registered' AND n.status<>? AND a.auth_status=? AND a.deleted_time=0)`,
		node, installation, mode, registered, FleetNodeStatusDeleted, AuthStatusActive).Scan(&ok).Error
	return ok, err
}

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

const FleetOutcomeUnknown = "FLEET_OUTCOME_UNKNOWN"

func (r *FleetRepo) ResolveManagementRestart(ctx context.Context, op FleetOperation, status, code string, payload json.RawMessage, at int64) error {
	if (status != FleetOperationStatusSucceeded && status != FleetOperationStatusFailed) || !json.Valid(payload) {
		return ErrInvalidArgument
	}
	return normalizeDBError(r.db.WithContext(ctx).Model(&FleetOperation{}).
		Where("operation_id=? AND fleet_node_id=? AND container_id=? AND operation_type='container.restart' AND status=? AND error_code=?", op.OperationID, op.FleetNodeID, op.ContainerID, FleetOperationStatusTimedOut, FleetOutcomeUnknown).
		Updates(map[string]any{"status": status, "error_code": code, "result_json": payload, "finished_at": at, "updated_time": time.Now().UTC()}).Error)
}
