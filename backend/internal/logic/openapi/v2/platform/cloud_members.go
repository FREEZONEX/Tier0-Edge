package platform

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/common"
	"backend/internal/domain/iam"
	"backend/internal/domain/unsv2"
	"backend/internal/repo"
	"backend/internal/svc"
	"github.com/google/uuid"
)

// These adapters use the Cloud wire contract while retaining Enterprise's
// current key intersection, App grants and native workspace membership model.
func cloudMemberPermission(ctx context.Context, subject contextx.Subject, permission string) error {
	if subject.APIKeyID <= 0 || !contextx.HasIdentity(subject) {
		return &apiError{401, "UNAUTHENTICATED", "An authenticated API key is required", ""}
	}
	if subject.APIKeyAppID != "" && subject.APIKeyUsageType != repo.APIKeyUsageAppData {
		return forbidden()
	}
	return unsv2.CheckAppPlatformPermission(ctx, permission)
}

func cloudWhoami(ctx context.Context, _ *svc.ServiceContext, subject contextx.Subject, raw []byte) (any, error) {
	if err := cloudMemberPermission(ctx, subject, "openapi.base"); err != nil {
		return nil, err
	}
	if err := decode(raw, &struct{}{}); err != nil {
		return nil, err
	}
	permissions := make([]string, 0, len(subject.ResourceKeys))
	for key := range subject.ResourceKeys {
		if subject.APIKeyAppID != "" && cloudKnownPlatformPermission(key) {
			if err := unsv2.CheckAppPlatformPermission(ctx, key); err != nil {
				var fault *unsv2.Fault
				if errors.As(err, &fault) && fault.Code == "FORBIDDEN" {
					continue
				}
				return nil, err
			}
		}
		permissions = append(permissions, key)
	}
	sort.Strings(permissions)
	roles := []string{}
	userID, userName, email := subject.UserID, "", ""
	// A service/App credential is a workload even when its historical record
	// names a human owner. Never present the owner's personal profile as it.
	if subject.KeyType == "personal" || subject.KeyType == "agent" {
		userName, email = subject.UserName, subject.Email
		if userID > 0 {
			var err error
			roles, err = repo.CloudIdentityRoleKeys(ctx, userID)
			if err != nil {
				return nil, err
			}
		}
	}
	return map[string]any{
		"userID": userID, "userName": userName, "email": email,
		"workspaceID": common.PlatformWorkspaceID, "workspaceName": "",
		"apiKeyName": subject.APIKeyName, "keyPrefix": subject.APIKeyPrefix,
		"permission": subject.APIKeyPermission, "permissions": permissions,
		"roles": roles, "keyType": subject.KeyType,
	}, nil
}

func cloudKnownPlatformPermission(key string) bool {
	for _, permission := range unsv2.AppPlatformPermissions() {
		if permission == key {
			return true
		}
	}
	return false
}

type cloudWorkspaceMembersRequest struct {
	Keyword        string   `json:"keyword"`
	RoleKey        string   `json:"roleKey"`
	Roles          []string `json:"roles"`
	Statuses       []string `json:"statuses"`
	UpdatedAtStart string   `json:"updatedAtStart"`
	UpdatedAtEnd   string   `json:"updatedAtEnd"`
	Page           int64    `json:"page"`
	Size           int64    `json:"size"`
}

