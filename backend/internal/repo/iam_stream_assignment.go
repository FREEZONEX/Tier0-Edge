package repo

import (
	"context"
	"strconv"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const IAMStreamRolePrefix = "iam:"

type StreamPrincipal struct {
	PrincipalType string `json:"principalType"`
	PrincipalID   string `json:"principalId"`
}

type iamStreamAssignment struct {
	RoleID     int64  `gorm:"primaryKey"`
	NodeID     string `gorm:"primaryKey"`
	StreamID   string `gorm:"primaryKey"`
	Revision   int64
	Principals []StreamPrincipal `gorm:"serializer:json"`
}

func (iamStreamAssignment) TableName() string { return "iam_stream_assignment" }

type streamRoleRow struct {
	ID         int64
	Name       string
	Revision   int64
	Actions    []string          `gorm:"serializer:json"`
	Principals []StreamPrincipal `gorm:"serializer:json"`
}

func (r streamRoleRow) role(nodeID, streamID string) FleetEngineerRole {
	grants := make([]FleetEngineerGrant, 0, len(r.Principals))
	for _, p := range r.Principals {
		grants = append(grants, FleetEngineerGrant{NodeID: nodeID, StreamIDs: []string{streamID}, PrincipalType: p.PrincipalType, PrincipalID: p.PrincipalID})
	}
	return FleetEngineerRole{ID: IAMStreamRolePrefix + strconv.FormatInt(r.ID, 10), Name: r.Name, Revision: r.Revision, Actions: r.Actions, Grants: grants}
}

func streamRoleQuery(tx *gorm.DB, nodeID, streamID string) *gorm.DB {
	return tx.Table("iam_stream_assignment AS a").
		Joins("JOIN sys_role_info r ON r.id=a.role_id").
		Joins("LEFT JOIN iam_assignable_stream_role active ON active.id=r.id").
		Where("a.node_id=? AND a.stream_id=?", nodeID, streamID).
		Select("r.id, r.name, COALESCE(active.actions, '[]'::jsonb) AS actions, a.revision, a.principals")
}

func IAMStreamRoles(ctx context.Context, nodeID, streamID string) ([]FleetEngineerRole, error) {
	var rows []streamRoleRow
	err := streamRoleQuery(GetCommonConn(ctx).WithContext(ctx), nodeID, streamID).
		Where("a.principals <> '[]'::jsonb").Order("r.name,r.id").Find(&rows).Error
	if err != nil {
		return nil, err
	}
	roles := make([]FleetEngineerRole, 0, len(rows))
	for _, row := range rows {
		roles = append(roles, row.role(nodeID, streamID))
	}
	return roles, nil
}

// RetainIAMStreamPrincipals can only revoke members of a pre-existing assignment.
func RetainIAMStreamPrincipals(ctx context.Context, roleID int64, nodeID, streamID string, principals []StreamPrincipal, expected int64) (FleetEngineerRole, error) {
	var role FleetEngineerRole
	err := GetCommonConn(ctx).WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row streamRoleRow
		err := streamRoleQuery(tx, nodeID, streamID).Where("a.role_id=?", roleID).
			Clauses(clause.Locking{Strength: "UPDATE", Table: clause.Table{Name: "a"}}).Take(&row).Error
		if err != nil {
			return err
		}
		if row.Revision != expected {
			return ErrConflict
		}
		existing := make(map[StreamPrincipal]bool, len(row.Principals))
		for _, p := range row.Principals {
			existing[p] = true
		}
		for _, p := range principals {
			if !existing[p] {
				return ErrEngineerGrantTarget
			}
			delete(existing, p)
		}
		if len(existing) > 0 {
			row.Principals = principals
			row.Revision++
			assignment := iamStreamAssignment{RoleID: roleID, NodeID: nodeID, StreamID: streamID, Revision: row.Revision, Principals: principals}
			if err := tx.Model(&assignment).Select("Revision", "Principals").Updates(&assignment).Error; err != nil {
				return err
			}
		}
		role = row.role(nodeID, streamID)
		return nil
	})
	return role, err
}
