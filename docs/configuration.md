# Configuration

[Home](../README.md) | [Profiles](#profile-files) | [Pools](#pools-and-overrides) | [Templates](#model-templates) | [Cooldowns](#cooldowns-and-schedules) | [Token budgets](#token-budgets) | [Costs](#cost-estimates) | [Runtime](#runtime-overrides)

A **model** describes one upstream registration. A **pool** groups models
that can handle a workload. A **member** connects a registration to a pool
and can override settings just for that pool. Register the same model once
and reuse its name in several pools to share capacity across them.

## Operational accounting and telemetry

Both sections are optional and absent by default. Merge only what you need.
Use distinct, absolute, protected file paths. Initialize the store with
`llmgw diagnostics init PROFILE` before starting the gateway. For scripted
setup, `--operations` and `--telemetry` each accept the corresponding JSON
object or `null` to remove it.

```yaml
costs:
  enabled: true
  currency: USD
operations:
  vault:
    vault: D:\LLMGW\private\operations.vault
    unlock_file: D:\LLMGW\private\operations.unlock
  retention_days: 90
  reserve_per_attempt: 0.25
  limits:
    - window: day
      user: alice
      attempts: 200
      alert_percent: 80
    - window: month
      provider: named-account
      spend: 100
      alert_percent: 80
telemetry:
  prometheus: 127.0.0.1:9109
  otlp: https://collector.example
  trace_percent: 5
```

- `retention_days` is required (1-365, at least 31 for monthly limits).
  Expired receipts disappear from reports and are discarded on the next
  successful write. The encrypted v1 state is capped at 32 MiB; a full or
  unavailable ledger blocks new reservations. Keep enough space for peaks.
  A monthly report only includes retained receipts.
- Windows start at UTC midnight on the current day or first day of the
  month. Every matching rule applies. Omit either selector for all values.
  `user` matches the listener username (`@local` for unnamed traffic);
  `provider` matches the provider account, otherwise the worker registration,
  or the media pool for media requests. `attempts` counts upstream attempts,
  including classification and retries, not end-user requests.
- Set a positive `attempts`, `spend` or both per rule. `alert_percent` is
  1-100 (zero or omitted means 100). `spend` requires `costs.enabled` and
  a positive `reserve_per_attempt` no larger than that limit. Use the
  [cost estimate](#cost-estimates) currency and rates. Each admission adds
  the full reserve before sending. Measured prices replace the hold;
  missing or partially priced usage retains the unaccounted balance.
  Interrupted calls retain their hold. Choose a reserve covering the largest
  allowed attempt: a measured charge can exceed it. This is **not** a cap on
  the provider invoice. Media estimates are in USD only.
- `prometheus` binds a separate numeric loopback socket. Scrape `GET /metrics`
  with that exact Host, not from a browser. `otlp` is an HTTPS origin or
  numeric-loopback HTTP origin without credentials, path, query or fragment.
  Metrics go to `/v1/metrics`; `trace_percent` (0-100, default zero) samples
  anonymous attempts for `/v1/traces`. No OTLP setting means no export.
  The 64-event queue drops observations rather than waiting for a collector;
  requests time out after three seconds. Shutdown does not flush the queue.
  Configure retention on the collector separately.

Restart after changing either section, or prices while accounting is enabled.
Removing the policy stops further recording but does not delete data. The
ledger currency is fixed; use a separately initialized vault for a new
currency. See [private reports and repairs](operations.md#diagnostics-and-usage).

## Paired control and daily clients

Both are optional. Merge this example into an existing [encrypted sessions
profile](sessions.md#enable-sessions) with named listener users. Use distinct
ports for the primary API, WebChat and control. Restart `serve` after policy
changes. No separate listener starts in a private CLI gateway.

```yaml
sessions:
  idle_ttl: 24h
  quota_bytes: 16777216
  max_detached: 2
  max_control_connections: 4
  live_replay_bytes: 65536
  daily:
    offline_drafts: false
    interactive_widgets: false
  webchat:
    listen: 127.0.0.1:8091
    code_ttl: 2m
    grant_ttl: 1h
    max_codes: 8
    max_grants: 4
  control:
    listen: 127.0.0.1:8092
    max_devices: 16
    max_connections: 8
    invite_ttl: 5m
    admin_http: false
    openclaw: false
    node_commands: [notify]
listener_access:
  users:
    alice: [chat, chat:daily, webchat:login, sessions:read, sessions:write, sessions:live, sessions:detach, control:pair, control:read]
```

Omit `control` to disable it. `max_devices` is 1-1024, `max_connections`
is positive and no larger than the device limit, and `invite_ttl` is
positive and at most 15 minutes. The older `max_control_connections`
applies to local session streams, not paired control. A non-loopback bind
requires explicit `certificate` and `private_key` absolute PEM paths.
`discovery` is an optional short service label for a specific non-loopback
IPv4 bind. See [deployment](operations.md#control-deployment).

Enable `daily: {}` independently of control for [daily chat](clients.md#daily-chat).
No scope turns on a disabled module. For steering, also configure
`detached_queue` with positive `max_followups`, `max_waiting` and
`max_per_owner` and grant `sessions:steer` and `sessions:queue`.
For text references configure `sessions.attachments`, grant `attachments:read`
and `files:route`, and review the file revision before sending.

**Paired model pool.** Enroll the node first with `chat` among `node_commands`.
Record its public device ID. Register a new model with `remote: true`,
`base_url: https://node.invalid`, a nonempty `model`, `apis: [chat/completions]`,
`disable_chat_tools: true` and explicit capacity. Do not attach an account,
key, native provider protocol, tools or vision. Set `allow_remote: true`.
Add the registration as the **only** member of one ordinary text pool
(for example `simple` to enable automatic routing there). Set the route
under `sessions.control`:

```yaml
node_commands: [notify, chat]
node_models:
  desk_text:
    device: "<64 lowercase hex characters from the node>"
    service: desktop
    users: [alice]
```

`desk_text` is the new registration name. Each permitted user needs `chat`
and `nodes:models`. The node's own service selects its fixed local model;
the URL above is a sentinel, not an HTTP service. Routed chat uses the
gateway's usual classification, capacity and token accounting. Streaming
and tool requests are unsupported on this route. Direct node calls, including
embeddings, are not routed pool inference.

## Profile files

New profiles default to `llmgw/config.yaml` under your operating system's
user configuration directory (`%APPDATA%` on Windows). Without `-c`, llmgw
looks for `config.yaml`, `config.yml`, then `config.json` in that directory.
Existing JSON profiles still work without conversion. Pass `-c PATH` or
`--config PATH` to use another file. JSON, YAML and YML use the same fields
and validation rules. YAML accepts a single document. Command-line options
that take JSON objects still require JSON when the file is YAML.

After the [quickstart](../README.md#quickstart), create a separate annotated
YAML copy of the default profile:

```powershell
.\llmgw.exe setup --output .\local.yaml --explicit-defaults
```

`--output` requires a new destination. For a different source, add `-c PATH`
before `setup`. To convert back to JSON, choose a new `.json` destination.
`--explicit-defaults` writes commented defaults in YAML and expanded values
in JSON. To customize the classifier prompt and keep its examples, uncomment
the entire `classification` block. Explicit overrides such as `priority: 0`
remain active.

The top-level `router` selects [listener workflows](planning.md#listener-workflows).
`router.default: classify` is the default. See [workflows in chat](workflows.md#workflows-in-chat)
for personal creation, listing, sharing and the `router.personal` switch.
Top-level `workflows` defines those pipelines. `planner.workflows` is the
older workload-to-strategy mapping used on the legacy path. These are
separate from the [local administrative runner](workflows.md). See the
[tested profile fragment](../examples/routing/workflows.yaml) for a custom
agent and a tool-free summary pipeline. The [Chat tier selector](planning.md#workflow-pools-and-inputs)
is built in and uses the profile's pool memberships.

Use [`planner.tool_selection`](planning.md#workflow-tool-selection) to
control which client functions named chat, coordinators and delegated workers
see. The default filters large menus. Set `enabled: false` to restore the
previous behavior. This does not change the workflow router or grant tools.

The top-level `read_loop` supplies defaults. To change a limit for one
listener workflow, add `read_loop` alongside `steps` in its existing
definition, for example `read_loop: {max_identical: 10, read_ttl: 2m}`.
See [workflow read limits](guardrails.md#workflow-read-limits) for supported
overrides and how the gateway counts reads across workers and runs.

> **Before editing:** `setup` validates **and rewrites** the profile. It does
> not preserve handwritten comments. Guided replacement verifies a sibling
> `.pre-setup-*.bak` first. Back up custom profiles before scripted changes.
> `serve` and `cli` read the profile without rewriting it.

## Model prompts

Override individual gateway instructions in the top-level `prompts` section.
No profile migration is needed. For example:

```yaml
prompts:
  tool_call_correction: >-
    No calls ran. Retry with only the offered functions, unique IDs and
    arguments matching their JSON schemas. If blocked, explain what is missing.
  required_action: 'This step requires a call. Use an offered function now.'
  discovery_feedback: 'Use only the newly offered tools. Do not guess names.'
  doctor_notes:
    quickstart: 'Run llmgw setup, then llmgw serve. Use llmgw doctor to check the profile.'
  workflow_examples:
    - {task: "Explain the test failure.", workload: standard}
    - {task: "Fix the failing tests.", workload: "workflow:agent"}
```

Use `setup --explicit-defaults --output PATH` with a new path to inspect the
effective text as annotated YAML or expanded JSON. Omitted strings use the
[embedded messages](../internal/gateway/prompts/messages.yaml). Empty strings
also select the default; whitespace-only wording is invalid. Apply changes
through a reviewed, drained profile reload or restart. Doctor identifies an
individual fragment that reaches `runtime.request_bytes` without displaying
its contents. Combined messages and tools still need to fit the model budget.

| Keys under `prompts` | Use |
| --- | --- |
| `tool_call_correction`, `required_action`, `discovery_feedback` | Private invalid-call correction, missing mandatory action reminder and tool-search result. Both corrections share `planner.tool_call_retries`. |
| `research_system`, `research_planning`, `research_synthesis`, `research_review` | Common system instruction followed by the applicable report stage. Preserve the expected JSON response shapes. |
| `decision`, `skill_draft` | Structured decisions and skill generation from quoted conversation turns. |
| `memory_context`, `note_context`, `skill_context`, `workspace_context`, `doctor_context` | Headers for transient references. `user_request_label` separates each reference from the request. |
| `text_attachment` | Label preceding a JSON-quoted text file. |
| `doctor_notes` | Override individual topics: `overview`, `quickstart`, `doctor`, `health`, `memory`, `webchat`, `access`, `routing`. Use general, non-sensitive product information only. |
| `workflow_examples` | Ordered classifier examples. Labels unavailable for a request are skipped. `[]` disables workflow examples, not ordinary workload examples. |
| `probe_prompt`, `probe_tool_prompt`, `probe_schema_prompt`, `probe_embedding` | Plain/streaming, tool, structured and embedding probes. An explicit `--probe-prompt` takes precedence. |
| `hosted_flow` | Model-step template. Include `{prompt}`, `{data}` and `{outputs}` exactly once each. |
| `work_context` | Background event and dependency template. Include `{data}` and `{goal}` exactly once each. |
| `read_matches` | Repeated-read details. Include `{tool}`, `{ttl}` and `{times}` exactly once each. |

Templates substitute their listed fields once, without interpreting braces
inside inserted data. Changing `hosted_flow` or `work_context` changes the
binding for previously reviewed runs or work. Recheck outstanding work before
changing these templates. Prompt wording never grants permissions, bypasses
consent, or replaces schema, citation or tool validation.

Existing settings stay under their original keys, including `classification`,
`router.workflow_prompt`, workflow steps, `planner`, `read_loop` and
`reasoning_watchdog`. Without an explicit `workflow_examples` list, the
calibrated examples are used only with the shipped workflow prompt and an
available agent workflow. A custom workflow prompt can opt in by supplying a list.
The tool-family selector and discovery **description** still use
`planner.tool_selection.classifier_prompt` (include `{families}`) and
`planner.tool_selection.discovery_prompt`, with
[embedded defaults](../internal/toolmenu/prompts/).

## Guided setup

Run `llmgw setup` (or `llmgw -c PATH setup`), or use `/setup` in
[terminal chat](clients.md#terminal). Use Up and Down or Tab to move between
choices, or type a name or number. Enter accepts the highlighted choice.
In a text field, press Enter to keep the displayed default, Tab to edit it,
or type a replacement. The final save question defaults to **No**.

Esc or `/cancel` cancels the terminal wizard. Canceling, closing the browser
wizard or ending input before choosing the format leaves the profile unchanged.
Redirected setup uses plain line prompts. Use `--non-interactive` or configuration
flags to skip the questions entirely.

Use `llmgw setup --web` to open guided setup in your default browser
without starting inference or the management console. The wizard follows
your system theme by default. Switch between **System**, **Light** and **Dark**
in the header from the first question onward. The step guide adapts to
Quick, Full or Repair. Each numbered stage can contain several questions;
checkmarks show completed stages. Select a button to choose an option, then
press **Continue**. **Back** returns to the previous question.

In the browser, **Models** lists each registration, model ID and provider.
Use **New Model** or **Import** to add registrations, **Edit** to change a
model without renaming its pool references, and **Enable** to turn it on or
off without deleting it. **Undo change** reverses the last staged operation.
You can make several changes before continuing to remote approval and
pool mapping. Keeping existing pool assignments does not enroll new models.
Nothing is written until **Finish**.

**Review** shows the offline checks, listener access, routing and pool
assignments. Each registered model has one row. Check any **Before serving**
instructions, then choose **Yes** and **Continue** to select a file format.
Offline checks do not contact providers.

- **Existing format** keeps the current filename and format. This is the
  default when a profile already exists.
- **YAML** is the default for a new profile. **JSON** is also available.
  The wizard shows the destination filename before saving.

Press **Finish** to write the profile. Switching formats creates a verified
backup, writes and checks the new file beside the original, then removes
the old filename. Setup refuses to overwrite a different file at the new
path. Use `--output` instead to keep both files. After a filename change,
restart any running console and use the new filename with `-c` if applicable.

If the browser does not open, copy the full private link printed in the terminal. Keep the terminal
open for any credential prompts. **Finish** or **Cancel** stops the temporary
loopback server. If you close the tab, reopen the link or press Ctrl+C in the
terminal. `--web` cannot be combined with scripted setup options.

Configuration flags such as `--pull`, `--listen`, `--admin` and `--output`
select the scripted workflow without questions. `--non-interactive` does
the same with defaults. These do not bypass administration or vault prompts.

For an existing profile the first step checks authorization. **Repair**
restores missing defaults, removes dangling/duplicate memberships and fills
missing routes without re-ranking populated pools. It cannot recover broken
syntax or invalid credentials. **Edit** starts from the saved profile;
**new** resets settings but retains administration and listener key policies.
Neither deletes vaults or history. A missing profile goes straight to depth
selection.

- **Quick** keeps, imports or configures models and suggests workflow pools.
  The local classifier remains separate, even for remote providers.
- **Full** also offers classifier settings, model capabilities, loopback
  listener, workspace, listener and admin credentials, web console, budgets
  and CLI API. Advanced JSON or YAML prompts cover workflow definitions, routing,
  runtime, planner/cache, model prompts, tool policies and pool overrides. Initialize new
  administration vaults from the CLI.

Full setup suggests the current working directory as the workflow project.
For `config.yaml`, the suggested vaults are `config.yaml.vault` and
`config.yaml.admin.vault` beside the profile. The listener unlock file defaults
to `private/config.yaml.unlock` relative to the selected vault directory.
Keep the unlock file out of vault backups. Enter `-` for passphrase-only
access or, at the project prompt, to use the working directory at runtime.
Existing paths are offered first.

When listener keys are required, saving a guided setup opens the existing
vault or creates a new one and its missing directories. If no key is active,
setup issues a client key with the vault's default lifetime. It does not
rotate or redisplay existing keys. Store the new key securely when it appears:

- `llmgw setup` and `llmgw setup --web` print it **once in the terminal**.
  Passphrase-only vaults use a hidden prompt there after confirmation.
- Setup in the authenticated management console shows it **once in the save
  dialog**. For passphrase-only vaults, use one of the terminal commands.

Scripted setup does not initialize listener credentials. Use `keys init`
and `keys create` separately for a new vault in that case.

For multiline settings, paste JSON or YAML directly into the terminal editor
and press Enter to submit. Alt+Enter or Ctrl+J inserts a line. For line-by-line
input, including scripts, enter `---` on its own line, the settings, then `...`
on its own line. In the browser, paste directly into the text area.
The pool prompt accepts a bare list or a `pools:` section.
It replaces the whole list, so include the classifier and answering pools.
Leave it blank to keep the proposed mapping.

The review checks the configuration offline. It does not contact a provider,
download a model or test API keys. It checks which provider variables are set
in the setup process without displaying their values. Set any missing variables
in the server's environment before starting it. Use `setup --pull` separately
for local Ollama downloads.

### Local Chat presets

In `llmgw setup` or `llmgw setup --web`, select the server you run separately.
Keep the suggested registration name or choose a unique name for the worker.
Enter the **exact model ID** the server accepts, including any namespace or
alias. For example, use the alias passed to `llama-server --alias` when set.
Choose a model with a working chat template.

| Preset | Registration | Suggested base URL |
| --- | --- | --- |
| [LM Studio](https://lmstudio.ai/docs/developer/openai-compat) | `lmstudio` | `http://127.0.0.1:1234/v1` |
| [llama.cpp](https://github.com/ggml-org/llama.cpp/blob/master/tools/server/README.md) | `llamacpp` | `http://127.0.0.1:9931/v1` |
| [vLLM](https://docs.vllm.ai/en/latest/serving/online_serving/) | `vllm` | `http://127.0.0.1:8000/v1` |
| [SGLang](https://docs.sglang.io/docs/basic_usage/openai_api_completions) | `sglang` | `http://127.0.0.1:30000/v1` |

Match the URL to your server. Use HTTP or HTTPS, a numeric loopback address
such as `127.0.0.1` or `[::1]`, an explicit port and the path `/v1`. Do not
use `localhost`, a query, a fragment or embedded credentials. Some llama.cpp
deployments use `8080`, also llmgw's default port. Choose distinct ports.
Keep the worker off the managed Ollama address (`http://127.0.0.1:11434/v1`
by default). Quick setup keeps the separate Ollama classifier. Full setup
lets you select a different local classifier with JSON schema support.

Leave the key blank for no authentication. For an authenticated server, enter
only the **name** of an environment variable containing its bearer token.
The preset saves an ordinary `chat/completions` registration with one slot,
no vision and `disable_chat_tools: true`. It adds no price, provider account
or Responses support. Full setup can set capacity and token limits. Reusing
a registration name replaces the worker; enter the URL, ID and any key
reference for the intended server. Use **Custom provider** for other APIs.

Setup does not start these servers, download models, discover IDs or run
inference. An optional [one-shot check](#one-shot-capability-checks) such as
`llmgw models --probe lmstudio --capability chat` sends a real request.

### Native Ollama Chat

Choose **Ollama (native Chat)** (`ollama-native`) for a separately installed
local model using [Ollama's `/api/chat`](https://docs.ollama.com/api/chat).
The original **Ollama** choice and OpenClaw `ollama` imports keep their
OpenAI-compatible `/v1` transport. For example, under `models`:

```yaml
- name: ollama-native
  protocol: ollama-chat
  base_url: http://127.0.0.1:11434
  model: qwen2.5:3b
  apis: [chat/completions]
  disable_chat_tools: true
  capacity: 1
```

Use a numeric loopback HTTP(S) origin with a port and **no path**. No
credentials, provider account, `remote: true` or `:cloud` / `-cloud` model
IDs are allowed. Use a trusted local server with cloud features disabled;
llmgw cannot verify what the server does with a local alias. This preset
does not discover, download or start a model. The separate default classifier
still uses the compatible interface.

Send system, user and assistant messages with string content. The adapter
maps the output limit to `options.num_predict` and accepts `temperature`,
`top_p` and stop sequences. It translates JSON and newline-delimited
streaming replies to Chat JSON and SSE, including `prompt_eval_count` and
`eval_count` when reported. Separate thinking fields stay out of the answer.
The preset is text-only. Set `disable_chat_tools: false` on a tool-capable
native model to translate Chat function schemas, assistant calls and matching
tool results. Use automatic selection or `tool_choice: none`, not forced
choices. Native calls require object arguments and a successful `stop`;
llmgw assigns IDs when absent and validates the entire batch before emitting
any calls. Return results using those IDs. The client still executes the tools.
No media, Responses or arbitrary Ollama options are supported.
Use a local `token_counter` if you configure a context limit.

### Hosted Chat presets

In `llmgw setup` or `llmgw setup --web`, choose a provider and enter the
**exact model ID** from that provider, including any prefixes and slashes.
Setup pins the base URL below. The gateway sends `POST` requests to
`chat/completions` under that URL and does not follow redirects.

| Preset | Registration | Fixed base URL | Default `key_env` |
| --- | --- | --- | --- |
| [Groq](https://console.groq.com/docs/openai) | `groq` | `https://api.groq.com/openai/v1` | `GROQ_API_KEY` |
| [Together AI](https://docs.together.ai/docs/openai-api-compatibility) | `together` | `https://api.together.ai/v1` | `TOGETHER_API_KEY` |
| [Fireworks AI](https://docs.fireworks.ai/tools-sdks/openai-compatibility) | `fireworks` | `https://api.fireworks.ai/inference/v1` | `FIREWORKS_API_KEY` |
| [xAI (deprecated Chat)](https://docs.grok.com/developers/model-capabilities/legacy/chat-completions) | `xai` | `https://api.grok.com/v1` | `XAI_API_KEY` |
| [DeepSeek](https://api-docs.deepseek.com/api/create-chat-completion/) | `deepseek` | `https://api.deepseek.com` | `DEEPSEEK_API_KEY` |
| [Mistral AI](https://docs.mistral.ai/api/endpoint/chat) | `mistral` | `https://api.mistral.ai/v1` | `MISTRAL_API_KEY` |
| [Cerebras](https://inference-docs.cerebras.ai/resources/openai) | `cerebras` | `https://api.cerebras.ai/v1` | `CEREBRAS_API_KEY` |
| [NVIDIA](https://docs.api.nvidia.com/nim/reference/llm-apis) | `nvidia` | `https://integrate.api.nvidia.com/v1` | `NVIDIA_API_KEY` |
| [SambaNova](https://docs.sambanova.ai/docs/en/get-started/api-keys-urls) | `sambanova` | `https://api.sambanova.ai/v1` | `SAMBANOVA_API_KEY` |

Keep the suggested variable name or enter a different one dedicated to that
provider. Never paste the key. The reference is required; `-` is not allowed.
Setup can save the profile with a missing variable, but the worker cannot
authenticate until its server process has the variable. The value is sent
as a bearer token. Setup does not discover models or send test prompts.

Review the destinations and explicitly choose **Yes** each time you select a
hosted preset, even when editing a remote-enabled profile. **No** or a blank
answer cancels setup without saving. Approval enables `allow_remote` for the
**whole profile**. Requests routed to a paid model can incur charges.
Callers without a [named provider account](#named-provider-accounts) assignment
can use shared `key_env` workers. A named assignment cannot fall back to one.
The preset does not create accounts or replace account-bound registrations.

These are text Chat registrations with JSON and streaming replies,
one slot by default, `disable_chat_tools: true`, no vision and no Responses.
Full setup can adjust capacity and limits. Use a separate registration name
when changing providers to keep routing and model-specific prices distinct.

xAI marks Chat Completions **deprecated**. Its preset uses the documented
Grok host and never switches to Responses or another host automatically.

DeepSeek and Mistral use `protocol: deepseek-chat` and `protocol: mistral-chat`
respectively. These protocols require the exact URL above and translate the
final output cap to `max_tokens` after applying llmgw limits. Supply only one
of `max_tokens` and `max_completion_tokens`. DeepSeek accepts `stream_options`
and does not use a `/v1` prefix. Mistral reports usage in its stream without
`stream_options`; the adapter removes the `include_usage` option and rejects
unknown stream options. Existing custom models do not gain a protocol from
their URL. Importing a registration with either protocol requires fresh
remote approval.

Cerebras, NVIDIA and SambaNova use `cerebras-chat`, `nvidia-chat` and
`sambanova-chat`. These registrations pin the URL even after setup and
require fresh remote approval on import. They accept text Chat without
provider routing overrides. Supply just one completion limit. Cerebras
accepts either spelling; NVIDIA and SambaNova receive `max_tokens`.
Use a local `token_counter` for context limits. The presets do not change
custom workers registered at the same URLs.

For [cost estimates](#cost-estimates), enable tracking and supply your own
rates, preferably by registration name in `costs.per_million`. No prices for
these providers are bundled. Missing rates leave tokens **unpriced**, not
free. Missing or unusable counts are recorded as missing usage. The gateway
reads standard `usage`, including on Fireworks' final stream chunk, and
falls back to `x_groq.usage` for Groq streams. Together's nested and flat
cached-token counts and DeepSeek's `prompt_cache_hit_tokens` are alternatives
to the standard cached count, not additional input tokens.

### Azure OpenAI v1

Choose **Azure OpenAI** (`azure`) in terminal or web setup. Select the host
shown for your resource, enter the resource name without its DNS suffix and
enter the **deployment name**. This can differ from the underlying model ID.
The two [Microsoft v1 endpoint formats](https://learn.microsoft.com/en-us/azure/foundry/openai/api-version-lifecycle)
are `https://RESOURCE.openai.azure.com/openai/v1` and
`https://RESOURCE.services.ai.azure.com/openai/v1`. There is no default host,
automatic switch, dated `api-version` or custom endpoint.

Choose **Chat** (the default), **Responses** or **Chat and Responses**.
The `azure-openai-chat` protocol identifier is shared by all three choices.
The `apis` list controls which requests can use the deployment. Existing
Chat registrations stay Chat-only. A dual-API registration shares capacity,
limits and pricing. Example under `models`:

```yaml
- name: azure
  protocol: azure-openai-chat
  base_url: https://my-resource.openai.azure.com/openai/v1
  model: Chat-Prod.2
  key_env: AZURE_OPENAI_API_KEY
  remote: true
  apis: [chat/completions, responses]
  disable_chat_tools: true
  capacity: 1
```

Use `apis: [responses]` and omit `disable_chat_tools` for Responses alone.
For Chat alone use `apis: [chat/completions]` and `disable_chat_tools: true`.
Neither API accepts tools. Text-only deployments cannot serve as tool planners.

Check the deployment, APIs and URL before approving remote routing. Selecting
or importing the preset requires a fresh **Yes**. Approval applies to the
whole profile. Add the registration only to the intended pools; normal llmgw
failover and [shared access rules](#hosted-chat-presets) still apply.

The gateway posts to `/openai/v1/chat/completions` or `/openai/v1/responses`
with the deployment in `model`. It sends the referenced key in `api-key`,
not a bearer token. Use a separate variable for each resource. No Entra login,
model discovery, provisioning or extra data sources are enabled.

For Responses, send a string `input` or a history of text messages. Message
content may be a string or `input_text` parts. Optional fields include string
`instructions`, `max_output_tokens`, `temperature`, `top_p` and `stream`.
The gateway always sends `store: false` to Azure. Ordinary calls requesting
storage, `previous_response_id`, `conversation`, `background`, item references,
files, images or unsupported extensions are rejected. This disables Azure
Responses storage, not every form of provider logging or retention.

With an explicitly enabled [llmgw session](sessions.md), continuation IDs
and saved turns belong to llmgw. The gateway sends the assembled text history
to the selected deployment, not the session ID or previous response ID.
Ordinary requests do not create local sessions.

JSON and streaming replies use standard token counts. Set
`costs.per_million` by registration name for your deployment; missing prices
leave tokens unpriced. The deployment name alone does not identify a rate.

### Microsoft Foundry Chat

Choose **Microsoft Foundry** (`foundry`) for a non-OpenAI deployment that
supports [v1 Chat Completions](https://learn.microsoft.com/en-us/azure/foundry/openai/api-version-lifecycle).
Enter the resource name and exact deployment name, not the underlying model.
The `foundry-chat` protocol accepts only
`https://RESOURCE.services.ai.azure.com/openai/v1`. It uses `api-key` from
the registration's `key_env` (suggested: `FOUNDRY_API_KEY`).

This choice reuses the Azure v1 transport for text Chat JSON and streaming,
sending the completion limit as `max_tokens`. It does not use the legacy
model inference endpoint or imply Responses support. Keep `apis: [chat/completions]`,
`disable_chat_tools: true` and `remote: true`. Review the destination and
deployment before approving. Use operator rates and a local counter for
context limits. Existing Azure OpenAI choices are unchanged.

### Amazon Bedrock Mantle

Choose **Amazon Bedrock Mantle** (`mantle`) only for a model served by that
endpoint. Select a [supported region](https://docs.aws.amazon.com/bedrock/latest/userguide/endpoints-region-availability.html)
and the **exact path** from the model card: `/v1` or `/openai/v1`.
Verify that the model supports [Chat](https://docs.aws.amazon.com/bedrock/latest/userguide/inference-chat-completions.html),
[Responses](https://docs.aws.amazon.com/bedrock/latest/userguide/inference-responses-api.html)
or both in that region. The gateway does not try another prefix, region
or Bedrock runtime when a request fails.

```yaml
- name: mantle
  protocol: bedrock-mantle
  base_url: https://bedrock-mantle.us-east-1.api.aws/v1
  model: openai.gpt-oss-120b
  key_env: AWS_BEARER_TOKEN_BEDROCK
  remote: true
  apis: [chat/completions, responses]
  disable_chat_tools: true
  capacity: 1
```

Confirm the model, APIs and URL in setup. Use a Bedrock API key, not an
OpenAI key. The gateway uses bearer authentication without AWS credential
discovery or refresh. Chat is the default. For Responses alone, set
`apis: [responses]` and omit `disable_chat_tools`. A combined registration
shares capacity. Responses always send `store: false`; remote continuation,
background processing and tools are rejected. Both APIs are text only,
with JSON or SSE replies. Use operator prices and a local counter for
context limits. Setup does not check live availability or data residency.

### Amazon Bedrock Converse

Select **Amazon Bedrock** (`bedrock`) in terminal or web setup, choose a
[source region](https://docs.aws.amazon.com/general/latest/gr/bedrock.html)
and supply one exact `anthropic.claude-*` or `amazon.nova-*` ID. Choose
Chat (default), stateless Responses or both. The same deployment capacity
and output limit apply to both client APIs. Example entry under `models`:

```yaml
- name: bedrock
  protocol: bedrock-converse
  base_url: https://bedrock-runtime.us-east-1.amazonaws.com
  model: amazon.nova-lite-v1:0
  key_env: AWS_BEARER_TOKEN_BEDROCK
  remote: true
  apis: [chat/completions, responses]
  disable_chat_tools: true
  capacity: 1
```

Only the listed commercial region hosts are accepted. For Responses only,
use `apis: [responses]` and omit `disable_chat_tools`. Use `max_output_tokens`
to cap generation. If you set `context_tokens`, also choose a local token
counter. This adapter does not call a provider token-count endpoint.

**Check the source and destination regions before approving.** A geographic
profile (`us.`, `eu.` or `apac.` before the model ID) permits AWS to route
across regions. The source endpoint and prefix alone do not establish the
destinations. Verify the [profile for your source region](https://docs.aws.amazon.com/bedrock/latest/userguide/inference-profiles-support.html)
and your AWS policies. Setup shows the ID, source URL, selected APIs and a
cross-region warning for those profiles. Global profiles, ARNs, custom hosts
and automatic discovery are not supported. Check model availability yourself.

Use a per-model [Bedrock API key](https://docs.aws.amazon.com/bedrock/latest/userguide/api-keys-use.html)
environment reference. The gateway sends a bearer token. It does not load AWS
profiles, contact the metadata service, sign requests, renew credentials or
provision models. Selection and import require fresh remote consent; the
[shared access and profile-wide approval rules](#hosted-chat-presets) apply.

Text requests use [Converse](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_Converse.html)
or ConverseStream. Put system or developer instructions first, then send
user and assistant text ending in a user turn. Basic sampling and output
caps are translated. Tools, media, reasoning blocks, provider-managed state
and arbitrary AWS request extensions are rejected. Streaming clients receive
SSE translated from AWS binary events. An interrupted or invalid stream
does not receive a successful completion marker.

Set operator rates in `costs.per_million` by registration name. The native
adapter does not infer a price from the Bedrock catalog. Reported cache reads
and writes count once toward input; the adapter does not request caching.
Missing rates leave usage unpriced. AWS retention depends on your account,
project and model policies.

### Google Vertex AI

Choose **Google Vertex AI** (`vertex`) in terminal or web setup. Enter a
Google Cloud project ID, select a location and enter an exact published
`gemini-*` model ID. Choose text Chat (default), stateless Responses or
both. Example entry under `models`:

```yaml
- name: vertex
  protocol: vertex-generate-content
  base_url: https://us-central1-aiplatform.googleapis.com/v1/projects/test-project/locations/us-central1/publishers/google
  model: gemini-2.5-flash
  key_env: GOOGLE_OAUTH_ACCESS_TOKEN
  remote: true
  apis: [chat/completions, responses]
  disable_chat_tools: true
  capacity: 1
```

Replace `test-project` and verify the model is available in your chosen
[location](https://docs.cloud.google.com/vertex-ai/generative-ai/docs/learn/locations).
The regional hostname and location in the path must match. **Selecting
`global` permits worldwide routing.** Its base URL is
`https://aiplatform.googleapis.com/v1/projects/test-project/locations/global/publishers/google`.
There is no automatic switch to global or another location. A regional
endpoint alone does not guarantee data residency or in-region processing.
Setup and import require fresh approval of the URL, model and APIs, with a
worldwide routing warning for global. The [shared access and remote approval
rules](#hosted-chat-presets) apply.

Set the referenced environment variable to a Google OAuth access token
authorized for the project. The gateway sends it as a bearer token, not a
[Gemini Developer API](#native-gemini-workers) key. **Renew the token yourself**
and restart the gateway with the updated environment when necessary. Profile
reload does not update the process environment. This adapter does not use
application default credentials, metadata services, `gcloud`, login or
automatic renewal. Keep tokens out of the profile and setup answers.

The adapter sends native [generateContent or streamGenerateContent](https://docs.cloud.google.com/vertex-ai/generative-ai/docs/model-reference/inference)
requests with text history, leading instructions, basic sampling and output
caps. JSON and SSE use the same capacity. For Responses only, set
`apis: [responses]` and omit `disable_chat_tools`. No tools, media, remote
continuation IDs, provider-managed conversations, discovery or explicit cache
requests are supported. Stateless generation does not override Google's
logging or retention policies.

If you set `context_tokens`, choose a local `token_counter`. The adapter
does not call Vertex `countTokens`. Set `costs.per_million` by registration
name. Reported cached tokens count within input and reported thinking tokens
within output. Missing prices leave usage unpriced.

### Pinned OpenRouter Chat

Choose **OpenRouter** in terminal or web setup. Enter an `author/model` ID
and **one provider slug** from the model's [provider list](https://openrouter.ai/docs/guides/routing/provider-selection).
Both OpenRouter and the selected provider receive the prompt. Check the
model, slug and URL at the remote approval prompt. Selecting the preset or
importing a pinned registration requires a fresh **Yes**, even if the
profile already allows remote routing.

Example entry under `models` (check availability before use):

```yaml
- name: openrouter
  protocol: openrouter-chat
  base_url: https://openrouter.ai/api/v1
  model: google/gemma-4-31b-it
  openrouter_provider: deepinfra/turbo
  key_env: OPENROUTER_API_KEY
  remote: true
  apis: [chat/completions]
  disable_chat_tools: true
  capacity: 1
```

Add the registration to the intended pools. The per-model key, shared access
and operator rates work as in [hosted Chat presets](#hosted-chat-presets).
The dedicated protocol sends the configured model and
`provider: {only: [deepinfra/turbo], allow_fallbacks: false}` in this example.
There is no `order` list. An unavailable provider cannot trigger a switch
to another provider **inside OpenRouter**. The gateway's own pool selection,
account restrictions and failover rules still apply. Review those separately
if no other worker should receive the request.

OpenRouter matches slugs by prefix. A base slug can cover several regions,
variants or service tiers. A longer slug narrows the choice but does not
guarantee data residency, a particular private endpoint or a billing tier.
Setup validates syntax offline, not availability or the service's handling
of the pin. Reusing the same URL in a custom registration does **not**
enable this protocol or alter any existing route.

Use plain text Chat messages or arrays of `text` parts. JSON and streaming
replies are supported. The preset excludes model routers (`openrouter/*`),
suffixes such as `:nitro`, presets, tools, images and Responses. Caller
overrides such as `provider`, `models`, `route`, `plugins` and `transforms`
are rejected before the OpenRouter request. Explicit probes use the same pin.

### Importing models

Select **import** and enter a path, or choose a file in the browser. The CLI
suggests a `models.json`, `models.yaml` or `models.yml` next to the profile
when present. Use trusted files only; browser uploads go to the local admin
console. Supported formats:

- An llmgw JSON/YAML profile or `models` object (including `model_templates`),
  or a JSON array of registrations. Template values are expanded. Matching
  registration names replace existing models. Import does not copy a source
  profile's admin policy, vaults, routing or remote permission.
- An OpenClaw `models.json` with `providers`, `baseUrl` and model IDs.
  Compatible `openai-completions`, `openai-responses`, `anthropic-messages`,
  `google-generative-ai` and `ollama` registrations
  are named `provider/id`. Unsupported APIs are skipped. Use environment
  references such as `${OPENAI_API_KEY}`. Inline `apiKey` secrets are not
  copied; supply an environment variable name when prompted.

Before you allow remote routing, the browser groups enabled remote models by
endpoint so you can see which models share a destination. Importing a catalog
does not contact those endpoints.

### Reviewed catalogs and compatible providers

`llmgw models --inventory` classifies the provider inventory. Native and
preset mean the documented transports have fixture coverage, not that a
vendor, account or deployment was tested live. `pinned-contract` means
only an operator-reviewed OpenAI-compatible endpoint: configure the
registration's exact `base_url`, model ID, `apis`, limits and credentials,
omit `protocol`, then label it, e.g. `provider_contracts: {my-chat: litellm}`.
Remote contracts require HTTPS and a credential reference. A label does
not select a URL, provision an account, authorize remote use or certify
the vendor. Check each needed capability explicitly, e.g.
`llmgw models --probe my-chat --capability chat-structured`. A probe can
cost money. `voyage` requires an embeddings-only compatible contract.
`rerank` uses typed decisions below. No native Apple FM, ONNX,
GitHub Copilot subscription or Anthropic-on-Vertex transport. Compatible
proxies are separate registrations, not emulation of these runtimes.

`llmgw models --refresh NAME` fetches a bounded catalog and prints old
and candidate metadata plus a revision. Review it, then repeat with
`--apply REVISION`. This fetches again and rejects a changed profile,
catalog or candidate. `llmgw models --cached NAME` reads the last saved
snapshot offline. The registration-bound JSON sidecar beside the profile
is metadata, not a credential vault; protect it like the profile. Remove
the old sidecar before repurposing a registration. Neither refresh nor
startup activates discovered IDs or changes operator overrides. Add chosen
models explicitly. Fixed deployments and dedicated runtimes use explicit IDs.

### Direct purpose and file policies

Optional top-level example for an authenticated listener with an enabled
ordinary `simple` pool. Replace names with real registrations and users.

```yaml
purposes:
  rank:
    pool: simple
    users: [alice]
    apis: [chat/completions, responses]
    decisions: true
openai_files:
  pool: simple
  max_files: 3
  max_bytes: 262144
  pdf_models: [document-worker]
  private: true
```

`decisions` needs Chat and a model supporting structured output. All enabled
members of the file pool are candidates for quoted text; `pdf_models` names
only approved vision registrations in that pool. Set `private` only with
session attachments configured. `max_bytes` cannot exceed `runtime.request_bytes`.
Combining files with a purpose requires matching pools. Restart to change
these permissions. See the [client contract](clients.md#purpose-aliases-and-decisions).

### Named provider accounts

`llmgw models` lists registrations offline. `llmgw models --discover NAME`
contacts just the selected HTTP registration's model catalog with its configured
credentials and prints validated results without editing the profile. Discovery
uses the shared administrative context, not a listener user's private account.
Remote discovery and inference both require `allow_remote: true`.

Existing `key_env` registrations need no changes. To share a credential and a
quota cooldown across registrations, declare a named account. This example
shows top-level settings and a model to add to an existing profile with an
enabled local classifier and generation pools:

```yaml
provider_accounts:
  team:
    base_url: https://api.anthropic.com/v1
    protocol: anthropic-messages
    key_env: TEAM_ANTHROPIC_KEY
default_provider_account: team
models:
  - name: team-claude
    account: team
    base_url: https://api.anthropic.com/v1
    protocol: anthropic-messages
    model: your-claude-model-id
    remote: true
    capacity: 1
    apis: [chat/completions, responses]
```

Use the same URL and protocol on the registration and account, and omit the
registration's `key_env`. For OpenAI-compatible models omit `protocol` on both.
Choose exactly one source on each account: `key_env` for an environment
variable or `vault: true` with the [provider vault](security.md#provider-vault).
Hosted presets can also use a matching named account, keeping their exact
protocol and destination restrictions. Vault-backed bearer accounts may use [OAuth device sign-in](security.md#oauth-device-sign-in)
instead of a static key. Pin the issuer, endpoints, public client ID and
scopes under `oauth`. Profile changes do not initiate sign-in.
Both sources are read at use time. `disabled: true` or
an expired RFC 3339 `expires_at` disables an account without deleting its
registrations. Startup and profile validation do not require keys or contact
providers.

With `api_keys`, optional [listener_access](security.md#listener-permissions)
restricts endpoints and request rates by verified username. Provider selection
remains independent. Set an account's `owner: alice` and the top-level
`user_provider_accounts: {alice: personal}` for an account named `personal`.
Assignments use the verified listener username, never request fields or
headers. Only a shared account (no owner) can be the default. An assigned
user cannot switch to an unrelated paid registration. Local, keyless workers
remain eligible. The administrative workflow catalog excludes private accounts.

Accounts are pinned unless the operator sets the same `fallback_group` on
explicit alternatives with the same owner, protocol, `organization` and
`region`. Both organization and region are required for a group. Each backup
needs a registration in an eligible pool. Missing, expired or disabled primary
credentials and quota cooldowns permit a backup; priority alone does not.
The administrative status snapshot reports account readiness and quota expiry,
plus per-account estimates when costs are enabled. Listener status omits these
account fields. Estimates are not provider invoices.

### Named agents

Operators can expose named assistants to specific listener users. Add these
top-level settings to a profile with `api_keys`:

```yaml
listener_access:
  users:
    alice: [models:read, chat, sessions:read, sessions:write]
    bob: [models:read, chat]
agents:
  review:
    users: [alice]
    instructions: "Review the proposed changes and identify material risks."
    max_output_tokens: 1024
    limit:
      requests: 12
      window: 1m
    projects:
      release: 'C:\Work\Release'
  writing:
    users: [alice, bob]
    instructions: "Edit technical prose for clarity and precision."
```

Names start with a lowercase letter followed by lowercase letters, digits,
`_` or `-`, up to 64 characters total. Each allowlist must be nonempty and
contain distinct configured users with `chat`. The public IDs are
`agent:review` and `agent:writing`. Model discovery additionally needs `models:read`.
Unknown and unavailable agents both return 404 on direct requests. Changes
to `agents` require a listener restart.

To publish a [native discovery card](clients.md#native-agent-cards), add a
separate top-level map and grant `agent-cards:read` to selected users in
the agent's existing allowlist. For example, add that scope to `alice`
above and publish only `review`:

```yaml
agent_cards:
  review: "Reviews proposed changes for material risks."
```

Each key must name a registered agent. Write a nonblank, printable
description suitable for disclosure. The gateway never derives it from
private instructions. Omit the map to disable the routes. Changes require
a restart, but changing only this map leaves pinned agent sessions valid.

The agent supplies a leading system message for Chat or the initial
instructions for Responses. It uses direct inference through the existing
workload router and the caller's account policy, not a named workflow.
Instructions reach the model: do not put secrets in them. An agent alone
grants no file, tool, account or workspace access. Stateless use does not require
an assistant vault. See [pinned agent sessions](sessions.md#pinned-agents)
for durable use.

The optional `projects` map assigns project names to absolute roots on the
gateway host. Use the same naming rules as agents. The listener advertises
only project names, not paths. Roots are metadata only unless you also
configure `workspace`. A change to a root changes the agent revision.

`max_output_tokens` optionally caps a single completion. A lower client or
worker limit still wins. Omit it or set zero to inherit existing limits.
The optional `limit` requires a positive request count and rolling window.
Each verified username gets its own allowance on each agent. Direct Chat,
Responses and session generation share that counter across keys and rotations.
Exhaustion returns 429 with `Retry-After` before admitting detached work.
Ordinary listener limits are checked first; agent limits cannot increase
those allowances or override provider quotas. Counters are process-local.

`delegates` optionally lists other registered agents that may receive an
explicit [child task](sessions.md#delegated-tasks) from this agent. Each
target must be distinct and available to the caller. No delegation is
enabled by default. Positive `sessions.max_children` (retained per parent)
requires positive `sessions.max_detached` (running across the listener).

#### Resident agent settings

The following example extends the earlier profile. Enable sessions, add
`workspace:read` to Alice's scopes and replace the example digest with the
SHA-256 of the exact reviewed guidance bytes. Remove `tools` unless you
also register the `format` managed tool and authorize Alice separately.

```yaml
agent_templates:
  editor:
    version: 2
    instructions: "Check claims against the supplied evidence."
agent_teams:
  release:
    guidance: "Distinguish release blockers from suggestions."
agents:
  review:
    users: [alice]
    template: editor
    team: release
    identity: "Release reviewer"
    personality: "Concise and specific."
    bootstrap: "Start with the most serious finding."
    instructions: "Review the proposed changes."
    memory_bytes: 2048
    preference_bytes: 512
    projects:
      release: 'C:\Work\Release'
    workspace:
      max_bytes: 8192
      projects:
        release:
          notes: {path: docs/notes.txt}
          rules:
            path: docs/review.txt
            guidance_sha256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
    tools:
      allow: [format]
      limit: {requests: 4, window: 1m}
```

The operator instruction order is template, team, identity, personality,
bootstrap, then the agent's own required instructions. Template versions
are positive integers. Changing the version, text, team or agent settings
changes the effective revision. Existing sessions require explicit rebind;
removing a profile does not erase user work. These settings require restart.

`workspace` enables only named UTF-8 text under the named local roots. Use
relative slash-separated paths without traversal or links. The gateway never
enumerates directories for clients. The byte limit must fit the request
limit; it bounds reads and the complete serialized array of selected texts.
Only files with an operator digest may participate in automatic guidance.
See [workspace turns](sessions.md#workspace-and-preference-turns).

`memory_bytes` narrows existing memory limits for this agent; zero disables
note context. Omit it to inherit the operator ceiling. Positive
`preference_bytes` enables the optional preference selection within that
ceiling. `tools` is a separate per-agent, per-username rolling allowance for
[agent-tagged direct calls](clients.md#managed-tools), not permission for
a model to invoke anything. Omitting it disables such calls. Direct human
calls without an agent still follow listener and tool policy.

### Private session storage

The optional [sessions configuration](sessions.md#enable-sessions) requires
an independent `assistant_vault`, authenticated `api_keys`, `listener_access`,
a positive `sessions.idle_ttl` and an encrypted `sessions.quota_bytes` limit.
Configuring a vault does not enroll ordinary inference requests in storage.

Optional [queued detached turns](sessions.md#queued-detached-turns) require
positive `sessions.max_detached` and `sessions.detached_queue` with positive
`max_waiting` and `max_per_owner` no larger than `max_waiting`. Both waiting
and held prompts count. Omit the block to disable queueing. Changes require
a restart. Only explicitly queued detached sends with `sessions:queue` can
wait for a slot; this is separate from worker pool queueing.

Optional native controls (merge into `sessions`, restart after changes):

```yaml
sessions:
  max_detached: 2
  detached_queue: {max_waiting: 12, max_per_owner: 6, max_followups: 4}
  max_control_connections: 4
  live_replay_bytes: 65536
  tool_history_bytes: 16384
  allow_thread_links: true
  incognito: {model: local-text, ttl: 10m, max_sessions: 4, max_turns: 12, max_bytes: 65536}
```

These are independent opt-ins. Omit `allow_thread_links` without configured
identity registrations. Replace `local-text` with a pinned numeric-loopback
ordinary Chat model or omit `incognito`. The tool budget must fit the
assistant quota. Live output requires detached and control capacity;
`max_followups` must not exceed `max_per_owner`. See [native session
requests](sessions.md#client-requests) for permissions and retention.

Optional [supervised work and jobs](sessions.md#supervised-work-and-jobs)
use `sessions.work`, not the detached-turn limits. Configure named lanes
with local text models, authorized agents, concurrency and per-attempt token
and spending reservations. Set per-owner and global board limits, maximum
duration, delegation depth, event retention and retry bounds. Bridge
`sources` and delivery `webhooks` are separate opt-ins. Scheduled work
requires a named listener key and a reviewed agent revision. Restart after
changes and explicitly resume held work. No schedule is enabled by default.

Optional [private notes](sessions.md#private-notes) require `sessions.memory`
with positive per-owner `max_notes` and `max_bytes` plus separate listener
scopes. Session expiry does not apply to notes. Omitting `memory` disables
access without deleting notes or excluding them from encrypted backups.

Optional [note evidence and correction history](sessions.md#note-evidence-and-correction-history)
requires positive `sessions.memory.evidence.max_revisions` (prior versions
per enrolled note) and `sessions.memory.evidence.max_bytes` (per-owner
citation and history bytes, no larger than `sessions.quota_bytes`). Restart
after changes. Omitting `evidence` disables enrollment, review and editing
of enrolled notes, but permits authorized local purge and deletion.

Optional [ranked note recall](sessions.md#ranked-note-recall) requires
`sessions.memory.recall.max_results` and `sessions.memory.recall.max_bytes`.
Both must be positive and no larger than the parent `max_notes` and
`max_bytes`, respectively. Only explicitly marked note revisions qualify.
Omit `recall` to disable it. Changes require a restart.

`sessions.memory.recall.allow_attach` defaults to false. Enabling it lets
authorized native clients [attach reviewed notes to one turn](sessions.md#attach-notes-to-one-turn)
within the recall limits. This is a separate opt-in to normal model routing,
including any configured remote providers. Each send requires explicit consent.

For [agent memory and knowledge](sessions.md#agent-memory-and-knowledge),
`recall.allow_active` additionally enables per-turn selection and stateless
group questions. It requires `allow_attach`. Optional `recall.embedding_space`
references a named space with **only numeric loopback replicas**. Omitting
it disables vector and hybrid retrieval, not keyword review.

`sessions.memory.maintenance_interval` (at least `1m`) is required for
`capture` or `knowledge`. Capture requires positive `keep_turns` and
`draft_ttl` at least as long as the interval. Knowledge requires positive
`max_facts`, `max_revisions` and `max_bytes` within the assistant quota.
Each optional group lists distinct `readers` with `knowledge:read` and
`editors` drawn from those readers with `knowledge:write`. Changes to
these settings or listener permissions require a restart. Disabling a
library or maintenance does not erase encrypted records or archives.

Optional [private reminders](sessions.md#private-reminders) require
`sessions.reminders` with positive per-owner `max_reminders` and `max_bytes`
and separate listener scopes. One-time deadlines are evaluated on read.
Set `sessions.reminders.min_interval` to `1m` or longer to enable the
[recurring reminder worker](sessions.md#recurring-reminders). Omit it to
disable recurrence. Changes require a restart. Neither session expiry nor
disabling the routes removes retained reminders.

Optional [private text attachments](sessions.md#private-text-attachments)
require `sessions.attachments` with positive per-owner `max_files`,
`max_file_bytes` and `max_bytes` and separate listener scopes. Files are
immutable and independent of conversations. Changes require a restart.

`sessions.max_control_connections` caps simultaneous [local live control](sessions.md#local-live-control)
WebSockets. Omit it or set zero to disable this separate read-only endpoint.
It requires `control:read` and `sessions:read`, even for existing session users.

### Local WebChat

WebChat is off by default. Add `webchat` to the existing
[session configuration](sessions.md#enable-sessions) and extend the intended
users' scopes. Merge these settings with existing vault and access definitions:

```yaml
listen: 127.0.0.1:8080
sessions:
  idle_ttl: 30d
  quota_bytes: 16777216
  webchat:
    listen: 127.0.0.1:8081
    code_ttl: 1m
    grant_ttl: 1h
    max_codes: 3
    max_grants: 4
listener_access:
  users:
    alice: [webchat:login, sessions:read, sessions:write, chat]
```

All five `webchat` fields are required. Use a canonical numeric loopback
address with a nonzero port distinct from the primary listener and available
to this process. Both durations and both capacities must be positive. Limits
count pending codes and active browser grants across all users. At capacity,
requests fail with HTTP 429 instead of evicting another sign-in.

Restart `serve` after configuration changes. It binds the configured port
or fails startup. The [WebChat client](clients.md#webchat) is independent of
the optional `serve --web` administrator console. A private in-memory CLI
gateway never starts the browser listener.

### Local notifications

With `api_keys` configured, opt in to [temporary local notification clients](clients.md#notification-pairing)
independently of sessions and WebChat:

```yaml
listener_access:
  users:
    alice: [notifications:pair, notifications:send]
notifications:
  code_ttl: 2m
  grant_ttl: 1h
  max_clients: 3
  max_messages: 10
  text_bytes: 1024
```

Set all five positive limits. Each issuing listener key can have up to
`max_clients` pending and paired clients combined. Each paired client holds
up to `max_messages` unacknowledged notifications of at most `text_bytes`
UTF-8 bytes each. `runtime.request_bytes` still limits JSON requests. Code
and grant lifetimes are capped by the original key's expiry. Omit the
policy to disable these endpoints. Policy changes require a restart.

### Private media and Talk

Optional `sessions.media` requires an initialized assistant vault and named
listener users. Merge into an existing sessions profile, retaining its other
settings. Restart to change this policy. Nothing is installed or downloaded
by the gateway.

```yaml
listener_access:
  users:
    alice: [sessions:read, sessions:write, chat, webchat:login, media:read, media:write, media:run, talk:use]
sessions:
  idle_ttl: 24h
  quota_bytes: 33554432
  media:
    max_files: 12
    max_file_bytes: 4194304
    max_bytes: 16777216
    max_pixels: 12000000
    max_pages: 80
    max_duration: 60s
    max_concurrent: 3
    timeout: 90s
    ttl: 24h
    pools:
      ears:
        operation: transcribe
        protocol: worker
        model: local-stt
        endpoints: [http://127.0.0.1:8821/run, http://127.0.0.1:8822/run]
        users: [alice]
        capacity: 2
        unit: second
      narrator:
        operation: speech
        protocol: worker
        model: local-tts
        endpoints: [http://127.0.0.1:8823/run]
        users: [alice]
        capacity: 1
        unit: character
        voices:
          calm: {voice: reader, instructions: "Speak slowly and clearly."}
```

Each pool has **one operation, protocol, model and trust boundary**. Register
full submission URLs, not base URLs. Replicas rotate at admission; no retries
or fallback. Use numeric loopback HTTP(S) or exact public HTTPS endpoints on
443. For hosted pools enable `allow_remote`, grant `media:remote`, and obtain
per-operation `allow_remote: true`. Set `key_env` to a dedicated bearer token
environment variable name when required. Credentials never come from callers.
Quota bytes count original files per owner; leave room for base64, metadata
and other encrypted records in the global quota. Each runtime request and
reply limit must fit base64 plus metadata. Maximum 40 million pixels, 1,000
pages, one hour duration and one hour processing timeout.

| Operation | Input | Output | Protocols |
| --- | --- | --- | --- |
| `vision` | image + prompt | text | worker, openai Chat Completions |
| `audio`, `video` | corresponding file + prompt | text | worker |
| `transcribe` | audio, optional prompt | text | worker, openai audio/transcriptions |
| `image`, `edit` | prompt; edit also requires an image | image | worker, openai images/generations or images/edits (GPT Image base64 PNG) |
| `music`, `movie` | prompt | audio or video respectively | worker, replicate |
| `speech` | text + persona | PCM16 WAV | worker, openai audio/speech (raw 24 kHz PCM) |
| `realtime` | manual PCM turn + persona | streamed PCM and text | openai Realtime WebSocket |

`worker` receives one JSON POST: `operation`, `model`, `prompt`, plus
`type` (MIME) and `data` (standard base64) for input files, or `voice` and
`instructions` for speech. Return HTTP 2xx `application/json` containing
`{"text":"..."}` or `{"type":"image/png","data":"..."}` with the appropriate
MIME type and bytes. No URL results, paths, tools or redirects. A disconnect
means stop processing. Deploy workers with logging and retention disabled
for speech. `speech` and `realtime` require named `voices`.

Example hosted pool entries **under `pools`**, subject to all hosted grants:

```yaml
live:
  protocol: openai
  operation: realtime
  model: gpt-realtime
  endpoints: [https://api.openai.com/v1/realtime]
  key_env: LLMGW_VOICE_TOKEN
  users: [alice]
  capacity: 1
  unit: second
  voices: {calm: {voice: marin, instructions: "Be concise."}}
film:
  protocol: replicate
  operation: movie
  model: "REPLACE_WITH_EXACT_64_HEX_VERSION"
  endpoints: [https://api.replicate.com/v1/predictions]
  output_hosts: [replicate.delivery]
  key_env: LLMGW_FILM_TOKEN
  users: [alice]
  capacity: 1
  unit: call
```

Use a separate pinned prediction version for music. The model must accept
`input.prompt` and return one file URL or a single-element URL array. Register
each exact output host; file downloads receive no bearer token. For Realtime
use the HTTPS handshake URL without query; the gateway selects the model,
manual turn detection and `gpt-4o-mini-transcribe` input transcription.
`unit` is `call`, `image` (image operations), `character` (speech), or
`second` (audio/video, including both directions for Realtime). Optional
`usd_per_unit` is a nonnegative estimate, not a provider invoice. Omit for
unknown price. See [processor installation](operations.md#media-processors)
and [clients](clients.md#media-and-talk).

### Research sources

With `api_keys` configured, operators can enable [one-page retrieval](clients.md#registered-research-pages)
by publishing specific URLs to specific users. For example:

```yaml
listener_access:
  users:
    alice: [research:read]
research:
  max_concurrent: 2
  timeout: 10s
  response_bytes: 1048576
  text_bytes: 16384
  sources:
    guide:
      url: https://example.org/guide
      users: [alice]
```

All four limits must be positive. `max_concurrent` limits in-flight fetches
across users. `timeout` covers DNS and retrieval. `runtime.header_bytes`
limits response headers. `response_bytes` rejects larger bodies entirely;
`text_bytes` shortens extracted text at a UTF-8 boundary. Use valid source
names as for [agents](#named-agents), with distinct `research:read` users.
Omit `research` to disable both routes. Changes require a restart.

Register only non-sensitive public HTTPS pages at a DNS hostname on port
443. No IP literals, user information, query strings or fragments. Startup
performs no lookups. Each fetch checks all returned IP addresses against
special-purpose ranges and connects to the first approved address only if
all pass. TLS still verifies the configured hostname. No proxy, credentials,
cookies, redirection or compressed responses are used. Only UTF-8
`text/html` and `text/plain` are accepted. The remote site sees the gateway's
network address and requested path. Registration is permission to make
that request, not permission to browse the rest of the site.

### Web research

Add `web` inside `research` to enable [search and reports](clients.md#web-search-and-reports).
The four retrieval limits above are still required. `sources` may be omitted
when `web` is present. Grant `research:web` to each listed user. For example,
extend the previous `alice` scopes with `research:web` and `research:report`:

```yaml
web:
  users:
    alice:
      hosts: [example.org]
      providers: [local]
  providers:
    local:
      kind: searxng
      endpoint: http://127.0.0.1:8181/search
      usd_per_call: 0
  max_results: 5
  max_redirects: 2
  reports:
    max_jobs: 16
    max_sources: 10
    max_follow: 3
    max_bytes: 262144
    timeout: 3m
    retention: 168h
    model_tokens: 2048
```

`hosts` allows only exact public HTTPS DNS names on port 443. Use
`public: true` **instead** for a user permitted to retrieve arbitrary public
HTTPS pages. Neither setting authorizes private addresses. Page queries
are allowed; credentials and fragments are not. Each redirect and follow-up
is checked separately. HTML extraction favors main article text, removing
navigation, sidebars, forms and scripts. The web policy requires
`text_bytes <= response_bytes <= 16 MiB`, request timeout up to five minutes,
1-20 results and 0-8 redirects. Search providers never follow redirects.

Register full endpoint URLs, not base URLs. Use an explicit `key_env` name
for a **separate** provider key (optional for SearXNG). Only numeric
loopback HTTP/HTTPS and public HTTPS with `allow_remote` are accepted.
The listener never infers cloud search access from a chat account.

| `kind` | Endpoint example | Contract |
| --- | --- | --- |
| `searxng` | `http://127.0.0.1:8181/search` | Enable JSON output on the instance. |
| `brave` | `https://api.search.brave.com/res/v1/web/search` | Web results, subscription header. |
| `tavily` | `https://api.tavily.com/search` | Search without generated answer. |
| `exa` | `https://api.exa.ai/search` | Search with highlights. |
| `firecrawl` | `https://api.firecrawl.dev/v2/search` | Web matches, no scrape request. |
| `parallel` | `https://api.parallel.ai/v1/search` | Objective with bounded results. |
| `openai` | `https://api.openai.com/v1/responses` | Native web search; set `model` explicitly. |
| `anthropic` | `https://api.anthropic.com/v1/messages` | Native web search; set `model` explicitly. |

`usd_per_call` is an optional operator estimate per successful search
request. Native search is limited to one tool call and 2048 output tokens;
provider-side costs can vary. Configure `reports` only with `sessions` and
an assistant vault. `max_jobs` counts retained jobs per owner. `max_sources`
is 1-64; `max_follow` cannot exceed it. `max_bytes` bounds input and
collected text and must fit the encrypted quota, which also holds metadata,
findings and other sessions. Report timeout is at most 24h. `model_tokens`
is the per-pass output limit (0 disables synthesis, maximum 65536).
`max_planning_rounds` defaults to 0. Set it to 1-8 with positive `model_tokens`
to permit [additional model-planned searches](clients.md#registered-research-pages).
Each round can incur an extra model generation and provider search. A client
must request the rounds explicitly; source, follow-up, byte and time limits
are shared across the entire report.
All requests and jobs share `max_concurrent`. Restart to apply changes.

### Managed WASI tools

`managed_tools` is absent by default. It enables [explicit native API calls](clients.md#managed-tools)
on an authenticated loopback gateway. It does not change how clients execute
model tool calls. Add the following to a profile with `api_keys` configured,
merging existing `listener_access` entries. Replace the example path with an
absolute local path and the placeholder with the approved module's SHA-256:

```yaml
listener_access:
  users:
    alice: [tools:read, tools:invoke]
    reviewer: [tools:read]
managed_tools:
  max_concurrent: 2
  module_bytes: 8388608
  memory_bytes: 67108864
  input_bytes: 65536
  output_bytes: 65536
  timeout: 5s
  tools:
    format:
      module: 'C:\llmgw\tools\format.wasm'
      sha256: 'REPLACE_WITH_REVIEWED_64_HEX_DIGITS'
      description: Format a text fragment
      users: [alice, reviewer]
```

Use a reviewed WASI Preview 1 command with a no-argument `_start`, not a
native executable. Verify its provenance before pinning its exact bytes.
The gateway does not install, scan for or download tools. `serve` checks each
listed regular file against `module_bytes` and its SHA-256 before compiling
the exact bytes in memory. A missing file, mismatched digest, incompatible
entry point or unsupported function import fails startup. Replacing the file
does not replace the loaded module. Restart after reviewing configuration or
module changes. The private CLI fallback does not load managed tools.

All limits are required and positive. `max_concurrent` applies across users
and tools. `memory_bytes` caps guest linear memory per invocation, in 65536-byte
pages up to 4294967296 bytes. This is not an OS process memory limit: the
interpreter, compilation, guest tables and gateway buffers also consume memory.
`timeout` limits execution wall time. The gateway's normal request body limit
applies to the JSON envelope in addition to the text input limit.

By default each invocation gets a new interpreter guest with no filesystem
mounts, network connections, host environment, arguments or gateway secrets.
Only the supplied text is delivered to stdin. No host command fallback exists.
Modules must be trusted and operator-reviewed; the interpreter shares the
gateway process. Do not use this as an arbitrary user-upload execution service.

To offer tool descriptions as [read-only MCP resources](clients.md#mcp-resources),
set `mcp_resources: true` alongside `max_concurrent` under `managed_tools`.
Grant `mcp:read` and `tools:read` to each eligible listener username and
include that username in the intended tools' `users` lists. For example,
change the `reviewer` scopes above to `[tools:read, mcp:read]`. The option
defaults to false. Restart to change the catalog or its permissions. No
MCP client credentials, external URLs or new listening port are required.

#### Managed commands and private worktrees

The following additions require sessions with an unlocked assistant vault.
Merge them into the policy above, **retaining the resource limits**. Add
`actions:decide` to the independent reviewer's listener scopes. Configure
[identity](security.md#access-profiles-and-pairing) with positive `ttl`,
`max_pending`, `max_receipts` and `tools: {publish: reviewer}`. For the
[hosted workflow example](workflows.md#hosted-workflows), give Alice
`flows:run` as well as `tools:read` and `tools:invoke`.

```yaml
managed_tools:
  processes: {max_handles: 8, ttl: 2m}
  max_program_steps: 8
  worktrees:
    max_trees: 3
    max_bytes: 65536
    projects:
      release:
        root: 'C:\Work\Release'
        files: {notes: docs/notes.txt}
  tools:
    snapshot: {kind: tree.open, project: release, users: [alice], description: Copy release notes}
    read: {kind: tree.read, project: release, users: [alice], description: Read a copy}
    search: {kind: tree.search, project: release, users: [alice], description: Find literal text}
    write: {kind: tree.write, project: release, users: [alice], description: Replace a copy}
    patch: {kind: tree.patch, project: release, users: [alice], description: Edit a copy}
    diff: {kind: tree.diff, project: release, users: [alice], description: Compare a copy}
    publish: {kind: tree.publish, project: release, verify: check, users: [alice], description: Publish reviewed notes}
    drop: {kind: tree.drop, project: release, users: [alice], description: Discard a copy}
    sequence: {kind: program, users: [alice], description: Bounded registered calls}
    check:
      module: 'C:\llmgw\tools\check.wasm'
      sha256: 'REPLACE_WITH_REVIEWED_64_HEX_DIGITS'
      description: Check text on stdin
      users: [alice]
    inspect:
      module: 'C:\llmgw\tools\inspect.wasm'
      sha256: 'REPLACE_WITH_REVIEWED_64_HEX_DIGITS'
      project: release
      command:
        args: [--summary]
        env: {FORMAT: plain}
        mounts: [notes]
        background: true
      description: Inspect a snapshot
      users: [alice]
```

`command` supplies the registered name as argv[0], fixed arguments and
literal, nonsecret environment values. No host variables are inherited or
expanded. A command with `project` requires explicit `mounts`: a read-only
in-memory copy of each alias at `/ALIAS`, **not** the project directory.
No sockets, subprocesses, uploaded code or native fallback. Background
execution requires both `processes` and `command.background: true`.
`max_handles` counts running and retained handles across users. The guest
timeout still applies. Register `kind: program` only with a positive
`max_program_steps` (maximum 128).

Worktrees are owner-private encrypted snapshots, not Git checkouts.
`max_trees` is per owner. Each tree's originals and changed copies together
must fit `max_bytes` and the encrypted store quota. Register only trusted
local roots and exact slash-separated paths to existing regular UTF-8
files. No directory scans, links, repository metadata or environment
files. Do not register credentials or mutable paths controlled by other
tenants. The credential filter is heuristic. Changing a project binding
invalidates its old snapshots; retain an authorized drop tool for cleanup.

`tree.publish` requires a named independent reviewer. The optional `verify`
names a separately authorized, unmounted, unprotected WASI filter. Its
stdin is the proposed text, not a path. A nonzero exit, error or truncated
output triggers guarded rollback. A verifier is not a host shell.
See [managed requests](clients.md#worktrees-and-commands).

### Offline extension inspection

The native `llmgw.extension.v1` contract describes **one WASI text filter**.
Inspection is optional and separate from enabling [managed tools](#managed-wasi-tools).
Supply the two local files explicitly, plus the SHA-256 of the exact manifest
bytes from an independently trusted source:

```sh
llmgw extensions inspect format.json format.wasm --sha256 MANIFEST_SHA256
```

The manifest is one UTF-8 JSON object. Replace the example module hash with
the **module's** 64 hexadecimal digits before publishing the manifest pin:

```json
{
  "api_version": "llmgw.extension.v1",
  "name": "format",
  "revision": 1,
  "capability": "wasi-text-filter",
  "description": "Format a text fragment",
  "module_sha256": "REPLACE_WITH_REVIEWED_MODULE_SHA256"
}
```

All fields are required and case-sensitive. Duplicate and unknown fields,
including file paths, permissions and users, are rejected. Names match
`^[a-z][a-z0-9_-]{0,63}$`. Use a positive integer revision and nonblank
printable description. The revision is descriptive, not an update policy.

The inspector verifies the manifest before parsing it, checks the module
against `module_sha256`, then performs the same compilation, entry point
and WASI function import checks as startup. It never starts the guest. It
does not check runtime behavior, sign the package or establish its publisher's
identity. Even a whitespace or line-ending change invalidates the manifest pin.

`--manifest-bytes` defaults to 65536, `--module-bytes` to 8388608 and
`--memory-bytes` to 67108864. Use the intended gateway's module and linear
memory limits for a matching compatibility check. No profile, credentials,
discovery, installation or downloads are involved.

On success the JSON preview contains `manifest`, `manifest_sha256` and
`tools`. Review the named entry under `tools` before manually merging it into
`managed_tools.tools`. The preview deliberately has `users: []`, which is
invalid for serving. Choose authorized listener usernames and resource limits
yourself. The gateway loads only the registered module, not the manifest,
and rechecks the registered **module** SHA-256 at startup.

### Offline skill inspection

Inspect one explicit [Agent Skills](https://agentskills.io/specification)
file without a profile, credentials or running gateway:

```sh
llmgw skills inspect check-data/SKILL.md
llmgw skills inspect check-data/SKILL.md --sha256 REVIEWED_SHA256 --skill-bytes 131072
```

Use a local regular file named `SKILL.md`. `--skill-bytes` defaults to
262144. The optional 64-digit hexadecimal pin is checked before parsing.
The reported SHA-256 covers the exact file, including line endings and
instructions. A digest alone does not identify or authenticate the author.

Start the UTF-8 file with a YAML mapping between `---` lines and follow it
with nonempty Markdown. Use a `name` matching the parent directory (up to
64 lowercase letters or digits, with single hyphens between words) and a
`description` of 1 to 1024 characters. Optional fields are `license`,
`compatibility` (up to 500 characters), `allowed-tools` and `metadata`
(string keys and values). Quote strings that YAML would read as numbers
or booleans. Duplicate field names and aliases are rejected.

The JSON report includes `name`, `description`, `bytes`, `sha256` and two
lists. A successful inspection can still have findings:

- `unsupported_fields` names extra top-level fields and nested vendor data
  such as `metadata.openclaw`. The inspector does not interpret them.
- `unchecked_requirements` names any `compatibility` and `allowed-tools`
  declarations. Inspection does not check installed software or grant access.

The report omits the instruction body and arbitrary metadata values. Treat
reported names and descriptions as untrusted text. No directories are
scanned, referenced files opened, software installed or instructions sent
to a model. This command does not add the skill to a library or activate it.

### One-shot capability checks

`llmgw models` lists registrations offline. `llmgw models --discover NAME`
reads the selected registration's provider catalog. Neither tests inference.
To explicitly authorize one **potentially billable** check, name one model
registration and one capability, for example:

```sh
llmgw models --probe claude --capability chat-tools --probe-tokens 96
llmgw models --probe gemini --capability responses-structured
llmgw models --probe docs-a --capability embeddings
```

| Capability | Expected observation |
| --- | --- |
| `chat`, `responses` | A completed text reply of `OK` |
| `chat-stream`, `responses-stream` | The same reply through a completed event stream |
| `chat-tools`, `responses-tools` | One `confirm_check` function call with `{"ok":true}`; nothing is executed |
| `chat-structured`, `responses-structured` | A schema request returning exactly `{"ok":true}` |
| `embeddings` | One valid vector of the dimension declared by the registration's space |

The command requires administrative authorization. It targets an enabled
HTTP registration with the requested API and honors remote permission,
disabled capabilities and account binding. A named account must be the
shared default. No classifier, alternate registration, retry or paid-account
fallback is used. This is a standalone diagnostic, outside the running
gateway's queue, schedules, quota state and cost ledger. Configured token
counting and credential renewal may make additional requests.

`runtime.probe_timeout` limits the check. Generation output defaults to 64
tokens, subject to the registration's tighter limits. `--probe-prompt` can
replace the synthetic input but does not change the expected result. Use
only non-sensitive test text: command arguments can appear in shell history.
Success prints registration, capability and `matched: true` as JSON. Failure
returns a nonzero exit status without printing provider content. A mismatch
is not proof that the feature is unsupported. Neither outcome edits the
profile or changes route selection. Checks never run automatically.

### Embedding spaces

Add dedicated OpenAI-compatible registrations under `models`, then name their
public spaces at the top level. Keep the existing generation and classifier
pools. Embedding registrations do not belong in those pools.

```yaml
models:
  - name: docs-a
    base_url: http://127.0.0.1:11434/v1
    model: nomic-embed-text
    apis: [embeddings]
    capacity: 2
  - name: docs-b
    base_url: http://127.0.0.1:11435/v1
    model: nomic-embed-text
    apis: [embeddings]
    capacity: 1
embedding_spaces:
  docs:
    dimensions: 768
    max_batch: 16
    replicas: [docs-a, docs-b]
```

The operator must verify that every replica uses the same model revision,
preprocessing and output space. Equal vector lengths alone do not guarantee
compatibility. Use a new alias and re-embed stored data when changing spaces.
`dimensions` and `max_batch` are required positive integers. A single replica
pins the alias. Replicas are tried in order subject to remote permission,
verified account policy, scheduling, capacity and cooldown. Account failover
also requires an approved account group. A quota rejection permits reselection
inside the same space; malformed results and ordinary rate limits do not.
Aliases sharing a registration share its capacity and quota. No catalog probe,
model download or classifier call is needed. See [clients](clients.md#embeddings).

### Native Gemini workers

Choose **Gemini Developer API** in guided setup, enter a model ID available to
your account and review remote routing. Or add this entry under `models`,
replace the example ID and reference `gemini` in a generation pool. Keep the
classifier local and set `allow_remote: true` for Google's public service.

```yaml
- name: gemini
  protocol: google-generative-ai
  base_url: https://generativelanguage.googleapis.com/v1beta
  model: your-gemini-model-id
  key_env: GEMINI_API_KEY
  remote: true
  capacity: 1
  apis: [chat/completions, responses]
  vision: true
```

The gateway uses `X-Goog-Api-Key` from the process environment or a matching
[named account](#named-provider-accounts). The `/v1beta` suffix and `models/`
prefix on the model ID are optional. `llmgw models --discover gemini` lists
models advertising `generateContent`, including their reported token limits.
This is the [Developer API](https://aistudio.google.com/api-reference/generate-content),
not [Vertex AI](#google-vertex-ai), the Interactions API or a Google sign-in flow.

Chat and Responses support JSON and SSE, initial system instructions, text,
inline base64 images and PDFs with `vision`, JSON schemas, stop sequences,
function tools and parallel text results. Tool execution stays with the client.
URL media, hosted tools, multiple candidates and forcing parallel calls off
are unsupported. Sampling and thinking controls depend on the selected model:
`none`/`off` requests a zero thinking budget; `minimal`, `low`, `medium`,
`high` and `xhigh` request the corresponding thinking level. Without an output
limit the provider default applies. Usage includes cached prompt tokens in input
and thinking tokens in output.

For signed tool calls, return the full history, including the original call IDs
and arguments. Private signatures stay in the bounded process-local replay
cache (`runtime.history_prefixes` and `runtime.reply_bytes`), scoped to the
listener identity, worker, account, credential and matching history. After a
restart, credential change or eviction, the provider may reject a continuation.

### Native Claude workers

Choose **Anthropic Claude** in guided setup and enter the provider model ID,
or add a registration like this to `models` and reference its `name` in a
generation pool. Replace the example model ID with one your account supports.
Keep the classifier local. Public Anthropic access also requires the top-level
`allow_remote: true`. An ordinary OpenAI-compatible registration omits `protocol`.

```yaml
- name: claude
  protocol: anthropic-messages
  base_url: https://api.anthropic.com/v1
  model: your-claude-model-id
  key_env: ANTHROPIC_API_KEY
  remote: true
  capacity: 1
  apis: [chat/completions, responses]
  vision: true
  anthropic:
    default_output_tokens: 4096
    cache_ttl: 5m
```

The `apis` list names client formats, not upstream paths. Direct, planner,
delegated and workflow queries use `/v1/messages` with version `2023-06-01`.
The provider key comes from the gateway environment or named account, never a client
header or CLI subscription. A base URL with or without `/v1` works. Beta
features are off by default; provider-hosted tools are not enabled.
Use `llmgw models` to list the
configured registrations offline. `llmgw models --discover claude` queries
that registration's `/v1/models` and prints the catalog without saving changes.
Both commands use local admin authorization. A failed lookup leaves the
configured registrations usable.

`default_output_tokens` applies when neither a request nor a model output
limit supplies a value. `max_output_tokens` remains the model cap. Enable
`vision` for images and documents. OpenAI file inputs require the separate
[file policy](#direct-purpose-and-file-policies); no file URLs. The adapter maps
function tools, parallel results, stop sequences and JSON schema output. It
does not emulate JSON-object mode, multiple choices, or simultaneous
`temperature` and `top_p`. Set `disable_sampling`, `disable_structured_output`
or `disable_forced_tools` under `anthropic` for incompatible models. The optional
`service_tier` is `auto` or `standard_only`.

For the Messages listener, `anthropic.betas` is a comma-separated
allowlist. The reviewed names are `claude-code-20250219`,
`interleaved-thinking-2025-05-14`, `effort-2025-11-24`,
`structured-outputs-2025-11-13` and `prompt-caching-2024-07-31`. The first
three were requested by the tested Claude Code client. Only requested,
registered names are rebuilt upstream. `anthropic.request_cache: true`
allows up to four `cache_control` markers on tools, system blocks,
message blocks or the request. Use `type: ephemeral` and optional `ttl`
(`1h` before `5m` or omitted). They replace the default cache policy on
that request; counts omit markers. No nested tool-result markers.
Thinking requests support `disabled`, `adaptive` or `enabled` with a
`budget_tokens` of at least 1024 and below the final output cap. Active
thinking and effort require the adaptive-thinking capability. No forced
tools or sampling with active thinking.

Set `anthropic.adaptive_thinking: true` only on compatible models and list
the supported `reasoning_efforts` on the registration. Adaptive thinking cannot
be combined with forced tools or sampling overrides. Signed thinking from a
tool turn stays in memory, scoped to the same registration, provider key,
listener identity and matching conversation. Each model retains at most
`runtime.history_prefixes` entries and `runtime.reply_bytes` encoded bytes.
Restarting or rebuilding the pool clears that state. Clients receive only
visible text and tool calls.

Caching is off unless `anthropic.cache_ttl` is `5m` or `1h`. Provider-side
cache retention is separate from llmgw's local caches. Native input totals
include regular input, cache reads and cache writes once. Configure
`input`, `cached_input`, `cache_write_5m`, `cache_write_1h` and `output` under
`costs.per_million.<registration>`. Aggregate writes without a TTL breakdown
use `cache_write`. Unpriced usage stays visible. OpenClaw `cacheRead` and
`cacheWrite` populate cached input and the base write rate; for Claude the
base rate also applies to 5-minute writes, not the 1-hour rate.

### Suggested pool mappings

Setup examines enabled inference workflows, their input choices, fixed
pools, category and role routes, and workloads. It can enroll optional Chat
tiers and keyed Agent pools. It excludes disabled models, dedicated classifier
and exceptional registrations, and remote workers without permission.
Edit defaults to **keep**; choose another option to remap.

Automatic mapping enrolls up to **five eligible models per pool**, in
rank order. If necessary, the last slot preserves support for a client
API (Chat or Responses) that the higher-ranked models lack. Planner
members use their own upstream APIs and must support tools. Explicit
model pins and manual pool lists are not padded with backups.

1. **Lowest cost** picks the cheapest eligible model that meets each task's
   capability target. Simple work targets basic capability, standard work
   targets general, complex work targets advanced, and maximum quality and
   planning target expert. If no model meets a target, setup prefers the
   strongest available fit. Known or explicitly rated planners must be
   at least advanced at planning.
   Setup compares standard input plus output rates. Unpriced local models
   and private LAN IPs are treated as self-hosted; unknown public pricing
   ranks last for the same fit. Explicit rates take precedence. LAN models
   still require remote routing permission.
2. **Intelligence** favors the strongest task ratings without a price
   penalty. Estimated size and context limits break ties.
3. **Speed** starts with smaller models and uses the gateway's measured
   `fastest` strategy in ordinary answer pools. Planner uses priority.
4. **Custom** accepts preferences like `prefer local`, `lowest cost`,
   `best intelligence` or `fastest`, an exact model name, or assignments
   such as `simple=local, complex=provider/large`. Other pools use cost.
   Suggestions are interpreted locally, not sent to an LLM.

#### Task ratings

Setup uses llmgw's [task categories](routing.md#task-categories), not
OpenRouter spending as a measure of quality. With the built-in Agent,
**Lowest cost** and **Intelligence** compare each enabled category separately,
including those matched by `*`. When the selected members differ from the
tier, setup adds a workflow-only pool and saves explicit `category_pools`
on the Agent's `execute` step. The web review shows each model registration
once, with its highest-ranked assignments first. Expand **more pools** to
see lower ranks, or expand a pool to see its tasks. **Before serving** lists
each provider variable needed by active members, including backups, once.
Existing workflow definitions, including previously saved splits,
keep their routes on subsequent edits. Remapping re-ranks the members of
each pool against all its tasks. Manual pool replacement discards new splits.

The offline defaults are estimates informed by [Artificial Analysis' OpenAI
evaluations](https://artificialanalysis.ai/providers/openai), not live scores.
For example, at maximum effort Sol and Astra scored about 44% and 48% on
FrontierCode-AA 2.0 and 60% and 66% on Terminal-Bench 4.1. Setup puts both
in the expert coding band, so Sol wins at standard prices. AA-Briefcase and
AutomationBench are **proxies** for planning, not direct tests of llmgw's
planner. HLE-Diamond and Terminal-Bench-Science inform reasoning and research.

| Model | General rating | Coding | Planning | Research | Reasoning |
| --- | --- | --- | --- | --- | --- |
| GPT-6 Luna | 1 | 1 | 1 | 1 | 1 |
| GPT-6.1 Terra | 2 | 3 | 2 | 2 | 2 |
| GPT-6.2 Sol | 3 | 4 | 3 | 3 | 3 |
| GPT-6.3 Astra | 4 | 4 | 4 | 4 | 4 |

Coding, planning, research and reasoning categories target expert capability.
Other tasks use the pool's difficulty target. The planner uses
`planning-decision-support`. The review shows the lowest rating across a
pool's tasks. Ratings guide setup only; runtime uses the saved routes.

Use 1 (basic), 2 (general), 3 (advanced) or 4 (expert). An exact task
override takes precedence over an explicit general rating, then the bundled
estimates. Unfamiliar models use size, reasoning and model ID hints. For
example, these fields on a model registration describe a coding specialist:

```yaml
capability: 2
task_capabilities:
  implementation: 4
  testing-verification: 4
  planning-decision-support: 1
```

In **Full → advanced policies**, enter general ratings by registration
name (`{"my-worker": 2}`; `0` restores automatic estimates). The next
question replaces the task overrides for each named registration, e.g.
`{"my-worker": {"implementation": 4}}`. Use `{"my-worker": {}}` to clear
its task overrides. Both questions accept JSON or YAML.

### A complete local profile

This example uses the two models downloaded by the quickstart. The three
answer pools share **one** slot because they reference the same registration.
The classifier has its own slot and must support Chat with JSON Schema output.

```yaml
listen: 127.0.0.1:8080
allow_remote: false
models:
  - name: classifier
    base_url: http://127.0.0.1:11434/v1
    model: qwen2.5:0.5b
    capacity: 1
    apis: [chat/completions]
  - name: local
    base_url: http://127.0.0.1:11434/v1
    model: qwen2.5:3b
    capacity: 1
    apis: [chat/completions, responses]
pools:
  - {name: classification, members: [{model: classifier}]}
  - {name: simple, members: [{model: local}]}
  - {name: standard, members: [{model: local}]}
  - {name: complex, members: [{model: local}]}
```

`name` identifies a registration inside llmgw. `model` on the registration
is the ID sent to the upstream. `model` on a pool member refers to `name`.
An unassigned model receives no requests and is not downloaded by `--pull`.

To update your separate copy and run it on a free loopback port:

```powershell
.\llmgw.exe -c .\local.yaml setup --listen 127.0.0.1:8090 --allow-remote=false
.\llmgw.exe -c .\local.yaml serve
```

Use the same `-c` path with `cli` and `status`. When editing a running
gateway, check which changes [require approval or restart](operations.md#reloading-profiles).

### MCP connections and exports

Omit `mcp` to disable the client and scoped server. This is **not** the
`managed_tools.mcp_resources` switch for the original read-only server.
Merge a policy like this with the existing listener access and session settings:

```yaml
mcp:
  ttl: 5m
  timeout: 15s
  max_grants: 8
  max_bytes: 262144
  export_sessions: true
  export_tools: [echo]
  connections:
    docs:
      url: http://127.0.0.1:8088/mcp
      users: [alice]
      agents: [editor]
      tools: [lookup]
      prompts: [outline]
      resources: ["docs://reference", "ui://docs/page"]
      apps: {"ui://docs/page": "REVIEWED_HTML_SHA256"}
      relay: true
```

Replace placeholders with independent lowercase SHA-256 values. Omit
`export_tools` unless the named standalone WASI tools are already registered.
`export_sessions` requires encrypted sessions. For stdio, replace `url` with
an absolute `executable`, `sha256` and fixed `args` array. This is trusted
native code, not a sandbox. Use an operator-owned executable directory.
HTTP uses the exact endpoint, no redirects or ambient proxy. Use HTTPS with
`allow_remote` or numeric loopback. Optional `bearer_env` and `account` are
mutually exclusive. `account` names a vault-backed OAuth device account
with the same `base_url` and owner restrictions. Complete device login
separately. An optional `event_source` names a configured `mcp` work source.
See [grant and relay requests](clients.md#scoped-mcp).

### Reviewed skill library

Under `sessions`, configure `skills` separately from the offline inspector:

```yaml
skills:
  max_skills: 32
  max_versions: 4
  max_bytes: 65536
  context_bytes: 16384
  roots:
    - source: personal
      directory: 'D:\reviewed\alice'
      users: [alice]
      agents: [editor]
      pins:
        brief:
          sha256: "REVIEWED_SKILL_MD_SHA256"
          resources: {"references/style.txt": "REVIEWED_RESOURCE_SHA256"}
          platforms: [windows, linux]
```

Roots contain direct child directories such as `brief/SKILL.md`.
Precedence is bundled, managed, personal, then workspace. A later source
must explicitly pin `override: true` to replace a verified earlier source.
Personal roots name exactly one user. Workspace roots require `project`
and `agents`; other roots may restrict either. Unpinned candidates,
unknown fields, unchecked tool/compatibility requirements, unsupported
platforms and changed digests are not activatable. `dependencies` maps
absolute local files to independent checksums, never commands to execute.
Keep administrator-only material outside these roots. The
[library API](sessions.md#reviewed-skills) does not install software.

### Coding runtimes

Add `coding` **under `sessions`** in an authenticated, assistant-vault-enabled
profile. Omit it to disable coding sessions, the IDE bridge's listener API
and A2A. For example:

```yaml
coding:
  max_sessions: 32
  max_concurrent: 4
  max_bytes: 1048576
  timeout: 10m
  idle_ttl: 5m
  runtimes:
    editor:
      user: alice
      adapter: acp
      executable: 'D:\tools\editor-acp.exe'
      sha256: "REVIEWED_ADAPTER_SHA256"
      home: 'D:\agents\alice-editor'
      workspaces: {project: 'D:\src\example'}
      permissions: [read, edit]
      peers: [reviewer]
    reviewer:
      user: alice
      adapter: codex
      executable: 'D:\tools\codex.exe'
      sha256: "REVIEWED_CODEX_SHA256"
      home: 'D:\agents\alice-codex'
      workspaces: {project: 'D:\src\example'}
  inbound:
    alice: {runtime: reviewer, workspace: project}
```

Register each runtime for **one listener user**. Give every local registration
a separate private home, prepared and signed in outside llmgw. Use existing
absolute, unlinked directories and a pinned executable, not a shell command.
Optional fixed `args` precede adapter-specific arguments. `permissions`
lists the kinds of requests that can be presented for **one-time** approval
(`read`, `edit`, `execute`), not a grant. `peers` lists same-user targets
for explicit delegation. `inbound` is optional; each entry exposes exactly
one local assignment to that authenticated A2A caller.

| Adapter | Runtime contract |
| --- | --- |
| `codex` | Native `app-server` stdio. Requires ChatGPT sign-in in `HOME/.codex`. Uses read-only sandbox and on-request approval, supports live steering. |
| `claude` | Claude Code stream-JSON. Requires `auth status` to report a logged-in `claude.ai` account and the expected `HOME/.claude` config directory. No Console/API key fallback. |
| `acp` | An installed ACP v1 stdio adapter for Copilot, Gemini, Muse or another approved harness. Use a separate registration per harness. The adapter owns sign-in, billing and native capabilities. |
| `a2a` | Hosted HTTP+JSON text peer. Supply `user`, `adapter: a2a`, `url` (exact base without trailing slash) and `bearer_env`. No executable, home, workspace or local permissions. Non-loopback requires HTTPS and `allow_remote`. |

Local children run **as the gateway OS user** in the actual project, not a
private copy. Pins, a minimal environment and a dedicated home do not sandbox
trusted programs or their descendants. Inspect their settings, project
hooks, plugins, persistent permissions, account and billing before enabling.
Do not reuse a home or hosted account across owners. The gateway neither
supplies provider keys to children nor substitutes its inference pool.

`max_sessions` is per owner; `max_concurrent` covers active operations and
idle non-resumable ACP processes across the listener. `max_bytes` limits
prompts, protocol lines, replies, progress and catalog data, within 16 MiB
and the assistant quota. Allow room for protocol overhead. `timeout` is at
most 24 hours and `idle_ttl` at most one hour. Changes require restart.
Existing bindings require the same runtime registration. See
[coding sessions and interoperability](clients.md#coding-sessions).

### Native extension host

The public [Go SDK](../extension/extension.go) uses `llmgw.extension.v2`.
The v1 inspector remains offline. Example opt-in host:

```yaml
extensions:
  directory: 'D:\llmgw-data\installed'
  max_concurrent: 2
  package_bytes: 16777216
  memory_bytes: 67108864
  input_bytes: 65536
  output_bytes: 65536
  timeout: 10s
  publishers: {team: "BASE64_ED25519_PUBLIC_KEY"}
  feeds:
    reviewed: {directory: 'D:\llmgw-data\feed'}
  slots:
    format:
      publisher: team
      feed: reviewed
      capability: wasi-text-filter
      users: [alice]
```

Use distinct existing private directories. The optional top-level
`extensions.directory` persists signed current and previous packages, not
execution permission. Without it installs are in memory. Instead of a feed
directory, `url` and `sha256` pin an exact HTTPS JSON array of signed
packages (`allow_remote` required); no automatic refresh or activation.
`package_bytes` bounds the feed, including JSON/base64 overhead.

`wasi-text-filter`, `wasi-tool`, `wasi-context` and `wasi-command` consume
explicit UTF-8 input on stdin and return UTF-8 stdout; `wasi-hook` requires
an `events` allowlist and receives JSON `{event,input}` only on explicit
dispatch. No host shell, mounts, network or automatic interception.
For `service`, `provider` and `runtime`, configure `executable`, `sha256`
and fixed `args` on the slot for a single binary. To switch binaries on
upgrade, use `versions` **instead** of those three slot-level fields:

```yaml
echo:
  publisher: team
  feed: reviewed
  capability: service
  users: [alice]
  versions:
    "1":
      executable: 'D:\services\echo-v1.exe'
      sha256: "REVIEWED_V1_SHA256"
      args: [service]
    "2":
      executable: 'D:\services\echo-v2.exe'
      sha256: "REVIEWED_V2_SHA256"
      args: [service, --compact]
```

Place `echo` under `extensions.slots`. Keys are positive decimal manifest
revisions without leading zeros. Each pin must match the signed digest.
Install the binaries independently; packages cannot supply launch paths
or arguments. Keep the current and rollback pins and files available.

Provider and runtime slots also require `model` naming a distinct non-streaming,
Chat-only registration with `base_url: http://127.0.0.1:1` as an inert
marker, no credentials, custom protocol or token counter. The gateway
dispatches to the child instead of that address. Streaming Chat requests
skip these slots during routing. The model still uses
ordinary generation routing and accounting. See [operations](operations.md#extension-lifecycle).

## Cost estimates

Tracking is off by default. Enable it in the profile or replace the whole
section with `setup --costs JSON`. This is enough for known OpenAI models:

```yaml
costs:
  enabled: true
  monthly_budget: 100
```

### Provider pricing

With tracking enabled, llmgw matches the exact `base_url` hostname and
upstream `model` ID. The OpenAI catalog covers `api.openai.com` for GPT-6
Luna, GPT-6.1 Terra, GPT-6.2 Sol and GPT-6.3 Astra, including long-context
rates. Registrations sharing the same upstream ID can use the same card.
An OpenAI-compatible API alone does not imply OpenAI prices. For a proxy,
set `pricing_provider: openai` on the model or its `model_templates` entry
to select that catalog explicitly. This does not change the destination,
credentials or inference protocol.

For [Amazon Bedrock](https://aws.amazon.com/bedrock/pricing/), set
`pricing_provider: bedrock` explicitly. The catalog uses exact upstream
`model` values, not local registration names. For example, `gpt-6.3-astra`
uses the same prices as the `global.openai.gpt-6.3-astra` inference profile,
while `openai.gpt-6.3-astra` uses US in-region prices. Keep the ID your
endpoint accepts. The catalog does not add or remove region prefixes.
See the [Bedrock pricing guide](../internal/gateway/pricing/bedrock.md)
for model IDs, regional and long-context rates, and example costs.

The Bedrock catalog also includes gateway aliases that are not AWS model
IDs. These use public standard token prices from [Fireworks](https://fireworks.ai/pricing),
[Together](https://www.together.ai/pricing) (`-together`),
[Google Cloud](https://cloud.google.com/vertex-ai/generative-ai/pricing) (Gemini Global)
and [BytePlus](https://docs.byteplus.com/en/docs/ModelArk/1544106) (dated DeepSeek Pro and GLM 5.2).
These estimates exclude promotional credits and are not verified AWS or
gateway contract rates. For example, `glm-5.3`, `glm-5.3-together` and
`glm-5.3-bedrock` select distinct prices.

For `gemini-3.1-pro-preview`, add this override under `costs` to apply
Google's 200,000-token threshold independently of the catalog's 272,000-token
GPT threshold. Only include it when that ID is registered.

```yaml
long_context:
  above_input_tokens: 200000
  per_million:
    gemini-3.1-pro-preview: {input: 4.00, cached_input: 0.40, output: 18.00}
```

The source catalogs in `internal/gateway/pricing/` are embedded and also
shipped in `pricing/` beside the executable. Installed files replace the
corresponding embedded provider in full. A standalone executable uses its
embedded prices when the files are absent. Set `costs.catalog_dir` to use a
different directory for installed files, or `costs.use_catalog: false` to
use only inline rates. A relative directory is relative to the process's
working directory. Restart after editing catalog files; they are not watched.
Prices are never fetched over the network.

To add a provider, add a JSON file named after its lowercase `provider` ID,
for example `example.json` with these illustrative prices:

```json
{
  "provider": "example",
  "hosts": ["api.example.com"],
  "currency": "USD",
  "per_million": {"model-id": {"input": 1, "output": 3}},
  "long_context": {
    "above_input_tokens": 100000,
    "per_million": {"model-id": {"input": 2, "output": 6}}
  }
}
```

Each host can belong to only one provider. Use `hosts: []` for explicit
selection only. Provider thresholds are independent. Unknown hosts, unknown
model IDs and currency mismatches remain unpriced unless overridden. An
unknown explicit provider or invalid pricing file fails validation when
catalog pricing is enabled.

### Profile price overrides

Use prices **per million tokens** and only registration names or upstream
IDs present in your profile. Inline base prices replace the provider's
entire price schedule for that model, so include a `long_context` override
if applicable. A long-context override alone retains the provider base price.
Review the [OpenAI rates](https://developers.openai.com/api/docs/pricing#text-tokens)
for your service tier, discounts and premiums. For example:

```yaml
costs:
  enabled: true
  currency: USD
  monthly_budget: 100
  per_million:
    gpt-6.3-astra:
      input: 8.00
      cached_input: 0.40
      cache_write: 10.00
      cache_write_12h: 20.00
      output: 40.00
  long_context:
    above_input_tokens: 272000
    per_million:
      gpt-6.3-astra:
        input: 16.00
        cached_input: 0.80
        cache_write: 20.00
        cache_write_12h: 40.00
        output: 60.00
```

- `currency` defaults to `USD`. Use one three-letter uppercase code for all
  rates and the budget. There is no currency conversion. `monthly_budget`
  defaults to zero (no budget) and never blocks requests.
- An upstream ID can price several registrations. A registration's own rate
  card replaces the upstream card in full within each table. A zero rate means
  free. Tokens with an omitted rate appear as **unpriced** and do not contribute
  to the estimate.
- Optional `long_context` selects a different card when total reported input,
  including cache reads and writes, exceeds `above_input_tokens`. At exactly
  272,000 input tokens the example uses the base rates. At 272,001 it uses the
  long rates for **all** input and output in that call. Models without a long
  card keep their base rates. This setting does not change input limits.
- Chat and Responses use reported prompt/input and completion/output totals.
  In `prompt_tokens_details` or `input_tokens_details`, `cached_tokens` are
  reads. OpenAI's [cache write breakdown](https://developers.openai.com/api/docs/guides/prompt-caching#monitor-cache-performance)
  splits `cache_write_tokens` into `cache_write_tokens_details.ttl_30m_tokens`
  and `ttl_12h_tokens`. These use `cache_write` and `cache_write_12h`
  respectively. The split must sum to the write total, which is not charged
  again. Without the split, `cache_write_tokens` uses `cache_write` and the
  optional separate `cache_write_tokens_12h` uses `cache_write_12h`.
  Only remaining input uses `input`. Reported output includes reasoning once.
- Without these details all reported input uses `input`. A provider that
  reports cache writes differently, bills tools separately or applies discounts
  may produce a different invoice. For streaming Chat workers that support it,
  `runtime.request_usage: true` requests usage in the stream.

See [tracking period and coverage](operations.md#estimated-costs) before
comparing a partial month with a provider bill.

## Runtime overrides

The optional `runtime` and `planner` mappings accept partial overrides. Use
`setup --runtime JSON` and `setup --planner JSON` to update them. Generate a
separate profile with `setup --explicit-defaults --output PATH` for commented
defaults in YAML or expanded values in JSON. See [reloading profiles](operations.md#reloading-profiles).
An explicit command flag wins over its profile default, including explicit
`false` for boolean flags. A partial `--planner` update preserves omitted
compaction settings, including nested pool restrictions. A supplied list
replaces that list in full.

```yaml
runtime:
  request_timeout: 30m
  request_bytes: 32 MiB
  status_minutes: 120
  refresh_interval: 5s
planner:
  soft_rounds: 12
  max_components: 3
```

| Runtime settings | Defaults and use |
| --- | --- |
| `quiet`, `request_usage` | Both `false`. Suppress serve request logs or request usage from streaming Chat workers. Mutually exclusive. |
| `cli_responses`, `cli_show_route` | Both `false`. Use Responses instead of Chat or show routing details in `cli`. |
| `status_json`, `status_costs`, `status_watch` | Full text status and a single snapshot. Set `status_json: true` for JSON, `status_costs: true` for costs only, and a positive interval such as `status_watch: 5s` for shell polling. Omit the interval to disable polling. |
| `cache_json`, `cache_documents` | Both `false`. Default to JSON output or a document inventory instead of file ranges. Explicit `--view` and `--contents` select one entry. |
| `workflow_directory`, `workflow_team` | Optional absolute CLI project directory and default team. The team also applies to enabled console workflows. These settings do not enable console execution or grant project trust. |
| `workflow_output`, `workflow_debug` | `console` (also `json` or `quiet`) and `false` for [workflow commands](workflows.md). |
| `npu_tokens`, `npu_port` | `128` and `11435` for [standalone NPU commands](npu.md#standalone-prompts-and-http) with an explicit `--config`. |
| `request_timeout`, `probe_timeout`, `retry_after` | 15m inference and CLI deadline, 3s CLI probe/status deadline, 1s busy response hint (rounded up to HTTP seconds). Nested deadlines cannot extend their parent. |
| `progress_interval` | `5s` between [agent progress](clients.md#agent-progress) events, minimum `1s`. Applies to new subscriptions. Each connection lasts at most `request_timeout`. |
| `busy_status` | HTTP `503` for unavailable gateway capacity. Set to `429` only for clients that require it. |
| `quota_cooldown` | `5m`. After [provider quota exhaustion](clients.md#provider-credits), skip the failed model registration across all pools for this positive duration. Independent of normal request allowances. |
| `quota_status` | HTTP `402` for [exhausted provider credits](clients.md#provider-credits) when no permitted fallback succeeds. Set to `429` for OpenAI status compatibility. The error code remains `insufficient_quota`. |
| `quota_message` | Explanation of the upstream credit or billing limit in JSON replies and terminal planner stream errors. Omit for the default text. Set to `""` for [clients that display their own quota warning](clients.md#provider-credits). |
| `header_timeout`, `read_timeout`, `idle_timeout`, `header_bytes` | 5s, 1m, 2m, 1 MiB for local HTTP servers. |
| `request_bytes`, `reply_bytes`, `event_bytes` | 16 MiB each for incoming inference, buffered planner/worker generations and CLI input events/status. |
| `metric_bytes`, `count_bytes`, `error_bytes` | 1 MiB inspection window, 4096-byte token count response, 16 KiB diagnostic input. |
| `identifier_bytes`, `parameter_bytes` | 64 and 128 bytes for filtered diagnostic fields. Free-form provider messages are never logged. |
| `retry_context` | `true`: try another eligible worker if the input still exceeds the budget after [automatic compaction](planning.md#context-compaction). Set `false` to disable switching workers, independently of compaction. |
| `chat_reserve`, `item_reserve` | 1024 tokens plus 8 per converted input item/tool for Chat preflight. Explicit zero is honored. Native Responses has no conversion reserve. |
| `estimate_image_tokens`, `estimate_margin_percent` | For local counting only: 4096 tokens per image, then 10% extra on the estimated input. Image allowance must be positive; the margin accepts 0 through 100. |
| `history_users`, `history_prefixes`, `loop_retries` | 128 recent identities, 512 classification prefixes and separately 512 [direct read timestamps](guardrails.md#guard-repeated-reads-and-searches) per identity, 512 retry markers. |
| `status_minutes`, `latency_samples` | 60 one-minute bins and 256 successful requests for p95. |
| `fastest_samples`, `fastest_refresh` | `8` successful generations per member for warm-up and the rolling mean; refresh after `5m` without a result. Independent of the status window. |
| `console_bytes`, `console_key_bytes` | 16 MiB for chat/profile input, 4096 bytes for key changes. |
| `profile_interval` | 1s between file checks by `serve`. |
| `refresh_interval`, `refresh_timeout`, `scroll_margin` | 3s between dashboard polls, 5s for subsequent fetches, 75 pixels for chat auto-scroll. |
| `help_width`, `profile_indent` | 80 columns when terminal sizing is unavailable, 2 spaces when setup writes JSON/YAML. |
| `ollama_port`, `ollama_binary` | Loopback port 11434; optional absolute executable path instead of portable installation/PATH detection. Set the managed model URLs to the matching port. |
| `ollama_startup`, `ollama_interval`, `ollama_timeout` | 30s startup window, 200ms polling interval, 1s probe timeout. |

`api_keys.default_duration` sets the [new listener key lifetime](security.md#manage-keys-and-unlock-slots)
(`30d`). `admin.workflow_directory` pins an absolute project directory for the
[Local commands view](workflows.md#management-console) when the console is running.
It defaults to empty (disabled), independently of `runtime.workflow_directory`.
The [inference workflow library](workflows.md#inference-workflow-administration)
is available to administrators without either directory.
`admin.workflow_approval_timeout` sets the console's single-use workflow
approval lifetime (`5m`). Changes to `admin` require a fresh `serve` process.

On Windows, `api_keys.retry_window` (2s), `first_delay` (10ms) and `max_delay`
(160ms) control retries for sharing failures during atomic replacement. These
are profile options, not changes to the vault. Version 1 remains read-only.

## Console listener preferences

These `admin` settings apply to authenticated console inference requests,
including live CLI runs. Changes require a fresh `serve` process.

| Setting | Default | Effect |
| --- | --- | --- |
| `allow_listener_selection` | `true` | Administrators may select an active listener key by user and name. Set `false` to require manual tokens and ignore saved selections. |
| `remember_listener` | `true` | Save the user and key name when selected or when a manual token authenticates. Set `false` to keep the picker without reading or writing preferences. |
| `console_settings_file` | `<profile>.console.json` | Optional absolute `.json` path. Use a different file for each profile, separate from credentials. |

The default settings file is shared by administrators of that profile. Version
1 stores only `version` and `last_listener` (`username`, `name`). It contains
no token, digest, key ID, or conversation. Restrict access to the file and
its directory. An unreadable, malformed or unsupported version is ignored
and left untouched; a save warning does not cancel an inference request.
Disabling persistence does not delete an existing file.

## Migrating older profiles

`serve` and `cli` read the old `endpoints` and
`escalation` format without rewriting the file. Run `setup` with the desired
`--config` path to save the new format. Workload tags become memberships;
`exceptional: true` moves that worker into `exceptional`, not ordinary
`complex`. Existing timers, schedules, enablement and priorities are retained.
Do not mix the two formats in one file. Review pending changes in `serve` after editing.

## Custom workload example

This complete local example adds a `coding` label. Its `fast-code` pool is
preferred for coding; `standard` can take the same label if `fast-code` is full.
The second local server is illustrative, not installed by setup.

```json
{
  "listen": "127.0.0.1:8080",
  "allow_remote": false,
  "classification": {
    "retry_pool": "standard",
    "labels": {
      "coding": {
        "description": "Implement a feature or write tests in an existing project",
        "examples": ["Add pagination to the results table."]
      }
    }
  },
  "models": [
    {
      "name": "classifier",
      "base_url": "http://127.0.0.1:11434/v1",
      "model": "qwen2.5:0.5b",
      "capacity": 1,
      "apis": ["chat/completions"]
    },
    {
      "name": "local",
      "base_url": "http://127.0.0.1:11434/v1",
      "model": "qwen2.5:3b",
      "priority": 10,
      "capacity": 1,
      "apis": ["chat/completions", "responses"]
    },
    {
      "name": "local-large",
      "base_url": "http://127.0.0.1:8001/v1",
      "model": "your-local-model",
      "capacity": 2,
      "reasoning_efforts": ["low", "high"],
      "apis": ["chat/completions", "responses"]
    }
  ],
  "pools": [
    {"name": "classification", "members": [{"model": "classifier"}]},
    {"name": "simple", "members": [{"model": "local"}]},
    {
      "name": "standard",
      "classifications": ["standard", "coding"],
      "priority": 20,
      "defaults": {"priority": 30},
      "members": [{"model": "local"}, {"model": "local-large"}]
    },
    {
      "name": "fast-code",
      "classifications": ["coding"],
      "priority": 5,
      "capacity": 1,
      "members": [{"model": "local-large", "reasoning_effort": "low"}]
    },
    {
      "name": "complex",
      "members": [{"model": "local", "priority": 50}, {"model": "local-large", "reasoning_effort": "high"}]
    },
    {
      "name": "exceptional",
      "classifications": ["complex"],
      "defaults": {"cooldown": "15m"}
    }
  ]
}
```

## Sizes and times

Plain integer sizes still work. For strings, the space before a unit is
optional. Quote strings in JSON. `setup` saves sizes as integers and durations
in Go notation, so equivalent settings have the same gateway fingerprint.

| Setting | Accepted examples |
|---|---|
| `planner_cache.quota_bytes`, `max_response_bytes` | `64k` = `64KB` = `64KiB` = 65536, `256M` = `256MB` = `256 MiB` |
| `context_tokens`, `max_input_tokens`, `max_output_tokens`, `max_tokens`, `npu --tokens` | `272k` = 272000, `16Ki` = 16384 |
| `sample_runes`, `min_runes` | `2k` = 2000, `1Ki` = 1024 |
| `idle_ttl`, `timeout`, `retry_window`, `cooldown`, `keys create --duration` | `250ms`, `30 SEC`, `15 minutes`, `1h30m`, `1 hr 30 min`, `2d`, `1 week` |

Size prefixes are case-insensitive. **Byte fields always use powers of 1024.**
For example, `1M`, `1MB`, `1mb` and `1MiB` all mean 1,048,576 bytes.
For exactly 1,000,000 bytes, write `1000000`.

For token and rune counts, `k`, `M`, `G`, `T`, `P`, `E` scale by 1000 and
`Ki`, `Mi`, `Gi`, `Ti`, `Pi`, `Ei` scale by 1024.
Fractional sizes must resolve to a whole byte, token or rune.

Durations accept [Go notation](https://pkg.go.dev/time#ParseDuration) and
case-insensitive names from nanoseconds through weeks. `m` means minutes,
`ms` milliseconds. Days and weeks must be whole numbers and represent fixed
24-hour and 168-hour intervals. Existing per-field limits still apply. Schedule
windows remain clock times. Only key lifetimes accept `forever`.

## Pools and overrides

| Goal | Setting |
| --- | --- |
| Prefer local models before LAN or paid workers | Put each tier in a separate pool. Lower pool `priority` wins. |
| Prefer a worker within a pool | `strategy: priority` (default). [Key affinity](routing.md#classifier-input) can take precedence over member priority. |
| Rank workers by task category, difficulty or delegated role | [Task categories](routing.md#task-categories) and `rules.route` with `prefer`. |
| Distribute fresh requests evenly | `strategy: round-robin` rotates through eligible members. |
| Prefer lower observed latency | `strategy: fastest` learns separately in each ordinary pool. |
| Limit simultaneous work | Set `capacity` on the registration, pool or member. |
| Limit work over time | Set [cooldown and request count](#cooldowns-and-schedules). |

### Selection order

1. The local classifier samples [conversation history or new additions](routing.md#classifier-input).
   Its label is an estimate, not a security decision. Invalid decisions return
   502 without answer generation. Reasoning effort alone cannot promote a task.
2. Matching ordinary pools are tried by ascending pool `priority` (default 0),
   then declaration order. The first pool with a compatible available member
   wins. The gateway does not replay an upstream failure in another pool.
3. Within an ordinary pool, try the matching `rules.route` preference list
  first, skipping unavailable or incompatible members. Without a match,
  `strategy: priority` applies [key affinity](routing.md#classifier-input)
    first, then lower member priorities, locality, lower shared utilization and
    rotation. `round-robin` and `fastest` take precedence over cached prefixes.
    API, vision, reasoning, schedules and available capacity are checked first.
    Pinned tool continuations do not advance the fresh-assignment cursor.

### Fastest responder

Set `strategy: fastest` on an ordinary pool such as
`standard` or `complex`. Fresh assignments rotate in member order, just like
`round-robin`, until every eligible, available, healthy member has a full
window of `runtime.fastest_samples` successful generations. A member with
stale timings or a newly eligible member without enough samples brings back
rotation. The gateway sends each request once, with no races or probes.
After warm-up, the lowest mean elapsed time wins; equal times use the usual
priority, locality and utilization tie-breaks. A slower member can still take
work when the winner is busy. Keep public providers in a separate, lower-ranked
pool if they should only take overflow: a remote member of a `fastest` pool
can receive both warm-up and regular assignments.

Each member keeps its own rolling mean of the last `runtime.fastest_samples`
successful generations (default `8`). Direct answers, delegated components
and their continuations count. The measurement runs from upstream dispatch
through the complete reply, including stream delivery, not time to first token
or tokens per second. Classification, queueing and client tool execution do
not count. Short replies can be faster than long ones. `standard` and `complex`
learn independently even when they share a model. The status page's lifetime
model mean combines calls across pools, including failures, so it can differ.

Failed or incomplete generations don't contribute a duration. A failed member
ranks behind healthy alternatives until it succeeds or its observation expires.
Client cancellations are ignored. After `runtime.fastest_refresh` without a
result (default `5m`), the next eligible assignment refreshes that member with
a new window. Both runtime settings must be positive; omitted or zero values
use the defaults. Compatible in-process reloads keep the history; a different
upstream, changed sample window or process restart starts fresh.

### Settings precedence

From lowest to highest: `pool.defaults`, model templates
(parent first), the registered model, then that pool's member. A cooldown
and its request count form one limit. Other fields resolve separately. An explicit
priority of 0 wins over an inherited value. In the example `local` uses 10
instead of 30 in `standard`, but 50 in `complex`. The member's `model` field
is always a reference, never a replacement upstream ID.

- Overridable settings: `priority`, `reasoning_effort`, `context_tokens`,
  `max_input_tokens`, `max_output_tokens`, `cooldown`, `cooldown_requests`, `schedule`, and
  specialist `specialties`.
  Lists and schedules replace their inherited values. Model token ceilings
  cannot be raised by a member. URL, key environment variable, remote status,
  APIs, vision, Chat tool compatibility and supported or fixed effort levels
  belong to the model.
- Model `capacity` is the shared ceiling across **all** memberships and APIs.
  A pool's optional `capacity` caps its total reservations; a member's optional
  `capacity` caps only that model in the pool. Use a positive integer or
  `capacity: unlimited` (`"capacity": "unlimited"` in JSON). `unlimited`
  removes only that level's ceiling. For example, an unlimited model in a
  pool with `capacity: 4` can still take at most four slots in that pool.
  Schedules and cooldowns still apply. A slot stays occupied until the stream
  ends. Other clients of the upstream server are not measured.
- `disabled: true` on a pool, model or member excludes that association. With
  `allow_remote: false`, no remote model is used. For overflow-only routing,
  put remote workers in separate pools with higher numeric pool priorities.
  Member priority alone cannot override key affinity in the same pool.
  A remote worker can receive **the complete conversation
  and tools**, not just the classifier sample.

`setup --model JSON` and `setup --pool JSON` add or replace complete named
objects, not partial patches. `--remove NAME` removes a model and all of its
memberships. `--remove-pool NAME` removes a pool without deleting models
(built-ins reset to empty membership). These flags are repeatable.
`--classification JSON` replaces the classification policy. The legacy
`--endpoint` and `--escalation` flags remain available.

Use `setup --explicit-defaults` to keep model, pool and member defaults
visible on subsequent saves of this profile. Templated registrations retain
only their references and overrides so future template edits still apply.
With the default classifier it
also writes the prompt, label descriptions and examples. A `null` override
inherits its setting. A zero pool capacity means no additional cap; zero
member capacity or token limits and an empty effort string mean no override.
`setup --explicit-defaults=false` resumes compact saves without deleting the
classifier settings you have edited.

## Model templates

Define `model_templates` once in a YAML or JSON profile. Both models and
templates can include one template or an ordered list. The following
fragment registers the same provider model twice: an unrestricted planner
and a weekday specialist with its own cooldown. These remote registrations
still require `allow_remote: true`, explicit pool membership and the named
environment variable. A planner pool also requires listener API keys.

```yaml
model_templates:
  openai:
    base_url: https://api.openai.com/v1
    key_env: LLMGW_ASTRA_API_KEY
    remote: true
    capacity: 1
    apis: [chat/completions, responses]
    planning_api: responses
    reasoning_efforts: [low, high, xhigh]
    context_tokens: 272k
    max_output_tokens: 16000
  business-hours:
    cooldown: 15m
    schedule:
      days: [mon, tue, wed, thu, fri]
      hours: ["09:00-17:00"]
  openai-business:
    template: [openai, business-hours]
    token_counter: o200k_base
models:
  - name: astra
    template: openai
    model: gpt-6.3-astra
    reasoning_effort: xhigh
  - name: astra-exceptional
    template: openai-business
    model: gpt-6.3-astra
    reasoning_effort: xhigh
```

Use `astra` in `planner` and `astra-exceptional` in `exceptional`. Both
registrations inherit both APIs. The exceptional pool limits direct routing
to Chat; `planning_api` separately selects the upstream API for planned
turns. Each registration owns its own
capacity and timer even when the upstream model ID is identical. A template
itself is never a worker and cannot be a pool member.

- `template: openai` includes one template. `template: [openai, business-hours]`
  merges fully resolved templates from left to right. Later entries override
  earlier ones, then fields on the including template or model win.
- Template names follow the same syntax as pool names. Declaration order does
  not matter. Templates can share ancestors. Unknown references, empty lists,
  unknown fields and direct or indirect cycles fail validation, even in unused
  templates. Set `name` and `model` on registrations, not templates.
- Omit a field to inherit it. An explicit value replaces the whole field,
  including lists, schedules and `false` booleans. `null` clears a template
  value before ordinary pool defaults apply. The resulting model must pass
  the normal validation rules.
- `setup --model-templates JSON` replaces the complete map. Use it alongside
  `--model JSON` to create or replace registrations in the same update.
  For example, with the templates above, `--model` accepts
  `{"name":"luna","template":"openai-business","model":"gpt-6-luna","reasoning_efforts":["none","low"]}`.
  Replacing the map with `{}` requires removing or replacing its references.

## Cooldowns and schedules

Pool `defaults`, models and individual members accept `cooldown`,
`cooldown_requests` and `schedule`.
Ordinary workers and classifiers have no time restrictions by default.

For up to three upstream requests in **any rolling 15 minutes**, add these
fields to a model or model template:

```yaml
cooldown: 15m
cooldown_requests: 3
```

Requests can use the allowance back-to-back, subject to capacity. Sends at
09:00, 09:04 and 09:10 free one request each at 09:15, 09:19 and 09:25.
There is no reset on the quarter hour. Omitting `cooldown_requests` keeps
the existing limit of **one** per period. The count must be a positive
integer on the same model, pool defaults or member as the cooldown. The
exceptional pool's built-in `15m` period also qualifies.

| Where the limit is set | What spends the allowance | Shared across |
| --- | --- | --- |
| Pool `defaults` | New reservations | Members that inherit this pool limit |
| Model or resolved model template | Each upstream send, including retries and continuations. The first send uses the reserved allowance. | Pools using this registration's limit |
| Pool member | New reservations | Only this membership |

These limits do not stack. A member cooldown replaces a model cooldown;
a model cooldown replaces a pool default. **Omitting the count on a new
cooldown means one**, even when the lower-precedence limit allowed more.
Keep a model-level limit free of member overrides to enforce it on every send.

### Schedule examples

For example, this `defaults` value allows one reservation every 15 minutes
during two weekday windows:

```json
{
  "cooldown": "15m",
  "schedule": {
    "timezone": "America/New_York",
    "days": ["mon", "tue", "wed", "thu", "fri"],
    "hours": ["08:00-12:00", "13:00-18:00"]
  }
}
```

To give one specialist its own timer and a Friday night shift, add these
fields to its model or member object:

```json
{
  "cooldown": "1h30m",
  "schedule": {
    "timezone": "America/New_York",
    "days": ["fri"],
    "hours": ["22:00-02:00"]
  }
}
```

- `cooldown` defaults to `15m` in the exceptional pool and is optional elsewhere.
  Use a positive [duration](#sizes-and-times) such as `30s`, `1.5m`,
  `1h30m` or `2 days`.
- Pool and member limits count new reservations. A **model-level** limit
  reserves one request before token counting and starts its period at the
  first upstream send, without counting that send twice. Retries and pinned
  tool continuations each need another allowance. Each send rechecks the
  schedule. A continuation cannot switch models to bypass the limit.
- Once a slot is reserved, a failed preflight or failed send does not refund
  the allowance. Compatible profile reloads retain the rolling history. Restarting
  clears cooldowns and task fingerprints.
- When a model cooldown applies and `context_tokens` is set, configure a local
  `token_counter` such as `o200k_base` or `cl100k_base`. Provider counting
  would consume the request allowance before generation, so the gateway
  rejects that combination. Without `context_tokens` there is no count call.
- **An overriding schedule replaces the entire inherited schedule**, including its
  time zone. This does not change which timer applies. No effective schedule
  means 24/7. Times default to the gateway machine's local time; set `timezone`
  to `UTC` or an IANA name for a specific zone and its daylight saving rules.
- Specify `days`, `hours`, or both. Omitted days mean every day; omitted
  hours mean all day. Use full English weekday names or three-letter forms,
  case-insensitive. Each `HH:MM-HH:MM` window includes its start and excludes
  its end. `24:00` is valid only as an end. Overnight windows belong to the
  starting day: Friday `22:00-02:00` ends Saturday at 02:00.
- New reservations skip closed or cooling workers before ranking candidates.
  Existing streams continue. A closed schedule or spent request allowance
  alone does not trigger paid overflow. [Provider quota exhaustion](routing.md#provider-quota-failover)
  is a separate overflow condition. A separate promotion
  can still select an open specialist. A temporarily unavailable pool returns
  `gateway_busy`. Approve the reload after editing schedules; time boundaries need no reload.

## Pool reasoning levels

Use `reasoning_effort_map` on an answering pool to translate the client's
level before matching workers. For example, these pools send `low` only to
complex tasks when the client requests `low`:

```yaml
pools:
  - name: simple
    reasoning_effort_map: {none: none, low: none, medium: none, high: low, xhigh: medium}
    members: [{model: local}]
  - name: standard
    reasoning_effort_map: {none: none, low: none, medium: low, high: medium, xhigh: high}
    members: [{model: local}]
  - name: complex
    reasoning_effort_map: {none: none, low: low, medium: medium, high: high, xhigh: xhigh}
    members: [{model: local}]
```

Each pool looks up the original Chat `reasoning_effort` or Responses
`reasoning.effort` once. For compatibility, `/v1/responses` also accepts
top-level `reasoning_effort`. The gateway moves it into `reasoning.effort`
before routing and token counting, preserving options such as `reasoning.summary`.
If both fields have non-null values, they must agree or the gateway returns HTTP 400.

Unmapped inputs pass through. Use `default` as an input key for omitted or
null effort; otherwise existing worker defaults apply.
The accepted levels are `none`, `off`, `minimal`, `low`, `medium`, `high`,
`xhigh`, and `max`. Use the exact output names the provider accepts and
advertise them in the model's `reasoning_efforts`. For example, a provider
that accepts `none` but not `off` can use `"off": none`. A worker that cannot
honor the mapped level is skipped, not silently downgraded.

Route logs show the effective level. Routing rules still see the client's
original effort. An exceptional pool can set its own map. Classification,
including retries on an answering pool, uses its own controls.

## Optional worker controls

### Capabilities and tool compatibility

- `disabled: true` excludes a worker even when `allow_remote` is true.
- `vision: true` allows Chat `image_url` and Responses `input_image` parts.
  Image history counts even when the latest user message is text only.
  The classifier receives text only, not the image data.
- `reasoning_efforts: ["low", "high", "xhigh"]` lists selectable levels. The
  gateway forwards the effective level after pool mapping. An optional `reasoning_effort`
  supplies a default when the client omits it. Without the list, that setting
  pins the worker to a single level and sends it upstream.
- `disable_chat_tools: true` on a model or template skips that worker before
  reservation for Chat requests with tools, legacy functions or tool-call
  history. Plain Chat and Responses stay eligible. `planning_api: responses`
  lets planners and components use tools on that worker, but does not convert
  direct Chat requests. The default is `false`. Do not combine this restriction
  with `chat_tool_reasoning_effort`.
- `chat_tool_reasoning_effort: none` on a model or template handles providers
  that reject reasoning with Chat Completions function tools. After normal
  pool selection, this overrides the outgoing effort only for Chat requests
  offering a function tool or a nonempty legacy `functions` list. It does not
  change the tools, retry the request, or affect tool-free Chat or Responses
  (including `planning_api: responses`). If `reasoning_efforts` is set, include
  the override in that list. Omit the setting to keep normal effort mapping.
- `fixed_reasoning_effort: "high"` declares an intrinsic level for a worker
  that **does not accept** an effort parameter. It matches `high` or an
  unspecified effort, and llmgw removes the effort before forwarding. Do not
  combine it with the other reasoning settings. A worker with no reasoning
  settings only accepts requests without an explicit effort. Existing profiles
  must declare these capabilities before using the corresponding controls.

### Token budgets

Start with the context size actually loaded by the upstream, not the model's
advertised maximum. For a 131,072-token worker, this fragment reserves room
for 16,000 output tokens at the input ceiling:

```yaml
context_tokens: 131072
max_input_tokens: 115072
max_output_tokens: 16000
token_counter: cl100k_base
```

The effective output limit is the smallest of the client's limit, the
model's output ceiling and the remaining context. An input limit is a
separate check. Leave room for [client-side estimation differences](clients.md#vs-code).

- `max_output_tokens` sets a default and ceiling for each completion, including
  reasoning. Smaller client limits win. Chat uses `max_completion_tokens` and
  also accepts a legacy `max_tokens` limit instead.
- `max_input_tokens` optionally limits input independently of the total context.
  It requires `context_tokens` and cannot exceed it. The input count including
  any Chat formatting reserve may equal the cap. Larger requests follow the
  same compaction and routing rules as a full context. For example, `context_tokens: 1.05M`,
  `max_input_tokens: 272k` and `max_output_tokens: 128k` allow the full 128,000
  output tokens at the input ceiling. Omit the input cap for no separate limit.
  Local counters enforce the estimate including its safety margin, not the
  provider's billed count. They cannot guarantee a particular pricing tier.
- `context_tokens` requires a positive output cap below the context budget.
  After reserving a worker, llmgw limits output to the remaining space.
  If there is no room or the input cap is exceeded, llmgw first tries
  [automatic compaction](planning.md#context-compaction) on that worker.
  `planner.compaction.strategy` defaults to `excerpts`, which shortens
  eligible tool results and assistant text. The [whole-turn strategies](planning.md#input-strategies)
  `compact_middle` and `rolling_window` can remove older user messages.
  Both retain at least `keep_last_turns` recent turns; `compact_middle` also
  protects `keep_first_turns` opening turns. Both counts default to 1.
  [Adaptive compaction](planning.md#adaptive-compaction) adds configurable
  `compress`, `micro`, `checkpoint` and `ranked` stages. Only `ranked` can
  remove user messages in this strategy. Set `adaptive.trigger_percent`
  below 100 to try an earlier reduction toward `adaptive.target_percent`.
  Each smaller copy must pass a fresh count. By default a provider counter
  can see the original request plus up to three recounts per worker (five
  for `adaptive` when `input_recounts` is omitted). Set
  `planner.compaction.input_recounts: 1` to allow only one attempt.
  Set `planner.compaction.on_input_overflow`
  to `false` to keep full history on every attempt.

  With `excerpts` and a local tokenizer, `planner.compaction.local_omission_fallback` allows
  up to three more local recounts before escalation, ending with omission
  markers for long eligible text if necessary. It defaults to `true` unless
  `input_recounts` or `input_min_excerpt_runes` is explicitly configured.
  Set it to `false` to require the ordinary excerpt minimum. These passes
  never contact a provider or change the token ceiling or estimate margin.

  `planner.compaction.specialist_escalation.enabled: true` authorizes potentially
  billable [specialist edits](planning.md#specialist-summaries) to an encrypted
  temporary context file after local compaction fails. It is off by default.
  Within `specialist_escalation`, `pools` defaults to `[exceptional]` and
  sets the complete destination order. `allowed_source_pools` and
  `denied_source_pools` filter requesting pools. `allowed_destination_pools`
  and `denied_destination_pools` filter receiving pools. An empty allowlist
  blocks all; `null` leaves the filter unset. `local_only` excludes remote
  editors. `max_edits` (16) limits replacements across the session.
  `max_edits_per_round` limits replacements in one reply and defaults to
  `max_edits`. `max_edit_rounds` (4) limits calls, including read-only rounds.
  Override `summary_prompt`, `omission` and `overflow_message`
  directly under `compaction`; `edit_protocol`, `summary_label` and
  `summary_marker` belong under `specialist_escalation`.
  Older profiles with flat `escalate`,
  `max_edits` and `max_edit_rounds` still load, but cannot mix those keys
  with the nested block. Saving a profile writes the nested form.
  A finished copy adds a recount on the original worker before any switch,
  even with `retry_context: false`.

  If the request still cannot fit, `runtime.retry_context` lets llmgw release
  the slot and try the **original history** on another eligible worker for
  the same workload, using its own counter, reserves, effort mapping and limits.
  Logs identify the switch with `context_retry`. A rejected registration is
  skipped for the rest of that turn. There is no reclassification or watchdog retry.
  Without `context_tokens` a worker remains eligible, but its context cannot
  be verified in advance. Its output cap still applies.

  Ordinary work follows the configured pool order and selection strategies.
  A context rejection never promotes the original generation to the exceptional pool.
  Planner and exceptional turns stay in their respective pools. A resumed
  component can move if its updated history no longer fits; provider-specific
  replay stays with the original model. Watchdog retries stay restricted to
  monitored members of the same pool.

  If switching is disabled or no eligible alternative remains, including when
  other models are off schedule or cooling down, the last check returns HTTP 413
  with `context_length_exceeded`. Compact the conversation or send less input.
  Occupied alternatives use the normal queue and can return `gateway_busy`.
  This only retries a failed context preflight, not an oversized HTTP request,
  a failed token counter, or an error after generation has started.

### Choosing a token counter

- Native `google-generative-ai` workers use `:countTokens` with the prepared
  `generateContentRequest`, including system instructions and tools. This
  sends the input to the selected provider under the same routing policy as
  generation. No OpenAI conversion reserve is added.
- Native `anthropic-messages` workers use `POST /v1/messages/count_tokens`
  for provider counting. This sends the converted history to the selected
  destination under the same remote policy as generation. No OpenAI Chat
  conversion reserve is added to this native count.
- On OpenAI-compatible workers, `token_counter: provider` (default) requires `POST /v1/responses/input_tokens`,
  even for a Chat-only model. It sends the full input to that worker for
  counting. A failed or invalid count returns 502 without generation. An
  HTTP 200 error envelope is **not** a count. The gateway never silently
  switches a provider-counted model to an estimate.
  Responses counts inline input, instructions, tools and formatting directly.
  Chat maps text, images, function definitions, calls and results to equivalent
  Responses input with extra headroom. This is **not an exact Chat billing
  count**. See the [budget details](../examples/qwen4/README.md#astra-budget).
  Unsupported request fields on budgeted workers return 400.
- For a server without the counting endpoint, set `token_counter: cl100k_base`
  or `token_counter: o200k_base` on that model registration. Both use embedded
  vocabularies and skip the counter request. Use one of these local counters
  when a model-level cooldown and `context_tokens` are both configured.

  This is an **estimate**, not the provider's native tokenizer or chat template.
  It counts the serialized input including tool definitions, calls and results,
  substitutes an allowance per image instead of counting base64 text, rounds
  the safety margin up, then adds the usual Chat reserves. Inline files, audio
  and stored item references aren't supported. A near-limit prompt can still
  be rejected early or exceed the provider's actual context. Tune the two
  `runtime.estimate_*` settings above if needed. These settings never change
  provider-counted models or increase a client or model output limit.
