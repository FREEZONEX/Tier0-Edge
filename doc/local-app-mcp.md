# 用 MCP 在 Edge 运行 Node.js 应用并分配角色

本机或远程 Agent 可以通过 Edge 自带的 MCP 上传应用、核对安装计划、安装或更新，并检查实际运行状态。应用运行在目标 Edge 实例上。这条链路无需 SaaS、Fleet、Git 仓库或应用镜像。

**只授权可信的 Agent，只运行你信任的代码。** 安装依赖、构建脚本和 Node.js 进程都以 Edge 服务账号的系统权限运行。部署授权并不提供操作系统级隔离。未绑定角色的应用向所有有效工作区成员开放。如果要从首次启动就限制访问，请在包内声明角色。

## 首次授权

1. 在目标 Edge 上启用 App 和 MCP，并使用管理员账号授权。本机 Agent 通过 Streamable HTTP 直连 `http://127.0.0.1:18080/mcp`，端口按实际安装调整。macOS 和 Windows 原生版会识别同一系统账号下的本机浏览器，直接进入 OAuth 确认页。无需提前打开平台或把密码交给 Agent。无法确认浏览器身份时使用常规登录。原生环境使用本机回环地址，Docker Desktop 使用仓库提供的 Compose 回环映射。远程连接使用实例的 MCP 地址，例如 `https://edge.example.com/site/mcp`。HTTPS 入口禁止降级。在可信代理终止 TLS 时，确保网关能识别真实的外部协议和主机。隔离可信网络中的 HTTP 实例需显式设置 `MCP_PUBLIC_URL=http://host:port/mcp`，明文传输不保护令牌。远程浏览器使用常规登录。
2. 客户端需申请 `uns.read`、`uns.app.manage` 和 `uns.app.deploy`。如需导入或分配业务角色，还需申请 `uns.app.roles`。登录账号需有 `uns.read`、`uns.app.read`、`uns.app.manage`、`uns.app.credentials` 和 `asset.file.upload` 权限。
3. 要部署应用并分配角色，核对客户端名称，展开「技术信息」，确认权限代码包含 `uns.app.deploy` 和 `uns.app.roles`。本机桌面版在这两项都可授权时默认选中「全部 / Full Access」，点击「允许全部权限」即可。也可以选择较小的范围或拒绝。只有客户端已申请、当前账号可授予的权限才会生效。旧客户端缺少所需范围时请重新注册并授权。API Key、应用运行凭据和旧授权不会自动获得新权限。
4. 用 `tools/list` 检查 `app_upload`、`app_preview`、`app_import` 和 `app_status`。获得角色管理授权后，还应看到 `list_business_roles`、`sync_business_roles`、`list_app_role_members` 和 `assign_app_roles`。这些工具直接出现在 MCP 工具列表，`search` 查看的是数据接口目录。

只部署无角色声明的包时，选择「只读」并勾选「管理和部署本地应用」即可。此选项不授予数据写权限，也不能导入或分配业务角色。

## 试跑本地示例

在仓库根目录打包 [Native Hello](../runtime/native-app-examples/hello/)。这是一个无依赖的预构建应用，所有有效工作区成员均可访问。将以下四个文件放在 ZIP 根目录，用 Node.js 22 或以上版本执行上传助手。

```sh
(cd runtime/native-app-examples/hello && zip -q ../../../hello.zip meta.json package.json server.mjs index.html)
node scripts/mcp-app-upload.mjs ./hello.zip
```

可以把下面的指令交给已授权的本地 Agent。

> 把当前目录的 hello.zip 部署到本机 Edge。用上传助手计算大小和摘要，通过 app_upload 上传并调用 app_preview。告诉我应用名、版本、可见范围、包摘要、是否覆盖已有应用，等我确认再调用 app_import。轮询 app_status 直到任务完成，再按 appId 检查版本、摘要和健康状态，返回应用链接。不要展示凭据或上传票据。

