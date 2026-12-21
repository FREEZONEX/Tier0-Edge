# third_party/gopcua — 内嵌的 gopcua/opcua 源码

本目录存放第三方 Go 库 `github.com/gopcua/opcua` 的完整源码副本，供本仓库直接修改和构建，不再单独维护 fork。

## 上游信息

- 模块路径：`github.com/gopcua/opcua`
- 版本：`v0.9.2`
- 上游仓库：https://github.com/gopcua/opcua
- 引入日期：2026-11-25
- 引入方式：原样复制，未做任何代码修改。`backend/go.mod` 通过 `replace github.com/gopcua/opcua => ../third_party/gopcua/opcua` 指向本副本；导入路径 `github.com/gopcua/opcua/...` 保持不变。

## 许可证

MIT License。上游的原始许可证文本保留在 [`opcua/LICENSE`](opcua/LICENSE)，未做修改。修改或再分发本目录代码时必须继续携带该许可证声明。

## 来源校验

引入时上游模块在 `backend/go.sum` 中的哈希（升级前比对用）：

```
github.com/gopcua/opcua v0.9.2 h1:rJUEwhmqDud8stty6ov5O0V2tvRuzxAN8dI5aerWbz4=
github.com/gopcua/opcua v0.9.2/go.mod h1:Z6aellk0gIzznZd2UX+Syd/hUMBt65gRlTakpGo6se8=
```

## 目录内容与排除项

`opcua/` 内保留了上游 v0.9.2 的全部 Go 包（含 `*_test.go`、`uapolicy/testdata` 测试证书、`schema/` 下被 `go:embed` 引用的 `Opc.Ua.NodeSet2.xml`）、`go.mod`、`go.sum`、`LICENSE`、`README.md`、`CHANGELOG.md`、`SECURITY.md`、`doc.go`。

引入时排除了以下内容（升级时同样不需要恢复）：

| 排除项 | 原因 |
| --- | --- |
| `logo/`、`gopher.png` | 图片资源，README 中的引用多为 GitHub 绝对链接，不影响编译与功能 |
| `.github/` | 上游 CI/issue 模板，在本仓库无意义 |
| `examples/` | 示例程序，不参与库的编译与测试 |
| `cmd/` | 上游代码生成器命令行工具，本仓库不生成其源码 |
| `tests/` | 依赖外部 OPC UA 服务器与 Python 环境的集成测试；例外：`tests/python/generate_cert.go`、`tests/python/py_server.go` 是被 `uasc` 测试 import 的编译期助手，已恢复，见「本地修改记录」 |
| `Makefile`、`generate.sh`、`generate.go` | 上游开发/代码生成流程入口，`generate.go` 仅含 `//go:generate` 指令，不参与编译 |
| `.gitignore` | 含 `*.pem`、`*.crt` 等通配规则，若保留会导致 `uapolicy/testdata/certs/` 下的证书无法入库 |
| `.goreleaser.yml` | 上游发布流水线配置，本仓库不使用 |

编译期依赖检查：上游唯一的 `go:embed` 位于 `schema/uaNodeSet.go`（嵌入 `schema/Opc.Ua.NodeSet2.xml`），该文件已随目录完整保留。

## 本地修改记录

