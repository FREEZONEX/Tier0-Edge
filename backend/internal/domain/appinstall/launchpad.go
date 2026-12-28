package appinstall

import (
	"context"
	"math"
	"sort"
	"strings"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/common"
	domainlicense "backend/internal/domain/license"
	"backend/internal/domain/unsv2"
	"backend/internal/repo"
	"github.com/google/uuid"
)

const (
	MaxLaunchpadAppIDs  = 2000
	MaxLaunchpadFolders = 100
	// 应用中心个人文件夹沿用 SaaS 的名称限制。
	LaunchpadFolderNameMaxLen = 40
)

type Launchpad struct {
	Items       []map[string]any                   `json:"items"`
	Preferences repo.NativeAppLaunchpadPreferences `json:"preferences"`
}

func launchpadActor(ctx context.Context) (int64, error) {
	actor, _ := contextx.SubjectFrom(ctx)
	if !sessionPermission(ctx, "launchpad.view") || !domainlicense.Default().CapabilityAllowed("app") || !domainlicense.Default().AllowResource("launchpad.view") {
		return 0, forbiddenRequest("Launchpad access is forbidden")
	}
	member, err := repo.IsActiveWorkspaceMember(ctx, actor.UserID)
	if err != nil {
		return 0, err
	}
	if !member {
		return 0, forbiddenRequest("Launchpad access is forbidden")
	}
	return actor.UserID, nil
}

// Catalog is the single source of installed/live App visibility. Personal
// ordering and pins are intersected with it on every read, including after
// membership/role revocation, uninstall, trash or runtime shutdown.
func (m *Management) launchpadItems(ctx context.Context) ([]map[string]any, error) {
	catalog, err := m.Catalog(ctx, false, true)
	if err != nil {
		return nil, err
	}
	return catalog.(map[string]any)["items"].([]map[string]any), nil
}

func (m *Management) Launchpad(ctx context.Context) (Launchpad, error) {
	var result Launchpad
	userID, err := launchpadActor(ctx)
	if err != nil {
		return result, err
	}
	result.Items, err = m.launchpadItems(ctx)
	if err != nil {
		return result, err
	}
	storage := repo.NewNativeAppLaunchpadRepo(ctx)
	result.Preferences, err = storage.Preferences(ctx, userID)
	if err != nil {
		return result, err
	}
	visible := make(map[string]bool, len(result.Items))
	ids := make([]string, 0, len(result.Items))
	for _, item := range result.Items {
		id := item["appId"].(string)
		visible[id] = true
		ids = append(ids, id)
	}
	result.Preferences.OrderedAppIDs = visibleLaunchpadIDs(result.Preferences.OrderedAppIDs, visible)
	result.Preferences.PinnedAppIDs = visibleLaunchpadIDs(result.Preferences.PinnedAppIDs, visible)
	result.Preferences.Folders = visibleLaunchpadFolders(result.Preferences.Folders, visible)
	views, err := storage.Views(ctx, userID, ids)
	if err != nil {
		return result, err
	}
	pinned := make(map[string]bool, len(result.Preferences.PinnedAppIDs))
	for _, id := range result.Preferences.PinnedAppIDs {
		pinned[id] = true
	}
	order := make(map[string]int, len(result.Preferences.OrderedAppIDs))
	for i, id := range result.Preferences.OrderedAppIDs {
		order[id] = i + 1
	}
	for _, item := range result.Items {
		id := item["appId"].(string)
		item["isPinned"] = pinned[id]
		if timestamp := views[id]; timestamp > 0 {
			item["lastOpenedAt"] = timestamp
		}
	}
	sort.SliceStable(result.Items, func(i, j int) bool {
		a, b := order[result.Items[i]["appId"].(string)], order[result.Items[j]["appId"].(string)]
		return a > 0 && (b == 0 || a < b)
	})
	return result, nil
}

func visibleLaunchpadIDs(ids []string, visible map[string]bool) []string {
	result := make([]string, 0, len(ids))
	for _, id := range ids {
		if visible[id] {
			result = append(result, id)
		}
	}
	return result
}

func visibleLaunchpadFolders(folders []repo.NativeAppLaunchpadFolder, visible map[string]bool) []repo.NativeAppLaunchpadFolder {
	result := make([]repo.NativeAppLaunchpadFolder, 0, len(folders))
	for _, folder := range folders {
		folder.AppIDs = visibleLaunchpadIDs(folder.AppIDs, visible)
		if len(folder.AppIDs) > 0 {
			result = append(result, folder)
		}
	}
	return result
}