func cloudMembersListWorkspace(ctx context.Context, service *svc.ServiceContext, subject contextx.Subject, raw []byte) (any, error) {
	if err := cloudMemberPermission(ctx, subject, "platform.users.read"); err != nil {
		return nil, err
	}
	var in cloudWorkspaceMembersRequest
	if err := decode(raw, &in); err != nil {
		return nil, err
	}
	if subject.APIKeyAppID == "" && subject.KeyType != "app" {
		// Keep personal and service credentials on the existing full directory.
		value, err := service.App.IAM.PlatformMembers(ctx, iam.PlatformMembersQuery{Keyword: in.Keyword, RoleKey: in.RoleKey, Roles: in.Roles, Statuses: in.Statuses, UpdatedAtStart: in.UpdatedAtStart, UpdatedAtEnd: in.UpdatedAtEnd, Page: in.Page, Size: in.Size})
		if err != nil {
			return nil, err
		}
		list := make([]map[string]any, 0, len(value.List))
		for _, member := range value.List {
			list = append(list, map[string]any{"userId": member.UserID, "userName": member.UserName, "nickName": member.NickName, "email": member.Email, "status": member.Status, "roles": member.Roles, "updatedAt": member.UpdatedAt, "avatarUrl": ""})
		}
		return map[string]any{"list": list, "total": value.Total, "page": value.Page, "size": value.Size}, nil
	}
	if len(cloudRoleFilter(append([]string{in.RoleKey}, in.Roles...))) > 0 {
		return nil, invalid("roleKey/roles", "Role filters are not available to App credentials")
	}
	start, end, exclusive, err := cloudMemberTimes(in.UpdatedAtStart, in.UpdatedAtEnd)
	if err != nil {
		return nil, err
	}
	statuses, err := cloudMemberStatuses(in.Statuses)
	if err != nil {
		return nil, err
	}
	rows, err := repo.ListCloudDirectoryMembers(ctx, false)
	if err != nil {
		return nil, err
	}
	keyword := strings.ToLower(strings.TrimSpace(in.Keyword))
	filtered := make([]repo.CloudDirectoryMember, 0, len(rows))
	for _, row := range rows {
		status := "disabled"
		if row.Status == 1 {
			status = "active"
		}
		if len(statuses) > 0 && !statuses[status] {
			continue
		}
		// No email search: counts would otherwise disclose a hidden contact.
		if keyword != "" && keyword != strconv.FormatInt(row.UserID, 10) && !strings.Contains(strings.ToLower(row.UserName), keyword) && !strings.Contains(strings.ToLower(row.NickName), keyword) {
			continue
		}
		if !cloudMemberTimeMatches(row.UpdatedAt, start, end, exclusive) {
			continue
		}
		filtered = append(filtered, row)
	}
	sort.Slice(filtered, func(i, j int) bool {
		if filtered[i].UpdatedAt.Equal(filtered[j].UpdatedAt) {
			return filtered[i].UserID < filtered[j].UserID
		}
		return filtered[i].UpdatedAt.After(filtered[j].UpdatedAt)
	})
	page, size, lo, hi := cloudMemberPage(in.Page, in.Size, len(filtered))
	list := make([]map[string]any, 0, hi-lo)
	for _, member := range filtered[lo:hi] {
		status := "disabled"
		if member.Status == 1 {
			status = "active"
		}
		// Exactly the Cloud App minimum directory: no username, email,
		// system roles or role-derived update metadata.
		nickName := member.NickName
		if strings.TrimSpace(nickName) == "" {
			nickName = member.UserName
		}
		list = append(list, map[string]any{"userId": strconv.FormatInt(member.UserID, 10), "nickName": nickName, "status": status, "avatarUrl": ""})
	}
	return map[string]any{"list": list, "total": int64(len(filtered)), "page": page, "size": size}, nil
}

type cloudAppMembersRequest struct {
	AppID          string   `json:"appId"`
	RoleKeys       []string `json:"roleKeys"`
	GrantedAtStart int64    `json:"grantedAtStart"`
	GrantedAtEnd   int64    `json:"grantedAtEnd"`
	Page           int64    `json:"page"`
	Size           int64    `json:"size"`
	Scope          string   `json:"scope"`
}

