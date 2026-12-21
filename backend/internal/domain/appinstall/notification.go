package appinstall

import (
	"context"
	"encoding/json"
	"strconv"

	domainlicense "backend/internal/domain/license"
	"backend/internal/domain/unsv2"
	"backend/internal/repo"
)

// NotificationApp 仅供通知领域读取可信来源元数据。消息归属先由通知领域校验；
// 图标仅返回本安装绑定资产，打开权限仍要求当前成员、业务角色和真实运行状态。
func (m *Management) NotificationApp(ctx context.Context, id string, userID int64) (string, int64, bool, error) {
	definition, err := repo.NewUnsMetaRepo(ctx).Get(ctx, id, false, "app")
	if err != nil {
		return "", 0, false, err
	}
	var data unsv2.AppData
	if json.Unmarshal(definition.Data, &data) != nil || definition.MountID != nil || !unsv2.IsNativeAppEntry(id, data) {
		return "", 0, false, repo.ErrNotFound
	}
	row, err := repo.NewAppInstallationRepo(ctx).Get(ctx, id)
	if err != nil {
		return data.Name, 0, false, err
	}
	bundle, err := m.installedBundle(row)
	if err != nil {
		return data.Name, 0, false, err
	}
	if err = m.runtime.loadConfiguration(&bundle, id); err != nil {
		return data.Name, 0, false, err
	}
	var icon int64
	if bundle.Configuration != nil {
		if candidate, e := strconv.ParseInt(bundle.Configuration.IconAssetID, 10, 64); e == nil && candidate > 0 {
			if owner, e := appMediaOwnerType(id); e == nil {
				if _, e = repo.NewAssetRepo(ctx).GetAssetFileByOwner(ctx, candidate, owner, 0); e == nil {
					icon = candidate
				}
			}
		}
	}
	if userID <= 0 || !domainlicense.Default().CapabilityAllowed("app") || !domainlicense.Default().AllowResource("launchpad.view") {
		return data.Name, icon, false, nil
	}
	member, err := repo.IsActiveWorkspaceMember(ctx, userID)
	if err != nil || !member {
		return data.Name, icon, false, err
	}
	if _, err = unsv2.ResolveNativeAppRoles(ctx, id, userID); err != nil {
		return data.Name, icon, false, nil
	}
	if row.Status != "running" || row.Stage == "uninstalled" {
		return data.Name, icon, false, nil
	}
	if _, err = m.runtime.EntryURLs(ctx, id, ""); err != nil {
		return data.Name, icon, false, nil
	}
	if _, err = m.runtime.Resolve(id); err != nil {
		return data.Name, icon, false, nil
	}
	return data.Name, icon, true, nil
}
