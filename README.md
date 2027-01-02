# Cuebo Server

Cuebo 的模块化 Go 服务端。Agent 模块通过 **A2A 1.0** 提供 Codex、OpenCode、Claude Code 和 DeepSeek Harness。App 可通过 SSH 隧道访问。

服务端基础层不依赖 A2A。文件、终端等后续能力可作为独立模块加入，共享认证、HTTP 路由和生命周期。目前提供 Agent 与 App 工具桥接两个模块。

## 当前能力

- 官方 `a2a-go/v2` SDK 实现 JSON-RPC 和 HTTP+JSON（REST）两种标准绑定。
- Agent Card、发送消息、流式输出、任务查询与列表、取消、任务重新订阅。
- 同一 `contextId` 复用原生会话；同一会话串行执行，不同会话允许并发。
- [手动导入电脑会话与查询用量](docs/sessions.md)支持 Codex、OpenCode 和 Claude Code。DeepSeek Harness 支持通过同一 `contextId` 续聊。
- SQLite 保存任务快照、消息去重记录、事件和原生会话映射。
- HTTP / SSE 断开只停止观察，Agent 在服务端继续运行。
- 原生思考与工具/命令事件持久化，支持按游标完整补拉，便于 App 退出后恢复过程记录。详见 [事件日志扩展](docs/progress.md)。
- 审批使用标准 `input-required` 状态；用带相同 `taskId` 的用户消息回复 `approve`、`approve-session` 或 `deny`。
- 通过独立的 App 工具桥接模块，把 App 已启用、已授权的工具作为会话专属 MCP 服务交给各原生 Agent。详见 [App 工具桥接](docs/app-tools.md)。
- 首次启动生成持久化 Host ID 和 Bearer Token；默认只监听回环地址。

支持标准 A2A 文本与内联文件（Raw Part，含 `mediaType` / `filename`）。图片、PDF、文本、代码及其他文件会保存到服务端工作目录并交给原生 Agent；实际解析能力取决于模型和宿主工具。Codex 的常见图片使用原生 `localImage`，OpenCode 使用原生文件附件。不会自动下载客户端提供的文件 URL。

每次输入最多 16 个文件、合计 16 MiB；生成文件同样最多 16 个、合计 16 MiB。Agent 将交付文件写入该任务专用输出目录，服务端以标准 A2A 文件产物返回。只收集这个目录内的常规文件，不跟随输出符号链接，不扫描整个项目。`.cuebo/` 保存附件与交付物，并用内部 `.gitignore` 排除日常 Git 提交；文件保留供后续会话使用，需按宿主磁盘策略定期清理。

OpenCode v2 的 `form.created` 及待答表单查询已桥接为 `input-required`，使用可选的结构化输入扩展传递 JSON Schema。选项和文本回复回到同一个原生表单；漏收 SSE 事件也会从原生接口恢复询问。

支持从原生服务查询模型并在下一次请求切换模型，保持同一 A2A context 和原生会话；不修改原生全局模型配置。模型选择通过 [可选扩展](docs/model-selection.md) 传递，普通 A2A 客户端不需使用它。

推送通知和跨机器调度尚未实现。

## 环境

