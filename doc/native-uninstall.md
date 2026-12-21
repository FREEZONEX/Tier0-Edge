# 原生包卸载契约

默认保留数据。Windows 和 macOS 在同一个卸载确认框中提供「同时删除数据」，
复选框默认未选中。Linux 用 `tier0 uninstall --purge-data` 并输入 `DELETE` 一次确认。
Windows 清理本实例的 `data/`，包括日志和升级备份。Linux 和 macOS 清理数据库、App、配置和本机身份，保留日志及升级备份。云端节点记录在中心单独管理。

适用于 Windows x64、macOS AMD64 / ARM64 和 Linux AMD64 / ARM64 原生安装。Docker、系统 Tailscale、用户配置的 systemd/launchd 服务和云端节点记录各自管理。

- Windows 在当前用户的“已安装的应用”注册卸载入口，文件入口为 `program/Uninstall.exe`。卸载先停止本套进程和数据库，再按包文件清单清理 `program/`。默认保留 `data/` 和未归属于包的用户文件。升级与卸载共用安装变更锁。
- Windows 保留包清单和卸载完成标记，匹配产品/平台/数据格式且源码、业务版本相同的安装器可在原目录重装，继续使用原数据；跨版本先装回原版，再走带完整备份的更新事务。中断卸载可重复运行卸载程序。安装/升级暂存目录不得注册系统卸载入口。
- Linux 运行 `sudo /etc/tier0-edge/current/tier0 uninstall`，停止并禁用安装器登记的 `tier0-edge.service`，按清单删除当前版本程序。`--yes` 自动确认并保留数据，`--purge-data` 要求输入 `DELETE`，由服务账号持有 supervisor 文件锁后清理数据。
- macOS 从菜单栏“退出并停止”后将应用移到废纸篓，保留独立数据目录和目录偏好。也可从服务窗口“更多 → 卸载”选择是否清理数据。

验证入口：Windows 执行 `pwsh -File scripts/deploy/test-windows-native-uninstall.ps1`；Linux 执行 `node --test scripts/deploy/test-linux-native-uninstall.mjs`。覆盖路径越界、数据保留、重复清理、安装变更互斥及原目录重装保护。发行前另用真实安装包验证系统登记、运行中卸载、数据库保留与同版重装。没有 Mac/Linux 实机时，必须区分静态/隔离验证和实机验证。