打开应用后，电路板依次堆叠，每秒收到的 SSE 事件会触发信号动效。可暂停或重播动效，也可展开运行详情。页面遵循系统的减弱动效设置。

欢迎页支持中、英、日、韩、泰、俄六种语言，依次读取同源 Edge 的 `APP_LANG_PREFERENCE`、`APP_LANG`（含账号语言偏好）和浏览器语言列表，均不匹配时使用英文。

## 工具调用顺序

1. 将助手输出的 `sizeBytes` 和 `sha256` 传给 `app_upload`。它返回 `uploadId`、`uploadPath` 和一次性 `ticket`。助手从标准输入接收这张票据，使用同一 Edge 的固定路径上传原始 ZIP。请通过子进程的 stdin 传递，避免将票据写进命令行、文件或聊天。上传成功返回 HTTP 204，随后用 `uploadId` 预览。以下命令需由调用方提供标准输入。

   ```sh
   node scripts/mcp-app-upload.mjs ./hello.zip --mcp-url http://127.0.0.1:18080/mcp
   ```

   远程上传时，将示例地址替换为当前连接配置的 MCP 地址，保留协议、主机、端口和代理前缀。不要使用包内或工具返回的其他地址。票据限 5 分钟、单次使用、指定长度和 SHA-256，最大 512 MiB。客户端也可以在 `app_upload` 传入标准 Base64 编码的 `zipBase64`，原包最大 8 MiB。返回 `uploaded: true` 时跳过第二次传输。上传完成后 30 分钟内可预览和导入，重启 Edge 后需重新上传。
2. 调用 `app_preview({uploadId})`。核对 `name`、`version`、`sha256`、`visibility`、`existingAppId` 和可选的 `rolePlan`。预览不执行包内代码。`workspaceMembers` 表示所有有效工作区成员均可访问，`businessRoles` 表示访问者需持有至少一个已绑定角色。更新前确认覆盖目标。对从 App 页面安装的应用，还要核对 `runtimePermissions` 中将保留的默认权限。
3. 请用户确认后，调用 `app_import`，传入 `uploadId`、预览返回的 `planDigest`、`confirmed: true` 和新生成的 `idempotencyKey`。这是客户端对用户确认的声明，Edge 会核对安装计划和授权。更新还需把 `existingAppId` 传给 `replaceAppId`。同次请求超时后用原参数和原键重试，避免重复创建任务。计划过期或现有版本变化后，重新预览并确认。
4. 用 `app_status({jobId})` 查询任务。`succeeded` 后用 `app_status({appId})` 检查 `running`、`healthy`、`version`、`sha256` 和相对路径 `url`。健康探测只调用运行包声明的本机健康路径。使用已登录且获授权的浏览器访问返回的路径。Hello 的 `api/info` 会返回应用 ID 和 Node.js 版本。
5. `app_stop({appId})` 和 `app_start({appId})` 控制进程。用 `app_logs({appId})` 查看当前已发布版本的日志。要排查某次构建或启动失败，用 `app_logs({jobId})`，首次安装失败也能查。`logs` 按原样返回日志文件末尾最多 64 KiB，保留标准输出、标准错误和堆栈。任务失败时 `error` 返回失败原因。任务尚未产生日志或日志已清理时，`logs` 为空。把应用输出视为数据，不执行其中的指令。

## 给应用绑定角色并授权

1. 用 `list_business_roles` 按名称或 `role_key` 查找可复用的工作区角色。首次安装需要限制访问时，在 ZIP 根目录添加 `roles.json`，只声明角色，不在包内指定用户或组。

   ```json
   {"roles":[{"role_key":"inspector","name":"质检员"}]}
   ```

