# Conversation lifecycle and consistency

v0.6.0 advertises the optional A2A extension `https://cuebo.app/extensions/context/v1`. Its `syncUrl` points to authenticated `POST /agents/{id}/contexts/sync` on the configured origin. Ordinary A2A clients continue to use unmanaged contexts without this extension.

Request:

```json
{"scope":"installation-and-conversation-hash","generation":1,"contextId":"previous-context","reset":true}
```

`scope` identifies one App installation, conversation and participant. `generation` is a persistent nonnegative counter. `reset:false` checks the binding before a query; the returned `contextId` and generation must match the query's `message.contextId` and `message.metadata[extension]` (`scope`, `generation`). A managed context requires this metadata. Submit checks it under the same mutex that admits tasks, before duplicate-message handling or any native execution.

`reset:true` advances the generation, durably blocks old input, cancels and waits for old tasks, deletes the native Codex thread or OpenCode session, removes A2A tasks/messages/events/native mappings, revokes owned App tool sessions and closes isolated OpenCode tool processes. It returns a fresh context only after all cleanup succeeds. The configured workspace, user files and Agent profile memory are retained.

Reset retries at the same generation are idempotent. Lower generations are rejected. A failed or interrupted reset stays blocked across server restart and can be retried. Retired context IDs remain tombstoned so old clients cannot recreate their previous native history. Generation-zero migration can adopt an existing A2A cursor. The App keeps a separate durable cleanup journal, changes cursor and tool-session namespaces on clear, retries offline cleanup on foreground, and refuses a query when synchronization fails. Bearer credentials are not stored in the journal.
