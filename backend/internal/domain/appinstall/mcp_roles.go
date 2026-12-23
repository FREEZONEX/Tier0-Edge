package appinstall

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"backend/internal/domain/unsv2"
	"backend/internal/repo"
)

const rolePageSize = 50

func rolePage(items []map[string]any, page int) map[string]any {
	if page < 1 {
		page = 1
	}
	start := len(items)
	if page-1 <= len(items)/rolePageSize {
		start = min((page-1)*rolePageSize, len(items))
	}
	return map[string]any{"items": items[start:min(start+rolePageSize, len(items))], "page": page, "size": rolePageSize, "total": len(items)}
}

func (api *MCP) roleAccess(ctx context.Context) (*mcpRun, error) {
	run, err := api.authorize(ctx)
	if err != nil {
		return nil, err
	}
	if err = run.requireRoles(ctx); err != nil {
		return nil, err
	}
	return run, nil
}

// Only the workspace role catalog is global. Reading membership or changing
// access also requires management access to the installed local App.
func (r *mcpRun) roleApp(ctx context.Context, id string) (unsv2.AppData, error) {
	var app unsv2.AppData
	if _, err := r.managedApp(ctx, id); err != nil {
		return app, err
	}
	row, err := repo.NewUnsMetaRepo(ctx).Get(ctx, id, false, "app")
	if err != nil {
		return app, err
	}
	if row.MountID != nil || json.Unmarshal(row.Data, &app) != nil || !unsv2.IsNativeAppEntry(id, app) || app.Status == "disabled" {
		return app, repo.ErrNotFound
	}
	return app, nil
}

func (api *MCP) ListBusinessRoles(ctx context.Context, search string, page int) (map[string]any, error) {
	if _, err := api.roleAccess(ctx); err != nil {
		return nil, err
	}
	var roles []repo.BusinessRole
	if err := repo.GetUnsConn(ctx).Select("role_key,name,description,revision").Order("role_key").Find(&roles).Error; err != nil {
		return nil, err
	}
	bindings, err := repo.NativeAppRoleBindings(ctx)
	if err != nil {
		return nil, err
	}
	byKey := map[string][]repo.AppRoleBinding{}
	for _, b := range bindings {
		byKey[b.Key] = append(byKey[b.Key], b)
	}
	items := []map[string]any{}
	search = strings.ToLower(strings.TrimSpace(search))
	for _, role := range roles {
		if !strings.Contains(strings.ToLower(role.Name), search) && !strings.Contains(role.Key, search) {
			continue
		}
		items = append(items, map[string]any{"role_key": role.Key, "name": role.Name, "description": role.Description, "revision": role.Revision, "appliedApps": byKey[role.Key]})
	}
	return rolePage(items, page), nil
}

func roleTargets(ctx context.Context, kind string) (targets, groups []repo.BusinessRoleOption, err error) {
	users, groups, err := repo.BusinessRoleDirectory(ctx)
	if kind == "group" {
		return groups, nil, err
	}
	if kind != "user" {
		return nil, nil, repo.ErrInvalidArgument
	}
	return users, groups, err
}

func roleTargetInfo(target repo.BusinessRoleOption, kind string) map[string]any {
	info := map[string]any{"targetId": target.ID, "targetType": kind, "name": target.Name}
	if kind == "group" {
		info["memberCount"] = len(target.MemberIDs)
	} else {
		info["account"] = target.Account
	}
	return info
}

