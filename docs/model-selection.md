# Optional model selection extension, v1

URI: `https://github.com/cuebo/cuebo-server/extensions/model-selection/v1`

This optional A2A extension adds native model selection without changing the A2A task protocol. Clients that do not use it continue to use the server-configured model.

The Agent Card advertises the URI under `capabilities.extensions`, with `required: false` and `params.modelsUrl`. The URL is on the same origin as the Agent Card and requires the same Bearer authentication. It works unchanged over an SSH tunnel.

`GET modelsUrl` returns only display metadata:

```json
{
  "models": [{"id": "provider/model", "name": "Model", "provider": "provider", "isDefault": true}],
  "defaultModel": "provider/model"
}
```

A model catalog is a snapshot from the native agent, not a guarantee that a provider call will succeed. Native credentials and permissions remain server-owned. API keys, native headers and private configuration are never included.

Select a model on a new A2A user message:

```json
{
  "extensions": ["https://github.com/cuebo/cuebo-server/extensions/model-selection/v1"],
  "metadata": {
    "https://github.com/cuebo/cuebo-server/extensions/model-selection/v1": {"model": "provider/model"}
  }
}
```

The selection applies to that task's next native turn. Codex receives it on thread setup/resume and `turn/start`; OpenCode receives it on session creation or its session model-switch API. The server preserves the native session mapped to the A2A context. There is no global provider reconfiguration or automatic fallback to a different model. A running task continues with its original model; a retry that has already been durably accepted recovers its existing task.

Codex catalog IDs use the native `model` identifier. OpenCode IDs combine `providerID/id`, split at the first slash. Clients can restore the current remote default by selecting the ID in `defaultModel`.
