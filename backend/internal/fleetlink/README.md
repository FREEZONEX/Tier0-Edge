# Fleet 通道与传输扩展

企业版的 `backend/internal/fleetlink` 和 SaaS 的 `share/fleetlink` 共用相同的线协议、协商规则和测试。在 SaaS 仓库运行 `bash scripts/check-fleetlink.sh <企业版仓库路径>` 可检查两份目录是否一致。

| 逻辑通道 | 内置传输 | 成功条件 |
| --- | --- | --- |
| 管理 | 新登记默认 WSS，企业版保留显式 MQTT 5 管理模式 | 接收端校验会话、操作权限、请求标识，返回业务结果 |
| 上报 | 配有 Broker 时走 MQTT 5，可用 WSS 或 TLS 承载。未配置时复用管理 WSS | 心跳与运行状态允许用下一份快照覆盖，不能用它确认命令或数据提交 |
| 数据 | 新登记默认独立 WSS，也可显式使用 HTTPS | WSS 等待提交回执。HTTPS 收到 202 后由 Edge 查询回执。连接中断时按原批次身份恢复 |

注册和短期令牌交换仍走 HTTPS。业务入口保留 OpenAPI 的权限检查和目标节点选择。已协商的协议故障时只重连原通道。旧登记的 HTTPS 回访受原策略限制。

## 如何看懂连接状态

`mqtt5` 表示 MQTT 5.0 消息协议。查看企业版和 SaaS 节点的通道状态时，用 `reportTransport` 判断上报协议，用 `reportCarrier` 判断 MQTT 的连接方式。

| reportTransport | reportCarrier | Edge 出站连接示例 | 上报经过 Broker |
| --- | --- | --- | --- |
| `mqtt5` | `wss` | `wss://center.example/mqtt`，通过 HTTPS 网关传 MQTT 消息 | 是 |
| `mqtt5` | `tls` | `mqtts://broker.example:8883`，直连 MQTT 的 TLS 监听端口 | 是 |
| `wss` | 空 | 复用已建立的 Fleet 管理 WebSocket | 否 |

企业版托管 Broker 通过网关对外公布 WSS 地址。Fleet 拒绝在对外 Broker 地址中配置明文 `mqtt://` 或 `ws://`。托管订阅端使用的私有上游地址单独配置。原生管理和数据 WSS 使用 Fleet 自己的帧格式。

## 新增传输

这里采用编译期注册。两端在进程启动时构造不可变的 `Registry`，运行期间不改写已签名计划的含义。

1. 在本包内实现适配器，在 `provider.go` 的内置列表注册一个 `Provider`。用 `Channels` 声明支持的通道。名称重复、缺失实现或不受支持的组合应当在注册或协商时失败。
2. 使用 Broker 时，由适配器负责端点校验、凭据格式、Edge 凭据签发、Center 订阅身份和拨号。私有订阅地址仅来自本地配置。外部 Broker 的账号和地址都由本地运维配置。每个计划最多绑定一个 Broker。独立的上报凭据不能用于下发命令。
3. 在企业版 `internal/domain/cluster/fleet_provider.go` 绑定实际工厂与配置。数据适配器需声明提交回执的获取方式。使用连接池时，先中断阻塞的连接，等工作线程退出后再回收空闲资源。新增入口时同步接入网关、鉴权和最小权限的发布订阅规则。
4. SaaS 在 `share/fleetrelay` 限定托管计划，在 `service/unssvr/internal/domain/fleetnetwork` 读取部署配置。当前只有 WSS 管理连接使用跨实例归属和路由。新增托管 Broker 还需实现其订阅权限和跨实例凭据校验。
5. 参照 `TestRegistryOpensAdditionalReportProvider` 和企业版的 `TestFleetProviderExtension`，在局部注册表测试新增能力、真实收发、拒绝未知配置及拨号失败。上线前还要验证权限隔离、断线、重复交付和回执丢失。变更签名字段或消息格式时，单独处理协议版本和旧登记兼容。
