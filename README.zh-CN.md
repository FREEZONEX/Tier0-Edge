<h1 align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="frontend/apps/web/src/assets/custom-nav/logo-edge-dark.svg">
    <img src="frontend/apps/web/src/assets/custom-nav/logo-edge-light.svg" width="255" alt="Tier0 Edge">
  </picture>
</h1>

<p align="center"><strong>面向工业现场的开源统一命名空间（UNS）</strong></p>

<p align="center">
  <a href="https://github.com/FREEZONEX/Tier0-Edge/releases/latest"><img alt="下载最新版本" src="https://img.shields.io/github/v/release/FREEZONEX/Tier0-Edge?label=Download&amp;color=669900"></a>
  <a href="LICENSE"><img alt="Apache License 2.0" src="https://img.shields.io/badge/License-Apache_2.0-blue"></a>
  <a href="https://tier0.app/"><img alt="试用 Tier0 Cloud" src="https://img.shields.io/badge/Tier0_Cloud-Free_trial-555"></a>
</p>

<p align="center">
  <a href="README.md">English</a> · <strong>简体中文</strong>
</p>

Tier0 Edge 把 PLC 和传感器的读数采集到本地，按工厂、产线和设备组织数据。看板、告警和 Node.js 应用可以复用同一份数据。即使与云端断开连接，现场采集和本地应用也能继续运行。

