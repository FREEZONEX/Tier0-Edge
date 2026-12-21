package repo

import (
	"context"
	"encoding/json"
	"errors"
	"gorm.io/gorm"
)

type StreamAccessPolicy struct {
	NodeID     string            `json:"nodeId" gorm:"primaryKey"`
	StreamID   string            `json:"streamId" gorm:"primaryKey"`
	Revision   int64             `json:"revision"`
	Principals []StreamPrincipal `json:"principals" gorm:"serializer:json"`
}

func (StreamAccessPolicy) TableName() string { return "iam_stream_access" }

func GetStreamAccess(ctx context.Context, nodeID, streamID string) (StreamAccessPolicy, error) {
	var policy StreamAccessPolicy
	err := GetCommonConn(ctx).WithContext(ctx).Where("node_id=? AND stream_id=?", nodeID, streamID).Take(&policy).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return StreamAccessPolicy{NodeID: nodeID, StreamID: streamID, Principals: []StreamPrincipal{}}, nil
	}
	return policy, err
}

func SaveStreamAccess(ctx context.Context, nodeID, streamID string, expected int64, principals []StreamPrincipal) (StreamAccessPolicy, error) {
	policy := StreamAccessPolicy{NodeID: nodeID, StreamID: streamID, Revision: expected + 1, Principals: principals}
	err := GetCommonConn(ctx).WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		allowed := make([]FleetEngineerGrant, 0, len(principals))
		for _, p := range principals {
			allowed = append(allowed, FleetEngineerGrant{PrincipalType: p.PrincipalType, PrincipalID: p.PrincipalID, NodeID: nodeID})
		}
		if err := validateEngineerTargets(tx, allowed); err != nil {
			return err
		}
		data, err := json.Marshal(principals)
		if err != nil {
			return err
		}
		var changed *gorm.DB
		if expected == 0 {
			changed = tx.Exec("INSERT INTO iam_stream_access(node_id,stream_id,revision,principals) VALUES (?,?,1,?::jsonb) ON CONFLICT DO NOTHING", nodeID, streamID, string(data))
		} else {
			changed = tx.Exec("UPDATE iam_stream_access SET principals=?::jsonb, revision=revision+1 WHERE node_id=? AND stream_id=? AND revision=?", string(data), nodeID, streamID, expected)
		}
		if changed.Error != nil {
			return changed.Error
		}
		if changed.RowsAffected != 1 {
			return ErrConflict
		}
		return nil
	})
	return policy, err
}

// Reuse the same predicate for direct access and paginated repositories. Only
// active workspace members can satisfy a restriction through their user/group.
func restrictedStreamQuery(ctx context.Context, userID int64) *gorm.DB {
	return GetCommonConn(ctx).WithContext(ctx).Table("iam_stream_access a").
		Where("a.principals <> '[]'::jsonb").
		Where(`NOT EXISTS (
            SELECT 1 FROM sys_workspace_user w
            JOIN sys_user_info u ON u.user_id=w.user_id AND u.deleted_time=0 AND u.status=1
            JOIN sys_role_info r ON r.id=w.role_id AND r.deleted_time=0 AND r.status=1
            WHERE w.workspace_id=1 AND w.deleted_time=0 AND u.user_id=? AND (
                lower(trim(r.code)) IN ('admin','builder')
                OR a.principals @> jsonb_build_array(jsonb_build_object('principalType','user','principalId',u.user_id::text))
                OR EXISTS (SELECT 1 FROM sys_user_group_member m JOIN sys_user_group g ON g.id=m.group_id AND g.deleted_time=0
                           WHERE m.user_id=u.user_id AND a.principals @> jsonb_build_array(jsonb_build_object('principalType','group','principalId',g.id::text)))
            )
        )`, userID)
}

// StreamAccessAllowed is a restriction, never an independent grant.
func StreamAccessAllowed(ctx context.Context, userID int64, nodeID string, streamID int64) (bool, error) {
	if streamID <= 0 || nodeID == "" {
		return false, ErrInvalidArgument
	}
	var count int64
	err := restrictedStreamQuery(ctx, userID).Where("a.node_id=?", nodeID).Where("a.stream_id=?", streamID).Count(&count).Error
	return count == 0 && err == nil, err
}

func RestrictedStreamIDs(ctx context.Context, userID int64, nodeID string) ([]int64, error) {
	var ids []int64
	err := restrictedStreamQuery(ctx, userID).Where("a.node_id=?", nodeID).Order("a.stream_id").Pluck("a.stream_id", &ids).Error
	return ids, err
}