type cloudAccessSource struct {
	Type      string `json:"type"`
	GroupID   string `json:"groupId,omitempty"`
	GroupName string `json:"groupName,omitempty"`
}
type cloudAccessMemberRole struct {
	RoleID   string              `json:"roleId"`
	RoleKey  string              `json:"roleKey"`
	RoleName string              `json:"roleName"`
	Sources  []cloudAccessSource `json:"sources"`
}
type cloudAccessMember struct {
	UserID    string                  `json:"userId"`
	UserName  string                  `json:"userName,omitempty"`
	Email     string                  `json:"email,omitempty"`
	AvatarURL string                  `json:"avatarUrl"`
	GrantedAt int64                   `json:"grantedAt"`
	Roles     []cloudAccessMemberRole `json:"roles"`
}
type cloudAccessRole struct {
	RoleID      string `json:"roleId"`
	RoleKey     string `json:"roleKey"`
	RoleName    string `json:"roleName"`
	Description string `json:"description,omitempty"`
	Status      string `json:"status"`
	MemberCount int64  `json:"memberCount"`
}

func cloudMembersListApp(ctx context.Context, _ *svc.ServiceContext, subject contextx.Subject, raw []byte) (any, error) {
	if err := cloudMemberPermission(ctx, subject, "platform.users.read"); err != nil {
		return nil, err
	}
	var in cloudAppMembersRequest
	if err := decode(raw, &in); err != nil {
		return nil, err
	}
	if _, err := uuid.Parse(in.AppID); err != nil || strings.TrimSpace(in.AppID) != in.AppID {
		return nil, invalid("appId", "A local App UUID is required")
	}
	// A bound service key has the same restriction as an App-typed key.
	if subject.APIKeyAppID != "" && subject.APIKeyAppID != in.AppID || subject.KeyType == "app" && subject.APIKeyAppID == "" {
		return nil, forbidden()
	}
	if in.Scope != "" && in.Scope != "production" {
		return nil, invalid("scope", "Native Apps expose their deployed roles; scope must be production")
	}
	if in.GrantedAtStart < 0 || in.GrantedAtEnd < 0 || in.GrantedAtStart > 0 && in.GrantedAtEnd > 0 && in.GrantedAtStart > in.GrantedAtEnd {
		return nil, invalid("grantedAtStart/grantedAtEnd", "Invalid grantedAt range")
	}
	startSecond := in.GrantedAtStart / 1000
	if in.GrantedAtStart%1000 != 0 {
		startSecond++
	}
	if in.GrantedAtEnd > 0 && (in.GrantedAtEnd/1000 == 0 || in.GrantedAtEnd/1000 < startSecond) {
		return nil, invalid("grantedAtStart/grantedAtEnd", "The grantedAt range must cover at least one whole second")
	}
	installation, err := repo.NewAppInstallationRepo(ctx).Get(ctx, in.AppID)
	if err != nil {
		return nil, err
	}
	if installation.Stage == "uninstalled" {
		return nil, repo.ErrNotFound
	}
	row, err := repo.NewUnsMetaRepo(ctx).Get(ctx, in.AppID, false, "app")
	if err != nil {
		return nil, err
	}
	var app unsv2.AppData
	if json.Unmarshal(row.Data, &app) != nil || row.MountID != nil || app.SchemaVersion != 1 || !unsv2.IsNativeAppEntry(in.AppID, app) {
		return nil, repo.ErrNotFound
	}
	page, size, _, _ := cloudMemberPage(in.Page, in.Size, 0)
	published := int64(2)
	if installation.ReleaseID != "" {
		published = 1
	}
	allActive := int64(2)
	if len(app.Roles) == 0 {
		allActive = 1
	}
	response := map[string]any{"appId": in.AppID, "published": published, "allActiveMembers": allActive, "roles": []cloudAccessRole{}, "list": []cloudAccessMember{}, "total": int64(0), "page": page, "size": size}
	if published != 1 {
		return response, nil
	}
	response["productionVersionId"] = installation.ReleaseID
	appCaller := subject.APIKeyAppID != "" || subject.KeyType == "app"
	members, err := repo.ListCloudDirectoryMembers(ctx, !appCaller)
	if err != nil {
		return nil, err
	}
	roleFilter := cloudRoleFilter(in.RoleKeys)
	roles := []cloudAccessRole{}
	roleFacts, groups, groupMembers := []repo.BusinessRole{}, []repo.UserGroup{}, []repo.UserGroupMember{}
	if len(app.Roles) > 0 {
		keys := make([]string, 0, len(app.Roles))
		for _, role := range app.Roles {
			keys = append(keys, role.ID)
		}
		roleFacts, groups, groupMembers, err = repo.CloudBusinessRoleFacts(ctx, keys)
		if err != nil {
			return nil, err
		}
	}
	byRole := map[string]repo.BusinessRole{}
	for _, role := range roleFacts {
		byRole[role.Key] = role
	}
	groupNames := map[string]string{}
	for _, group := range groups {
		groupNames[strconv.FormatInt(group.ID, 10)] = group.GroupName
	}
	memberGroups := map[string]map[string]int64{}
	for _, member := range groupMembers {
		id := strconv.FormatInt(member.UserID, 10)
		if memberGroups[id] == nil {
			memberGroups[id] = map[string]int64{}
		}
		memberGroups[id][strconv.FormatInt(member.GroupID, 10)] = member.CreatedTime
	}
	for _, role := range app.Roles {
		fact, found := byRole[role.ID]
		if !found {
			return nil, &apiError{503, "APP_ACCESS_MEMBERS_UNDETERMINED", "A deployed App role has no current workspace role definition", ""}
		}
		roles = append(roles, cloudAccessRole{RoleID: fact.Key, RoleKey: fact.Key, RoleName: fact.Name, Description: fact.Description, Status: "active"})
	}
	sort.Slice(roles, func(i, j int) bool { return roles[i].RoleKey < roles[j].RoleKey })
	list := []cloudAccessMember{}
	for _, member := range members {
		if member.Status != 1 {
			continue
		}
		id := strconv.FormatInt(member.UserID, 10)
		item := cloudAccessMember{UserID: id, UserName: member.UserName, Email: member.Email, Roles: []cloudAccessMemberRole{}}
		grantedAt, unknownTime := int64(0), false
		observeGrant := func(at int64) {
			if at <= 0 {
				unknownTime = true
			} else if grantedAt == 0 || at < grantedAt {
				grantedAt = at
			}
		}
		workspaceRoles := map[string]string{}
		for _, role := range roleFacts {
			sources := []cloudAccessSource{}
			for _, user := range role.UserIDs {
				if user == id {
					sources = append(sources, cloudAccessSource{Type: "direct"})
					observeGrant(role.UserGrantedAt[id])
					break
				}
			}
			for _, group := range role.GroupIDs {
				joinedAt, memberOf := memberGroups[id][group]
				if name, exists := groupNames[group]; exists && memberOf {
					sources = append(sources, cloudAccessSource{Type: "group", GroupID: group, GroupName: name})
					// Both facts must exist before this inherited grant exists.
					// A legacy missing role-assignment time cannot be reconstructed
					// from the group's creation or the latest role edit.
					at := role.GroupGrantedAt[group]
					if at <= 0 || joinedAt <= 0 {
						observeGrant(0)
					} else {
						observeGrant(max(at, joinedAt))
					}
				}
			}
			if len(sources) > 0 {
				workspaceRoles[role.Key] = role.Name
			}
			for _, declared := range roles {
				if declared.RoleKey == role.Key && len(sources) > 0 {
					sort.Slice(sources, func(i, j int) bool {
						if sources[i].Type == sources[j].Type {
							return sources[i].GroupID < sources[j].GroupID
						}
						return sources[i].Type < sources[j].Type
					})
					item.Roles = append(item.Roles, cloudAccessMemberRole{RoleID: role.Key, RoleKey: role.Key, RoleName: role.Name, Sources: sources})
				}
			}
		}
		// Use the gateway's exact role intersection and open-App rule.
		_, allowed := unsv2.NativeAppRoles(app, workspaceRoles)
		if !allowed {
			continue
		}
		for i := range roles {
			for _, role := range item.Roles {
				if role.RoleKey == roles[i].RoleKey {
					roles[i].MemberCount++
				}
			}
		}
		matches := len(roleFilter) == 0
		for _, role := range item.Roles {
			if roleFilter[strings.ToLower(role.RoleKey)] {
				matches = true
			}
		}
		if !matches {
			continue
		}
		if len(app.Roles) == 0 {
			item.GrantedAt = member.CreatedAt.Unix() * 1000
			if item.GrantedAt < 0 {
				item.GrantedAt = 0
			}
		} else if !unknownTime {
			// Match Cloud's public millisecond field with whole-second precision.
			item.GrantedAt = grantedAt / 1000 * 1000
		}
		if (in.GrantedAtStart > 0 || in.GrantedAtEnd > 0) && item.GrantedAt == 0 {
			return nil, &apiError{503, "APP_ACCESS_MEMBERS_UNDETERMINED", "A current access grant has no recorded acquisition time; historical dates cannot be reconstructed", "grantedAtStart/grantedAtEnd"}
		}
		if in.GrantedAtStart > 0 && item.GrantedAt < in.GrantedAtStart || in.GrantedAtEnd > 0 && item.GrantedAt > in.GrantedAtEnd {
			continue
		}
		sort.Slice(item.Roles, func(i, j int) bool { return item.Roles[i].RoleKey < item.Roles[j].RoleKey })
		list = append(list, item)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].GrantedAt != list[j].GrantedAt {
			return list[i].GrantedAt > list[j].GrantedAt
		}
		a, _ := strconv.ParseInt(list[i].UserID, 10, 64)
		b, _ := strconv.ParseInt(list[j].UserID, 10, 64)
		return a < b
	})
	page, size, lo, hi := cloudMemberPage(in.Page, in.Size, len(list))
	response["roles"], response["list"], response["total"], response["page"], response["size"] = roles, list[lo:hi], int64(len(list)), page, size
	return response, nil
}

