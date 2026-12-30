# Planning and delegation

[Home](../README.md) | [Setup](#planner-pool) | [Tool calls](#how-a-turn-works) | [Workflows](#adaptive-orchestration) | [Recovery](#recovery-limits) | [Resume](#progress-and-continuation) | [Storage](#encrypted-working-documents)

Planning is optional. A planner coordinates work, delegates tasks to workers
and combines their results. The client still selects `llmgw`, approves tools
and executes them. It never needs to address an internal worker directly.

| Configuration | When the planner runs |
| --- | --- |
| No enabled planner pool (fresh profile) | Never. Requests go to ordinary routing. |
| Enabled pool, `planner.mode: tools` (default mode) | Requests offering client functions, except `tool_choice: "none"`. Outstanding tool results return to the saved plan. |
| Enabled pool, `planner.mode: adaptive` | The workload selects a [workflow](#adaptive-orchestration), even for eligible requests without tools. `direct` skips the planner. |

The built-in `cli` does not advertise function tools. Slash commands stay
local. To test `tools` mode use a [client that offers functions](clients.md#vs-code).

## Planner pool

1. Configure [listener API keys](security.md#listener-api-keys). Use a distinct
  key for each trust boundary: saved work is scoped to the key, not the chat.
2. Choose a model that supports function calls. Add the entry below to
  `pools`, or replace an existing disabled planner entry. Change `local` to
  the **registration name**, not the upstream ID.
3. Keep `allow_remote: false` for local-only operation. [Apply the profile](operations.md#reloading-profiles)
  and send a tool-enabled task using the listener key. Inspect the route and
  generation logs.

```yaml
- name: planner
  classifications: []
  members: [{model: local}]
```

A registration used for both planning and answering shares its capacity
across both roles. For an example with a smaller worker, see
[local Qwen delegation](../examples/qwen4/README.md#optional-local-workers).

### Remote planners and cost

> A remote planner can see conversation history, tool definitions and saved
> results from other chats using the same key. A single request can produce
> multiple billable generations. The exceptional pool's cooldown does not
> limit planner calls. Use a [model-level limit](configuration.md#cooldowns-and-schedules)
> when a registration needs a shared request budget.

The Qwen example includes a disabled remote planner. To use Astra, enable
its registration, set `allow_remote: true`, supply its provider key in the
gateway environment and replace the planner entry in `pools`. Review other
remote memberships before enabling the registration.

```yaml
- name: planner
  classifications: []
  reasoning_effort_map: {"off": low, none: low, minimal: low, medium: high, max: xhigh}
  members:
    - model: astra
```

Set `planning_api: responses` on the Astra **model** in `models`. Astra can
reject Chat Completions with `param=reasoning_effort` when functions and
reasoning are combined. With Responses, the gateway sends `reasoning.effort`
and native function tools while VS Code can keep using Chat Completions.

To cap planner effort at `high` without changing the shared model's `xhigh`
default for exceptional requests, use this map on the planner pool instead:

```yaml
reasoning_effort_map: {default: high, "off": low, none: low, minimal: low, medium: high, xhigh: high, max: high}
```

`default` covers requests that omit effort. Lower effort can leave more
space for tool arguments and answers, but does not guarantee they will fit.

### Upstream API

`planning_api` selects the upstream API for planner and delegated turns on
that model. It defaults to `chat/completions` when listed in `apis`, otherwise
`responses`. It does not add a direct route, change `apis`, or create more
model capacity. The route log shows the upstream API. Native Responses turns
use `store: false`, omit sampling overrides with reasoning enabled and preserve
encrypted reasoning items for tool continuations on the same registration.
Those items are not included in the client reply.

To turn off planning, switch back to `mode: tools` before disabling an
adaptive planner. Set `disabled: true` on the planner pool or remove it with
`setup --remove-pool planner`, then approve the reload.

## Recovery limits

| Failure | Setting | Default scope |
| --- | --- | --- |
| Input exceeds a worker's budget | `planner.compaction.on_input_overflow`, `input_recounts` | Up to 3 compacted recounts per worker per turn |
| No worker slot for a component | `planner.capacity_recoveries` | 1 recovery per plan |
| Truncated generation | `planner.output_recoveries` | 1 recovery per plan |
| Still truncated after recovery | `planner.compaction.retries` | 1 compacted attempt per plan |
| Invalid adaptive assignment | `planner.delegation_retries` | 1 correction per planner round |

### Capacity recovery

If a delegated component cannot reserve a slot, llmgw keeps successful
sibling results and sends the planner a `gateway_busy`
report for each blocked component. The configured `planner.capacity_recovery_prompt`
asks it to use existing results, delegate only unfinished work one task at a
time and avoid repeating client actions. No client tool is automatically
replayed. Normal routing and capacity rules still apply. A recovery can
incur additional model charges and is logged as `capacity_recovery`.

`planner.capacity_recoveries` defaults to `1` per plan, shared by busy
components in the same batch and persisted across handoffs and checkpoints.
Set it to `0` to return the capacity error immediately after the queue policy
is applied. Direct requests and the planner's own reservations do not use
this recovery. Provider errors, cancellations, and the output recovery
budget are independent.

### Output recovery

`planner.output_recoveries` defaults to `1` per plan,
shared across tool handoffs and checkpoints. Set it to `0` to skip ordinary
recovery and go straight to the compaction check.
On Chat `finish_reason: length` or Responses `incomplete_details.reason:
max_output_tokens`, LLMGW discards all partial text and calls from that
generation. A truncated component reports a failure to the planner alongside
successful siblings. Multiple cutoffs in the same component batch share one
recovery. If the planner itself is cut off, only the interrupted turn is
retried, with `planner.output_recovery_prompt` appended to its system prompt
for that retry. This configurable instruction asks for a shorter turn or a
smaller delegation. Recovery can incur additional model charges. It never
raises token limits or treats a content filter as an output cutoff.

### Context compaction

**Before generation**, llmgw checks the full request first. If it exceeds
`max_input_tokens` or leaves no room for output in `context_tokens`, llmgw
tries a smaller copy of that turn's history. This applies to direct Chat and
Responses requests, planner turns and delegated components. Each pass starts
from the original history. The gateway recounts a candidate only if it saves
at least `min_savings_bytes` and is smaller than the last counted copy. It
uses the same counter, reserves and safety margin. The first copy that fits
proceeds to generation. If none fits, normal [context routing](configuration.md#optional-worker-controls)
continues with the original history.

**After generation**, a planner or component that still hits the output
limit after ordinary recovery can retry that generation with a smaller copy.
That retry can be billable. Both paths run the methods locally in the listed
order, without a summarizer call.

```yaml
planner:
  capacity_recoveries: 1
  output_recoveries: 1
  compaction:
    on_input_overflow: true
    input_recounts: 3
    input_min_excerpt_runes: 128
    retries: 1
    methods: [json, deduplicate, tool_excerpts, assistant_excerpts]
    excerpt_runes: 2048
    min_savings_bytes: 256
    omission: "\n[... omitted by context compaction ...]\n"
```

- `json` removes insignificant whitespace from valid JSON tool output.
- `deduplicate` replaces identical tool text with a `duplicate_of` reference
  to an earlier call ID. Arguments, calls and result IDs stay paired.
- `tool_excerpts` and `assistant_excerpts` keep the beginning and end of long
  results and earlier assistant prose. `excerpt_runes` is the total number of
  retained characters per text part, excluding the omission marker. To avoid
  dropping middle sections, use `methods: [json, deduplicate]`.

User, system and developer messages, images, tool definitions, assistant
tool calls and provider replay are preserved. The encrypted transcript and
file cache retain full results. Later turns use the full history again.

- `on_input_overflow` defaults to `true` unless `retries` is zero. Set it
  explicitly to enable or disable input compaction independently. A recount
  spends no output recovery or generation retry budget.
- `input_recounts` limits passes per worker, excluding the original count.
  Set it to `1` for the original fixed-size pass. With the default `3`, the
  first pass uses `excerpt_runes`. The next halves the longest eligible text
  length, capped at the previous excerpt size before halving. This also works
  when many short results together exceed the budget. The last pass uses
  `input_min_excerpt_runes`. For long results the default sequence is 2,048,
  1,024, then 128 characters. If a recount does not reduce the token count,
  the gateway stops trying that worker.
- `input_min_excerpt_runes` sets the smallest input excerpt, counting both
  ends together. It defaults to `128` or `excerpt_runes`, whichever is
  smaller. Set a positive value no larger than `excerpt_runes`. This does
  not enable excerpt methods that you excluded from `methods`.
- `retries` limits compacted **output** retries across the whole plan,
  including components, handoffs and checkpoints, with at most one per turn.
  Set it to `0` to disable that fallback. Direct requests never retry a
  truncated generation. Compaction never raises a client or model token cap.

## How a turn works

When eligible planner slots are busy, each planner turn waits in a separate
FIFO queue governed by `rules.queue` (default: eight waiters, 15 seconds).
Releasing a shared slot in another pool also wakes the planner. Disconnects
remove waiters. To wait through a cooldown or until a schedule opens, set
[`wait_inactive: true`](routing.md#waiting-for-capacity) in the queue rule.
Otherwise an inactive planner returns `gateway_busy` immediately. Full queues
and expired waits also return `gateway_busy` with `Retry-After: 1` by default.
`pool=planner` identifies a failed planner reservation. A resumed
component can be waiting for its original worker even after its siblings ran.

1. The planner starts by delegating, asking the client for a tool, or consulting
  saved work. `llmgw_delegate` submits self-contained components. Each new
  component goes through local classification, the ordinary pool rules and
  protected escalation. Independent components can run concurrently. Workers
  receive the component prompt, system/developer constraints and client tools.
2. Both planner and workers can request client functions. Only the client
  executes them. Return all outputs together using the **exact** call IDs and
  the same API key. Chat uses `role: tool` and `tool_call_id`; Responses uses
  `type: function_call_output` and `call_id`. Output order doesn't matter.
  The gateway releases slots while waiting, then resumes each component on
  its original worker while the encrypted plan is available. Keep the same
  gateway session or enable encrypted persistence to resume after a restart.
3. Completed component results go back to the planner for synthesis. Only the
  public tool requests, progress updates or final answer reach the client. The gateway returns
  the caller's JSON or SSE format. Planner turns are
  buffered before SSE dispatch so internal calls never appear in the stream.
  Direct routes still stream live. The `llmgw_` function namespace is reserved.

## Adaptive orchestration

Keep one client model, `llmgw`. With listener keys and an enabled planner
pool, set `planner.mode: adaptive` in the profile. The gateway classifies new
user requests even when no client tools are available. Existing profiles keep
`tools` mode. This example shows the default workflow choices and **optional**
role overrides; no role is pinned by default.

```yaml
planner:
  mode: adaptive
  workflows: {simple: direct, standard: delegate, complex: review}
  role_routes:
    research: simple
    implementation: standard
    testing: simple
    review: complex
    synthesis: standard
  max_components: 3
  stream_progress: false
```

| Workflow | Behavior |
| --- | --- |
| `direct` | Route to an ordinary answering worker without acquiring the planner. |
| `delegate` | The coordinator delegates substantive work. Internal workers run one at a time. |
| `parallel` | Run ready, independent tasks concurrently up to `max_components` and available model capacity. |
| `review` | Allow parallel work, then send a private draft and evidence to a separate tool-free review conversation. The coordinator revises once without tools. |

For example, set `standard: parallel` for independent investigations. Custom
classification labels are supported; unmapped custom labels run directly.
Forced or disabled tool choices, non-function tools, structured output, multiple
completions and ordinary tool continuations stay direct. Private handoffs and
checkpoints resume the saved workflow. `parallel_tool_calls: false` prevents
parallel calls. `X-LLMGW-Run: direct` skips planning for a fresh request, not
for an outstanding private tool call or checkpoint.

Each new component still goes through the classifier. `role_routes` replaces
its workload label before normal scheduling and escalation. Use classification
labels, not model names. Unmapped roles use the classifier result. Use the
[local Qwen example](../examples/qwen4/README.md#optional-local-workers) to put
research on a smaller registration. The `synthesis` role is for delegated
summaries; the planner still owns the final answer. Separate conversations
need not use different physical models. Assign distinct pools if that matters.
Review adds a critique and another planner generation, both subject to normal
limits and possible charges. The reviewer can receive client tool results.

### Assignments and dependencies

The adaptive `llmgw_delegate` function accepts `task` plus optional `title`,
`id`, `role`, `parent`, `depends_on` (an array of IDs) and `criteria`. Valid
roles are `research`, `implementation`, `testing`, `review` and `synthesis`.
New tasks need unique IDs across the plan, including completed tasks. Omit
`id` to let the gateway assign one. Generated IDs skip completed, queued and
blocked tasks. A parent is also a prerequisite. Reference earlier tasks only,
including earlier calls in the same batch. This prevents cycles.
Workers get their assignment, criteria and prerequisite answers, not other
workers' private conversations. A suspended tool call pauses dependent work.
Completed siblings are retained. A failed prerequisite blocks descendants.
Workers can explicitly report `{"llmgw_status":"blocked","reason":"..."}`.
Retry failed tasks under the same IDs, prerequisites first. If the planner
tries to finish with blocked tasks, the gateway returns a resumable checkpoint.
Criteria otherwise guide the models; the gateway does not independently run
the client's tests or verify arbitrary claims.

If the coordinator proposes an invalid adaptive assignment, the gateway
rejects the entire batch before starting workers or sending client tool
calls. It asks the coordinator to correct the specific error, keeping prior
rounds intact. `planner.delegation_retries` defaults to `1` extra generation
per planner round. Set it to `0` to disable retries. Each retry uses the
normal model budget and can incur charges. `planner.delegation_retry_prompt`
overrides the correction instructions. The `delegation_retry` log entry
reports the call position and validation reason without the task arguments.

The coordinator sees completed IDs separately from blocked IDs. When it
reuses a completed ID, the retry identifies the conflict and suggests an
available ID for new work. The gateway never silently renames and reruns a
completed task. If the retry budget runs out on this conflict, the gateway
saves a resumable checkpoint without the rejected calls. Reply `continue`
to pick up from the last accepted results.

### Client coordination tools

By default `require_first_action` requires an internal or native delegation
before an adaptive answer; preliminary tool requests alone do not count.
The coordinator recognizes only advertised client functions. The defaults
below map exact names to coordinator-only capabilities. A supplied map
replaces the defaults; `{}` treats all client functions as ordinary tools.

```yaml
planner:
  client_tools:
    runSubagent: subagent
    run_subagent: subagent
    task: subagent
    manage_todo_list: progress
    write_todos: progress
```

The model chooses when to request these functions using the client's schema.
Only the client approves and runs them. Unavailable capabilities are not
invented: internal delegation works without a native agent host. A native
subagent is a new client request; restrict its tools and use the direct header
on that request where supported to prevent recursive planning. Internal
workers cannot call the configured coordination functions. Override
`task_prompt`, `client_prompt`, `worker_prompt`, `review_prompt` and
`revision_prompt` alongside `prompt` as needed. Generate the effective
defaults with `setup --explicit-defaults --output PATH`.

Inspect `X-LLMGW-Workflow` and `X-LLMGW-Workload` for the chosen workflow
and original classification. Route logs include `task_role` for named tasks.
`stream_progress: true` flushes SSE comments with stage and round only.
Clients may ignore comments. Planned text and tool arguments remain buffered.
After the first comment, HTTP 200 is committed: subsequent errors use stream
error frames and `X-LLMGW-Endpoint` and `X-LLMGW-Resume` use HTTP trailers.
Leave this off for clients that require status-based retries or regular headers.
The separate [agent progress API](clients.md#agent-progress) works with this
setting off and does not commit the inference response headers.

## Tool results after a restart

With `planner_cache.persistent: true`, restarting with the same cache and
vault restores the original plan, pending tool calls, component results,
provider replay and checkpoints. Keep the same API key identity and API.
VS Code can return the original call IDs and results without a new planning
pass. The gateway does not execute client tools or automatically replay
unfinished requests. An interrupted stream or generation cannot resume
mid-token. Direct requests still rely on client-supplied message history.

Persistence is off by default. Work from a previous temporary cache cannot
be imported after shutdown. When a client returns a prior session's tool
results without a saved plan, `planner.missing_tool_state` controls recovery:

- `replan` (default): Start a **new plan** from the conversation supplied by
  the client. Include the user task, assistant function calls with their IDs,
  names and arguments, and all matching results. The planner can answer
  directly from those results. Replanning can repeat work and incur charges.
  With incomplete history (for example, just `function_call_output` items),
  the gateway instead returns a local HTTP 200 assistant reply asking for the
  task and completed work. No model is called for that reply.
- `reply`: Always return the local reply for a missing prior-process handoff.
- `error`: Return HTTP 410 instead of recovering.

Override `planner.recovery_prompt` and `planner.recovery_reply` to customize
the replanning instructions and local reply. Both Chat Completions and
Responses support JSON and SSE. Logs show `recovery=replan` or `recovery=reply`.

New call IDs identify the issuing session, API, key and expected batch size.
Older IDs lack that information: the gateway can only check the supplied
conversation, never retrieve the old process's private documents. Live foreign
or consumed handoffs, expired handoffs from the current session and unavailable
checkpoint handles still return HTTP 410 (`planner_continuation_unavailable`).
The gateway blocks duplicate recovery while a plan is being rebuilt and while
the replacement plan remains cached. Persistent stores preserve recovery
markers and the session across restarts, not across independent stores.

## Progress and continuation

`planner.soft_rounds` defaults to 16 consecutive autonomous planner turns per
request, not a lifetime counter. A client tool handoff always takes precedence
and starts a fresh window when the results arrive. A final answer takes
precedence too. Set `soft_rounds: 0` to disable automatic progress pauses.

If more work remains, the gateway saves an encrypted checkpoint and returns
an ordinary HTTP 200 assistant completion in the requested format (JSON or
SSE). It describes the goal, completed component titles, tool results received
and next step. It does not announce a threshold, expose tool arguments or
request another paid generation to summarize. The response header
`X-LLMGW-Resume` carries an opaque, single-use handle.

- Keep the visible conversation, including the progress reply, and reply
  **continue**. The gateway resumes saved work even if no tools are resubmitted.
- To continue without these pauses, ask **keep going until done** or send
  `X-LLMGW-Run: until-complete` initially or on continuation. The setting
  survives client tool calls. `X-LLMGW-Run: normal` restores pacing and takes
  precedence over wording. Only the latest requester instruction can opt in,
  never a tool result. Client tool calls still require the client to respond.
- For a shortened transcript, new instructions or an ambiguous match, send
  `X-LLMGW-Resume: <handle>` with a new user message. Use the same key,
  API and planner cache. Missing, expired, foreign or used handles return
  HTTP 410. An operational failure releases the claim for another attempt.
- Until-complete mode can incur additional model charges. Deadlines, provider
  budgets, cache quotas, queueing, schedules and other protections still apply.

`planner.max_components` controls parallel fan-out (16); larger batches run
in waves. `max_calls` (8) bounds calls per model response, `component_bytes`
(64 KiB) bounds each task and `read_page_bytes` (16 KiB) sizes document pages.
`summary_runes` (240) bounds each public preview. Override `prompt`,
`require_first_action` (true), `continue_pattern`, `finish_pattern` and
`resume_hint` to customize policy and wording. Patterns use Go regular
expressions and must not match empty input. Keep the hint and patterns in sync.

## Encrypted working documents

The top-level `planner_cache` settings below are the defaults. When supplying
the block, include `quota_bytes`, `lru_percent` and `idle_ttl`. Optionally set `directory` to an absolute
private local parent directory. `setup --planner-cache JSON` accepts the same
settings. The cache is created only for an enabled planner.

```yaml
planner_cache:
  persistent: false
  snapshots_per_plan: 1
  quota_bytes: 256 MiB
  lru_percent: 80
  idle_ttl: 1h
  max_matches: 8
  preview_bytes: 320
  lead_percent: 25
  eviction_retry: 1s
```

### Snapshot retention

`snapshots_per_plan` counts the current or final snapshot. The default `1`
replaces superseded copies after the new encrypted document and, for a
persistent store, its index have been saved. Set `3` to keep the latest plus
two previous snapshots, or `full` for full history (`"full"` in JSON).
Numeric limits must be positive integers. Replace any previous `0` with `full`.
The quota and idle expiry still apply in every mode. Reading an old copy
does not change its revision order or make it resumable. Separate plans
stay separate even when they have identical content or use the same key.

**Upgrade:** To retain existing history, set `snapshots_per_plan: full` before
opening an existing persistent store with this version. The default reclaims
old consumed copies on open, except those still needed for recovery protection.
Older indexes lack plan links, so with a limit above one, unlinked historical
copies expire through the normal idle and quota rules. Increasing the limit
cannot bring back discarded snapshots.

The original planner delegation is the immutable assignment document inside
the encrypted snapshot. Components reference its message and call, keeping
their subsequent exchanges separately. On each turn the gateway resolves
the assigned task, applicable instructions and prerequisite answers without
sending sibling conversations. Retry guidance is separate from the original
assignment. No worker needs a previous snapshot, another key's documents or
a client-visible resume handle to retrieve its task.

`preview_bytes` also bounds search queries. `lead_percent` controls context
before a match. `eviction_retry` sets the retry delay after failed cleanup.
At checkpoints, client tool handoffs and completion, the gateway records the conversation,
declared tools, component tasks, results and tool exchanges as authenticated
AES-256-GCM documents. Authorization headers and provider credentials are not
recorded. `llmgw_search` returns recent exact-substring matches and `llmgw_read`
reads pages. Planner tools can only access documents for the authenticated key
ID, even when two keys have the same username. The local administrator's
[cache view](operations.md#browse-cached-files) can show transcripts and file ranges when
preview access is enabled. Direct requests are not recorded here.

The 256 MiB quota counts encrypted file bytes across all keys in this gateway.
If a write would exceed it, least recently used documents are removed until
the total including the new document reaches at most 80%, or just the new
document remains. A single document larger than the quota returns HTTP 507.
Documents also expire after one hour without access. Eviction can remove
pending tool state and checkpoints. In temporary mode each instance uses its
own directory and a fresh memory-only key. Normal shutdown removes only that
directory. A forced process kill can leave unreadable encrypted files behind.

### Persistent storage

To keep working documents across stops, use a dedicated absolute local
directory per profile, for example:

```yaml
planner_cache:
  persistent: true
  directory: 'C:\Users\alice\AppData\Local\llmgw\qwen4-cache'
  quota_bytes: 256 MiB
  lru_percent: 80
  idle_ttl: 7d
```

The existing `api_keys` vault must be unlocked. HKDF-SHA-256 derives a
separate planner encryption key from its data key without changing the vault
or storing another secret. The `planner-v1` subdirectory contains encrypted
documents, a separately authenticated and encrypted index, and a writer lock.
The quota counts document ciphertext, not the index or lock. Only one gateway
can open that store at a time. A wrong vault or unauthenticated index prevents
startup. Keep the vault and its unlock material protected and backed up.

The gateway saves each turn before returning its result. Idle time includes
downtime; expired documents are removed when the cache reopens. Removing or
redirecting a model invalidates saved work to prevent sending private history
to another provider. Turning off persistence does not delete previous stores.
To erase one, stop the gateway and remove only that profile's `planner-v1`
subdirectory. Never delete the vault to clear planner history.
