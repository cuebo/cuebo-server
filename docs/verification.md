# 验证记录

日期：2026-12-24。以下区分可重复的协议测试与真实模型调用，不代表所有后端版本、模型或部署环境都已验证。

## 自动测试

在 macOS arm64、Go 1.26.12 上执行：

```sh
go vet ./...
go test -race ./...
```

覆盖：

- 官方 A2A Go SDK 作为客户端，JSON-RPC / HTTP+JSON 两种绑定往返。
- Agent Card、Bearer 认证、消息发送、任务查询、列表与历史长度。
- 相同消息去重、消息 ID 内容冲突拒绝。
- 流式客户端断开不会取消服务端任务；新订阅从当前快照继续。
- 标准 `input-required` 与同任务后续消息；并行进度不能覆盖待审批状态。
- 原生取消确认前不提前进入 canceled。
- SQLite 重开后保留任务，并且不自动重新派发故障时的在途工作。
- SSH 端口转发场景的 HTTP authority 映射（使用本地反向代理模拟）。
- 与 A2A 无关的示例模块使用相同路由和认证，Host ID / Token 跨重启保持不变。
- 数据目录的单进程所有权。
- Codex 子进程 fixture：初始化、恢复、文本流、命令审批、原生 `turn/interrupt`。
- OpenCode HTTP fixture：原生权限回复、SSE 断开后读取持久化结果、无重复派发。

## DeepSeek Harness 原生协议验证

在 macOS arm64 上使用 npm 版 `dsh 0.4.0-rc.2` 和 Node.js 26.13.1，将模型请求发往本机模拟接口。验证了同一会话在服务端重启后续聊、切换模型、调用 App 工具、回答用户提问，以及在等待输入时取消任务。模拟接口检查了续聊请求中的历史内容和模型 ID。测试使用模拟凭据，未调用付费模型。

缺少密钥时，原生 SDK 返回 `MISSING_CREDENTIAL`。后端测试覆盖凭据缺失、认证失败、额度不足、频率限制和上下文超限，并检查未知错误不会把原始消息传给客户端。

## 真实 Agent

使用实际安装的 CLI 与本机已有登录配置，在独立工作目录中验证：

| 后端 | 版本 | 验证内容 |
|---|---|---|
| Codex | 0.180.0-alpha.5.1 | 标准 JSON-RPC 流式结果、任务完成、两个任务复用原生线程、原客户端离开后继续完成、原生取消 |
| OpenCode | 2.6.4 | 标准 A2A 流式结果、标准 REST 两次任务复用原生会话、原客户端离开后继续完成、原生取消 |

上下文验证：第一条消息要求记住标记，原 A2A 客户端退出；新的客户端查询到任务完成，再用相同 `contextId` 发起新任务，能得到之前的标记。

取消验证：请求一个包含 `sleep 30` 的任务，观察到原生执行已开始或正在等待审批，然后使用标准 A2A `CancelTask`；返回状态为 canceled。

本机较旧的 Codex 0.144.1 曾返回模型访问错误；不将该版本标为真实调用验证通过。服务端可以通过 Agent 配置中的 `command` 使用不同安装位置，不更改全局 CLI 或模型配置。

真实测试默认跳过，避免 CI 调用模型。启动服务后可手动执行：

```sh
CUEBO_LIVE_URL=http://127.0.0.1:7340 \
CUEBO_LIVE_TOKEN_FILE="$PWD/.state/token" \
CUEBO_LIVE_CANCEL=1 \
go test -v ./integration -count=1 -timeout 6m
```

这会调用模型，并运行可取消的短暂 shell 睡眠任务。测试原始日志、凭据和任务数据库均不提交。

## 构建

本机 macOS arm64 二进制构建通过。Linux amd64 使用以下命令交叉编译通过：

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/cuebo-server-linux-amd64 ./cmd/cuebo-server
```

Linux 原生测试由仓库 CI 单独执行；交叉编译成功不等同于已在远程 Linux 主机上完成真实 Agent 验证。

## 尚未验证或实现

- 毛球 App 的界面接线、真机 SSH 连接和远程主机安装尚未进行。
- 网关重启后接管原生在途回合尚未实现；当前保留记录、明确报告结果未确认、不自动重发。
- Webhook 推送和多租户尚未实现。
- 尚未覆盖各家全部原生交互；Codex 已适配命令/文件审批和用户提问，OpenCode 已适配权限审批，复杂原生表单暂未适配。

## 协议来源

- [A2A 规范](https://a2a-protocol.org/latest/specification/)
- [官方 A2A Go SDK](https://github.com/a2aproject/a2a-go)
- [Codex app-server](https://github.com/openai/codex/blob/main/codex-rs/app-server/README.md)
- [OpenCode 原生服务 API](https://opencode.ai/docs/build/api)
- [Claude Code CLI](https://code.claude.com/docs/en/cli-reference)
- [DeepSeek Harness SDK 协议](https://github.com/deepseek-ai/deepseek-harness/tree/master/packages/sdk/protocol)

## v0.4.0 additions

- `go test -race ./...` and `go vet ./...` cover standard JSON-RPC / REST binary attachment round trips, 16 MiB limits, workspace boundary checks, native model selection and OpenCode form responses.
- Form tests cover both nested `form.created` SSE delivery and missed-event recovery through the native pending-form API. A local OpenCode v2.6.4 API probe separately confirmed form creation, listing, reply and answered-state schemas.
- A detached-observer test completes one native task and replays 205 ordered native progress records over the authenticated event API, including pagination and SQLite reopen persistence. Backend tests verify Codex public reasoning-summary and command events plus OpenCode reasoning/tool event mapping.
- Native protocol fixtures are used for repeatable tests; these do not claim a real model produced the fixture output. App lifecycle and release-package verification are recorded separately by the App release workflow.
