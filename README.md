# Tier0 Edge

`main` 提供 Tier0 Edge 3.0.2 源码，包含新版 UNS 的 Namespace、Collection、Record、Sample、Source/Stream、Web 工作区、OpenAPI v2 和原生安装包构建脚本。旧版代码在 `edge2.0` 分支。

旧版 UNS 的目录、Flow 和历史数据需要单独转换和核对。验证新版前请备份数据，使用独立的安装和数据目录。参见 [UNS 数据模型](doc/uns-data-model.md) 和 [原生包卸载与数据保留](doc/native-uninstall.md)。

## 源码范围和远程连接

本仓库包含本地采集、告警、原生 Node.js App 管理、应用角色、Launchpad 和 Fleet 节点客户端。Fleet 中心管理、企业版项目和容器应用部署仍不可用，Edge 会拒绝这些功能的兼容路由请求。

连接 Fleet 前请核实目标站点和令牌来源。Edge 首次初始化时允许远程控制和元数据写入，连接页保存时会将这两项和 SSH 授权标志设为开启。远程请求仍需通过会话和操作权限校验。可查看[连接页](frontend/apps/web/src/pages/fleet-management/FleetCenterConnection.tsx)、[本地授权逻辑](backend/internal/domain/cluster/fleet_access.go)和[通道说明](backend/internal/fleetlink/README.md)。

## 运行本地 App

1. 登录 Edge，在用户管理中创建本地账号或用户组。账号和应用角色可离线使用。平台角色决定谁能导入、更新和管理应用。
2. 在 App 页面选择「更多 → 导入应用」，上传可信 ZIP，确认应用角色、环境变量和 UNS 数据授权。可从 [Node.js 示例](runtime/native-app-examples/) 开始。
3. 如果包内的 `roles.json` 声明了应用角色，在应用访问设置或用户管理中把对应角色分配给账号或用户组。如果应用未限制角色，所有有效工作区成员都可以访问。需要限权时，请在导入前确认角色声明。
4. 用户从 Launchpad 打开应用。默认使用 Edge 的 Web 端口和 `/apps/<id>/` 路径。网关对每次访问校验登录会话和应用角色。平台管理员也需匹配受限应用的角色。应用内部的业务操作由应用根据角色自行授权。

**只安装可信应用。** Edge 使用随包提供的 Node.js 直接启动子进程。构建脚本和应用拥有 Edge 服务账号的系统权限，没有独立的系统沙箱。应用的数据凭据和用户的访问角色分别管理。源码包安装依赖时可能访问 npm 仓库，离线环境请使用含运行依赖的预构建包。

本地开发 Agent 可通过 [MCP 部署、测试 Node.js App 并分配角色](doc/local-app-mcp.md)。在 Edge 的 OAuth 页面选择「全部 / Full Access」，核对权限详情中包含本地应用部署和工作区业务角色。只部署应用时，可选「读」并勾选「允许管理和部署本地应用」。请只授权可信客户端，应用代码会以 Edge 服务账号运行。

### 更新从 Cloud 导出的 App

在「应用管理」导入同一来源的新版本 ZIP，确认预览中的新建、复用、更新和保留项。展开更新项可查看具体字段变化。若原 App 在回收站，请先恢复。

- 对包含 `tier0-collections/manifest.json` 的包，Edge 可新建 App 自有表、添加兼容字段和索引。只有新表会导入包内初始记录。旧表中的本地修改和删除都会保留。
- 新版不再声明的表仍保留数据和现有授权。升级不会恢复管理员已撤销的权限。共享表授权、字段收窄或缩短数据保留期等冲突需要单独处理。
- 预览后若表结构或授权发生变化，请重新确认计划。索引或应用启动失败时，已提交的数据会保留，重试不会向已有表重复写入初始记录。

## MQTT 设备账号

在「MQTT 连接」页面可以查看在线客户端和管理设备凭据。Agent 可通过 [MCP 管理设备账号](doc/mqtt-mcp.md)，包括创建、查询、重置密码、启停和删除。普通设备保持原有的业务 Topic 访问规则。

## 登录与密码

Edge 原生安装包和 Docker 镜像全新安装时，管理员账号和初始密码均为 `tier0`。保留数据升级或重装会沿用已有密码。默认凭据是公开的，任何能访问登录页的人都可以在改密前以管理员身份登录。请只在可信网络使用，建议尽快改密。

