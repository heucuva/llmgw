# Qwen4 on Windows

[Home](../../README.md) | [Profile](pool.json) | [Local setup](#1-start-local-ollama) | [Benchmark](#3-measure-prefill-and-decode) | [LAN](#4-enable-lan-qwen) | [Paid overflow](#5-opt-into-astra) | [VS Code](#6-vs-code-chat)

Run Qwen4 35B A3B locally with a smaller Qwen2.5 classifier. The supplied
[profile](pool.json) starts with `allow_remote: false`, the paid worker
disabled and planning off. You need **no provider key** for local inference.

Use PowerShell from the source root or extracted release directory in every
window. These examples assume the [portable Ollama installation](../../README.md#1-install).
If you installed Ollama separately, replace the executable path with yours.
Budget about 34.4 GiB for the worker and projector alone, plus space for the
classifier, cache and working buffers.

**For local use, complete steps 1 and 2, then skip to [VS Code](#6-vs-code-chat).**
Benchmarking, LAN routing, paid overflow and [local planning](#optional-local-workers)
are independent choices. The paid overflow instructions assume the LAN tier
has already been configured.

## How this profile routes Chat requests

| Workload | First choice | With LAN enabled | With paid overflow also enabled |
| --- | --- | --- | --- |
| `simple` | Local Qwen4 | No additional worker | No additional worker |
| `standard` | Local Qwen4 | LAN Qwen4 | No additional worker |
| `complex` | Local Qwen4 | LAN Qwen4 | Astra |

Local pools have priority 0, `lan-overflow` has 10 and `paid-overflow` has 20.
Pool order takes precedence over API key affinity, so a fresh complex request
on an idle gateway stays local even after a paid turn. Each worker has one
slot shared across workloads and held until the response ends. If no eligible
slot opens before the queue fills or times out, the gateway returns
`gateway_busy` (HTTP 503 by default). See [queue diagnostics](../../docs/routing.md#waiting-for-capacity).
Capacity is measured at selection time in this gateway, not on other clients
of either Qwen server. A failed Qwen request is **not** retried on Astra.
Only the local worker accepts `/v1/responses` in this profile: the specified
LAN endpoint is Chat-only, so `cli --responses` cannot skip LAN to reach Astra.

All three workers advertise vision and the same `low`, `high`, `xhigh`
efforts. This prevents an Astra-only level from bypassing idle Qwens. Keep
the paid worker's capabilities within those of **both** cheaper workers.
The picker changes reasoning, not the classifier label or priority. With no
selection, Qwen keeps its own default and Astra uses `xhigh`.

## 1. Start local Ollama

The [Q4_K_M tag](https://ollama.com/library/qwen4:35b-a3b-q4_K_M) is a
starting point for a 24 GiB RX 7900 XTX with 128 GiB system RAM, not a
minimum hardware requirement. Expect some model data in system RAM. Only
3B parameters are active at a time, but the full model needs storage. Test
your usable context rather than assuming the [model's native window](https://huggingface.co/Qwen/Qwen4-35B-A3B)
will fit.

In **window A**, use the installed portable ROCm runtime. If another Ollama
already owns port 11434, exit it first when safe; new environment settings
do not affect a running server. Leave this window open.

```powershell
$env:OLLAMA_HOST = '127.0.0.1:11434'
$env:OLLAMA_NO_CLOUD = '1'
$env:OLLAMA_NOPRUNE = '1'
$env:OLLAMA_NUM_PARALLEL = '1'
$env:OLLAMA_MAX_LOADED_MODELS = '2'
$env:OLLAMA_KEEP_ALIVE = '30m'
$env:OLLAMA_FLASH_ATTENTION = '1'
$env:OLLAMA_KV_CACHE_TYPE = 'q8_0'
& "$env:LOCALAPPDATA\llmgw\ollama\ollama.exe" serve
```

One parallel request avoids duplicating a long context. Two model slots leave
room for the existing `qwen2.5:0.5b` classifier if memory permits. Leave layer
placement automatic. The [Q8 cache](https://docs.ollama.com/faq) needs Flash
Attention and can save memory versus F16. These settings apply to the whole
server. Check its log for support or fallback. If the backend rejects them,
restart with `f16` and remove `OLLAMA_FLASH_ATTENTION` for automatic selection.

## 2. Build and verify locally

In **window B**, check the classifier is installed with `list`. The `pull`
below starts the large download. The [Modelfile](Modelfile) sets the worker's
context to 262,144 and batch to 512 without giving the classifier a huge context.

```powershell
$env:OLLAMA_HOST = '127.0.0.1:11434'
$ollama = "$env:LOCALAPPDATA\llmgw\ollama\ollama.exe"
& $ollama list
& $ollama pull qwen4:35b-a3b-q4_K_M
& $ollama create llmgw-qwen4:262k -f .\examples\qwen4\Modelfile
& $ollama show llmgw-qwen4:262k --parameters
```

Stop if any command fails. If missing, pull the classifier separately with
`& $ollama pull qwen2.5:0.5b`. Do **not** run `setup --pull` on this pool:
`llmgw-qwen4:262k` is a local variant, not a registry tag.

### Create a separate profile

Run the copy step once; it does not
overwrite a previous copy. Keep using `--config $pool` for every command.
If another gateway is using port 8080, choose a free port with
`setup --listen 127.0.0.1:8090` on this profile and adjust the client URL.

**Existing profiles:** `setup` does not migrate the routing tiers. If your
`standard` or `complex` pool still contains remote workers, back up your
profile, keep only `local` in those pools and add the `lan-overflow` and
`paid-overflow` entries from the [example](pool.json). Within a single pool,
key affinity can select a paid worker even when both Qwens are idle.

```powershell
go build -o llmgw.exe .  # source checkout only; skip for a release ZIP
$pool = Join-Path $env:APPDATA 'llmgw\qwen4.json'
New-Item -ItemType Directory -Force -Path (Split-Path $pool) | Out-Null
if (-not (Test-Path -LiteralPath $pool)) {
    Copy-Item .\examples\qwen4\pool.json -Destination $pool -ErrorAction Stop
}
.\llmgw.exe --config $pool setup --allow-remote=false
.\llmgw.exe --config $pool cli --show-route 'Explain how to implement a bounded Go worker pool.'
& $ollama ps
```

Look for `local` in the route, then **CONTEXT 262144** and the CPU/GPU split
in `ollama ps`. Check both models
stay loaded across requests. If the classifier is being evicted or cannot run
while Qwen is busy, reduce context and recheck before testing overflow. All
fresh direct requests need classification first.

### Start the local listener

For a local-only editor connection, run the following in window B and leave
it running. Continue with [VS Code](#6-vs-code-chat). Stop `serve` before
changing its environment or starting another instance with this profile.

```powershell
.\llmgw.exe --config $pool serve --web
```

## 3. Measure prefill and decode

Run [Measure-Qwen.ps1](Measure-Qwen.ps1) while Ollama is otherwise idle. It
calls only the local native API, warms each combination, checks the reported
context and changes the prompt prefix per sample. No credentials are needed.

```powershell
.\examples\qwen4\Measure-Qwen.ps1 | Format-Table -AutoSize
.\examples\qwen4\Measure-Qwen.ps1 -Context 65536,131072,262144 -Batch 512 -Rows 2048 | Format-Table -AutoSize
```

- At 262,144 compare the median of three runs for batches 256, 512 and 1024.
  Favor higher `PrefillTPS` for large prompts; watch `DecodeTPS` for generation
  speed. Keep 512 if a larger batch increases memory pressure or hurts decode.
  Timings are model tokens/s, including any thinking, not time to first visible text.
- Compare contexts at the winning batch. If 262,144 fails to load, start at
  `-Context 65536` and work up to 131,072. Check `InputTokens`: allocating a
  window does not test a full-window prompt. Increase `-Rows` gradually and
  leave room for output. `runtime.request_timeout` defaults to 15 minutes.
- For a decode experiment, compare the runtime default with `PARAMETER draft_num_predict 0`
  only if logs show active drafting. Keep the faster measured result. A lower
  thinking effort may shorten answers without improving raw tokens/s.
- To persist a change, adjust `num_ctx` or `num_batch` in a working copy of the
  Modelfile, recreate the model under the same name and recheck `ollama ps`.
  The benchmark passes runtime options only. Verify the winning settings with
  representative real requests before raising capacity.

## 4. Enable LAN Qwen

This step is optional. Stop the local listener in window B first. Check that
**every** enabled remote registration is one you intend to use: `--allow-remote`
is a profile-wide permission. Configure [listener keys](../../docs/security.md#listener-api-keys)
before allowing other local users to send requests.

Set the loaded context on the LAN server separately (target 262,144 if its
hardware permits). Run `notepad $pool` and replace the reserved
`https://qwen-lan.example.invalid/v1` placeholder on `qwen-lan` with your
server's actual `/v1` base URL. Prefer HTTPS or a protected tunnel. **Plain
HTTP exposes both the bearer token and prompts** to anyone who can observe
the connection. Save the JSON as UTF-8 without BOM and verify the address
before entering the token.

In window B, enter the token at the local masked prompt. Do not put it in
the profile, a command argument or chat. The environment value is plaintext
for this process and its children. The helper does not print or persist it.

```powershell
function Read-PoolSecret([string] $Label) {
    $secret = Read-Host $Label -AsSecureString
    [System.Net.NetworkCredential]::new('', $secret).Password
}
$profileData = Get-Content -LiteralPath $pool -Raw | ConvertFrom-Json
$lan = ($profileData.models | Where-Object name -eq 'qwen-lan').base_url
if (-not $lan -or $lan -like '*.invalid/*') { throw 'Set the qwen-lan base_url first.' }
$lan = $lan.TrimEnd('/')
$env:LLMGW_LAN_TOKEN = Read-PoolSecret 'LAN bearer token'
$models = Invoke-RestMethod "$lan/models" -MaximumRedirection 0 -Headers @{Authorization = "Bearer $env:LLMGW_LAN_TOKEN"}
$models.data.id
```

Expect `qwen/qwen4-35b-a3b`. If the server does not expose `/models`, verify
the identifier in its UI. Check the `astra` entry still has `disabled: true`
before enabling LAN on a reused profile. Then start one shared gateway:

```powershell
.\llmgw.exe --config $pool setup --allow-remote
.\llmgw.exe --config $pool serve
```

From two additional windows in the module directory, run the following while
the first answer is still streaming. Both clients attach to the same server;
only window B needs the secrets. Use non-sensitive prompts.

```powershell
$pool = Join-Path $env:APPDATA 'llmgw\qwen4.json'
.\llmgw.exe --config $pool cli --show-route 'Implement a Go worker pool with retries, cancellation and tests.'
```

For `standard` or `complex`, expect `local` then `qwen-lan`. The label is an
estimate; check it with `--show-route`. With Astra disabled a third simultaneous
request can queue or return `gateway_busy`. To test the full routing policy **without
charges** from a source checkout:

```powershell
go test ./internal/gateway -run '^Test(QwenPool|QwenOverflowHTTP|ContextBudget)$'
```

## 5. Opt into Astra

> **Paid traffic:** Any authorized client can trigger overflow. With a keyless
> listener this includes other local processes. OpenAI can receive the entire
> eligible history, including images, tool definitions, arguments and results.
> The supplied `paid-overflow` pool has no cooldown.

Continue from step 4 in the same PowerShell session so `Read-PoolSecret` and
the LAN credential are available. Check [the token budget](#astra-budget)
and your provider's current access, pricing and spending limits first.
In window B stop `serve` with Ctrl+C. Open the **separate** profile with
`notepad $pool`, change only the `astra` worker's `"disabled": true` to
`"disabled": false`, save as UTF-8 without BOM and close the editor. Then:

```powershell
$env:LLMGW_ASTRA_API_KEY = Read-PoolSecret 'OpenAI project API key'
.\llmgw.exe --config $pool setup
.\llmgw.exe --config $pool serve
```

Use a dedicated project key with access to the count and generation endpoints.
The example does not read `OPENAI_API_KEY`.

### Disable remote routing

To stop paid overflow, stop `serve`, restore `"disabled": true` on Astra
(add the field back if `setup` omitted `false`), remove the process variable
with `Remove-Item Env:LLMGW_ASTRA_API_KEY` and restart. To disable **both**
remotes, run `.\llmgw.exe --config $pool setup --allow-remote=false` before
restarting. Closing window B discards the session's environment variables.

### Optional rare escalation

The example defaults to capacity-only overflow. To also let Astra step in
while Qwen is available, **move** `{"model":"astra"}` from the `paid-overflow`
pool's `members` into the `exceptional` pool. Keep the registered model and
its token limits unchanged. The resulting `exceptional` entry in `pools` is:

```json
{
  "name": "exceptional",
  "classifications": ["complex"],
  "strategy": "priority",
  "defaults": {"cooldown": "15m"},
  "members": [{"model": "astra"}]
}
```

Approve the [profile reload](../../docs/operations.md#reloading-profiles) in the web
console or the `serve` terminal. By default all [exceptional workers](../../docs/routing.md#exceptional-pool)
share the same allowance, even with `round-robin` or `specialization`.
Responses are unaffected. The [classifier pool](../../docs/routing.md#classifier-pool)
uses separate local `classification` endpoints for both judgments.

The policy above runs 24/7. To limit exceptional routing to weekdays,
replace the exceptional pool's `defaults` value with this object:

```json
{
  "cooldown": "15m",
  "schedule": {"days": ["mon", "tue", "wed", "thu", "fri"], "hours": ["08:00-18:00"]}
}
```

Add `schedule` directly to `astra` to **replace** the shared schedule. Each
schedule defaults to the gateway's local time. Add `"timezone": "UTC"` or
an IANA zone inside it to use another clock. For a shared rolling allowance
of three reservations per 15 minutes, add `"cooldown_requests": 3` alongside
`"cooldown": "15m"` in `defaults`.

For a strict limit on **each upstream request**, set the cooldown on the
`astra` registration instead. Since this example has `context_tokens`, you
must also set `"token_counter": "o200k_base"` on that registration. This
replaces the provider count with a local estimate and replaces the shared
pool allowance with a model allowance. See [cooldowns and schedules](../../docs/configuration.md#cooldowns-and-schedules).

Use `serve` logs to see the reason:

- `reason=rescue`: Start the latest user message with `[rescue]`, for example
  `[rescue] Try a different approach to the failing test.` A marker in an old
  message or a tool result cannot request another rescue.
- `reason=tool_stall`: Three consecutive rounds each made the same single
  function call with identical arguments and returned the same result. Call
  IDs must match their results, but may differ between rounds.
- `reason=answer_stall`: Three consecutive identical assistant text replies
  of at least 80 characters, followed by the same user request or a retry
  such as `Try again`. Short acknowledgments do not count.
- `reason=exceptional`: A first user turn with at least 160 characters was
  classified complex, matched two narrow English evidence checks (such as
  failed fixes plus a cross-layer interaction, or a new derivation plus an
  adversarial bound), and got a second positive local judgment. Length or
  `xhigh` alone cannot promote a request. Use `[rescue]` for missed cases.
- `reason=overflow`: All otherwise eligible workers are full on a complex task.

The gateway only evaluates the history supplied in the next Chat request. It
does not interrupt a stream, replay a tool call, or infer a stall from latency.
These are heuristics, not proof that a model is stuck. Any local client can
cause a paid handoff, including one that discloses the full supported history,
images and tools to the provider for the token check.

All five reasons share **one reservation per 15 minutes** with the original
exceptional example and no overrides.
The timer starts before preflight, even if counting or generation fails.
In-memory fingerprints prevent repeat handoffs of the same task or stalled
answer. A blocked promotion uses an eligible Qwen (`reason=..._deferred`)
when possible; a full eligible pool can return `gateway_busy`. Restarting the gateway clears
the timer and fingerprints. Separate gateway processes have independent limits.
This is not a monetary cap. Moving the member back to `paid-overflow` and removing
any `specialties` restores ordinary overflow for that worker. Any model-level
cooldown or schedule still applies, but the pool policy no longer does. To stop
paid routing entirely, set `disabled: true` on every paid worker.

### Astra budget

[GPT-6.3-Astra](https://developers.openai.com/api/docs/models/gpt-6.3-astra)
defaults to `xhigh` reasoning in this profile. The published long-context pricing threshold is
272,000 **input** tokens, not the model's native context limit. This profile
budgets 272,000 for **input plus reasoning and visible output**, with a
configurable output ceiling of 16,384. This is per request, not a dollar cap.

With the supplied provider counter, only after selecting Astra does llmgw
send the full supported history, tools and effort to
OpenAI's [Responses input counter](https://developers.openai.com/api/reference/resources/responses/subresources/input_tokens/methods/count/).
Direct Chat has no matching counter, so the gateway converts to equivalent Responses
input and reserves another 1,024 tokens plus 8 per input item and function definition.
This is a conservative check, **not a guaranteed Chat billing limit**. For
example, 260,000 counted tokens across ten messages leaves at most 10,896
generated tokens. A smaller client cap wins. High reasoning can consume the
entire allowance before any visible answer.

The Astra registration sets `planning_api: responses` for [tool-enabled
planning](../../docs/planning.md#planner-pool). This lets Astra combine reasoning and
function tools. These turns count the native Responses input, use `store: false`
and keep the same output ceiling. The client can still use Chat Completions.

Direct paid Chat accepts text, user `image_url` parts, function tools, assistant
function calls, text tool results, function choices and parallel tool settings.
Generation keeps the Chat format, subject to the provider's model-specific
tool and reasoning restrictions. Unsupported content, tool types, multiple
choices and unknown options are rejected. Counting can disclose the input
even when it blocks generation. A failed counter, missing credential or
exhausted budget never triggers a generation retry.

## Optional local workers

The supplied profile keeps planning disabled. To try [adaptive orchestration](../../docs/planning.md#adaptive-orchestration)
in a separate copy, configure [listener API keys](../../docs/security.md#listener-api-keys)
first. Keep `allow_remote: false`. Add a **separate** local, tool-capable model
you already have to `models`, for example:

```json
{
  "name": "small",
  "base_url": "http://127.0.0.1:11434/v1",
  "model": "qwen2.5:3b",
  "remote": false,
  "priority": 10,
  "capacity": 1,
  "apis": ["chat/completions", "responses"]
}
```

Replace the `planner` and `simple` entries in `pools` with the following two
objects. Leave `classification`, `standard` and `complex` unchanged.

```json
[
  {"name":"planner", "classifications":[], "members":[{"model":"local"}]},
  {"name":"simple", "classifications":["simple"], "members":[{"model":"small"}]}
]
```

Set this top-level `planner` policy (separate from the pool):

```json
{
  "mode": "adaptive",
  "workflows": {"simple":"direct", "standard":"parallel", "complex":"review"},
  "role_routes": {"research":"simple", "testing":"simple", "implementation":"standard", "review":"complex"},
  "max_components": 2
}
```

This also sends simple direct requests to `small`. Use compatible text-only
requests, effort settings and context limits. The large model's single slot
is still shared between planner and workers. A review is an independent
conversation on `local`, not a third registration. Parallel work needs both
models to fit in memory and the inference server to run them concurrently.

## 6. VS Code Chat

Keep `serve` running with the same profile. In **Chat: Manage Language Models**,
add a Custom Endpoint using Chat
Completions and the following model entry. Use no key for the supplied keyless
profile. With planning enabled, enter the gateway listener key and adjust
capabilities and limits for the selected workers. Keep the upstream
keys in the gateway process only. `serve` watches for profile edits. Queue
timeouts apply live; approve model and pool changes with **Drain and reload**
or type `reload` in the `serve` terminal. Restart for new environment variables.

```json
{
  "id": "llmgw",
  "name": "LLMGW",
  "url": "http://127.0.0.1:8080/v1/chat/completions",
  "apiType": "chat-completions",
  "toolCalling": true,
  "vision": true,
  "supportsReasoningEffort": ["low", "high", "xhigh"],
  "reasoningEffortFormat": "chat-completions",
  "maxInputTokens": 245760,
  "maxOutputTokens": 16384,
  "modelOptions": { "temperature": null, "top_p": null }
}
```

Select **LLMGW** in a new chat and choose an effort in the model submenu.
The example assumes a 262,144-token context. Lower the client input limit
for smaller workers and leave headroom for [token estimates and Chat reserves](../../docs/configuration.md#token-budgets).
Test with a non-sensitive prompt first. The full request, including base64
images, must fit within `runtime.request_bytes` (default 16 MiB).