// Include unassigned accounts so the agent can resolve a precise ID before
// granting access. Group-derived access remains separate from direct grants.
func (api *MCP) ListAppRoleMembers(ctx context.Context, id, kind, search, roleKey string, page int) (map[string]any, error) {
	run, err := api.roleAccess(ctx)
	if err != nil {
		return nil, err
	}
	app, err := run.roleApp(ctx, id)
	if err != nil {
		return nil, err
	}
	if kind == "" {
		kind = "user"
	}
	targets, groups, err := roleTargets(ctx, kind)
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(app.Roles))
	for _, r := range app.Roles {
		keys = append(keys, r.ID)
	}
	if roleKey != "" && !slices.Contains(keys, roleKey) {
		return nil, repo.ErrInvalidArgument
	}
	var roles []repo.BusinessRole
	if err = repo.GetUnsConn(ctx).Where("role_key IN ?", keys).Order("role_key").Find(&roles).Error; err != nil {
		return nil, err
	}
	direct, viaGroup := map[string][]string{}, map[string][]string{}
	for _, role := range roles {
		for _, uid := range role.UserIDs {
			direct[uid] = append(direct[uid], role.Key)
		}
		for _, gid := range role.GroupIDs {
			viaGroup[gid] = append(viaGroup[gid], role.Key)
		}
	}
	if kind == "group" {
		direct = viaGroup
	}
	type inheritance struct {
		GroupID   string   `json:"groupId"`
		GroupName string   `json:"groupName"`
		RoleKeys  []string `json:"roleKeys"`
	}
	inherited := map[string][]inheritance{}
	if kind == "user" {
		for _, group := range groups {
			grants := viaGroup[group.ID]
			if len(grants) == 0 {
				continue
			}
			for _, uid := range group.MemberIDs {
				inherited[uid] = append(inherited[uid], inheritance{group.ID, group.Name, grants})
			}
		}
	}
	items := []map[string]any{}
	search = strings.ToLower(strings.TrimSpace(search))
	for _, target := range targets {
		if target.ID != search && !strings.Contains(strings.ToLower(target.Name), search) && !strings.Contains(strings.ToLower(target.Account), search) {
			continue
		}
		effective := slices.Clone(direct[target.ID])
		for _, source := range inherited[target.ID] {
			effective = append(effective, source.RoleKeys...)
		}
		slices.Sort(effective)
		effective = slices.Compact(effective)
		if roleKey != "" && !slices.Contains(effective, roleKey) {
			continue
		}
		item := roleTargetInfo(target, kind)
		item["directRoleKeys"] = append([]string{}, direct[target.ID]...)
		item["effectiveRoleKeys"] = append([]string{}, effective...)
		if kind == "user" {
			item["inherited"] = append([]inheritance{}, inherited[target.ID]...)
			item["canAccess"] = len(keys) == 0 || len(effective) > 0
		}
		items = append(items, item)
	}
	result := rolePage(items, page)
	result["appId"], result["roleKeys"], result["allActiveMembers"] = id, keys, len(keys) == 0
	return result, nil
}