- macOS 菜单栏或 Windows 托盘的「打开平台」会在本机自动登录。忘记密码时，从本机托盘的「设置 → 设置或重置访问密码」打开一次性页面，直接设置新密码。链接有效期为 5 分钟。
- macOS 和 Windows 原生版支持在运行 Edge 的同一系统账号下，从浏览器直接打开本机首页、Launchpad 和业务 App。请使用 `127.0.0.1` 或 `localhost` 加实际端口。新会话使用 `tier0`，已有会话继续使用当前账号。App 仍校验角色。
- 本机免密信任运行 Edge 的系统账号。请只在可信的个人系统账号下使用，避免多人共用该账号。无法确认浏览器进程、从代理或局域网访问、使用 Linux 或 Docker 版时，仍需登录。
- 在账号安全设置中输入旧密码即可修改。新密码为 8 至 32 个字符，最多 72 个 UTF-8 字节。改密后旧会话失效。本机可从托盘重新「打开平台」，其他设备用新密码登录。
- 登录页和账号设置不会显示当前密码。`state/LOGIN.txt` 只记录安装时的地址和初始凭据，不随改密更新。

## Docker 部署

> 以下命令适用于全新安装。已有 3.0.1 实例请保留原镜像和数据卷，先阅读[跨版本限制](deploy/docker/README.md#持久化与升级)。

[Docker 使用和手动发布说明](deploy/docker/README.md) 包含固定版本的 Compose 配置和独立的本地构建入口。默认镜像为 `registry.cn-hangzhou.aliyuncs.com/tier0-acr-dev/tier0-edge:3.0.2`。请先确认该 Docker 标签已发布，再执行 `docker compose pull && docker compose up -d`。也可以在仓库根目录从源码启动。

```bash
bash deploy/docker/build.sh
export TIER0_EDGE_REPOSITORY=tier0-edge-local
docker compose up -d --no-build --pull never --wait --wait-timeout 200
```

默认访问 <http://127.0.0.1:18080>，新装登录信息见[登录与密码](#登录与密码)。命名卷 `edge-data` 保存数据库及节点身份。通过 Fleet 新同步的账号如需本地密码登录，请由管理员设置密码。新构建默认连接 AWS 生产站点 <https://studio.tier0.app>，参见 [授权和切换站点](deploy/docker/README.md#授权和切换站点)。

## 从源码构建

准备 Git、Go 1.26.x、Node.js 22.20 或以上及 pnpm 10.13.1。下面的命令从仓库根目录执行。保留 Git 检出目录，打包时会记录当前提交。Go 模块使用仓库内的 `third_party`，其余依赖从公开 Go 和 npm 源获取。单独运行后端时，请通过安全配置提供独立的 `JWT_SECRET` 和 `ADMIN_INITIAL_PASSWORD`，不要提交到仓库。手动配置 MQTT 服务时请显式提供 `MQTT_BACKEND_PASSWORD`、`EMQX_API_KEY` 和 `EMQX_API_SECRET`。Docker 和原生包会自动配置。

```bash
export GOTOOLCHAIN=go1.26.12
(cd frontend && pnpm install --frozen-lockfile --ignore-scripts && pnpm build:web)
(cd backend && go build -mod=readonly -tags ts_omit_useproxy ./...)
```

从源码单独启动后端时，设置 `TIER0_RUNTIME_MODE=native`、`APP_RUNTIME_ROOT`（可写持久目录的绝对路径）、`APP_NODE_BINARY`（Node.js 可执行文件的绝对路径）和独立的 `APP_CREDENTIAL_KEY`。可用 `openssl rand -hex 32` 生成密钥，妥善备份并在重启和升级时保持不变。源码包还需将 `APP_NPM_CLI` 和 `APP_PNPM_CLI` 指向 `npm-cli.js` 和 `pnpm.cjs`。使用 `APP_GATEWAY_ACCESS_MODE=path` 可复用 Web 入口。

## 构建原生一键包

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

## 维护打包脚本

维护者可用 `node scripts/deploy/sync-edge-packagers.mjs /path/to/upstream REF --check` 比对指定提交的打包文件。显式指定 `--write` 才会写入干净的检出目录。该工具仅同步列出的打包文件，业务源码和依赖变更需单独审核。