func normalizeLaunchpadFolders(folders []repo.NativeAppLaunchpadFolder, visible map[string]bool) error {
	if len(folders) > MaxLaunchpadFolders {
		return invalidRequest("Too many Launchpad folders")
	}
	folderIDs := make(map[string]bool, len(folders))
	assigned := make(map[string]bool)
	for i := range folders {
		folder := &folders[i]
		if !validLaunchpadAppID(folder.ID) || folderIDs[folder.ID] {
			return invalidRequest("Invalid Launchpad folder identity")
		}
		folderIDs[folder.ID] = true
		folder.Name = strings.TrimSpace(folder.Name)
		if folder.Name == "" || common.ExceedMaxLength(folder.Name, LaunchpadFolderNameMaxLen) {
			return invalidRequest("Invalid Launchpad folder name")
		}
		for _, previous := range folders[:i] {
			if strings.EqualFold(folder.Name, previous.Name) {
				return invalidRequest("Duplicate Launchpad folder name")
			}
		}
		if len(folder.AppIDs) == 0 || len(folder.AppIDs) > MaxLaunchpadAppIDs-len(assigned) {
			return invalidRequest("Invalid Launchpad folder size")
		}
		for _, id := range folder.AppIDs {
			if !validLaunchpadAppID(id) || assigned[id] {
				return invalidRequest("Invalid or duplicate Launchpad folder App")
			}
			if !visible[id] {
				return forbiddenRequest("App is not available in Launchpad")
			}
			assigned[id] = true
		}
	}
	return nil
}

func validLaunchpadAppID(id string) bool {
	parsed, err := uuid.Parse(id)
	return err == nil && parsed != uuid.Nil && parsed.String() == id
}

func validateLaunchpadIDs(ids []string) error {
	if ids == nil || len(ids) > MaxLaunchpadAppIDs {
		return invalidRequest("Invalid Launchpad App list")
	}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if !validLaunchpadAppID(id) || seen[id] {
			return invalidRequest("Invalid Launchpad App identity")
		}
		seen[id] = true
	}
	return nil
}

func (m *Management) SaveLaunchpadPreferences(ctx context.Context, revision int64, ordered, pinned []string, folders []repo.NativeAppLaunchpadFolder) (repo.NativeAppLaunchpadPreferences, error) {
	var result repo.NativeAppLaunchpadPreferences
	userID, err := launchpadActor(ctx)
	if err != nil {
		return result, err
	}
	if revision < 0 || revision == math.MaxInt64 {
		return result, invalidRequest("Invalid Launchpad revision")
	}
	if err = validateLaunchpadIDs(ordered); err != nil {
		return result, err
	}
	if err = validateLaunchpadIDs(pinned); err != nil {
		return result, err
	}
	items, err := m.launchpadItems(ctx)
	if err != nil {
		return result, err
	}
	visible := make(map[string]bool, len(items))
	for _, item := range items {
		visible[item["appId"].(string)] = true
	}
	for _, ids := range [][]string{ordered, pinned} {
		for _, id := range ids {
			if !visible[id] {
				return result, forbiddenRequest("App is not available in Launchpad")
			}
		}
	}
	if err := normalizeLaunchpadFolders(folders, visible); err != nil {
		return result, err
	}
	result, err = repo.NewNativeAppLaunchpadRepo(ctx).SavePreferences(ctx, repo.NativeAppLaunchpadPreferences{
		UserID: userID, Revision: revision, OrderedAppIDs: ordered, PinnedAppIDs: pinned, Folders: folders,
	})
	if err == nil && folders == nil {
		// 原有目录可能包含已撤权应用，兼容旧客户端的回包也应按当前权限过滤。
		result.Folders = visibleLaunchpadFolders(result.Folders, visible)
	}
	return result, err
}

// RecordLaunchpadView records an authorized open intent, not an App grant or
// proof that a remote page finished loading. The real gateway checks again.
func (m *Management) RecordLaunchpadView(ctx context.Context, id string) (any, error) {
	userID, err := launchpadActor(ctx)
	if err != nil {
		return nil, err
	}
	if !validLaunchpadAppID(id) {
		return nil, invalidRequest("Invalid App identity")
	}
	items, err := m.launchpadItems(ctx)
	if err != nil {
		return nil, err
	}
	available := false
	for _, item := range items {
		if item["appId"] == id && item["canOpen"] == true {
			available = true
			break
		}
	}
	if !available {
		return nil, forbiddenRequest("App is not available in Launchpad")
	}
	// Reuse both the committed entrance and human-role checks from Native open;
	// neither a stale catalog item nor a management role can authorize a view.
	if _, err = unsv2.ResolveNativeAppRoles(ctx, id, userID); err != nil {
		return nil, forbiddenRequest("App is not available in Launchpad")
	}
	if _, err = m.runtime.EntryURLs(ctx, id, ""); err != nil {
		return nil, forbiddenRequest("App is not available in Launchpad")
	}
	if _, err = m.runtime.Resolve(id); err != nil {
		return nil, forbiddenRequest("App is not available in Launchpad")
	}
	now := time.Now().UnixMilli()
	if err = repo.NewNativeAppLaunchpadRepo(ctx).RecordView(ctx, userID, id, now); err != nil {
		return nil, err
	}
	return map[string]any{"appId": id, "lastOpenedAt": now}, nil
}
