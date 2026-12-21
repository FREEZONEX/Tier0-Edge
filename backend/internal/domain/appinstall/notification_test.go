package appinstall

// 真实 Native 元数据/安装/角色/资产与通知服务联合回归；运行状态复用受控测试进程。
import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"backend/internal/contextx"
	"backend/internal/domain/asset"
	"backend/internal/domain/notify"
	"backend/internal/repo"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestNativeNotificationIdentityMediaAndRevocation(t *testing.T) {
	f := newLaunchpadFixture(t)
	ctx := f.admin
	require.NoError(t, SaveBusinessRole(ctx, repo.BusinessRole{Key: "notify_reader", Name: "Reader", UserIDs: []string{"11"}}))
	id := f.app(t, "Quality Console", "notify_reader")
	f.management.runtime.options.Root = t.TempDir()
	f.management.runtime.options.ConfigurationKey = strings.Repeat("notify-test-key", 3)
	assets, err := asset.New(ctx, asset.Config{Driver: "local", FileRoot: t.TempDir()})
	require.NoError(t, err)
	f.management.assets = assets
	var data bytes.Buffer
	require.NoError(t, png.Encode(&data, image.NewRGBA(image.Rect(0, 0, 2, 2))))
	upload, err := assets.UploadContent(ctx, asset.UploadContentCommand{FileName: "notify-icon.png", ContentType: "image/png", Size: int64(data.Len()), Reader: bytes.NewReader(data.Bytes()), UserID: 1})
	require.NoError(t, err)
	iconID := upload["filePath"].(string)
	config := &DeploymentConfiguration{Name: "Quality Console", IconAssetID: iconID, AccessMode: "path", Environment: []EnvironmentVariable{}, Volumes: []Volume{}}
	require.NoError(t, f.management.validateConfigurationAssets(ctx, id, config, nil))
	ref, err := f.management.runtime.saveConfiguration(id, config)
	require.NoError(t, err)
	manifest, err := json.Marshal(Bundle{Name: config.Name, PackageName: "notification-test", ConfigurationRef: ref})
	require.NoError(t, err)
	require.NoError(t, f.store.DB().Model(&repo.AppInstallation{}).Where("app_id=?", id).Update("manifest", manifest).Error)
	s := notify.New(f.store)
	s.BindNativeApps(f.management)
	key, _, err := repo.NewAPIKeyRepo(f.store).CreateAppDataKey(ctx, "test-native-notification", id, 1, 1, []string{"notifications.send"})
	require.NoError(t, err)
	actor := contextx.Subject{AuthType: "apikey", UserID: 1, APIKeyID: key.ID, APIKeyAppID: id}
	n, err := notify.ValidateAndNormalize("11", "inbox", "订单提醒", "内容", "native-notify-1", "", "live", "/orders/42?tab=quality", []string{"web", "mobile"}, "app", uuid.NewString(), "Forged display", nil)
	require.NoError(t, err)
	sent, err := s.SendNotification(ctx, actor, n)
	require.NoError(t, err)
	requestID, err := strconv.ParseInt(sent.MessageID, 10, 64)
	require.NoError(t, err)
	require.NoError(t, s.HandleCreateInbox(ctx, notify.CreateInboxPayload{RequestID: requestID}))
	same, err := s.SendNotification(ctx, actor, n)
	require.NoError(t, err)
	require.Equal(t, sent.MessageID, same.MessageID)
	var stored repo.NotifyMessageRequest
	require.NoError(t, f.store.DB().First(&stored, requestID).Error)
	require.Equal(t, id, stored.SenderNativeAppID)
	require.Equal(t, id, stored.SenderID)
	require.Equal(t, notify.SenderTypeApp, stored.SenderType)
	require.Equal(t, "Quality Console", stored.SenderName)
	require.Zero(t, stored.SenderAppID)
	require.Equal(t, "web,mobile", stored.Channels)
	page, total, err := s.ListUserMessages(ctx, 11, notify.UserMessageQuery{SourceType: "app", SourceID: id}, 1, 20)
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	entry := notify.ToNotificationEntry(page[0])
	require.Equal(t, id, entry.SourceID)
	require.Equal(t, "Quality Console", entry.SourceName)
	require.Equal(t, "nativeApp", entry.TargetKind)
	require.Equal(t, id, entry.TargetAppID)
	require.True(t, entry.TargetAvailable)
	target, err := url.Parse(entry.TargetPath)
	require.NoError(t, err)
	require.Equal(t, "/api/core/app-runtime/apps/"+id+"/open", target.Path)
	require.Equal(t, n.Link, target.Query().Get("path"))
	require.Equal(t, "/api/core/notify/user-message/"+entry.ID+"/sender-icon", entry.SourceIconURL)
	icon, err := s.SenderIconAssetID(ctx, 11, page[0].Link.ID)
	require.NoError(t, err)
	require.Equal(t, iconID, strconv.FormatInt(icon, 10))
	_, err = s.SenderIconAssetID(ctx, 1, page[0].Link.ID)
	require.Error(t, err)
	// 来源是写入时的可信快照，删除 Key 不得把历史 App 消息变成平台消息。
	require.NoError(t, f.store.DB().Exec("DELETE FROM sys_api_key WHERE id=?", key.ID).Error)
	sources, err := s.NotificationSources(ctx, 11)
	require.NoError(t, err)
	require.Len(t, sources, 1)
	require.Equal(t, id, sources[0].SourceID)
	denied := func() {
		t.Helper()
		detail, e := s.GetUserMessageDetail(context.Background(), 11, page[0].Link.ID)
		require.NoError(t, e)
		got := notify.ToNotificationEntry(*detail)
		require.False(t, got.TargetAvailable)
		require.Empty(t, got.TargetPath)
		require.Equal(t, id, got.TargetAppID)
	}
	require.NoError(t, SaveBusinessRole(ctx, repo.BusinessRole{Key: "notify_reader", Name: "Reader", Revision: 1}))
	denied()
	// 可读消息并不授予 App 访问权；图标仍只能通过本人消息读取。
	icon, err = s.SenderIconAssetID(ctx, 11, page[0].Link.ID)
	require.NoError(t, err)
	require.Positive(t, icon)
	require.NoError(t, SaveBusinessRole(ctx, repo.BusinessRole{Key: "notify_reader", Name: "Reader", Revision: 2, UserIDs: []string{"11"}}))
	require.NoError(t, f.store.DB().Model(&repo.AppInstallation{}).Where("app_id=?", id).Update("status", "stopped").Error)
	denied()
	require.NoError(t, f.store.DB().Model(&repo.AppInstallation{}).Where("app_id=?", id).Update("status", "running").Error)
	require.NoError(t, f.store.UnsDB().Exec("UPDATE uns_meta SET deleted_at=1 WHERE id=?", id).Error)
	denied()
	require.NoError(t, f.store.UnsDB().Exec("UPDATE uns_meta SET deleted_at=0 WHERE id=?", id).Error)
	require.NoError(t, f.store.DB().Exec("UPDATE sys_workspace_user SET deleted_time=1 WHERE user_id=11").Error)
	denied()
	// 删除运行中的路由也立即关闭入口，不以数据库 running 冒充在线。
	require.NoError(t, f.store.DB().Exec("UPDATE sys_workspace_user SET deleted_time=0 WHERE user_id=11").Error)
	f.management.runtime.states[id].route.Store(nil)
	denied()
	// 普通 Key 的自报 App UUID 不可提升为 Native 来源。
	forged := contextx.Subject{AuthType: "apikey", UserID: 1, APIKeyID: 999}
	forgedRequest := *n
	forgedRequest.IdempotencyKey = "forged-source"
	forgedRequest.Sender.ID = id
	result, err := s.SendNotification(ctx, forged, &forgedRequest)
	require.NoError(t, err)
	forgedID, err := strconv.ParseInt(result.MessageID, 10, 64)
	require.NoError(t, err)
	require.NoError(t, s.HandleCreateInbox(ctx, notify.CreateInboxPayload{RequestID: forgedID}))
	rows, _, err := s.ListUserMessages(ctx, 11, notify.UserMessageQuery{}, 1, 20)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.Empty(t, rows[0].Source.NativeAppID)
	require.Equal(t, "platform", notify.ToNotificationEntry(rows[0]).SourceType)
}
