Tier0 Edge · macOS

Intel Mac 使用 amd64 包，Apple Silicon 使用 arm64 包。升级请使用相同架构的包。

安装：打开 DMG，双击「安装」。安装完成后会自动打开 Tier0 Edge。
所有依赖随应用携带，无需 Docker、虚拟机、Homebrew 或 License 激活。
首次启动自动使用 ~/Library/Application Support/Tier0 Edge/。已保存的数据目录会继续使用。
程序包与数据分离。数据库、配置、账号、App、文件、日志及 Fleet 身份都在数据目录内。

点击菜单栏的 Tier0 图标，可打开平台、启动或停止服务、检查更新、退出及卸载。
首次启动自动选择局域网 IPv4 和可用端口。没有可用的局域网 IPv4 时使用本机回环地址。
首次安装服务就绪后自动打开 Tier0 Cloud 授权页。可从菜单栏重新连接或断开云端。
从图标菜单打开平台会在本机免密进入管理员会话。直接访问网页需要登录，局域网地址见数据目录下的 state/LOGIN.txt。
新装管理员账号和初始密码均为 tier0。改密前，能访问登录页的人都可使用默认凭据管理设备。请只在可信网络使用。
从菜单栏「设置 → 设置或重置访问密码」打开本机一次性页面，无需旧密码即可设置新密码。升级保留原密码。
数据库、NATS、MQTT 原生适配器和 Fleet 本机管理端口仅监听回环地址。
包内含 Node.js、npm 和 pnpm。可通过 App 页面安装可信 Node.js 源码包或兼容的预构建 ZIP，再通过 Launchpad 打开已授权的应用。App 以当前用户身份运行，升级保留原有 App 数据。
Node.js 也用于运行原生 MQTT 适配器（Aedes）。Modbus、OPC UA、S7、KNXnet/IP 与 BACnet/IP 由独立 Go 进程 `source-runtime` 承载。

版本：业务/镜像使用 X.Y.Z，开发者显式指定时才带 -rN（从 1 开始）；安装包再加 6 位随机短串。
DMG 显示产品版本，如 v3.0.0。产品版本相同的更新按包清单中的修订号判断。
手动升级（支持 0.1.0～0.1.2 及 3.0.0 系列向前升级，数据格式 1、PostgreSQL 17）：
1. 打开新 DMG，双击「安装」。
2. 安装器校验安装包并停止旧服务，然后替换应用并打开新版。
3. 升级前创建 data/state/backend 的离线物理备份。剩余空间须至少为持久化内容大小加 512 MiB。
4. 完成必要数据库迁移并恢复服务后才写入成功版本。原密码、App、UNS 数据与 Fleet 身份保留。

失败处理：不要清空数据库。查看 logs/launcher.log、state/startup-progress.json 和 state/upgrade-pending.json。
失败或中断会阻止自动重试。backups/<时间>-<版本>/backup.json 标记完整备份。
恢复应把完整备份的 data、state、backend 复制到新的空数据目录，使用与备份匹配的旧版应用。
停止应用后可用 defaults write cn.tier0.edge.native dataDirectory -string '/absolute/restored/path' 选择恢复目录。
保留失败目录用于诊断；不支持任意降级、Windows 原型包数据目录迁入、同一完整包号对应不同源码或 PostgreSQL 跨大版本直接启动。
同一业务版本可更新为带新短串的较新构建。历史未发布 3.0.1～3.0.3 仅对已知源码构建提供归一入口，不代表一般降级支持。
应用定期检查更新。也可在菜单栏图标选择“检查更新”，发现新版本后确认“立即升级”，应用会下载并校验同架构完整包，替换应用并沿用原数据目录。
在线更新按安装包内置的站点配置从固定 HTTPS 发布源读取清单并按 SHA-256 校验整包。

旧实例升级时沿用既有网络配置。升级启动失败且有冷备份时，从菜单栏图标选择“恢复升级备份”，将数据恢复到新目录，再打开与备份匹配的旧版应用。

卸载：先在菜单栏选择“退出并停止”，等待图标消失，再把 Applications 中的 Tier0 Edge.app 移到废纸篓。
也可在菜单栏图标选择“卸载”并确认，默认保留数据。勾选“同时删除数据”会清理本实例数据，保留日志和升级备份。
应用与数据分离：默认卸载或直接移走 .app 时，保留数据库、App、账号、文件、日志、备份和 Fleet 身份。
默认数据目录为 ~/Library/Application Support/Tier0 Edge/；如果此前已配置其他目录，
卸载前可用 defaults read cn.tier0.edge.native dataDirectory 查询。
重新安装兼容版本后继续使用原目录，保留密码和身份；原有升级兼容检查仍生效。
如需彻底清理，先备份并确认实际数据目录，再单独移到废纸篓；不要删除其他实例的数据。
可另用 defaults delete cn.tier0.edge.native dataDirectory 清除目录设置，下次启动使用默认目录。
这些操作不会注销云端节点；云端记录需要在中心另行处理。

新装端口冲突时自动查找可用的一组端口。Fleet 使用独立用户态 tsnet，保留系统 Tailscale 身份。
不含 Vision、RustFS、Redis/Garnet、Anchor、AI Agent、Notebook/.NET。
原生 MQTT 临时会话和 retained 消息不保证跨重启保留。

签名为本地 ad-hoc，未使用 Developer ID，未经过 Apple 公证。
若 Gatekeeper 阻止打开，先核对 DMG SHA-256 与来源，再通过系统设置“隐私与安全性”允许打开。
最低构建目标 macOS 13；实际兼容性以验收记录为准，未对所有 macOS 版本实测。
