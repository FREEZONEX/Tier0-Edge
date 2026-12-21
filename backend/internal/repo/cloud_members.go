package repo

import (
	"context"
	"time"
)

// CloudDirectoryMember contains workspace membership facts, not App grants.
// Keep this query independent of system roles: an App directory must also
// include an active member whose system role was removed or is unavailable.
type CloudDirectoryMember struct {
	UserID                    int64
	UserName, NickName, Email string
	Status                    int64
	CreatedAt, UpdatedAt      time.Time
}

func ListCloudDirectoryMembers(ctx context.Context, includeEmail bool) ([]CloudDirectoryMember, error) {
	rows := []CloudDirectoryMember{}
	contact := "'' AS email"
	if includeEmail {
		contact = "u.email"
	}
	err := GetCommonConn(ctx).Table("sys_workspace_user wu").
		Select("wu.user_id, u.user_name, u.nick_name, " + contact + ", u.status, wu.created_time AS created_at, GREATEST(wu.updated_time,u.updated_time) AS updated_at").
		Joins("JOIN sys_user_info u ON u.user_id=wu.user_id AND u.deleted_time=0").
		Where("wu.workspace_id=1 AND wu.deleted_time=0").Order("wu.user_id").Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	if includeEmail {
		for i := range rows {
			email, _, err := decryptUserContacts(rows[i].UserID, rows[i].Email, "")
			if err != nil {
				return nil, err
			}
			rows[i].Email = email
		}
	}
	return rows, nil
}

// CloudBusinessRoleFacts retains the direct/group source before aggregation.
// Missing historical grant-time entries remain unknown after upgrade.
func CloudBusinessRoleFacts(ctx context.Context, roleKeys []string) ([]BusinessRole, []UserGroup, []UserGroupMember, error) {
	roles := []BusinessRole{}
	if err := GetUnsConn(ctx).Where("role_key IN ?", roleKeys).Order("role_key").Find(&roles).Error; err != nil {
		return nil, nil, nil, err
	}
	groups := []UserGroup{}
	if err := GetCommonConn(ctx).Where("deleted_time=0").Order("id").Find(&groups).Error; err != nil {
		return nil, nil, nil, err
	}
	members, err := NewUserGroupRepo(ctx).ListAllMembers(ctx)
	return roles, groups, members, err
}

func CloudIdentityRoleKeys(ctx context.Context, userID int64) ([]string, error) {
	keys := []string{}
	err := GetCommonConn(ctx).Table("sys_workspace_user wu").Select("DISTINCT r.code").
		Joins("JOIN sys_role_info r ON r.id=wu.role_id AND r.deleted_time=0").
		Where("wu.workspace_id=1 AND wu.user_id=? AND wu.deleted_time=0", userID).
		Order("r.code").Scan(&keys).Error
	return keys, err
}
