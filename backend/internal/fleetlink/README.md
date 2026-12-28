# Edge 的 Fleet 通道

本目录提供 Edge 客户端和共享线协议。连接到 Fleet 后，Edge 使用协商的传输建立出站连接，接收授权请求并发送状态和数据。

| 逻辑通道 | 内置传输 | 成功条件 |
| --- | --- | --- |
| 管理 | 新登记默认 WSS，也可显式使用 MQTT 5 | 接收端校验会话、操作权限、请求标识，返回业务结果 |
| 上报 | 配有 Broker 时走 MQTT 5，可用 WSS 或 TLS 承载。未配置时复用管理 WSS | 心跳与运行状态允许用下一份快照覆盖，不能用它确认命令或数据提交 |
| 数据 | 新登记默认独立 WSS，也可显式使用 HTTPS | 两种协议都等待 Sample 提交回执。结果不明时，Edge 按原批次查证或重试。普通 Collection 写请求可协商 Zstd |

注册和短期令牌交换走 HTTPS。已协商的协议故障时只重连原通道。旧登记的 HTTPS 回访受原策略限制。

## 如何看懂连接状态

`mqtt5` 表示 MQTT 5.0 消息协议。查看连接状态时，用 `reportTransport` 判断上报协议，用 `reportCarrier` 判断 MQTT 的连接方式。

| reportTransport | reportCarrier | Edge 出站连接示例 | 上报经过 Broker |
| --- | --- | --- | --- |
| `mqtt5` | `wss` | `wss://center.example/mqtt`，通过 HTTPS 网关传 MQTT 消息 | 是 |
| `mqtt5` | `tls` | `mqtts://broker.example:8883`，直连 MQTT 的 TLS 监听端口 | 是 |
| `wss` | 空 | 复用已建立的 Fleet 管理 WebSocket | 否 |

对外 Broker 地址必须使用加密传输。原生管理和数据 WSS 使用 Fleet 的帧格式。

修改通道时需验证端点、会话和操作权限，并测试连接中断、重复交付和回执丢失时的重试。签名字段和帧格式的变更需兼容已登记的节点。
