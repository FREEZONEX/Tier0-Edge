# Tier0 Edge Docker

一个容器运行 Linux 版 Edge 的五个程序和所需服务。程序身份为 `edge/native`，Docker 管理容器生命周期，使用内置的 PostgreSQL 17、TimescaleDB、NATS 和 MQTT。无需挂载 Docker socket 或准备外部数据库。只向宿主机发布 Web 端口，默认绑定在 `127.0.0.1:18080`。请使用 Linux 容器和 Docker Compose v2。

## 运行 App

Edge 在同一容器内使用内置 Node.js 启动各个 App，通过 `/apps/<id>/` 对外提供服务。请仅安装可信 App，所有 App 都以容器内的 Edge 服务账号运行。应用安装和运行数据保存在 `edge-data` 卷中。

源码 ZIP 可使用随包提供的 npm、pnpm，首次安装依赖可能需要访问包仓库。离线安装请使用包含运行依赖和直接入口的预构建包。含原生扩展的 App 需匹配容器的 Linux 架构、musl 和 Node.js 主版本。

## 使用正式镜像

> 以下启动示例适用于全新安装。已有 3.0.1 实例请先阅读[跨版本限制](#持久化与升级)。

`compose.yaml` 默认拉取 `registry.cn-hangzhou.aliyuncs.com/tier0-acr-dev/tier0-edge:3.0.2`。这个公开命名空间支持匿名拉取。Docker 镜像和原生安装包独立发布。请以 Docker 发布记录为准，标签尚未发布时可按下一节从源码构建。发布后，在仓库根目录运行以下命令。

```bash
docker compose pull
docker compose up -d --no-build --wait --wait-timeout 200
docker compose ps
```

打开 <http://127.0.0.1:18080>。新装管理员账号和初始密码均为 `tier0`。改密前，能访问登录页的人都可使用默认凭据管理设备。建议在向其他设备开放端口前，在账号安全设置中改密。保留旧数据卷不会重置密码。请保护好数据卷及其备份。可在仓库根目录的 `.env` 设置 `TIER0_EDGE_REPOSITORY`（镜像仓库地址，含主机和路径，不含标签）、`TIER0_EDGE_PORT` 或 `TIER0_EDGE_BIND`。建议保留回环绑定，在远程服务器上使用 SSH 隧道访问。查看日志可用 `docker compose logs edge`，各服务的详细日志在容器内 `/var/lib/postgresql/data/edge/logs`。

## 独立本地构建

准备 Bash、Docker BuildKit 和 Compose v2。构建需要访问公开镜像仓库、Alpine 软件包源、Go 和 npm 源。无需预装 Go、Node 或登录私有仓库。示例在本机架构编译。

```bash
bash deploy/docker/build.sh
export TIER0_EDGE_REPOSITORY=tier0-edge-local
docker compose up -d --no-build --pull never --wait --wait-timeout 200
```

可以通过 `GO_IMAGE`、`NODE_IMAGE`、`NATS_IMAGE`、`DB_IMAGE` 和 `GOPROXY` 配置兼容的公开来源。Node 与数据库镜像需要匹配的 Alpine 运行库，数据库镜像需要 PostgreSQL 17、TimescaleDB 和 pgvector。构建上下文不需要 Git 历史或认证文件。调试构建的版本标记为 `local`。

最终系统包来自 `DB_IMAGE`。构建时会更新 BusyBox 及其子包、Kerberos 和 SQLite 运行库。若镜像源缺少 Dockerfile 要求的修复版本，请更新镜像源后重新构建。发布前请对最终镜像复扫，并核对数据库扩展及应用启动情况。

## 授权和切换站点

首次连接时在终端运行下列命令，打开终端给出的链接或扫描二维码，在对应的 Studio 登录并选择工作区授权。请勿分享授权链接。完成后可在 Studio 的 Fleet 节点详情核对在线状态。

```bash
docker compose exec edge ./native-launcher --root /var/lib/postgresql/data/edge --connection connect
docker compose exec edge ./native-launcher --root /var/lib/postgresql/data/edge --connection summary
```

要主动断开，可将最后一条命令的 `summary` 换成 `disconnect`。断开后本地数据保留。

| 构建参数 `SITE_PROFILE` | 授权站点 |
| --- | --- |
| `aws-prod`（默认） | <https://studio.tier0.app> |
| `ali-prod` | <https://studio.tier0.cn> |

授权站点写入镜像，运行时修改 Compose 环境变量不会切换站点。镜像仓库和授权站点独立。切换时给新镜像和 Compose 项目分别命名，让原有数据卷和绑定保持不变。以下示例启动阿里云生产环境。退出子 Shell 后可用同样的环境变量再次管理该项目。

```bash
(
  export COMPOSE_PROJECT_NAME=tier0-edge-ali-prod TIER0_EDGE_PORT=18081
  export TIER0_EDGE_REPOSITORY=tier0-edge-ali-prod
  SITE_PROFILE=ali-prod TIER0_EDGE_LOCAL_REPOSITORY="$TIER0_EDGE_REPOSITORY" bash deploy/docker/build.sh
  docker compose up -d --no-build --pull never --wait --wait-timeout 200
  docker compose exec edge ./native-launcher --root /var/lib/postgresql/data/edge --connection connect
)
```

## 持久化与升级

**3.0.1 → 3.0.2** 直接将 3.0.1 数据卷挂载到 3.0.2 会触发 `UPGRADE_APPROVAL_REQUIRED`，业务服务无法启动。请保留原镜像、数据卷和备份，等待对应的迁移流程。不要删除安装状态文件或数据卷来绕过检查。如需并行试用，请使用独立的 Compose 项目名、数据卷和宿主机端口。

命名卷 `edge-data` 保存数据库、文件、密钥、日志和节点身份。保留相同的 Compose 项目名和卷，执行 `docker compose down` 后可重新启动。删除卷会丢失数据。运行实例之间不要共享一个数据卷。更换版本前先停止服务并备份整个卷。旧版 Edge 2.0 和开发环境的数据请独立迁移。相同版本号、不同源码提交的包不能直接复用同一份数据。Docker 实例不支持 Fleet 的原生安装包在线升级。跨版本切换请遵循目标版本的迁移说明，勿直接替换挂载旧卷的镜像。

## 手动发布

仅在决定正式发版时执行。正式镜像使用 `aws-prod`。下列命令以单一架构为例。每个正式版本对应唯一的源码提交和镜像标签，保留历史标签。发布前确认基础镜像及其再分发许可、扫描结果和目标仓库权限，并核对 `deploy/.env.default`、Dockerfile 版本标签及 Compose 版本。普通合并不会触发构建或推送。

1. 从已审核的 `main` 构建。脚本检查工作树与 `origin/main`，用该提交的 Git 归档作为构建上下文。验证需要 Python 3，临时 Compose 项目只使用自己的随机端口和数据卷，结束后会删除测试卷。

```bash
git fetch origin main
git switch main
git pull --ff-only origin main
git rev-parse HEAD
bash deploy/docker/build.sh --release
bash deploy/docker/smoke.sh tier0-edge-local
```

2. 检查构建输出的版本、架构、revision 和镜像内容。通过后，将待发布镜像打上同版本标签。首次发布前确认目标地址和历史版本保留策略。公开命名空间首次推送将自动建仓，镜像内容对互联网可见。确认该标签尚未使用。网络或权限错误不能证明标签不存在。使用 Skopeo 读取仓库外、权限受限的认证文件。

```bash
export TIER0_EDGE_REPOSITORY=registry.cn-hangzhou.aliyuncs.com/tier0-acr-dev/tier0-edge
export REGISTRY_AUTH_FILE='<仓库外的认证文件路径>'
version=$(sed -n 's/^PRODUCT_VERSION=//p' deploy/.env.default)
target="$TIER0_EDGE_REPOSITORY:$version"
local_image="tier0-edge-local:$version"
arch=$(docker image inspect "$local_image" --format '{{.Architecture}}')
docker image inspect "$local_image" --format '{{.Os}}/{{.Architecture}} {{json .Config.Labels}}'
docker history --no-trunc "$local_image"
skopeo inspect --no-creds --no-tags "docker://$target"
```

3. 仅在确认可发布新标签后显式推送。验证脚本会匿名读取标签和 digest，对比推送回执及架构。若要同时提供多种架构，应分别验收后发布多架构索引，逐平台记录摘要，避免向同一个标签依次覆盖推送。

```bash
set -eu
docker tag "$local_image" "$target"
work=$(mktemp -d)
docker image save -o "$work/edge.tar" "$target"
receipt="$work/digest"
skopeo copy --dest-authfile "$REGISTRY_AUTH_FILE" --digestfile "$receipt" \
  "docker-archive:$work/edge.tar" "docker://$target"
bash deploy/docker/verify-image.sh "$TIER0_EDGE_REPOSITORY" "$version" "$arch" "$(cat "$receipt")"
rm -f "$receipt" "$work/edge.tar"
rmdir "$work"
```

将仓库名、版本、Git 提交、架构、digest 及验收结果写入发布说明。验收完成前不要宣布正式可用。
