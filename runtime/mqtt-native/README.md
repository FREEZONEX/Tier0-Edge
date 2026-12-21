# Native MQTT adapter

Windows、macOS、Linux 原生安装包和 Edge 单容器镜像共用的轻量 MQTT 适配器。

采用 Aedes 1.2.0 + ws，MQTT 3.1.1，TCP/WS 均仅监听回环地址。内部 Backend
凭据由安装器随机生成；其他连接调用现有 `/api/core/mqtt/auth`，发布/订阅调用
`/api/core/mqtt/acl`，超时或异常默认拒绝。

Backend 使用 Basic 认证访问回环管理接口。列表和按 ID 断开均排除系统及内部客户端。

- `GET /api/v5/clients` 返回在线会话，支持 `page`、`limit`（1–100）、`conn_state=connected` 和 `like_clientid`。
- `DELETE /api/v5/clients/:id` 断开指定 Client ID 的连接。
- `DELETE /api/v5/clients?username=...` 按认证结果中的 `deviceUsername` 断开该普通设备的全部在线连接，包括随机后缀的 Client ID。没有匹配连接时也返回 HTTP 204。

会话、retained、离线队列仅保存在内存，不具备 EMQX 集群或 MQTT 5 能力；
验证包尚未声明生产兼容。客户端 auth、QoS1 pub/sub 和 WS 在验收中验证。
启动入口为 `server.mjs`，环境参数由 `native-launcher` 提供，不在这里维护固定密码。

从仓库根目录运行 `npm ci --prefix runtime/mqtt-native` 和 `node --test scripts/mqtt-native.test.mjs`，在临时回环端口验证 TCP 与 WebSocket 会话管理。
