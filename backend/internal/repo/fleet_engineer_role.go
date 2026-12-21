package repo

import (
	"context"
	"errors"
	"slices"
	"sort"
	"strconv"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const FleetEngineerLocalNode = "local"

var ErrEngineerGrantTarget = errors.New("invalid engineer grant target")

type FleetEngineerRole struct {
	ID       string               `gorm:"primaryKey" json:"id"`
	Name     string               `json:"name"`
	Revision int64                `json:"revision"`
	Actions  []string             `gorm:"serializer:json" json:"actions"`
	Grants   []FleetEngineerGrant `gorm:"foreignKey:RoleID" json:"grants"`
}

func (FleetEngineerRole) TableName() string { return "fleet_engineer_role" }

type FleetEngineerGrant struct {
	RoleID        string   `gorm:"primaryKey" json:"-"`
	PrincipalType string   `gorm:"primaryKey" json:"principalType"`
	PrincipalID   string   `gorm:"primaryKey" json:"principalId"`
	NodeID        string   `gorm:"primaryKey" json:"nodeId"`
	StreamIDs     []string `gorm:"serializer:json" json:"streamIds"`
}

func (FleetEngineerGrant) TableName() string { return "fleet_engineer_grant" }

func FleetEngineerRoles(ctx context.Context) ([]FleetEngineerRole, error) {
	roles := []FleetEngineerRole{}
	err := GetCommonConn(ctx).WithContext(ctx).Preload("Grants", func(db *gorm.DB) *gorm.DB { return db.Order("principal_type,principal_id,node_id") }).Order("name,id").Find(&roles).Error
	return roles, err
}

func GetFleetEngineerRole(ctx context.Context, id string) (FleetEngineerRole, error) {
	var role FleetEngineerRole
	err := GetCommonConn(ctx).WithContext(ctx).Preload("Grants").Where("id=?", id).Take(&role).Error
	return role, err
}

func validateEngineerTargets(tx *gorm.DB, grants []FleetEngineerGrant) error {
	users, groups, nodes := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, grant := range grants {
		if grant.PrincipalType == "user" {
			users[grant.PrincipalID] = true
		} else {
			groups[grant.PrincipalID] = true
		}
		if grant.NodeID != FleetEngineerLocalNode {
			nodes[grant.NodeID] = true
		}
	}
	for _, check := range []struct {
		ids   map[string]bool
		query string
	}{
		{users, "SELECT count(DISTINCT u.user_id) FROM sys_user_info u JOIN sys_workspace_user w ON w.user_id=u.user_id WHERE u.status=1 AND u.deleted_time=0 AND w.workspace_id=1 AND w.deleted_time=0 AND u.user_id IN ?"},
		{groups, "SELECT count(*) FROM sys_user_group WHERE deleted_time=0 AND id IN ?"},
		{nodes, "SELECT count(*) FROM fleet_collaboration_node c JOIN fleet_node n ON n.fleet_node_id=c.node_id WHERE c.registration_status='registered' AND n.status<>'deleted' AND c.node_id IN ?"},
	} {
		if len(check.ids) == 0 {
			continue
		}
		ids := make([]string, 0, len(check.ids))
		for id := range check.ids {
			ids = append(ids, id)
		}
		var count int64
		if err := tx.Raw(check.query, ids).Scan(&count).Error; err != nil {
			return err
		}
		if count != int64(len(ids)) {
			return ErrEngineerGrantTarget
		}
	}
	return nil
}

// Replace assignments and advance their role revision in the same transaction.
func SaveFleetEngineerRole(ctx context.Context, role FleetEngineerRole, expected int64) (FleetEngineerRole, error) {
	err := GetCommonConn(ctx).WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := validateEngineerTargets(tx, role.Grants); err != nil {
			return err
		}
		role.Revision = expected + 1
		if role.ID == "" {
			role.ID = uuid.NewString()
			if err := tx.Omit(clause.Associations).Create(&role).Error; err != nil {
				return err
			}
		} else {
			changed := tx.Model(&FleetEngineerRole{}).Where("id=? AND revision=?", role.ID, expected).Select("Name", "Actions", "Revision").Updates(&role)
			if changed.Error != nil {
				return changed.Error
			}
			if changed.RowsAffected != 1 {
				return ErrConflict
			}
			if err := tx.Where("role_id=?", role.ID).Delete(&FleetEngineerGrant{}).Error; err != nil {
				return err
			}
		}
		for i := range role.Grants {
			role.Grants[i].RoleID = role.ID
		}
		if len(role.Grants) > 0 {
			return tx.Create(&role.Grants).Error
		}
		return nil
	})
	return role, normalizeDBError(err)
}

func DeleteFleetEngineerRole(ctx context.Context, id string, expected int64) error {
	changed := GetCommonConn(ctx).WithContext(ctx).Where("id=? AND revision=?", id, expected).Delete(&FleetEngineerRole{})
	if changed.Error != nil {
		return changed.Error
	}
	if changed.RowsAffected != 1 {
		return ErrConflict
	}
	return nil
}

type EngineerActionScope struct {
	All       bool     `json:"all"`
	StreamIDs []string `json:"streamIds"`
}
type EngineerNodeScope struct {
	NodeID  string                         `json:"nodeId"`
	Name    string                         `json:"name"`
	Actions map[string]EngineerActionScope `json:"actions"`
}
type engineerGrantRow struct {
	NodeID, Name       string
	Actions, StreamIDs []string `gorm:"serializer:json"`
}

