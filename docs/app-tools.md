# App 工具桥接（实验）

v0.5.0 新增独立 `app-tools` host 模块。Agent 模块继续提供标准 A2A；App 工具通过可选扩展 `https://cuebo.app/extensions/app-tools/v1` 关联，不改变标准 A2A 消息结构。不使用扩展的客户端不受影响。

App 在每次远程运行前从同一套本地运行时生成完整的已启用工具目录，包含基础工具、原生能力、运行环境、插件、MCP、Skills 和已配置子 Agent。工具在 App 内通过现有 ADK 执行及权限流程运行，不为转发请求创建付费模型调用；工具本身需要模型（如子 Agent）时仍使用原有配置。

## 通道

- App 使用 host Bearer 认证的 `POST /v1/app-tools/sessions` 注册目录，`GET /v1/app-tools/sessions/{id}/calls` 长轮询，`POST /v1/app-tools/sessions/{id}/calls/{call}` 回传结果。
- A2A 用户消息的扩展元数据包含 `sessionId` 和 Agent 上下文。会话绑定到同一个服务端 Agent 与 A2A context，App 安装身份参与作用域隔离。
- 服务端通过 `/v1/app-tools/mcp/{id}` 提供 Streamable HTTP MCP，使用会话专属随机凭据，不把 host Bearer 交给原生 CLI。MCP 初始化、目录发现及调用使用标准方法。
- Codex 通过每个线程的临时 MCP 配置接入；该桥接服务的调用许可交给 App 现有权限流程，宿主命令审批策略保持原配置。OpenCode 通过运行时 MCP API 接入，等待目录连接完成后再提交任务，每个 App 会话使用独立受管进程。
- Claude Code 使用 `--mcp-config`，DeepSeek Harness 使用 `--patch`。两者按回合加载会话专属配置，结束后删除临时文件。调用权限由 App 工具桥接处理。

桥接使用 HTTP，可通过 SSH 隧道或[局域网 IP](../README.md#局域网直连)访问。默认只监听本机。显式监听 `0.0.0.0` 时，原生 CLI 的 MCP 回调仍连接 `127.0.0.1`，使用会话专属凭据。服务端没有内置 TLS 和多用户身份隔离。

## 断线与重复执行

任务、工具请求和结果落盘。App 断线不取消服务端原生任务；需要手机的工具等待 App 恢复连接。已完成调用按稳定 ID 回传缓存结果，不再次执行。App 曾开始执行但没有保存结果的调用返回“结果未确认”，避免重放写操作。服务端取消或重启后，不向离线 App 留下可自动执行的孤立请求。

本机命令复用后台任务 ID、状态查询和取消能力；完成结果进入远程 Agent 后续回合。App 退出后，手机原生工具与本地执行任务不能保证继续；服务端自身的原生工具可继续运行。

此版本面向单用户实验使用：最多 1024 个工具会话、每会话 2048 个工具和 4096 条调用；OpenCode 最多 32 个独立工具运行实例。数据位于 data_dir/app-tools，文件权限 0600。后续需增加会话回收和多用户配额。

## 验证

CI 验证目录、授权、持久化、重复调用、取消和既有 A2A 协议。真实原生模型调用需显式启用：

```sh
CUEBO_NATIVE_APP_TOOLS=1 go test ./internal/agents/backend -run TestLiveAppToolBridge -v
```

App 仓库的 `TestLiveRemoteAppToolsOverSSH` 验证完整 App Go 桥接、SSH、A2A、真实 Codex/OpenCode、MCP 和 App 原生交互事件回传；它使用隔离测试数据，不等同于真实手机 HealthKit 权限测试。