func cloudRoleFilter(values []string) map[string]bool {
	result := map[string]bool{}
	for _, value := range values {
		if v := strings.ToLower(strings.TrimSpace(value)); v != "" {
			result[v] = true
		}
	}
	return result
}
func cloudMemberPage(page, size int64, total int) (int64, int64, int, int) {
	if page <= 0 {
		page = 1
	}
	if size <= 0 {
		size = 20
	}
	if size > 100 {
		size = 100
	}
	lo := int64(total)
	if total > 0 && page <= (int64(total)-1)/size+1 {
		lo = (page - 1) * size
	}
	hi := lo + size
	if hi > int64(total) {
		hi = int64(total)
	}
	return page, size, int(lo), int(hi)
}
func cloudMemberTimes(startValue, endValue string) (*time.Time, *time.Time, bool, error) {
	var start, end *time.Time
	for _, input := range []struct {
		value, path string
		target      **time.Time
	}{{startValue, "updatedAtStart", &start}, {endValue, "updatedAtEnd", &end}} {
		if strings.TrimSpace(input.value) == "" {
			continue
		}
		value, err := time.Parse(time.RFC3339, strings.TrimSpace(input.value))
		if err != nil {
			return nil, nil, false, invalid(input.path, "An RFC3339 timestamp is required")
		}
		*input.target = &value
	}
	exclusive := end != nil && !strings.ContainsAny(strings.SplitN(strings.TrimSpace(endValue), "T", 2)[1], ".,")
	if exclusive {
		value := end.Add(time.Second)
		end = &value
	}
	return start, end, exclusive, nil
}
func cloudMemberTimeMatches(value time.Time, start, end *time.Time, exclusive bool) bool {
	if start != nil && value.Before(*start) {
		return false
	}
	if end == nil {
		return true
	}
	if exclusive {
		return value.Before(*end)
	}
	return !value.After(*end)
}
func cloudMemberStatuses(values []string) (map[string]bool, error) {
	result := map[string]bool{}
	for _, value := range values {
		switch v := strings.ToLower(strings.TrimSpace(value)); v {
		case "":
		case "active", "disabled":
			result[v] = true
		default:
			return nil, invalid("statuses", "Only active and disabled statuses are supported")
		}
	}
	return result, nil
}
