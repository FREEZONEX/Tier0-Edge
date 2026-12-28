package nativeui

import (
	"backend/internal/nativedesktop"
	"backend/internal/runtimeenv"
)

// The native views share this small catalog; no system locale or web session is
// needed to choose the service manager's language. Each entry is English/Chinese.
var managerText = map[string][2]string{
	"tray_settings":           {"Settings", "设置"},
	"tray_quit":               {"Quit", "退出"},
	"tray_healthy":            {"Running", "运行中"},
	"tray_service_fault":      {"Service issue", "服务异常"},
	"tray_restart":            {"Restart services", "重启服务"},
	"settings_cloud":          {"Cloud connection", "云端连接"},
	"tray_access_password":    {"Set or reset access password", "设置或重置访问密码"},
	"settings_cloud_retry":    {"Cloud unavailable. Retrying…", "云端暂不可用，正在重试"},
	"tray_cloud_auto_retry":   {"Reconnecting automatically", "正在自动重连"},
	"settings_not_connected":  {"Not connected", "未连接"},
	"settings_connect_cloud":  {"Connect to Cloud", "连接云端"},
	"settings_workspace":      {"Workspace", "工作空间"},
	"settings_device_id":      {"Device ID", "设备 ID"},
	"settings_version":        {"Version", "版本"},
	"tray_open_logs":          {"Open logs", "打开日志"},
	"tray_local":              {"Local", "本地"},
	"tray_cloud":              {"Cloud", "云端"},
	"tray_running":            {"Running", "运行中"},
	"tray_stopped":            {"Stopped", "已停止"},
	"tray_connect":            {"Connect", "连接云端"},
	"tray_service_ready":      {"Services running", "服务运行中"},
	"tray_service_stopped":    {"Services stopped", "服务已停止"},
	"tray_service_error":      {"Open logs for service details.", "打开日志查看服务详情。"},
	"tray_cloud_connected":    {"Cloud connected", "云端已连接"},
	"tray_connected":          {"Connected", "已连接"},
	"tray_cloud_unconfigured": {"Cloud disconnected", "未连接云端"},
	"tray_cloud_unknown":      {"Cloud status unavailable", "云端状态不可用"},
	"tray_cloud_connecting":   {"Connecting to Cloud…", "正在连接云端…"},
	"tray_cloud_waiting":      {"Waiting for authorization…", "等待授权…"},
	"tray_cloud_failed":       {"Cloud connection interrupted", "云端连接中断"},
	"tray_cloud_reconnecting": {"Reconnecting to Cloud…", "正在重连云端…"},
	"tray_cloud_reauthorize":  {"Authorization expired", "授权已失效"},
	"tray_update":             {"Check for updates", "检查更新"},
	"tray_checking":           {"Checking…", "正在检查…"},
	"tray_new":                {"New", "新版本"},
	"tray_open_auth":          {"Open authorization", "打开授权页"},
	"tray_open_fleet":         {"Open Fleet node", "打开 Fleet 节点"},
	"tray_sync_failed":        {"Sync incomplete · %d definitions, %d deliveries failed", "同步部分失败 · 定义 %d 项，投递 %d 项"},
	"cloud_unconfigured":      {"Local services are available. Connect to Cloud when ready.", "本地可用，尚未连接云端。可连接云端或继续本地使用。"},
	"cloud_connecting":        {"Authorization saved. Connecting automatically; open logs if this takes too long.", "授权已保存，正在自动连接。等待较久时可打开日志查看原因。"},
	"cloud_reconnecting":      {"Connection interrupted. Reconnecting automatically; local services remain available.", "连接中断，正在自动重连。本地服务仍可使用。"},
	"cloud_reauthorize":       {"Authorization expired or revoked. Open authorization to reconnect.", "授权已失效或被撤销。打开授权页即可重新连接。"},
	"cloud_conflict":          {"Device identity conflict. Contact the original workspace administrator; do not reinstall.", "设备身份冲突。请联系原工作空间管理员，无需重新安装。"},
	"cloud_agent":             {"Fleet Agent is unavailable. Open logs and restart services.", "Fleet Agent 不可用。请查看日志并重启服务。"},
	"sync_unknown":            {"Data sync: status unavailable", "数据同步：状态暂不可用"},
	"sync_localOnly":          {"Data storage: local only", "数据存储：仅本地"},
	"sync_idle":               {"Data sync: no collections", "数据同步：暂无集合"},
	"sync_upToDate":           {"Data sync: up to date", "数据同步：已同步"},
	"sync_pending":            {"Data sync: pending", "数据同步：等待投递"},
	"sync_partialFailure":     {"Data sync: partial failure", "数据同步：部分失败"},
	"sync_scope":              {"Failed: definitions %d · deliveries %d. Open Connect → Edge for details.", "失败：定义 %d · 数据投递 %d。可在 Connect → Edge 查看详情。"},
	"service_manager":         {"Service Manager", "服务管理"},
	"service_status":          {"Service status", "服务状态"},
	"open_platform":           {"Open platform", "打开平台"},
	"uninstall":               {"Uninstall…", "卸载…"},
	"notice_heading":          {"Notice", "提示"},
	"error_heading":           {"Operation failed", "操作失败"},
	"update_window_title":     {"Upgrade", "升级"},
	"update_heading":          {"Update Tier0 Edge", "更新 Tier0 Edge"},
	"update_confirm_detail":   {"A new version is available. Services will pause briefly during installation.", "新版本已可下载，安装时服务将短暂停止。"},
	"update_current_version":  {"Current version", "当前版本"},
	"update_target_version":   {"Target version", "目标版本"},
	"update_action":           {"Update", "更新"},
	"update_download_heading": {"Downloading update", "正在下载更新"},
	"update_download_detail":  {"Services remain available during the download.", "下载期间，服务正常运行。"},
	"update_download_stage":   {"Download the update package", "下载更新包"},
	"update_install_heading":  {"Installing update", "正在安装更新"},
	"update_install_detail":   {"Services will restart automatically when installation finishes.", "服务暂时停止，完成后将自动重启。"},
	"update_install_stage":    {"Apply the update and restart services", "写入更新并重新启动服务"},
	"logs":                    {"Recent logs", "最近日志"},
	"open_log":                {"Open log file", "打开日志文件"},
	"data_folder":             {"Data folder", "数据目录"},
	"logs_folder":             {"Logs folder", "日志文件夹"},
	"start_all":               {"Start all", "启动全部"},
	"stop_all":                {"Stop all", "停止全部"},
	"start_services":          {"Start services", "启动服务"},
	"stop_services":           {"Stop services", "停止服务"},
	"more":                    {"More", "更多"},
	"update_available":        {"Update available", "有可用更新"},
	"upgrade_in_progress":     {"Updating Tier0 Edge…", "正在更新 Tier0 Edge…"},
	"upgrade_failed":          {"Update failed", "更新未完成"},
	"upgrade_connecting":      {"Connecting to the update server…", "正在连接更新服务器…"},
	"upgrade_downloading":     {"Downloading %.1f / %.1f MiB (%.0f%%)", "正在下载 %.1f / %.1f MiB（%.0f%%）"},
	"upgrade_verifying":       {"Checking the package size and SHA-256…", "正在校验包大小和 SHA-256…"},
	"upgrade_prepare":         {"Preparing and validating the new installation…", "正在准备并验证新安装包…"},
	"upgrade_stop":            {"Waiting for services and PostgreSQL to stop…", "正在等待服务和 PostgreSQL 停止…"},
	"upgrade_switch":          {"Replacing the application bundle…", "正在替换应用程序…"},
	"upgrade_install":         {"Installing the new version and checking service readiness…", "正在安装新版本并检查服务就绪状态…"},
	"hide_window":             {"Hide window", "隐藏窗口"},
	"quit_stop":               {"Quit and stop services", "退出并停止服务"},
	"close_status":            {"Close status window", "关闭状态窗口"},
	"quit_confirm":            {"Stop this installation and its apps, then quit? Your data will be retained.", "停止本套服务及 App 并退出？数据会保留。"},
	"read_only":               {"Read-only", "只读"},
	"clipboard_error":         {"Clipboard unavailable. Please try again.", "剪贴板暂时不可用，请重试。"},
	"no_status":               {"Waiting for service status.", "等待服务状态。"},
	"supervisor_unavailable":  {"Supervisor unavailable; service status cannot be confirmed.", "监督进程不可用，无法确认服务状态。"},
	"startup_failed":          {"Startup failed. Check the logs, then retry.", "启动失败，请查看日志后重试。"},
	"stopping":                {"Stopping services and closing the database…", "正在停止服务并关闭数据库…"},
	"language":                {"Language", "语言"},
	"language_save_error":     {"Could not save the language preference.", "无法保存语言偏好。"},
	"state_pending":           {"Waiting", "等待启动"},
	"state_starting":          {"Starting", "启动中"},
	"state_running":           {"Running", "进程运行"},
	"state_ready":             {"Ready", "已就绪"},
	"state_stopping":          {"Stopping", "停止中"},
	"state_stopped":           {"Stopped", "已停止"},
	"state_failed":            {"Failed", "运行异常"},
	"state_unknown":           {"Unknown", "状态未知"},
	"summary_running":         {"%d / %d services running", "%d / %d 服务运行中"},
	"notice_starting":         {"Starting services…", "正在启动服务…"},
	"notice_stopped":          {"Services stopped. Your data is retained.", "服务已停止，数据已保留。"},
	"error_prefix":            {"Error: ", "错误："},
	"local_ipc":               {"Local IPC", "本地 IPC"},
	"per_app":                 {"Assigned per app", "按应用分配"},
	"log_empty":               {"No logs yet.", "暂无日志。"},
	"log_read_error":          {"Cannot read log: ", "无法读取日志："},
	"log_stat_error":          {"Cannot read log file status.", "无法读取日志文件状态。"},
	"log_seek_error":          {"Cannot locate recent logs.", "无法定位最近日志。"},
	"log_recent_error":        {"Cannot read recent logs.", "无法读取最近日志。"},
	"log_not_created":         {"The log file is not available yet. Start services and try again.", "日志文件尚未生成，请启动服务后重试。"},
	"cancel":                  {"Cancel", "取消"},
	"ok":                      {"OK", "确定"},
	"data_inside_app_error":   {"The data folder must be outside the application bundle.", "数据目录不能位于应用包中。"},
	"move_to_applications":    {"Double-click Install in the disk image.", "请双击磁盘映像中的「安装」。"},
	"stop_timeout":            {"Stopping timed out. Check the logs; do not replace the running application.", "停止超时，请查看日志。不要替换正在运行的应用。"},
	"status_read_failed":      {"Status unavailable", "无法读取状态"},
	"check_launcher_log":      {"Check the launcher log and try again.", "请查看启动器日志后重试。"},
	"startup_failure_detail":  {"Startup or upgrade failed. Existing data and backups are retained. Check launcher.log and upgrade-pending.json.", "启动或升级失败。原数据与备份已保留，请查看 launcher.log 和 upgrade-pending.json。"},
	"service_backend":         {"Tier0 Core", "Tier0 Core"},
	"service_postgres":        {"PostgreSQL", "PostgreSQL"},
	"service_nats":            {"NATS", "NATS"},
	"service_mqtt":            {"MQTT", "MQTT"},
	"service_opcua":           {"OPC UA", "OPC UA"},
	"service_modbus":          {"Modbus", "Modbus"},
	"service_executor":        {"Stream Executor", "数据流执行器"},
	"service_fleet":           {"Fleet Agent", "Fleet Agent"},
	"service_apps":            {"App Runtime", "App 运行环境"},
}

// DefaultLanguage is selected by the site stamped into the native package.
func DefaultLanguage() string {
	site := runtimeenv.BuildNativeSiteProfile
	if site == "" && runtimeenv.IsEdge() {
		site = nativedesktop.ExecutableSite()
		if site == "" {
			site = nativedesktop.DefaultSiteProfile
		}
	}
	profile, _ := nativedesktop.LookupSiteProfile(site)
	return NormalizeLanguage(profile.DefaultLanguage)
}

func Localized(language, english, chinese string) string {
	if NormalizeLanguage(language) == "zh-CN" {
		return chinese
	}
	return english
}

func NormalizeLanguage(language string) string {
	if language == "zh-CN" {
		return language
	}
	return "en"
}

func Text(language, key string) string {
	entry, ok := managerText[key]
	if !ok {
		return key
	}
	return Localized(language, entry[0], entry[1])
}

// Return a copy so a view cannot change translations for another window.
func Strings(language string) map[string]string {
	text := make(map[string]string, len(managerText))
	for key := range managerText {
		text[key] = Text(language, key)
	}
	return text
}