- 下载预编译包即可运行，支持 macOS / Linux 的 arm64 和 amd64，无需 Go 或 CGO。源码构建需要 Go 1.26+。
- Codex：安装支持 `codex app-server` 的 CLI，并在服务端配置有效的登录和模型。
- OpenCode：安装并配置 v2 CLI；验证版本为 2.6.4。旧版 v1 API 不在本版支持范围内。
- Claude Code 使用 `claude` CLI。请在服务用户下完成登录或通过服务进程环境提供 `ANTHROPIC_API_KEY`。
- Claude Agent Card 的 `claude-auth/v1` 扩展提供 `params.authUrl`，对应 `GET /agents/{id}/auth`。客户端使用服务端 Bearer 凭据查询。服务端在 Agent 工作目录运行 `claude auth status --json`，只返回登录状态和认证方式。用户通过 SSH 在宿主机运行 `claude auth login` 完成登录，然后重新检查状态。
- DeepSeek Harness 使用 `dsh --profile sdk`。通过 npm 安装 [DeepSeek Harness](https://github.com/deepseek-ai/deepseek-harness) 时，请在执行 `service configure` 或 `service install` 的终端中将兼容的 Node.js 放在 `PATH` 首位。对于通过 `/usr/bin/env node` 启动的脚本，服务端会把 Node.js 的绝对路径保存到 `dsh_node`。更换 Node.js 后重新配置即可更新路径。
- 用运行服务的系统账号打开 `dsh web`，在模型设置中保存 DeepSeek API Key。也可以直接在服务进程环境设置 `DEEPSEEK_API_KEY`。登录服务可能不会继承终端的环境变量。设置密钥和运行服务时应使用同一持久化的 `DSH_HOME`，npm 版默认为 `~/.dsh`。使用 Python 打包的运行时需显式设置该目录。

Claude Code 和 DeepSeek Harness 每轮启动一个独立进程。服务端用已保存的原生会话 ID 续聊。Claude 按文本增量输出，DeepSeek 在每个原生助手消息完成时更新答案。两者都支持工具进度、用户提问和取消。原生工具需要确认时，`approve` 和 `approve-session` 都只授权本次操作。

DeepSeek 默认使用 `deepseek-official` 的 `deepseek-flash`。工作区内的操作遵循原生 `workspace-write` 预设，`approval_policy: untrusted` 使用 `read-only`。`never` 拒绝需要额外审批的调用。不要把模型密钥写进 Agent 配置。

Codex 为每个会话复用常驻 app-server；模型、历史和用量查询复用独立的控制进程。不同会话的事件、审批与取消分别处理。空闲进程在 5 分钟后回收，进程池优先回收空闲实例，保留活跃任务；原生进程退出后，下次请求重新启动并恢复已保存的线程，不自动重放结果不明的回合。

OpenCode 的 `endpoint` 留空时，由服务端自动启动并管理 `opencode serve`，随机生成内部密码；也可连接已有的原生 API 服务。不会安装或升级原生 CLI，也不会修改其全局配置。启用 App 工具时，OpenCode 使用独立的受管实例隔离每个会话的 MCP 工具目录，即使常规请求配置了外部 endpoint；因此宿主仍需安装 v2.6.4 或更高版本的 CLI。

## 安装预编译版本

从 [Releases](https://github.com/cuebo/cuebo-server/releases) 下载对应平台的压缩包及 `SHA256SUMS`，校验后解压。App 的实验性远程 Agent 页面也能通过已配置的 SSH 环境完成下载、校验和安装。

```sh
./cuebo-server service install --backend codex --workspace /absolute/project --port 7340
./cuebo-server service status
# 添加 OpenCode，可复用同一服务和端口；配置更新会正常重启服务。
./cuebo-server service install --backend opencode --workspace /absolute/project --port 7340
./cuebo-server service install --backend claude --workspace /absolute/project --port 7340
./cuebo-server service install --backend dsh --workspace /absolute/project --port 7340
```

默认目录为 `~/.local/share/cuebo-server`。安装优先注册 macOS 用户 launchd / Linux systemd --user；宿主不支持时退回脱离 SSH 的后台进程，返回 `serviceMode: detached`，该模式不保证重启或注销后自动恢复。原生 Agent 必须已安装、登录并配置模型。不会要求管理员权限。

`service connection --backend codex` 只返回连接信息；原生客户端建立私密连接时可显式加 `--credentials` 取得 Bearer Token。不要将这个输出交给模型或保存到对话。App 将其直接写入系统凭据存储。

## 源码启动

```sh
go build -o bin/cuebo-server ./cmd/cuebo-server
go build -o bin/cuebo-client ./cmd/cuebo-client
cp config.example.json config.local.json
```

编辑 `config.local.json`：为每个 Agent 设置工作目录，按需设置 Codex `command`（支持绝对路径）和 `model`。模型必须是当前登录账号可用的模型，不会自动切换提供方。`listen` 支持 `127.0.0.1:0` 自动分配端口。

示例配置中的 OpenCode `endpoint` 可设为空以自动管理。也可以在另一终端运行独立服务：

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
| Claude Code | `/agents/claude/.well-known/agent-card.json` | `/agents/claude/a2a` | `/agents/claude/rest` |
| DeepSeek Harness | `/agents/dsh/.well-known/agent-card.json` | `/agents/dsh/a2a` | `/agents/dsh/rest` |

使用 `--backend deepseek` 时，服务使用同一个 `dsh` CLI，Agent ID 为 `deepseek`。App 可通过标准 Agent Card 连接已配置的服务。

Agent Card 可公开发现，任务 API 需要 `Authorization: Bearer <.state/token>`。支持的协议版本、绑定和能力均在 Card 中声明。任意兼容 A2A 1.0 的客户端都可以接入，无需 Cuebo 私有 SDK。

```sh
./bin/cuebo-client \
  -card http://127.0.0.1:7340/agents/codex/.well-known/agent-card.json \
  -token-file .state/token \
  -prompt '检查这个项目并描述它的结构'
```

客户端默认输出标准 A2A 流式事件。还提供 `-action send|get|list|subscribe|cancel`、`-task`、`-context` 和 `-binding HTTP+JSON`，便于验证；观察超时不会发起任务取消。

## 局域网直连

新安装默认监听 `127.0.0.1:7340`。要监听所有 IPv4 网卡，可在配置文件中设置 `"listen": "0.0.0.0:7340"` 并重启，或在安装用户服务时指定监听 IP。

```sh
./cuebo-server service install --backend codex --workspace /absolute/project --bind 0.0.0.0 --port 7340
```

`service configure` 和 `service install` 都支持 `--bind`。省略时沿用已有地址，包括通过 App 升级时。使用 `--bind 127.0.0.1` 可恢复仅本机监听。也可绑定某个网卡的 IP，或用 `--bind ::` 监听所有 IPv6 网卡。

客户端请填写服务器实际 IP，例如 `http://192.168.1.8:7340/agents/codex/.well-known/agent-card.json`。Agent Card 按请求的 IP 与端口生成接口地址。监听所有网卡时，`service connection` 和本机 MCP 回调仍使用回环地址。

服务使用明文 HTTP。健康检查和 Agent Card 可匿名读取，执行任务仍需 Bearer Token。请限制可访问端口的来源，在不受信任的网络中使用 SSH 隧道。

## 通过 SSH 使用

```sh
ssh -N -L 17340:127.0.0.1:7340 user@server
```

客户端连接 `http://127.0.0.1:17340/agents/codex/.well-known/agent-card.json`。Agent Card 使用实际请求的回环地址生成接口 URL，因此可以适配不同的本地转发端口。Host ID 和会话身份保存在服务端，独立于 SSH 连接。

通过已授权的 SSH / 文件传输通道读取或传递服务端 `.state/token`，作为 A2A Bearer 凭据。SSH 只负责部署与传输；服务进程应由 `launchd`、`systemd --user` 等宿主管理器持有，以便手机离开后继续工作。

## 生命周期与边界

- 客户端断开：任务继续，使用 `GetTask` 或 `SubscribeToTask` 接回。
- 主动取消：调用原生取消，确认后更新状态；未确认会报告失败，不提前显示已取消。
- 客户端重新进入：用持久化的 task/context 身份恢复观察，通过事件日志补齐过程，再获取最终答案和文件，不重新发送已知任务。
- 正常服务退出：尝试取消本服务正在执行的工作，然后关闭 HTTP 服务。
- 服务崩溃 / 重启：保留历史与原生会话映射；将未完成任务标记为失败并明确报告原生结果未确认，**不会自动重发**。当前不承诺在网关重启后继续托管原生在途回合。检查原生会话后，可在同一个 A2A context 中继续。
- 重复消息 ID：同内容复用已有任务；不同内容拒绝，不重复派发。保证范围是该网关的持久化消息登记；不宣称跨进程故障的原生 exactly-once。
- 每个 Agent 最多同时运行 8 个会话；同一 context 有任务时，新的独立任务会被明确拒绝。
- 单次 HTTP 请求限制 32 MiB（包括 Base64 和 JSON 开销），文件内容另有上述 16 MiB 限制。当前为单用户服务；不提供多租户权限隔离或完整命令沙箱。原生 Agent 的权限配置仍然生效。

## 模块结构

```text
cmd/cuebo-server/          服务入口与进程生命周期
cmd/cuebo-client/          官方 SDK 的标准 A2A 示例客户端
internal/host/            通用路由、认证、Host ID、模块接口、目录锁
internal/config/          本地部署配置
internal/service/         用户级安装、进程管理与私密连接信息
internal/agents/          Agent 任务管理、会话与 A2A 协议适配
internal/agents/backend/  Codex、OpenCode、Claude Code 和 DeepSeek Harness 原生适配
internal/agents/store/    Agent 模块的 SQLite 存储
```

基础接口是 `host.Module`：提供能力描述、路由和关闭方法。新增服务模块无需依赖 A2A，也无需修改 Agent 适配器。`GET /healthz` 用于存活检查；认证后的 `GET /v1/status` 返回版本及活动操作数，用于运行诊断；经过认证的 `GET /v1/capabilities` 用于服务端模块发现，**不是 Agent 任务协议的必要步骤**。

## 验证

```sh
go test -race ./...
go vet ./...
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./cmd/cuebo-server
```

自动测试使用官方 A2A 客户端进行协议往返，并验证断线、去重、审批、原生取消、重启和 SSH 转发地址行为。原生协议测试使用可控的子进程 / HTTP fixture；真实模型调用结果另见 [验证记录](docs/verification.md)，两者不混称。


## App 内升级

App 读取 Agent Card 的已安装版本，并独立查询官方仓库最新稳定版；检测不再绑定 App 发版。点击升级后，App 下载所提示版本的预编译包、校验 SHA256，更新用户服务并重新读取 Agent Card。既有 Host ID、Token、SQLite 历史、模型设置和原生权限配置会保留。活动操作数不再拦截配置、安装或重启；升级会正常关闭并重启服务，因此真正运行中的任务可能中断。仍校验安装身份及进程 PID，停止未确认时会明确报错。直接连接的第三方 A2A 服务由其自身部署方式管理。

Codex user questions and MCP elicitation are described in [Codex input](docs/codex-input.md).
