# Clients and API

[Home](../README.md) | [Terminal](#terminal) | [HTTP](#openai-clients) | [VS Code](#vs-code) | [Copilot CLI](#copilot-cli)

All clients use the same model ID, `llmgw`. Start the gateway with the
[quickstart](../README.md#quickstart) before connecting an external client.
The built-in CLI can also run a private gateway without listening on a port.

## Terminal

Run these commands from the release directory. PowerShell examples use
`.\llmgw.exe`; on Linux and macOS use `./llmgw`.

```powershell
.\llmgw.exe cli
.\llmgw.exe cli --show-route 'Explain how a Go channel works.'
'Summarize this text: ...' | .\llmgw.exe cli --responses
```

In an interactive terminal, `cli` and [guided setup](configuration.md#guided-setup)
share the same inline editor. Press Enter to send, Alt+Enter or Ctrl+J to add
a line, or paste a block and edit it before sending. At the top or bottom of
the message, Up and Down move through previous user messages and back to your
draft. `/new` clears that history.

Type `/` to see local commands. Use Up or Down to select a suggestion, Tab to
complete it, then Enter to run it. `/setup` opens the wizard and returns to
chat when you finish or cancel. Prompts and route details use stderr; replies
stream to stdout. Arguments and piped input still send a single prompt.

| Command in chat | Effect |
| --- | --- |
| `/new` | Start a fresh conversation. |
| `/help` or `/help keys create` | Show commands or help for a specific command. |
| `/setup` | Run guided setup for the active profile. |
| `/status` or `/status --json` | Inspect [gateway performance](operations.md) without sending a prompt. |
| `/status --costs` or `/status --costs --json` | Show [estimated spend](operations.md#estimated-costs) by model and line item. |
| `/cache` or `/cache --documents` | List cached file ranges or planner documents for the current listener key. |
| `/workflows list`, `/workflows show agent`, `/workflows run agent "question"` | [Administer inference workflows](workflows.md#inference-workflow-administration) on the active profile. Live operations require a console session. |
| `/cache --view REF` or `/cache --contents REF` | Read a summary or transcript, or the file text for a range. See [cache access](operations.md#browse-cached-files). |
| `/exit` | End the session. |

### Connection and history

Set `runtime.cli_responses: true` or `runtime.cli_show_route: true` for
the corresponding CLI defaults. Override them with `--responses=false` or
`--show-route=false`. `runtime.status_json`, `runtime.status_costs`,
`runtime.cache_json` and `runtime.cache_documents` apply to shell and slash
commands. Use `--costs=false` to restore the full status view. A configured
`runtime.status_watch` interval applies only in the shell; `status --watch=0`
requests one snapshot and `/status` always returns to the chat prompt.

The CLI probes the configured listener first. If the profile matches, it
uses the running gateway. **Only a refused connection** starts a private
in-memory gateway. A profile mismatch, invalid key or timeout stops the CLI.
Private sessions do not bind a TCP listener or start Ollama. They keep the
initial profile until you exit. A shared `serve` process can [reload a
profile](operations.md#reloading-profiles).

For standalone use with the default models, start Ollama separately. With
the portable Windows installation, run this in a second terminal:

```powershell
$env:OLLAMA_HOST = '127.0.0.1:11434'
$env:OLLAMA_NO_CLOUD = '1'
$env:OLLAMA_NOPRUNE = '1'
& "$env:LOCALAPPDATA\llmgw\ollama\ollama.exe" serve
```

Both modes stream replies and send the in-memory conversation with each
turn. Managed NPU classifiers use their own private loopback ports.
If Chat ends with `length` or `content_filter`, the CLI leaves partial text
visible, reports the reason on stderr and excludes the turn from history.
One-shot and piped calls exit with a nonzero status in that case.

### Local commands

At the chat prompt, `/keys` and `/setup` use the active profile's
[administration policy](security.md#administration-sign-in), just like the shell commands.
A listener token does not grant administration or vault access.
For example, `/keys list --user alice` lists local key metadata and
`/setup --pull` downloads configured Ollama models. In an in-memory session
it requires an already running Ollama. Use single quotes around Windows
paths or JSON arguments. The CLI does not expand shell variables. Start another
chat, server or NPU process from a shell; only their help is available in chat.

Lines starting with `/` after leading whitespace are reserved for commands.
Even unrecognized commands stay out of model requests and conversation history.
One-shot and piped prompts starting with `/` are rejected, never executed.
Model responses cannot invoke local commands.

## OpenAI clients

Set the SDK base URL to `http://127.0.0.1:8080/v1` and model to `llmgw`.
Use the exact address configured in `listen`. With [listener keys](security.md#listener-api-keys),
every inference-listener route requires `Authorization: Bearer <listener-key>`.
Only keyless profiles accept a placeholder if an SDK requires a key. The
listener rejects browser origins; use the [console](operations.md#local-web-console)
to chat in a browser.

| Method and path | Purpose |
| --- | --- |
| `GET /v1/models` | Verify the connection and discover the public model. |
| `POST /v1/chat/completions` | Send `messages`. Set `stream: true` for server-sent events. |
| `POST /v1/responses` | Send `input` with the full history. Streaming is supported. Do not send `previous_response_id` or `conversation`. |
| `GET /v1/status` | Inspect [traffic and capacity](operations.md#watch-routing-and-performance) without running inference. |
| `GET /v1/progress` | Poll or stream [active requests for this listener key](#agent-progress). Requires a keyed profile. |
| `GET /v1/progress/{snapshot}` | Read a retained [workflow task snapshot](#workflow-tasks) using the same listener key. |

Try Chat Completions with the default keyless profile:

```sh
curl http://127.0.0.1:8080/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"llmgw","messages":[{"role":"user","content":"Explain TCP in one paragraph."}]}'
```

Or try Responses from PowerShell:

```powershell
$body = @{ model = 'llmgw'; input = 'Explain TCP in one paragraph.' } | ConvertTo-Json
Invoke-RestMethod -Method Post -Uri http://127.0.0.1:8080/v1/responses -ContentType application/json -Body $body
```

For direct routing the gateway replaces `model`, applies configured worker
controls and forwards the request on the same API path. Tool, media and other
feature support depends on the chosen worker. [Planned requests](planning.md#planner-pool)
use the function-tool adapter instead.
Inspect `X-LLMGW-Workload`, `X-LLMGW-Pool` and `X-LLMGW-Endpoint` for the route.
With [category routing](routing.md#task-categories), `X-LLMGW-Category` reports
the top-level category independently of the workload and `X-LLMGW-Workflow`.
Request bodies default to a 16 MiB limit (`runtime.request_bytes`). For a
failed call, check the [error code](operations.md#troubleshooting) first.

### Provider credits

When a model provider reports exhausted credits or a billing limit, llmgw
[tries eligible alternatives](routing.md#provider-quota-failover) before
returning an error. If none can serve the request, Chat Completions and
Responses return HTTP `402 Payment Required` by default:

```json
{
  "error": {
    "type": "insufficient_quota",
    "code": "insufficient_quota",
    "retryable": false,
    "message": "The upstream model provider has insufficient credits or billing quota. Check the provider account balance and billing limits before retrying."
  }
}
```

Check `error.code`, not the message or status alone. Some installations use
`runtime.quota_status: 429`. Stop automatic retries and alert the operator;
changing the listener key or retrying immediately will not replenish credits.

If a client such as VS Code repeats the server explanation in its error
details, set `runtime.quota_message: ""`. The gateway sends an empty
`message` string and keeps the status, `code` and `retryable` fields intact.
This affects all clients using the profile. Omit the setting to restore the
default explanation.

For direct streams, the gateway checks the opening events up to
`runtime.error_bytes`. After forwarding output it can still cool the model,
but it does not replay the request or duplicate text or tool calls.

Once planner progress has started, HTTP `200` is already committed. Internal
model calls can still fail over. If no alternative succeeds, read the
terminal SSE error instead: Chat sends `data: {"error":{...}}` with
`error.code`, while Responses sends `event: error` with `type: "error"` and
`code` at the top level. Both carry `insufficient_quota`, `retryable: false`
and the configured message. Do not wait for `[DONE]` or `response.completed`
after a terminal error.

## Agent progress

Use a separate `GET /v1/progress` connection with the **same listener key**
as the inference POST. It covers streaming and non-streaming Chat Completions
and Responses. Named runs can include model-generated task titles and IDs.
It does not include private transcripts, reasoning, tool results or credentials.
Other keys, even for the same username, cannot see these requests.
Keyless listeners do not register this route.

By default the response is a JSON array. For periodic updates, send
`Accept: text/event-stream`. For example, with a listener key in the environment:

```sh
curl -N http://127.0.0.1:8080/v1/progress \
  -H "Authorization: Bearer $LLMGW_API_KEY" \
  -H 'Accept: text/event-stream'
```

Each `progress` event contains the **full current array**, immediately and
then every `runtime.progress_interval` (default `5s`):

```text
event: progress
data: [{"id":"6HTNZDYSJYR7TLUMBNQZL3HXHA","api":"responses","elapsed_ms":28100,"stage":"queued","pool":"planner","phase":"coordinator","round":2,"position":1,"queued_ms":25000,"reason":"cooldown","cooldown_ms":35000}]

event: progress
data: []
```

- Update one temporary indicator per `id`, not per array position. To match a
  concurrent call before its first response byte, send a fresh UUID as
  `X-LLMGW-Progress-ID` on the POST. It appears as `client_id` in progress only.
  A malformed or repeated header on a keyed listener returns HTTP 400.
- `stage` is `routing`, `queued`, `classifying`, `checking_input`, `compacting`,
  `planning` or `generating`. `pass` identifies a compaction attempt. Planner
  `phase` and `round` can accompany other stages. `workers` lists active
  delegated tasks with their own stage and queue details.
- `received_bytes` counts upstream generation response body bytes read so far,
  including SSE framing and metadata. It is omitted at zero and resets for
  each model call, independently for each worker.
- `output_kind` is the last observed `reasoning`, `response` or `tool_call`
  event, not the planner `phase`. It contains no text or tool arguments.
  Treat a missing value as unknown. Buffered replies and private reasoning
  may produce no intermediate events.
- For `queued`, `reason` is `capacity`, `schedule` or `cooldown`. `position`
  is one-based at the last scheduler check. Compatible requests may pass
  others. `queued_ms` measures this wait. `cooldown_ms`, when present, is
  time until the earliest known allowance in the selected pool, not a start
  time. Short stages may fall between snapshots.
- Clear missing IDs on each update and clear the indicator when the POST
  ends. Success, failure and cancellation all remove the entry; only the
  inference response tells you the outcome. Named workflow snapshots can
  outlive the live request.
- Subscriptions end at `runtime.request_timeout` or on disconnect. Reconnect
  while needed. The gateway rechecks the credential before each subsequent
  update and closes the feed if it is no longer valid.

This is an llmgw API, not an OpenAI chat event. Clients must consume it to
display progress. The stock VS Code Custom Endpoint does not do so automatically.
To watch Copilot without changing its settings or retrieving its listener key,
open [Live requests](operations.md#live-requests) in the admin console.

### Workflow tasks

[Named runs](planning.md#listener-workflows) return `X-LLMGW-Workflow` and
a stable `X-LLMGW-Run-ID`. Live progress includes `run.id`, `run.workflow`,
`run.tasks` and bounded `run.events` when available. Tasks carry `id`,
`title`, `role`, `depends_on`, `status` and the selected `pool` when known.
Statuses include `queued`, `running`, `waiting_for_tool`, `blocked` and
`completed`. Events have increasing sequence numbers within a run.

After a saved turn, use `GET /v1/progress/{snapshot}` with the opaque
`X-LLMGW-Run-Snapshot` value (an HTTP trailer if progress comments already
started the stream). It returns the task view, not private model messages.
Use the newest reference: expiry, eviction and consuming a handoff can
invalidate older references. Other keys and missing snapshots return 404.
The run ID and snapshot reference are not resume credentials.

- `auto` uses the advertised `manage_todo_list` contract if compatible.
  Otherwise use the progress API; unknown progress dialects remain available
  for coordinator requests using the client's own schema.
- `todo` requires a compatible advertised progress tool. `todo_tool` can
  choose a configured alias. It must take `todoList` with numeric `id`, string
  `title` and `status` supporting `not-started`, `in-progress` and `completed`.
- `progress` reports task state only through the gateway API. `none` disables
  task reporting; request-level telemetry remains available.

For compatible todo tools the gateway sends changed lists at handoff points,
using stable one-based IDs and one in-progress item. These are ordinary
client tool calls, not SSE events. Return the corresponding tool result as
usual. The gateway consumes the acknowledgement without replaying it to a
model. Announcing work does not ask the client to execute it. Native subagent
calls are separate and require `client_delegation: true` on named workflows.

## VS Code and Copilot CLI

These clients connect as model consumers. This does not replace Copilot Auto,
install an agent host or display private workers as native subagents. Keep
approval controls on the client. Use a distinct **listener** key per trust
boundary, never an administrator or upstream provider credential.

### VS Code

1. Open [Chat: Manage Language Models](https://code.visualstudio.com/docs/agent-customization/model-providers).
2. Choose **Add Models** > **Custom Endpoint**, then **Chat Completions**.
3. Enter the listener key when prompted and add the following entry to the
  provider's `models` array. Select **LLMGW** in the model picker.

The limits below are examples. Set `maxInputTokens` below the input limits of the workers
you want to keep eligible. Leave room for differences between tokenizers,
the local estimation margin and the Chat formatting reserve.

```json
{
  "id": "llmgw",
  "name": "LLMGW",
  "url": "http://127.0.0.1:8080/v1/chat/completions",
  "apiType": "chat-completions",
  "toolCalling": true,
  "maxInputTokens": 12288,
  "maxOutputTokens": 4096
}
```

For Responses use `/v1/responses`, `"apiType": "responses"` and
**`"statefulResponses": false`** on the model. For the Copilot harness,
enable `chat.agentHost.byokModels.enabled` if required. Advertise tool calling
only if the selected upstreams support it.

### Copilot CLI

Configure an [OpenAI provider](https://docs.github.com/en/copilot/how-tos/copilot-cli/customize-copilot/add-llm-models)
in a protected `~/.copilot/providers.json` or a separate file selected with
`COPILOT_PROVIDERS_CONFIG`. Replace the placeholder locally and select
`llmgw` in the CLI. Do not commit the populated file.

```json
{
  "providers": [
    {"name":"local-gateway", "type":"openai", "baseUrl":"http://127.0.0.1:8080/v1", "bearerToken":"YOUR-LISTENER-KEY"}
  ],
  "models": [
    {"id":"llmgw", "provider":"local-gateway", "maxPromptTokens":12288, "maxOutputTokens":4096}
  ]
}
```

Use the default `completions` wire API unless the client can send full
stateless history with `"wireApi":"responses"`. For local-only testing set
`COPILOT_OFFLINE=true` and keep `allow_remote: false` on the gateway.
In a disposable workspace, ask for a small edit and verification, inspect
the approval and result, then cancel a second request. Check the route and
generation logs. `go test ./internal/gateway -run '^TestAdaptive'` exercises
the HTTP contracts with simulated models, not the installed client applications.
