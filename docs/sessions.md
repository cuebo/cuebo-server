# 手动导入会话与用量

Agent Card 的可选扩展 `https://cuebo.app/extensions/sessions/v1` 提供 `params.url`，对应 `POST /agents/{id}/sessions`。请求须使用服务端 Bearer 认证。客户端只连接与 Agent Card 同源的地址，支持现有 SSH 通道。

## 数据范围

Claude Code 从当前工作区的原生 JSONL 记录读取历史。导入时创建原生分支。重置会话会解除 Cuebo 的会话映射，原生历史仍保留在宿主机。DeepSeek Harness 通过已保存的会话 ID 续聊，Agent Card 仅在支持历史导入时声明该扩展。

持有服务端凭据的客户端可以查看该服务用户能访问的原生历史，包括在其他项目目录中直接使用 Codex、OpenCode 创建的会话。请只向可信设备提供凭据。不同系统用户、独立的 CODEX_HOME 或 OpenCode 数据目录之间不共享历史。后续执行沿用服务端的 Agent 配置，导入不会改变原会话。

## 客户端调用

- 用户打开同步页才发送 `{"action":"list"}`。返回 `sessions` 和可选的 `cursor`。下一页带回 cursor。每次请求 25 条摘要，包含标题、工作目录、更新时间和会话标识。已映射的会话附带 contextId 供客户端去重。
- OpenCode 新会话使用首条用户提问生成简短标题。对于旧版统一命名为 `Cuebo remote agent` 的会话，服务端只向 OpenCode 查询首条用户消息作为标题来源，保留原生历史和自定义名称。查询失败时保留原标题。客户端按原生 ID 去重，同名、同目录的不同会话仍可分别选择。
- 用户选择会话后发送 `{"action":"read","sessionId":"..."}`。服务端按原生游标读取用户与助手文字，保留 Markdown，附件仅显示占位符。内部推理、工具参数、凭据和附件原文件不作为历史消息传输。单会话上限为 20000 条文字消息、12 MiB 正文和 16 MiB JSON 响应。超限时整条拒绝，客户端不保存半份历史。
- 返回的 revision 标识这份可见历史。第一次续聊时，在 A2A 用户消息的扩展元数据中发送 `{"forkFrom":"...","revision":"..."}`。服务端重新读取并核对版本，成功后用原生 fork 创建独立副本，后续复用副本。清空或删除仅清理副本，由原有 context generation 机制防止误用旧会话。
- `{"action":"usage","contextId":"..."}` 查询当前会话的用量。已导入但尚未续聊可传 sessionId。该接口不返回会话正文。用量字段缺失表示原生服务没有提供，时间戳单位为毫秒。

Codex 回合通过 thread/tokenUsage/updated 保存最近一次用量及模型窗口，额度来自 account/rateLimits/read。历史线程尚无记录时，在下一次由服务端执行的回合后可用。OpenCode 使用 v2 的实验性 context/usage 和 usage/limits，估算值标有 estimated，额度可能只包含 Go 和 Console 工作区预算。未登录、独立供应商和不提供用量的模型可能没有数据。