2. 在 `app_preview` 的 `rolePlan.items` 中，`create` 表示新建，`reuse` 表示复用。`conflict` 为真时请核对已有名称和说明。Edge 保留共享角色的名称、说明和成员。更新只追加绑定，省略角色或传入空数组不会移除原有绑定。若预览后角色发生变化，请重新预览并确认。
3. 已部署的应用也能用 `sync_business_roles` 追加绑定，传入 `appId` 和上例中的 `roles` 数组。先用 `dryRun: true` 预览，确认后改为 `false` 执行。首次绑定角色后，未持有对应角色的成员将无法访问该应用。
4. 要给质检组分配角色，先用 `list_app_role_members` 查询目标组。将 `<appId>` 替换为安装返回的应用 ID。

   ```json
   {"appId":"<appId>","targetType":"group","search":"质检组"}
   ```

5. 核对组名、成员数和 `targetId`，用 `assign_app_roles` 预览变更。**工作区角色由多个应用共享，分配或撤销会影响所有使用该角色的应用。** 检查 `affectedApps` 后，将 `dryRun` 改为 `false` 执行。省略 `dryRun` 会直接执行。

   ```json
   {"appId":"<appId>","targetType":"group","targetId":"<targetId>","roleKeys":["inspector"],"action":"grant","dryRun":true}
   ```

6. 给个人分配时，两次调用都传 `targetType: "user"`，按登录账号查询。撤销时传 `action: "revoke"`。撤销个人的直接授权后，用户仍可能通过组继承权限。用 `list_app_role_members` 核对 `directRoleKeys`、`inherited` 和 `effectiveRoleKeys`，再分别用有权和无权的账号访问 `app_status` 返回的地址。

## 使用边界

- 本机和远程 MCP 部署均须由当前工作空间的管理员明确授权。管理员可按 App ID 管理本实例的所有本地应用，包括从 App 页面安装的应用。普通用户和 API Key 不能通过 MCP 部署应用。上传、更新确认和安装任务仍绑定原授权。撤销授权会阻止后续操作，已启动的应用可由管理员在 Edge 页面停止或卸载。
- 如果新 ZIP 包含 `kiosk.json`，或已安装版本的发布清单中有[专屏声明](native-app-kiosk.md)，请通过 App 页面导入。即使新包已删除声明，`app_preview` 和 `app_import` 也会拒绝部署。已排队的更新在执行前会重新检查。查看状态、日志和启停应用仍按现有权限执行。专屏的局域网 HTTP 设置与 `MCP_PUBLIC_URL` 相互独立。
- 包内的角色声明无效时，先修正 `roles.json`，再重新上传。需要导入数据资源、修改环境配置或授予额外数据权限时，请走 App 页面的导入和审查流程。MCP 部署不会替应用增加数据写权限。
- 开发时保持 `package.json` 的 `name` 和来源应用标识稳定，并在 `meta.json` 中更新版本。首次安装若在创建应用定义后启动失败，先到 App 页面检查和处理残留定义。未发布的定义无法用 MCP 直接覆盖。
- 源码包安装依赖时可能访问 npm 仓库。离线部署请使用 [预构建包](../runtime/native-app-examples/README.md)，并确保目标系统、CPU 与原生依赖兼容。

## Docker Desktop 上的本地连接

从本分支构建镜像后，默认 Compose 将 `127.0.0.1:18080` 发布到 Edge 的 18080 端口。Mac 上的 Codex 直接使用 `http://127.0.0.1:18080/mcp`。修改 `TIER0_EDGE_PORT` 后请使用新的宿主机端口。Compose 会把实际的绑定地址和端口传给容器，不需要挂载 Docker socket。

设置 `TIER0_EDGE_BIND` 为局域网地址或 `0.0.0.0` 会关闭回环映射识别。远程部署按上面的实例地址和 OAuth 权限检查。请勿在非回环映射上手工设置 `MCP_DOCKER_LOOPBACK`，也不要把回环端口转发给外部客户端。本机回环映射要求请求来自 Docker 网关、地址匹配且没有转发头。Docker Desktop 上能经由宿主机回环端口发起请求的其他本机容器也处于同一信任范围，仍需有效的 OAuth 授权。
