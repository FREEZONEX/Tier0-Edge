# Tier0 Edge — Linux AMD64 / ARM64 原生包

构建基线：Ubuntu 24.04，AMD64（x86_64）或 ARM64（aarch64 / ARMv8.0），glibc 2.39。CM4 使用 ARM64 包及 64 位系统；Raspberry Pi OS（Debian 13）为 ARM64 运行验收目标，不支持 32 位 Raspberry Pi OS。每个安装包只含一种架构，安装器拒绝异架构包。

安装需要 root 或 sudo，以及正在运行的 systemd 系统管理器。建议至少 2 GB 可用内存及 2 GB 可用磁盘，升级另需下载、解包及保留上一版程序的空间。系统需有 Bash、coreutils、util-linux（flock 和 runuser）、useradd、tar、gzip、CA 证书，以及 `libssl3t64`、`zlib1g`、`libstdc++6`、`libgcc-s1`。

包内含 PostgreSQL 17 / TimescaleDB、Node.js、NATS、统一协议运行时 `source-runtime`（Modbus、OPC UA、S7、KNXnet/IP、BACnet/IP）、Backend/Web 和独立 Fleet Agent。Backend 按需启动包内的 `stream-executor` 来执行 Stream 脚本，无需配置服务或端口。Node.js 用于运行 App、原生 MQTT 适配器（Aedes）和安装管理脚本。内置 npm 和 pnpm 支持安装源码包，兼容的预构建包可离线启动。请仅安装可信 App，它们以 Edge 服务账号运行。Edition 由二进制编译绑定为 Edge，免激活。具体发行版和业务功能的实测范围以该包的验收记录为准。

## 可选 ODBC 连接

需要 ODBC 时，在主机安装 unixODBC（`libodbc.so.2`）与对应架构的厂商驱动。通过管理员维护的
`/etc/odbcinst.ini` 注册驱动，在 `/etc/odbc.ini` 配置系统 DSN。保证 `tier0-edge` 服务账号可读。
在 `tier0-edge.service` 的 systemd 覆盖配置中设置两份互不重叠的 DSN 名单，多个名称用逗号分隔。

```ini
[Service]
Environment="TIER0_ODBC_READ_DSNS=QualityRead"
Environment="TIER0_ODBC_WRITE_DSNS=ProductionWrite"
```

变更需在维护窗口重新加载服务配置并重启服务。未配置时默认禁止 ODBC 访问。数据库凭据在
Connect 单独设置。采集账号只授予查询权限，写入账号只授予已确认目标所需的权限。

## 安装

下载与 CPU 架构匹配的 `.run`，在文件所在目录执行以下命令。

```bash
sudo bash ./Tier0-Edge-linux-amd64.run
```

ARM64 使用 `Tier0-Edge-linux-arm64.run`。安装包校验架构及内容后自动解压和安装，显示校验、安装和启动进度。可以用 `bash ./Tier0-Edge-linux-amd64.run --check` 校验安装包，或加 `--verbose` 查看详细安装输出。安装器创建 `tier0-edge` 系统账号，通过 systemd 启动服务并启用开机启动。退出 SSH 后继续运行。

程序默认放在 `/opt/tier0-edge` 下，数据默认放在 `/var/lib/tier0-edge`，管理入口为 `/etc/tier0-edge/current/tier0`。可以用 `--install-dir` 和 `--data-dir` 指定路径，父目录必须由 root 管理，已有数据目录须属于 `tier0-edge`。使用 `--no-start` 只准备程序和服务单元，之后用 `sudo systemctl enable --now tier0-edge.service` 启动并启用。

首次安装成功后，终端显示平台地址、初始账号和初始密码，两者均为 `tier0`。改密前，能访问登录页的人都可使用默认凭据管理设备。请只在可信网络使用，建议登录后在账号安全设置中改密。升级或保留数据重装后，继续使用原有账号和密码。新装优先选择可用的局域网 IPv4，平台端口默认为 18080。没有合适的局域网地址时使用 `http://127.0.0.1:18080`。示例偏移 1000 时端口为 19080。安装前可用 `--listen-ip` 指定本机网卡的 IPv4 地址，也可指定 `127.0.0.1` 仅本机访问，或用 `0.0.0.0` 允许所有 IPv4 接口。用 `--web-port` 单独指定 Web 端口。端口预检在复制程序前执行，内部服务使用回环地址，升级沿用已保存配置。

| 服务 | 默认端口（加安装偏移） |
| --- | --- |
| Web | 18080 |
| PostgreSQL | 15432 |
| NATS | 14222 |
| MQTT / WS | 11883 / 18083 |
| Fleet local / ingress / SOCKS | 19732 / 19443 / 19733 |