// Serialize with installs and UI assignments. Re-read the App, its bindings
// and the caller's live permission inside the same transaction as the change.
func (api *MCP) changeRoles(ctx context.Context, id string, change func(context.Context, *mcpRun, unsv2.AppData) (map[string]any, error)) (map[string]any, error) {
	run, err := api.roleAccess(ctx)
	if err != nil {
		return nil, err
	}
	if _, err = run.managedApp(ctx, id); err != nil {
		return nil, err
	}
	m := api.management
	lock := m.appLock(id)
	lock.Lock()
	defer lock.Unlock()
	run.appID, run.ReplaceAppID = id, id
	var result map[string]any
	err = metadataTransaction(context.WithValue(ctx, mcpRunKey{}, run), func(ctx context.Context) error {
		if err := repo.LockBusinessRoles(repo.GetUnsConn(ctx)); err != nil {
			return err
		}
		if err := run.requireRoles(ctx); err != nil {
			return err
		}
		app, err := run.roleApp(ctx, id)
		if err != nil {
			return err
		}
		result, err = change(ctx, run, app)
		return err
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (api *MCP) SyncBusinessRoles(ctx context.Context, id string, roles []BundleRole, dryRun bool) (map[string]any, error) {
	raw, err := json.Marshal(map[string]any{"roles": roles})
	if err != nil {
		return nil, err
	}
	roles, err = readBundleRoles(raw)
	if err != nil || len(roles) == 0 {
		return nil, repo.ErrInvalidArgument
	}
	return api.changeRoles(ctx, id, func(ctx context.Context, run *mcpRun, app unsv2.AppData) (map[string]any, error) {
		plan, err := previewRolePlan(ctx, roles)
		if err != nil {
			return nil, err
		}
		added := []string{}
		for _, role := range roles {
			if !slices.ContainsFunc(app.Roles, func(bound unsv2.Role) bool { return bound.ID == role.Key }) {
				added = append(added, role.Key)
			}
		}
		if !dryRun && len(added) > 0 {
			run.roles, run.rolePlanDigest = roles, plan.Digest
			request := InstallRequest{AppID: id, MCP: &run.mcpConfirmation, RolePlanDigest: plan.Digest}
			if err := api.management.provisionDefinitionTx(ctx, request, Bundle{Roles: roles}); err != nil {
				return nil, err
			}
		}
		return map[string]any{"appId": id, "dryRun": dryRun, "roleKeys": added, "rolePlan": mcpRolePlan(plan), "visibility": "businessRoles"}, nil
	})
}

func (api *MCP) AssignAppRoles(ctx context.Context, id, kind, targetID, action string, keys []string, dryRun bool) (map[string]any, error) {
	if (action != "grant" && action != "revoke") || len(keys) == 0 || targetID == "" || (kind != "user" && kind != "group") {
		return nil, repo.ErrInvalidArgument
	}
	return api.changeRoles(ctx, id, func(ctx context.Context, run *mcpRun, app unsv2.AppData) (map[string]any, error) {
		requested := map[string]bool{}
		for _, key := range keys {
			if requested[key] || !slices.ContainsFunc(app.Roles, func(r unsv2.Role) bool { return r.ID == key }) {
				return nil, repo.ErrInvalidArgument
			}
			requested[key] = true
		}
		targets, _, err := roleTargets(ctx, kind)
		if err != nil {
			return nil, err
		}
		at := slices.IndexFunc(targets, func(t repo.BusinessRoleOption) bool { return t.ID == targetID })
		if at < 0 {
			return nil, repo.ErrNotFound
		}
		// Compute a delta against *all* direct grants. This preserves unrelated
		// workspace roles and never converts inherited access to direct access.
		var roles []repo.BusinessRole
		if err = repo.GetUnsConn(ctx).Order("role_key").Find(&roles).Error; err != nil {
			return nil, err
		}
		current, next, changed := []string{}, []string{}, []string{}
		for _, role := range roles {
			ids := role.UserIDs
			if kind == "group" {
				ids = role.GroupIDs
			}
			has := slices.Contains(ids, targetID)
			if has {
				current = append(current, role.Key)
			}
			want := has
			if requested[role.Key] {
				want = action == "grant"
				delete(requested, role.Key)
			}
			if want {
				next = append(next, role.Key)
			}
			if has != want {
				changed = append(changed, role.Key)
			}
		}
		if len(requested) > 0 {
			return nil, repo.ErrConflict
		}
		bindings, err := repo.NativeAppRoleBindings(ctx)
		if err != nil {
			return nil, err
		}
		bindings = slices.DeleteFunc(bindings, func(b repo.AppRoleBinding) bool { return !slices.Contains(keys, b.Key) })
		if !dryRun && len(changed) > 0 {
			if err := run.requireRoles(ctx); err != nil {
				return nil, err
			}
			if err := repo.ReplaceBusinessRoleAssignments(ctx, kind, targetID, next, current); err != nil {
				return nil, err
			}
		}
		result := roleTargetInfo(targets[at], kind)
		result["appId"], result["roleKeys"], result["action"] = id, keys, action
		result["dryRun"], result["changedRoleKeys"], result["affectedApps"] = dryRun, changed, bindings
		return result, nil
	})
}
