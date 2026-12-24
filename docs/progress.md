# Durable native progress, v1

URI: `https://github.com/cuebo/cuebo-server/extensions/progress/v1`

The optional Agent Card extension advertises `params.eventsBase`, an authenticated same-origin URL ending in `/tasks`. Core messages, tasks, status changes, files and cancellation remain standard A2A 1.0.

Native reasoning summaries, reasoning text intended for display, tool input, command output and completion states are appended to a private SQLite progress log. Provider-encrypted or private reasoning is not decoded or reconstructed. HTTP/SSE observer disconnection does not cancel native work.

A2A working-status updates can carry a Data part with the extension metadata and latest progress cursor. To recover every recorded event, including events coalesced by a live observer, clients read:

```text
GET {eventsBase}/{taskId}/events?after=0
Authorization: Bearer ...
```

The response contains `events`, `after`, and `hasMore`. Each event has a monotonically increasing `seq`, native item `id`, and a `kind`: `reasoning_start`, `reasoning_delta`, `reasoning_end`, `tool_start`, `tool_output`, or `tool_end`. Text, input, output, append mode and failure state are included when native execution supplies them. Continue with `after` until `hasMore` is false. Repeated reads do not dispatch work or change task state. The route checks task ownership within the selected Agent and uses the existing Bearer / SSH boundary.

Pages contain up to 64 events and normally up to 4 MiB of stored JSON; one larger native event is returned as its own page. Logs are retained after task completion and process restart until the data directory is removed; there is no automatic retention policy in this version.

The App stores its last displayed sequence atomically with its conversation execution snapshot. A new observer can replay from the beginning and ignore only the sequences already committed to the local display. It recovers the final answer and file artifacts with standard A2A `GetTask`. Known tasks are never resubmitted as new work.

The server process must stay running to continue an in-flight native task. A gateway process restart still reports unfinished execution as interrupted and does not automatically rerun it. Previously unrecorded native events cannot be reconstructed.
