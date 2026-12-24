# Cuebo Server

Cuebo 的模块化 Go 服务端。首个模块将 **Codex 和 OpenCode** 暴露为标准 **A2A 1.0** Agent，App 可通过 SSH 隧道访问。

服务端基础层不依赖 A2A。文件、终端等后续能力可作为独立模块加入，共享认证、HTTP 路由和生命周期。目前只实现 Agent 模块。

## 当前能力

- 官方 `a2a-go/v2` SDK 实现 JSON-RPC 和 HTTP+JSON（REST）两种标准绑定。
- Agent Card、发送消息、流式输出、任务查询与列表、取消、任务重新订阅。
- 同一 `contextId` 复用原生会话；同一会话串行执行，不同会话允许并发。
- SQLite 保存任务快照、消息去重记录、事件和原生会话映射。
- HTTP / SSE 断开只停止观察，Agent 在服务端继续运行。
- 审批使用标准 `input-required` 状态；用带相同 `taskId` 的用户消息回复 `approve`、`approve-session` 或 `deny`。
- 首次启动生成持久化 Host ID 和 Bearer Token；默认只监听回环地址。

输入和产物目前只声明 `text/plain`。推送通知、图片/文件传输、跨机器调度、Claude、DSH 尚未实现。可选能力未实现时返回标准 A2A 错误。

## 环境

- Go 1.26+；首批支持 macOS / Linux，无需 CGO。
- Codex：安装支持 `codex app-server` 的 CLI，并在服务端配置有效的登录和模型。
- OpenCode：已运行的 v2 原生 API 服务；验证版本为 2.6.4。旧版 v1 API 不在本版支持范围内。

Codex 由服务端按回合启动 app-server 并保存线程映射。OpenCode 当前连接独立运行的 `opencode serve`，网关不修改其全局配置，也不负责安装或升级它。

## 启动

```sh
go build -o bin/cuebo-server ./cmd/cuebo-server
go build -o bin/cuebo-client ./cmd/cuebo-client
cp config.example.json config.local.json
```

编辑 `config.local.json`：为每个 Agent 设置工作目录，按需设置 Codex `command`（支持绝对路径）和 `model`。模型必须是当前登录账号可用的模型，不会自动切换提供方。`listen` 支持 `127.0.0.1:0` 自动分配端口。

OpenCode 可以在另一终端运行：

```sh
# 按自己的部署方式提供 OpenCode 服务密码；两个进程使用同一个值。
export OPENCODE_SERVER_PASSWORD='your-local-server-password'
opencode serve --hostname 127.0.0.1 --port 4096
```

在启动 Cuebo Server 的终端中设置相同环境变量，然后运行：

```sh
./bin/cuebo-server -config config.local.json
```

网关自己的 Token 在 `.state/token`，不是 OpenCode 的密码。可删除示例配置中的任一 Agent，仅启用所需后端。一个数据目录只能有一个服务进程。

## 标准 A2A 接入

| Agent | Agent Card | JSON-RPC | REST 基址 |
|---|---|---|---|
| Codex | `/agents/codex/.well-known/agent-card.json` | `/agents/codex/a2a` | `/agents/codex/rest` |
| OpenCode | `/agents/opencode/.well-known/agent-card.json` | `/agents/opencode/a2a` | `/agents/opencode/rest` |

Agent Card 可公开发现，任务 API 需要 `Authorization: Bearer <.state/token>`。支持的协议版本、绑定和能力均在 Card 中声明。任意兼容 A2A 1.0 的客户端都可以接入，无需 Cuebo 私有 SDK。

```sh
./bin/cuebo-client \
  -card http://127.0.0.1:7340/agents/codex/.well-known/agent-card.json \
  -token-file .state/token \
  -prompt '检查这个项目并描述它的结构'
```

客户端默认输出标准 A2A 流式事件。还提供 `-action send|get|list|subscribe|cancel`、`-task`、`-context` 和 `-binding HTTP+JSON`，便于验证；观察超时不会发起任务取消。

## 通过 SSH 使用

```sh
ssh -N -L 17340:127.0.0.1:7340 user@server
```

客户端连接 `http://127.0.0.1:17340/agents/codex/.well-known/agent-card.json`。Agent Card 使用实际请求的回环地址生成接口 URL，因此可以适配不同的本地转发端口。Host ID 和会话身份保存在服务端，独立于 SSH 连接。

通过已授权的 SSH / 文件传输通道读取或传递服务端 `.state/token`，作为 A2A Bearer 凭据。SSH 只负责部署与传输；服务进程应由 `launchd`、`systemd --user` 等宿主管理器持有，以便手机离开后继续工作。

## 生命周期与边界

- 客户端断开：任务继续，使用 `GetTask` 或 `SubscribeToTask` 接回。
- 主动取消：调用原生取消，确认后更新状态；未确认会报告失败，不提前显示已取消。
- 正常服务退出：尝试取消本服务正在执行的工作，然后关闭 HTTP 服务。
- 服务崩溃 / 重启：保留历史与原生会话映射；将未完成任务标记为失败并明确报告原生结果未确认，**不会自动重发**。当前不承诺在网关重启后继续托管原生在途回合。检查原生会话后，可在同一个 A2A context 中继续。
- 重复消息 ID：同内容复用已有任务；不同内容拒绝，不重复派发。保证范围是该网关的持久化消息登记；不宣称跨进程故障的原生 exactly-once。
- 每个 Agent 最多同时运行 8 个会话；同一 context 有任务时，新的独立任务会被明确拒绝。
- 单次 HTTP 请求限制 1 MiB。当前为单用户服务；不提供多租户权限隔离或完整命令沙箱。原生 Agent 的权限配置仍然生效。

## 模块结构

```text
cmd/cuebo-server/          服务入口与进程生命周期
cmd/cuebo-client/          官方 SDK 的标准 A2A 示例客户端
internal/host/            通用路由、认证、Host ID、模块接口、目录锁
internal/config/          本地部署配置
internal/agents/          Agent 任务管理、会话与 A2A 协议适配
internal/agents/backend/  Codex app-server / OpenCode v2 原生适配
internal/agents/store/    Agent 模块的 SQLite 存储
```

基础接口是 `host.Module`：提供能力描述、路由和关闭方法。新增服务模块无需依赖 A2A，也无需修改 Agent 适配器。`GET /healthz` 用于存活检查；经过认证的 `GET /v1/capabilities` 用于服务端模块发现，**不是 Agent 任务协议的必要步骤**。

## 验证

```sh
go test -race ./...
go vet ./...
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./cmd/cuebo-server
```

自动测试使用官方 A2A 客户端进行协议往返，并验证断线、去重、审批、原生取消、重启和 SSH 转发地址行为。原生协议测试使用可控的子进程 / HTTP fixture；真实模型调用结果另见 [验证记录](docs/verification.md)，两者不混称。
