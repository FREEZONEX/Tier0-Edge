Tier0 — Windows 原生安装包

双击 Setup，选择一个安装根目录。Edge 默认目录名为 Tier0Edge，Enterprise 默认为 Tier0Enterprise。
安装、命令行升级和服务启动使用当前登录用户的普通权限。请选择当前用户有权管理的安装目录。
新布局从新装启用。安装器创建 program/ 和 data/。program/ 放置启动器和全部程序文件；data/instance/ 保存数据库、
配置、账号、Fleet 身份及日志；data/backups/ 保存升级前的程序和数据快照。

安装器启动时检查当前 Windows 用户的 Tier0 登记。发现采用新布局的同产品安装时，预选原目录，
显示已安装版本和目标版本，可确认升级或取消。登记缺失时可手动选择原安装根目录。
升级先停服务并备份，再替换 program/。新程序通过就绪检查后继续使用原 data/。
更新失败时恢复升级前的程序和数据。中断后重新运行 Setup 并选择原根目录恢复。
命令行：Setup --target 安装根目录 --upgrade；恢复：Setup --target 安装根目录 --recover。

双击安装根目录的 Tier0.exe 启动或恢复服务。点击任务栏通知区域的 Tier0 图标，可打开平台、启动或停止服务、退出及卸载。
新装自动选择局域网 IPv4 和可用端口，优先使用 18080 及配套服务端口。没有可用的局域网 IPv4 时使用本机回环地址。
升级沿用原地址和端口。从 Edge 托盘打开平台会在本机免密进入管理员会话。
Edge 图形安装完成后，尚未连接云端时可点击「去授权」打开 Tier0 Cloud 授权页。也可从托盘菜单连接或断开云端。
日志位于 data/instance/logs/。局域网访问地址与初始登录信息位于 data/instance/state/LOGIN.txt。
新装 Edge 的管理员账号和初始密码均为 tier0。改密前，能访问登录页的人都可使用默认凭据管理设备。请只在可信网络使用。
从托盘「设置 → 设置或重置访问密码」打开本机一次性页面，无需旧密码即可设置新密码。升级保留原密码。
产品版本与修订号记录在 program/package.json。
Edge 版免激活，Enterprise 版需要有效授权。

卸载可通过托盘菜单、Windows 的「已安装的应用」或 program/Uninstall.exe。
默认删除程序并保留 data/，勾选「同时删除数据」时清除该目录中的数据库、配置、日志和备份。
保留数据后，使用对应版本的安装包选择原根目录可重装。
命令行 program/Uninstall.exe --yes 自动卸载程序并保留数据。日志位于 data/instance/logs/uninstall.log。

本包需要 Windows x64。Fleet Agent 内置独立 tsnet 网络；云端身份与应用数据随 data/ 保留。
Edge 托盘菜单「检查更新」可下载完整包并升级。请为备份预留磁盘空间，在升级前暂停外部写入。

可选 ODBC 连接
使用 64 位 ODBC 数据源管理器和匹配的 64 位厂商驱动，创建当前运行账号可用的系统 DSN。
启动 Tier0.exe 前，在启动环境中分别设置 TIER0_ODBC_READ_DSNS 和 TIER0_ODBC_WRITE_DSNS。
每项仅填允许访问的 DSN 名，多个名称用逗号分隔，读写不能重叠。默认两项为空，禁止 ODBC 访问。
更改后需完全退出并重新启动 Tier0。只读账号和写入账号的凭据分别在 Connect 中保存。

功能边界：
- 真实新版 UNS Backend/前端、PostgreSQL + TimescaleDB、NATS。
- 缓存默认使用进程内存适配器，不运行 Redis/Garnet，不依赖 .NET。
- 文件存储使用本地目录和原有鉴权/元数据，不安装 RustFS。
- 携带统一协议运行时 source-runtime（Modbus、OPC UA、S7、KNXnet/IP、BACnet/IP）、Stream executor 和 Fleet Agent 原生进程。
- MQTT 使用原生 Node.js/Aedes 适配器，沿用 Backend 认证和 Topic ACL。
  仅 MQTT 3.1.1；会话和 retained 数据当前不跨重启持久化。无 EMQX Dashboard。
- Edge 内置 Node.js、npm 和 pnpm。可通过 App 页面安装可信 Node.js 源码包或兼容的预构建 ZIP，
  再通过 Launchpad 打开已授权的应用。App 以当前用户身份运行，升级保留原有 App 数据。
- 不提供 Anchor、AI worker、Notebook、Vision，不运行 Docker 容器。
- 配套新版云端 Fleet 页面按安装渠道显示“服务”：查看状态和日志，启动、停止或重启允许操作的服务。
  Fleet Agent 保留管理连接；Backend 仅允许重启；数据库有活动依赖时不能单独停止。
- 每套安装拥有独立网络身份；关闭整套安装会退出组网，后台系统服务和开机自启仍未实现。
- 原生 Stream executor 没有容器的网络/文件系统隔离，仅供可信脚本验证。

独立端口：18080 HTTP，15432 PG，14222 NATS，11883 MQTT，
18083 MQTT WS/管理，19732 Fleet Agent，19733 仅 tailnet 出站 SOCKS，19443 Fleet TLS。
App 子进程仅使用临时回环端口，浏览器统一通过平台路径访问。
新装遇到端口占用时自动查找可用的一组端口。已安装实例保留原端口。

本包为未签名的内部验证程序。Windows 可能显示发布者未知；文件完整性可用随附 SHA-256 校验。