[安装 Edge](#安装-edge) · [采集第一个测点](#采集第一个测点) · [运行示例应用](#运行示例应用) · [连接 AI 客户端](#连接-ai-客户端) · [从源码构建](#从源码构建)

## 架构

以 1 号泵的温度为例，看看设备读数如何进入统一命名空间。

```mermaid
flowchart LR
    PLC["PLC 或传感器"] --> Source["数据源 Source"]
    Source --> Stream["已发布的 Stream"]
    Stream --> Collection["集合 Collection<br/>记录与采样"]
    Collection --> Topic["UNS 主题"]
    Collection --> Apps["本地应用"]
    Collection --> API["OpenAPI v2 和 MCP"]
```

| 组件 | 作用 | 1 号泵示例 |
| --- | --- | --- |
| Source（数据源） | 保存设备连接配置。 | 通过 Modbus TCP 连接水泵控制器。 |
| Stream（流） | 读取数据源，将转换后的数据写入集合。 | 将温度寄存器的原始值换算成摄氏度。 |
| Collection（集合） | 定义记录（Record）和历史采样（Sample）的字段。 | 记录 `pump01_temp` 代表 1 号泵的温度测点。每次采样保存当时的温度，如 21.2 °C、21.4 °C。 |
| Namespace（命名空间） | 用目录和主题展示集合或选定字段。 | 在 `A 厂 / 1 号线 / 1 号泵` 查看最新温度。 |

Edge 内置 PostgreSQL 和 TimescaleDB 存储数据，通过 MQTT 收发设备消息，使用 Node.js 运行应用。详见 [UNS 数据模型](backend/internal/domain/mcpserver/documents/uns.zh-CN.md)。

## 安装 Edge

按操作系统和 CPU 架构[下载原生安装包](https://github.com/FREEZONEX/Tier0-Edge/releases/latest)。安装包已包含数据库和运行环境，也可以选择 [Docker 部署](#docker)。

> [!IMPORTANT]
> 全新安装的管理员账号和初始密码均为 **`tier0`**。任何能访问登录页的人都可以用这组公开凭据登录。请在可信网络中安装，向其他设备开放前先改密。

### 原生安装

| 平台 | 安装包 | 启动方式 |
| --- | --- | --- |
| [Windows x64](deploy/windows-native/README.txt) | `Tier0-Edge-Windows-x64-Setup.exe` | 以当前用户运行安装程序，选择可写目录，安装后从系统托盘打开平台。 |
| [macOS](deploy/macos-native/README.txt) | Apple 芯片选 `Tier0-Edge-macOS-arm64.dmg`，Intel 选 `Tier0-Edge-macOS-amd64.dmg` | 打开磁盘映像，双击「安装」，从菜单栏打开平台。 |
| [Linux](deploy/linux-native/README.md) | x86-64 选 `Tier0-Edge-linux-amd64.run`，ARM64 选 `Tier0-Edge-linux-arm64.run` | 用 `sudo` 执行安装包，安装完成后由 systemd 自动启动。 |

Linux 原生包以 Ubuntu 24.04 为构建基线，需要 systemd。建议安装时至少留出 2 GB 可用内存和 2 GB 可用磁盘。历史数据占用取决于测点数量、采样频率和保留时间，另需为应用和备份预留空间。

下面的命令将 Linux 版限制为仅本机访问。请在下载目录执行，ARM64 主机将 `amd64` 替换为 `arm64`。

```bash
bash ./Tier0-Edge-linux-amd64.run --check
sudo bash ./Tier0-Edge-linux-amd64.run --listen-ip 127.0.0.1 --no-connect
sudo systemctl status tier0-edge.service
```

### Docker

全新安装请使用 Docker Compose v2 和 Linux 容器。已发布的 `3.0.2` 镜像适用于 Linux AMD64。已有 3.0.1 实例请先阅读[升级说明](#升级与远程连接)。

```bash
git clone https://github.com/FREEZONEX/Tier0-Edge.git
cd Tier0-Edge
docker compose pull
docker compose up -d --no-build --wait --wait-timeout 200
docker compose ps
```

Compose 默认只映射 Web 端口。`edge-data` 卷保存数据、凭据和节点身份。`docker compose down` 保留该卷，加上 `-v` 会删除它。

<details>
<summary>从当前源码构建 Docker 镜像</summary>

原生安装包和 Docker 镜像独立发布。要运行本地检出的代码，请在仓库根目录用 Bash 执行以下命令。

```bash
bash deploy/docker/build.sh
export TIER0_EDGE_REPOSITORY=tier0-edge-local
export TIER0_EDGE_TAG="$(sed -n 's/^PRODUCT_VERSION=//p' deploy/.env.default)"
docker compose up -d --no-build --pull never --wait --wait-timeout 200
```

端口、日志、站点切换和升级步骤见 [Docker 部署指南](deploy/docker/README.md)。

</details>

### 首次登录

请使用安装程序或启动器显示的地址。本机默认地址为 <http://127.0.0.1:18080>。原生版可使用局域网地址，桌面版遇到端口占用时可能选用其他端口。

- **Windows 和 macOS 原生版**支持本机自动登录。请用运行 Edge 的同一系统账号，在浏览器打开 `127.0.0.1` 或 `localhost` 加实际端口。新会话使用 `tier0`，已有会话沿用当前账号。请勿多人共用此系统账号。
- **Linux、Docker、局域网和代理访问**需要登录。请在账号安全设置中修改初始密码。保留数据升级时，已有密码不变。
- **忘记桌面版密码**时，从托盘或菜单栏打开「设置 → 设置或重置访问密码」。一次性链接有效期为 5 分钟。`state/LOGIN.txt` 只记录安装时的信息，不随改密更新。

<details>
<summary>改密与 Fleet 同步账号</summary>

新密码需为 8 至 32 个字符，最多 72 个 UTF-8 字节。修改或重置密码后，该账号的旧会话、MCP 和 App OAuth 授权将失效。已连接的客户端需要重新授权。请从托盘或菜单栏重新打开平台，或用新密码登录。

Fleet 首次同步的新账号使用统一的初始密码，首次本地登录时必须改密。后续同步保留用户已修改的密码。初始密码可以从公开源码获知，请在首次登录和改密完成前限制登录页的访问范围。

</details>

## 采集第一个测点

原生运行时支持 Modbus、OPC UA、S7、KNXnet/IP 和 BACnet/IP。下面用一台 Modbus TCP 测试控制器或模拟器采集水泵温度。开始前，请先查好温度寄存器的地址和数据格式。

1. **连接控制器。** 创建 Modbus TCP 数据源，填写主机地址、端口和单元标识（Unit ID）。保存后测试连接，确认成功再启用。
2. **配置温度测点。** 基于该数据源创建采集流。在点表中添加只读点位，编码填 `pump01_temp`。按设备手册配置寄存器地址、数据类型、换算比例和单位。例如，寄存器以 0.1 °C 为单位时，原始值 `214` 应显示为 `21.4 °C`。
3. **保存历史采样。** 选择「单表 · 时序点位」和「自动建表」，将集合命名为 `Pumps`。保存并发布采集流。首次写入时，系统会用点位编码作为 ID 创建记录。
4. **核对读数。** 确认采集流正在运行，打开 `Pumps` 集合，查看 `pump01_temp` 的历史采样。对照控制器核实 `value` 和采样时间。收到三条采样后，也可以用 [AI 客户端](#连接-ai-客户端)查询。

使用 MQTT 设备时，可以在「MQTT 连接」中管理凭据、查看在线客户端。详见 [MQTT 设备管理](doc/mqtt-mcp.md)。

## 运行示例应用

没有设备也可以试用 [Native Hello](runtime/native-app-examples/hello/)。它无需数据授权。如果本机还没有仓库，请先[下载源码 ZIP](https://github.com/FREEZONEX/Tier0-Edge/archive/refs/heads/main.zip) 并解压。进入仓库根目录，执行以下命令，将四个文件直接放在 `hello.zip` 的根目录。

```bash
(cd runtime/native-app-examples/hello && zip -q ../../../hello.zip meta.json package.json server.mjs index.html)
```

Windows 用户可在 PowerShell 7 中一次打包[三个示例](runtime/native-app-examples/)，在 `app-examples` 目录找到 `hello.zip`。

```powershell
./scripts/deploy/package-native-app-examples.ps1 -OutputDirectory ./app-examples
```

选择「App → 更多 → 导入应用」，上传 `hello.zip`，核对权限后导入。从 Launchpad 打开 **Native Hello**，页面每秒会收到一次应用发来的时间戳。应用通过 `/apps/<appId>/` 共享 Edge 的 Web 端口。

> [!WARNING]
> 只安装可信 ZIP。构建脚本和应用拥有 Edge 服务账号的系统权限。未限制角色的应用对所有有效工作区成员开放。受限应用要求访问者拥有对应角色，平台管理员也不例外。

<details>
<summary>应用权限、离线安装与 Cloud 应用升级</summary>

- 平台角色决定谁能管理应用。将 `roles.json` 声明的应用角色分配给账号或用户组，另行核对应用的集合授权。应用内部的业务权限由应用自行校验。
- 源码包安装时可能需要联网下载依赖。离线环境请使用包含运行依赖的预构建 ZIP，确保与目标操作系统、CPU 和 Node.js 版本兼容。
- 更新 Cloud 导出的应用时，导入同一来源的新版 ZIP。若原应用在回收站，请先恢复。核对预览中将新建、复用、更新或保留的集合。表结构或授权发生变化后，请重新预览并确认。
- 包含 `tier0-collections/manifest.json` 的应用包可以新建应用自有表、添加兼容字段和索引。字段收窄或缩短数据保留期等冲突需要单独处理。
- 仅新表导入初始记录。旧表中的本地修改和删除会保留，已撤销的权限不会自动恢复。新版不再声明的表仍保留数据和已有授权。
- 在 `main` 分支中，升级失败时 Edge 会尝试恢复旧版表定义和授权。新增的过期清理任务会等到新版本通过健康检查并提交后再运行。重试前请查看安装日志和索引状态。

</details>

## 连接 AI 客户端

将 MCP 客户端的 Streamable HTTP 地址设为 `http://127.0.0.1:18080/mcp`，端口按实际情况调整。以本机 Codex 为例，运行以下命令。

```bash
codex mcp add tier0-uns --url http://127.0.0.1:18080/mcp
```

在浏览器中核对客户端和权限范围。即使桌面版已自动登录，仍需手动确认 OAuth 授权。下面的示例选择「只读」即可，无需勾选本地应用部署。请确认授权包含读取数据（`uns.read`）和数据源状态（`uns.source`）。

> 查询 `Pumps` 集合中 `pump01_temp` 最近三次采样的温度（°C）和时间，检查数据源状态。保持配置不变。

通过本机或远程 MCP 部署应用时，需由管理员用 OAuth 授权并申请 `uns.read`、`uns.app.manage` 和 `uns.app.deploy`。导入或分配应用角色另需 `uns.app.roles`。HTTPS 实例不能降级。仅在隔离可信网络使用 HTTP，并显式设置 HTTP 地址的 `MCP_PUBLIC_URL`。部署权限允许客户端以 Edge 服务账号的权限运行代码，请仅授予可信客户端。

在 `main` 分支中，工作区管理员明确授权部署后，客户端可以管理**本实例的所有本地应用**，包括从管理页或通过旧授权安装的应用。

[OAuth 连接与排障](backend/internal/domain/mcpserver/documents/connect.zh-CN.md) · [本地应用部署](doc/local-app-mcp.md) · [OpenAPI v2](backend/internal/domain/mcpserver/documents/clients.zh-CN.md)

## 升级与远程连接

- **从 Edge 2.0 迁移**前请备份旧实例，为新版使用独立的安装目录和数据目录。旧版 UNS 目录、Flow 和历史数据需要单独转换和核对。旧架构见 [2.0 分支](https://github.com/FREEZONEX/Tier0-Edge/tree/edge2.0)。
- **Docker 3.0.1 用户**请保留旧镜像、数据卷和备份。直接将旧卷挂载到 3.0.2 会触发 `UPGRADE_APPROVAL_REQUIRED`。请先阅读[升级说明](deploy/docker/README.md#持久化与升级)。
- **连接 Fleet** 前请核实目标站点和令牌来源。[默认站点](deploy/docker/README.md#授权和切换站点)为 `aws-prod`（<https://studio.tier0.app>）。远程控制和元数据写入默认开启，保存连接时还会开启 SSH 授权。远程操作仍需通过权限校验。详见 [Fleet 连接说明](backend/internal/fleetlink/README.md)。

Edge 包含 Fleet 节点客户端，不提供 Fleet 中心管理、企业版项目或容器应用部署功能。

## 从源码构建

准备 Git、Go 1.26.x、Node.js 22.20 或以上及 pnpm 10.13.1。下面的命令从仓库根目录用 Bash 执行。保留 Git 检出目录，打包时会记录当前提交。Go 模块使用仓库内的 `third_party`，其余依赖从公开 Go 和 npm 源获取。

```bash
export GOTOOLCHAIN=go1.26.12
(cd frontend && pnpm install --frozen-lockfile --ignore-scripts && pnpm build:web)
(cd backend && go build -mod=readonly -tags ts_omit_useproxy ./...)
```

<details>
<summary>单独运行后端</summary>

单独运行后端时，请通过安全配置提供独立的 `JWT_SECRET` 和 `ADMIN_INITIAL_PASSWORD`，不要提交到仓库。手动配置 MQTT 服务时请显式提供 `MQTT_BACKEND_PASSWORD`、`EMQX_API_KEY` 和 `EMQX_API_SECRET`。Docker 和原生包会自动配置。

从源码单独启动后端时，设置 `TIER0_RUNTIME_MODE=native`、`APP_RUNTIME_ROOT`（可写持久目录的绝对路径）、`APP_NODE_BINARY`（Node.js 可执行文件的绝对路径）和独立的 `APP_CREDENTIAL_KEY`。可用 `openssl rand -hex 32` 生成密钥，妥善备份并在重启和升级时保持不变。源码包还需将 `APP_NPM_CLI` 和 `APP_PNPM_CLI` 指向 `npm-cli.js` 和 `pnpm.cjs`。使用 `APP_GATEWAY_ACCESS_MODE=path` 可复用 Web 入口。

</details>

<details>
<summary>构建 Linux、Windows 和 macOS 原生安装包</summary>

先构建 Web，再选择一个目标平台执行对应步骤。打包会随 Node.js 一起放入 npm 和 pnpm。可用 `--pnpm <目录>` 指向已解压的 pnpm 10.13.1 包根目录，在 Linux 上构建 Windows 包时也可使用此参数。以下示例使用 Bash，`WORK` 指向仓库外的临时目录。依赖缓存按平台和架构分开，输出目录每次用新路径。可先运行以下命令查看五个目标的版本、组件和站点配置。默认站点为 `aws-prod`。可在打包时加 `--site-profile ali-prod` 切换到阿里云生产站点。

```bash
WORK=$(mktemp -d)
for platform in linux/amd64 linux/arm64 windows/amd64 darwin/arm64 darwin/amd64; do
  node scripts/deploy/package.mjs --edition edge --deployment native --platform "$platform" --plan
done
```

### Linux AMD64 和 ARM64

在与目标架构相同的 Ubuntu 24.04 主机上准备 PostgreSQL 和 TimescaleDB 编译依赖。运行 `bash scripts/deploy/fetch-linux-native.sh --help` 查看工具清单。ARM64 主机将下面的 `arch` 设为 `arm64`。

```bash
arch=amd64
bash scripts/deploy/fetch-linux-native.sh "$WORK/linux-cache" "$arch"
bash scripts/deploy/build-linux-native-binaries.sh "$arch" "$WORK/bin"
node scripts/deploy/package.mjs --edition edge --deployment native \
  --platform "linux/$arch" --cache "$WORK/linux-cache" --binaries "$WORK/bin" --output "$WORK/linux"
bash "$WORK/linux/Tier0-Edge-linux-$arch.run" --check
```

单独运行 `build-linux-native-binaries.sh` 可生成 backend、stream-executor、source-runtime、fleet-agent 和 native-launcher。省略预编译步骤和 `--binaries` 时，打包脚本会自动编译。使用自定义站点时，预编译前也要设置同名的 `TIER0_NATIVE_SITE_PROFILE`。安装步骤见 [Linux 安装说明](deploy/linux-native/README.md)。

### Windows x64

准备 PowerShell 7、7-Zip 和 MinGW-w64（含 windres）。Windows 上构建需要启用 Microsoft Defender 实时防护。Linux x64 主机额外需要 Wine x64，必要时用 `TIER0_WINDOWS_WINE` 指定可执行文件。

```bash
(cd runtime/mqtt-native && npm ci --omit=dev --bin-links=false)
pwsh -NoProfile -File scripts/deploy/fetch-windows-native.ps1 -CacheRoot "$WORK/win-cache"
node scripts/deploy/package.mjs --edition edge --deployment native \
  --platform windows/amd64 --cache "$WORK/win-cache" --output "$WORK/windows"
```

Windows 本机构建的安装程序位于输出目录的 `release/`，Linux 交叉构建的 EXE 位于 `candidate/`。交叉构建后在 Windows 上用 `scripts/deploy/test-windows-native-defender.ps1 -ScanPath` 分别扫描载荷和安装程序，并验证安装启动。参见 [Windows 安装说明](deploy/windows-native/README.txt)。

### macOS Apple Silicon 和 Intel

在 Mac 上准备 Xcode 工具链和 Python 3。Apple Silicon 使用 `arm64`，Intel 使用 `amd64`。

```bash
arch=arm64
bash scripts/deploy/fetch-macos-native.sh "$WORK/mac-cache"
node scripts/deploy/package.mjs --edition edge --deployment native \
  --platform "darwin/$arch" --cache "$WORK/mac-cache" --output "$WORK/mac"
```

Linux x64 交叉构建需要 7-Zip、`rcodesign` 和带 macOS SDK 的 Swift、Clang 交叉工具链。通过 `TIER0_MACOS_SWIFTC` 和 `TIER0_MACOS_CLANG` 指定目标编译器，或配置 `TIER0_MACOS_SDK`、`TIER0_MACOS_SWIFT_ROOT`、`TIER0_MACOS_SWIFT_RESOURCE` 和 `TIER0_MACOS_LD64`。将上面的缓存准备步骤替换为对应架构的命令，再运行相同的打包命令。

```bash
# Apple Silicon 使用脚本内固定校验值的参考 DMG
bash scripts/deploy/prepare-macos-cross-cache.sh "$WORK/mac-cache"

# Intel 需要预先将可信参考包的 SHA-256 写入环境变量 TIER0_MACOS_REFERENCE_SHA256
# bash scripts/deploy/prepare-macos-cross-cache.sh "$WORK/mac-cache" /path/to/Tier0-Edge-v3.0.0-macOS-amd64.dmg amd64
```

交叉构建沿用参考包的 PostgreSQL、TimescaleDB 和 Finder 素材，使用当前源码编译 Tier0 组件。将 DMG 和 SHA256SUMS 一同复制到对应架构的 Mac，运行 `bash scripts/deploy/verify-macos-cross-dmg.sh DMG` 校验。正式签名和公证由发布方完成。参见 [macOS 安装说明](deploy/macos-native/README.txt)。

</details>

## 支持与许可

- [报告问题或提出建议](https://github.com/FREEZONEX/Tier0-Edge/issues)时，请附上 Edge 版本、操作系统和复现步骤。提交日志前请移除凭据。
- [报告安全问题](SECURITY.md) · [贡献指南](CONTRIBUTING.md) · [Apache 2.0 许可证](LICENSE)
- [原生版卸载与数据保留](doc/native-uninstall.md) · [Windows 网络配置](doc/windows-native-network.md)

## 贡献者

感谢[所有为 Tier0 Edge 做出贡献的开发者](https://github.com/FREEZONEX/Tier0-Edge/graphs/contributors)，以及 2.0 版本列出的贡献者。

**Wenhao Yu**, **Liebo**, **Weipeng Dong**, **Kangxi**, **Lifang Sun**, **Minghe Zhuang**, **Wangji Xin**, **Fayue Zheng & Yue Yang**, **Yanqiu Liu**, **Dongdong An**, **Jianan Zhu**