- 2026-11-25：服务端会话与订阅硬化为可安全对外提供服务的状态。原因：托管 OPC UA 服务端会暴露给现场客户端，库的三处默认行为不适合（会话令牌可预测、会话超时与数量不受约束、订阅 ID 可复用覆盖）。改动：`server/session_broker.go` 的会话认证令牌改用 `crypto/rand` 且拒绝零值，会话记录最后活动时间并在 `Session` 查询与 `Expire` 清扫中按协商超时删除过期会话；`server.go` 增加 `sessionsDone` 与 `sweepSessions`（每 15 秒清扫一次，`Close` 停止），构造时把 `maxSessions` 交给会话代理；`server/session_service.go` 在达到会话上限时返回 `BadTooManySessions`；`server/subscription_service.go` 改为单调递增分配订阅 ID；`server/server_config.go` 新增 `SessionLimit(n int) Option` 与 `EndPointURL(url string) Option`（后者支持带资源路径的完整端点 URL）。新增测试：`server/session_lifecycle_test.go`。候选上游 PR。
- 2026-11-25：恢复上游 `tests/python/generate_cert.go` 与 `tests/python/py_server.go` 两个文件（从上游 v0.9.2 模块 zip 原样复制，未改动）。原因：引入时整个 `tests/` 目录被排除，但 `uasc/secure_channel_test.go` 等测试文件 import 了 `github.com/gopcua/opcua/tests/python`（`GenerateCert` 等编译期测试助手），缺包导致 `go test ./uasc/`、`go vet ./uasc/` 无法编译；`py_server.go` 带 `//go:build integration` 标签，默认构建不参与编译。升级新版上游时恢复这两个文件即可。
- 2026-11-25：为安全通道增加对端证书校验钩子 `VerifyRemoteCertificate func(cert []byte) error`（nil 表示不校验）。原因：gopcua 客户端默认信任 OPN 响应里对端自报的证书（`uasc/secure_channel.go` 的 `readChunk` 采用 `SenderCertificate`），签名模式下冒名者可转发明文发现请求后用自己的证书应答安全通道骗过客户端；本仓库的 Source 连接需要服务端证书固定。改动：`uasc/config.go` 增加 `VerifyRemoteCertificate` 字段；`uasc/secure_channel.go` 的 `readChunk` 在 OPN 块完整解码后（通道首次打开与每次令牌续期都经过此路径）、应答该块之前调用回调，返回错误则中止；`Receive` 对已解码出请求 ID 的失败块把错误派发给等待该响应的请求，使 `Open`/续期调用方立即拿到回调错误而不是等到请求超时；根包 `config.go` 增加同名 `Option` 映射到 `sechan` 配置。新增测试：`uasc/secure_channel_verify_test.go`、`config_test.go` 的 `TestVerifyRemoteCertificateOption`。候选上游 PR。
- 2026-11-25：修复服务端安全通道在通道配置没有 `RequestTimeout` 时永远无法通知对端通道关闭的问题。`uasc/secure_channel.go` 的 `sendAsyncWithTimeout` 在写出每个 chunk 前用 `SetWriteDeadline(now+timeout)` 限制写阻塞，而 `server.defaultChannelConfig` 的服务端通道 `RequestTimeout` 为 0，`now+0` 是一个过去的截止时间，写必然以 i/o timeout 失败；错误沿 `SecureChannel.close()` → `channelBroker.Close()` 被丢弃，`CloseSecureChannel` 永远发不出去，客户端在服务端 `Server.Close()` 之后仍停留在 Connected，收不到任何断开信号（本仓库 opcuaruntime 的「设备消失必须使 lease 失效」验收正是因此失败）。修复：timeout <= 0 时不设置写截止时间（无超时语义），> 0 时行为不变。新增测试：`uasc/secure_channel_close_test.go` 的 `TestServerChannelCloseReachesPeer`。候选上游 PR。

- 2026-11-26：新增 `server.Server.SessionNonce(token *ua.NodeID) []byte`，返回在线会话的 server nonce（未知会话为 nil）。原因：托管服务端替换了 `ActivateSession` 处理器并自行校验用户密码，而标准客户端按 OPC UA Part 4 §7.36.3 加密 `[length][password][serverNonce]`；没有 nonce 就无法把尾部 nonce 从密码中剥离，node-opcua 2.186.17 用正确凭据也得到 BadUserAccessDenied（`TestManagedServerNodeClient` 实测）。改动仅 `server/server.go` 一个导出访问器，不改变库原有行为。候选上游 PR。

规则：从现在起，每对本目录下的库源码做任何一处修改，都必须在本节追加一条记录，包含：日期、修改原因、涉及的文件，并尽量将同样的修复以 PR 形式提交回上游 https://github.com/gopcua/opcua 。没有记录的修改不允许合入。

## 升级到新版上游的做法

1. 核对新版发布的变更内容（CHANGELOG、diff），确认新版本的 `go.mod` 声明与 backend 模块（Go 1.25）兼容。
2. 用新版本源码替换 `opcua/` 目录内容，沿用本 README「排除项」的清单（注意保留 `.gitignore` 的排除决定，避免测试证书无法入库）。
3. 核对新版在模块缓存中的哈希（`go mod download github.com/gopcua/opcua@<new>` 后查 `backend/go.sum`），更新上「来源校验」一节，并在「本地修改记录」末尾确认哪些本地补丁需要重新套用。
4. 重新套用本地补丁（如有），逐条补充「本地修改记录」中对应的升级条目。
5. 在 `backend/` 下运行 `go build ./...`、`go vet ./...` 和相关包的 `go test` 验证；`go.sum` 中旧版 `gopcua` 哈希行同步更新。
6. 更新本 README 的版本号与引入日期。
