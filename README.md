# Tier0 Edge

`main` 提供 Tier0 Edge 3.0.1 源码，包含新版 UNS 的 Namespace、Collection、Record、Sample、Source/Stream、Web 工作区、OpenAPI v2 和原生安装包构建脚本。旧版代码在 `edge2.0` 分支。

旧版 UNS 的目录、Flow 和历史数据需要单独转换和核对。验证新版前请备份数据，使用独立的安装和数据目录。参见 [UNS 数据模型](doc/uns-data-model.md) 和 [原生包卸载与数据保留](doc/native-uninstall.md)。

## 源码范围和远程连接

本仓库包含本地采集、告警和 Fleet 节点客户端。Fleet 中心管理、企业应用部署和 Launchpad 在 Edge 上不可用。共享 API 契约保留了部分兼容路由，Edge 会拒绝对应的管理请求。

连接 Fleet 前请核实目标站点和令牌来源。Edge 首次初始化时允许远程控制和元数据写入，连接页保存时会将这两项和 SSH 授权标志设为开启。远程请求仍需通过会话和操作权限校验。可查看[连接页](frontend/apps/web/src/pages/fleet-management/FleetCenterConnection.tsx)、[本地授权逻辑](backend/internal/domain/cluster/fleet_access.go)和[通道说明](backend/internal/fleetlink/README.md)。

## Docker 部署

[Docker 使用和手动发布说明](deploy/docker/README.md) 包含固定版本的 Compose 配置和独立的本地构建入口。默认镜像为 `registry.cn-hangzhou.aliyuncs.com/tier0-acr-dev/tier0-edge:3.0.1`。发布说明确认版本可用后，可直接执行 `docker compose pull && docker compose up -d`。首次镜像发布前，在仓库根目录从源码启动。

```bash
bash deploy/docker/build.sh
export TIER0_EDGE_REPOSITORY=tier0-edge-local
docker compose up -d --no-build --pull never --wait --wait-timeout 200
```

默认访问 <http://127.0.0.1:18080>，新装管理员账号为 `tier0`。在可信终端运行 `docker compose exec edge cat /var/lib/postgresql/data/edge/state/LOGIN.txt` 查看本次安装生成的初始密码，首次登录后请修改。命名卷 `edge-data` 保存数据库及节点身份。通过 Fleet 新同步的账号如需本地密码登录，请由管理员设置密码。新构建默认连接 AWS 生产站点 <https://studio.tier0.app>，参见 [授权和切换站点](deploy/docker/README.md#授权和切换站点)。

## 从源码构建

准备 Git、Go 1.26.x、Node.js 22.20 或以上及 pnpm 10.13.1。下面的命令从仓库根目录执行。保留 Git 检出目录，打包时会记录当前提交。Go 模块使用仓库内的 `third_party`，其余依赖从公开 Go 和 npm 源获取。单独运行后端时，请通过安全配置提供独立的 `JWT_SECRET` 和 `ADMIN_INITIAL_PASSWORD`，不要提交到仓库。手动配置 MQTT 服务时请显式提供 `MQTT_BACKEND_PASSWORD`、`EMQX_API_KEY` 和 `EMQX_API_SECRET`。Docker 和原生包会自动配置。

```bash
export GOTOOLCHAIN=go1.26.12
(cd frontend && pnpm install --frozen-lockfile --ignore-scripts && pnpm build:web)
(cd backend && go build -mod=readonly -tags ts_omit_useproxy ./...)
```

## 构建原生一键包

先构建 Web，再选择一个目标平台执行对应步骤。以下示例使用 Bash，`WORK` 指向仓库外的临时目录。依赖缓存按平台和架构分开，输出目录每次用新路径。可先运行以下命令查看五个目标的版本、组件和站点配置。默认站点为 `aws-prod`。可在打包时加 `--site-profile ali-prod` 切换到阿里云生产站点。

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