func engineerScopeRows(ctx context.Context, userID int64, nodeID string) ([]engineerGrantRow, error) {
	var rows []engineerGrantRow
	if userID <= 0 {
		return rows, nil
	}
	db := GetCommonConn(ctx).WithContext(ctx).Table("fleet_effective_stream_grant g").
		Select("g.node_id, COALESCE(n.name,'Local node') AS name, g.actions, g.stream_ids").
		Joins("LEFT JOIN fleet_node n ON n.fleet_node_id=g.node_id AND n.status<>'deleted'").
		Where("(g.node_id=? OR n.fleet_node_id IS NOT NULL)", FleetEngineerLocalNode).
		Where("EXISTS (SELECT 1 FROM sys_workspace_user w JOIN sys_user_info u ON w.user_id=u.user_id WHERE w.user_id=? AND w.workspace_id=1 AND w.deleted_time=0 AND u.deleted_time=0 AND u.status=1)", userID).
		Where("(g.principal_type='user' AND g.principal_id=? OR g.principal_type='group' AND g.principal_id IN (SELECT CAST(m.group_id AS TEXT) FROM sys_user_group_member m JOIN sys_user_group ug ON ug.id=m.group_id AND ug.deleted_time=0 WHERE m.user_id=?))", strconv.FormatInt(userID, 10), userID)
	if nodeID != "" {
		db = db.Where("g.node_id=?", nodeID)
	}
	err := db.Order("g.node_id,g.role_id").Find(&rows).Error
	return rows, err
}
func collectEngineerScopes(rows []engineerGrantRow) []EngineerNodeScope {
	nodes := make([]EngineerNodeScope, 0)
	for _, row := range rows {
		if len(nodes) == 0 || nodes[len(nodes)-1].NodeID != row.NodeID {
			nodes = append(nodes, EngineerNodeScope{NodeID: row.NodeID, Name: row.Name, Actions: map[string]EngineerActionScope{}})
		}
		node := &nodes[len(nodes)-1]
		for _, action := range row.Actions {
			scope := node.Actions[action]
			if scope.All {
				continue
			}
			if len(row.StreamIDs) == 0 {
				scope = EngineerActionScope{All: true, StreamIDs: []string{}}
			} else {
				scope.StreamIDs = append(scope.StreamIDs, row.StreamIDs...)
			}
			node.Actions[action] = scope
		}
	}
	for _, node := range nodes {
		for action, scope := range node.Actions {
			sort.Strings(scope.StreamIDs)
			scope.StreamIDs = slices.Compact(scope.StreamIDs)
			node.Actions[action] = scope
		}
	}
	return nodes
}

// Remove restricted IDs from the scope directory itself. All-site grants keep
// their existing semantics; data queries still apply the per-Stream filter.
func effectiveEngineerScopes(ctx context.Context, userID int64, nodeID string) ([]EngineerNodeScope, error) {
	rows, err := engineerScopeRows(ctx, userID, nodeID)
	if err != nil {
		return nil, err
	}
	nodes := collectEngineerScopes(rows)
	if len(nodes) == 0 {
		return nodes, nil
	}
	var explicitNodes []string
	for _, node := range nodes {
		for _, scope := range node.Actions {
			if !scope.All && len(scope.StreamIDs) > 0 {
				explicitNodes = append(explicitNodes, node.NodeID)
				break
			}
		}
	}
	if len(explicitNodes) == 0 {
		return nodes, nil
	}
	type target struct {
		NodeID   string
		StreamID string
	}
	var excluded []target
	err = restrictedStreamQuery(ctx, userID).Where("a.node_id IN ?", explicitNodes).Select("a.node_id,a.stream_id").Scan(&excluded).Error
	if err != nil {
		return nil, err
	}
	if len(excluded) == 0 {
		return nodes, nil
	}
	denied := make(map[target]bool, len(excluded))
	for _, stream := range excluded {
		denied[stream] = true
	}
	for _, node := range nodes {
		for action, scope := range node.Actions {
			if scope.All {
				continue
			}
			scope.StreamIDs = slices.DeleteFunc(scope.StreamIDs, func(id string) bool { return denied[target{node.NodeID, id}] })
			if len(scope.StreamIDs) == 0 {
				delete(node.Actions, action)
			} else {
				node.Actions[action] = scope
			}
		}
	}
	return slices.DeleteFunc(nodes, func(node EngineerNodeScope) bool { return len(node.Actions) == 0 }), nil
}
func FleetEngineerCurrent(ctx context.Context, userID int64) ([]EngineerNodeScope, error) {
	return effectiveEngineerScopes(ctx, userID, "")
}
func FleetEngineerScope(ctx context.Context, userID int64, nodeID, action string) (bool, []string, error) {
	if nodeID == "" {
		return false, nil, nil
	}
	nodes, err := effectiveEngineerScopes(ctx, userID, nodeID)
	if err != nil {
		return false, nil, err
	}
	for _, node := range nodes {
		scope := node.Actions[action]
		return scope.All, scope.StreamIDs, nil
	}
	return false, nil, nil
}
func FleetEngineerNodeIDs(ctx context.Context, userID int64, action string) ([]string, error) {
	nodes, err := FleetEngineerCurrent(ctx, userID)
	if err != nil {
		return nil, err
	}
	ids := []string{}
	for _, n := range nodes {
		if _, ok := n.Actions[action]; ok {
			ids = append(ids, n.NodeID)
		}
	}
	return ids, nil
}
