# 用 MCP 管理 Edge 的 MQTT 设备账号

在 Edge 使用内置 MQTT 服务时，用浏览器登录 MCP 并选择「全部 / Full Access」。已有授权不会自动增加权限，需要在客户端重新登录。只管理设备时也可以选择「读」并勾选「管理 MQTT 设备账号」。

客户端需要 OAuth 范围 `uns.read` 和 `mqtt.manage`，登录账号需要 `uns.read`、`mqtt.auth.manage`、`mqtt.auth.write`。每次调用都会复核授权。删除还需要 `mqtt.auth.delete`。应用凭据和 API Key 无法使用这些工具。

| 工具 | 参数与结果 |
| --- | --- |
| `list_mqtt_devices` | 可选 `keyword`，每页至多 50 条。将返回的 `nextOffset` 作为下一次的 `offset`。 |
| `create_mqtt_device` | 必填 `name`，可选 `description` 和 `clientIdRandomSuffixEnabled`。返回设备 ID、Client ID、用户名和新密码。 |
| `reset_mqtt_device_password` | 用 `deviceId` 生成新密码，原密码随即失效。 |
| `set_mqtt_device_enabled` | 传入 `deviceId` 和布尔值 `enabled`。停用会拒绝登录，再次启用可使用当前密码。 |
| `delete_mqtt_device` | 用 `deviceId` 删除设备账号。 |

请原样传递字符串 `deviceId`。设备账号与系统账号、节点连接分开管理。设备密码只随创建或重置结果返回，直接交给安全的凭据存储或设备配置，避免输出到对话、日志和源码。结果不确定时先查设备列表，避免重复创建账号。

重置密码、停用或删除会断开这个账号在内置 Broker 上的所有在线连接，包括使用随机后缀的客户端。若返回 `sessionsRevoked: false`，账号变更已经保存，但断开连接未确认。请在「MQTT 连接」页面核对并断开旧会话。账号启用状态与客户端当前是否在线分别显示。

普通设备沿用现有业务 Topic 访问规则。分开创建设备账号可独立重置和停用凭据，账号之间没有按业务 Topic 隔离。