## 无浏览器连接云端

首次交互式安装就绪后，终端显示授权链接，在窗口够宽时同时显示二维码。授权后终端显示连接结果和工作空间。按 Ctrl+C 可以回到命令行，设备继续等待授权。安装时加 `--no-connect` 可稍后连接。日常操作可以运行：

```bash
sudo tier0 connect
sudo tier0 connection status
sudo tier0 disconnect
```

用手机扫码或在另一台电脑打开授权链接，登录包对应的 Tier0 云站，选择工作空间并授权。设备会主动领取授权并验证 Fleet 连接。

等待授权时关闭终端，运行中的 Edge 会继续处理。取消或授权过期后可重新运行 `tier0 connect`。离线或取消时，本地工作台仍可使用。新装 Edge 的远程 SSH、元数据写入和远程控制默认开启。

## 日常操作

```bash
sudo systemctl status tier0-edge.service
sudo journalctl -u tier0-edge.service -n 200
sudo systemctl stop tier0-edge.service
sudo systemctl start tier0-edge.service
sudo /etc/tier0-edge/current/tier0 logs backend
sudo /etc/tier0-edge/current/tier0 network --listen-ip 192.168.1.20 --web-port 18081
```

`tier0 logs` 显示最近 200 行，可选择 launcher/backend/postgres/nats/mqtt/opcua/modbus/executor/fleet。停止保留所有数据。systemd 负责重启退出的 supervisor，产品页面继续管理各采集组件。

Fleet 节点完成组网后，中心可通过该节点的组网地址和短期 SSH 证书打开 Linux Bash 终端。终端以启动 Tier0 的本机账号运行，沿用该账号的系统权限。监听仅在安装实例的组网内，宿主机 OpenSSH 的配置独立管理。

## 卸载

```bash
sudo /etc/tier0-edge/current/tier0 uninstall
# 自动化调用（仍保留全部持久化数据）：
sudo /etc/tier0-edge/current/tier0 uninstall --yes
# 清理本实例数据时，按提示输入 DELETE：
sudo /etc/tier0-edge/current/tier0 uninstall --purge-data
```

卸载会停止服务、取消开机启动，并按清单删除当前版本的程序文件。默认保留服务账号、数据库、配置、Fleet 身份、日志、备份及历史程序版本。显式清理数据时仍保留日志和备份。默认卸载后可用新的程序目录和原数据目录重装。云端节点记录在中心单独管理。

## 升级和恢复

在线检查用 `sudo /etc/tier0-edge/current/tier0 check-update`，确认升级用 `sudo /etc/tier0-edge/current/tier0 upgrade`。下载并校验完成后才停服务。旧程序保留供恢复，管理入口跟随已登记的版本。

1. 本机 `tier0 upgrade`、新版 `.run` 和 Fleet 在线升级共用程序升级事务。通过安装站点的 HTTPS 发布信息核对目标版本、包 SHA-256 和程序清单。旧版如果仍要求升级公钥，管理员先在本机运行同站点新版 `.run`，就能使用新版升级入口。
2. 在线升级由当前程序下载并校验完整 `.run`。校验通过后，新包的 launcher 在独立的 `tier0-edge-upgrade.service` 中负责停服务、切换、健康检查和失败回退。程序旁只保留上一版程序，数据库、密码、UNS、应用文件、日志和 Fleet 身份沿用原目录。`/etc/tier0-edge/upgrade/state/` 保存事务状态，服务用户只有读取权。
3. 新版业务启动失败或开机发现中断事务时自动恢复旧程序，旧版业务健康通过后才报告已回退。普通安装及管理员本机升级可在没有 sudo/visudo 的环境运行。Fleet 在线升级需要服务账号的固定 helper 授权。安装器会检查该授权，并在不可用时给出提示。
4. 历史冷备份仍可通过 `tier0 restore BACKUP_DIR NEW_DATA_DIR` 显式核验并恢复到新目录；该入口与上述程序升级事务分开。

旧用户级安装迁移需要先停止旧实例并备份数据。把数据复制到 root 管理的父目录下，将副本归属改为 `tier0-edge`，再用 `--data-dir` 指定副本。安装器会检查数据和版本兼容性，旧目录可保留用于恢复。

AMD64 机器使用文件名为 `linux-amd64` 的包。通过上述版本和数据格式检查的同架构 Linux 原生包可以原地升级数据；AMD64 与 ARM64 之间不能直接复用原数据目录升级。跨架构、Windows/macOS 数据目录及 Docker 卷需要独立的迁移流程。
