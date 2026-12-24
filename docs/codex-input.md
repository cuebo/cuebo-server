# Codex user input

Codex `item/tool/requestUserInput` (and the `tool/requestUserInput` alias)
becomes A2A `input-required` with the structured-input extension. Each native
question preserves its ID in the final Codex reply. Options retain their label,
value and description. Questions are presented sequentially; choosing Other
opens a separate text question, then continues the same native request.

The reply uses the native `answers: { questionId: { answers: [...] } }` shape.
The original turn remains running while the App disconnects or waits for a reply.

MCP `mcpServer/elicitation/request` supports `form`, `openai/form`, the older
`openaiForm` spelling, and `url`. The user explicitly chooses accept, decline or
cancel. Accepting a form opens its requested schema; answers are checked against
that schema before returning `action` and `content` to Codex. Invalid answers
raise the same form again. URL flows expose an HTTPS authorization link and wait
for the user's action; the bridge does not fetch or complete that flow itself.
JSON Schema remote references are not fetched.

Secret questions (`isSecret`) and password/write-only form fields are explicitly
rejected to Codex until a secure, non-persisted input channel is available. They
are never silently downgraded to ordinary chat input. Unknown input modes are
also explicitly rejected. These are not command/file approval decisions.

Tests exchange real native JSON-RPC frames with a child-process fixture, use
official JSON-RPC and REST A2A clients, disconnect/reconnect during input, validate
Other and multiple question replies, retry invalid forms, and check explicit MCP
decline/cancel and URL actions. App UI tests run the real server with a controlled
native peer; they do not consume a paid model or exercise third-party sign-in.
