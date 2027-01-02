# Request routing

[Home](../README.md) | [Labels](#classification-labels) | [Categories](#task-categories) | [Rules](#routing-rules) | [Queues](#waiting-for-capacity) | [Classifier](#classifier-pool) | [Escalation](#exceptional-pool)

For fresh requests, [workflow selection](planning.md#workflow-selection)
can choose an agent or another named pipeline before model inference.
A concrete [workflow pool](planning.md#workflow-pools-and-inputs) skips
classification, promotion and overflow for that stage. Its members still
follow the normal compatibility, schedule, cooldown, capacity and queue
rules. With no concrete pool, llmgw makes three decisions:

1. **Classify the work.** Unless a fixed route, rule or enabled replay cache
  supplies the workload, a local classifier reads a [text sample](#classifier-input)
  and returns an enabled workload label or an active [workflow handoff](workflows.md#workflows-in-chat).
  A workload normally stays in `chat`; a named handoff runs the selected workflow.
  Built-in Chat's **Automatic** option
  requests `route: classifier`, so a workload rule or a cached label cannot
  replace that decision. By default, a separate decision identifies the
  [task category](#task-categories). Neither decision can name a provider.
2. **Find a pool.** The gateway checks pools accepting that label in priority
  order. It filters out disabled, incompatible, off-schedule and cooling
  members before applying the [selection strategy](configuration.md#pools-and-overrides).
3. **Reserve a worker.** The gateway checks [token budgets](configuration.md#token-budgets)
  before generation. If eligible slots are occupied, the [queue policy](#waiting-for-capacity)
  determines how long to wait. [Exhausted provider credits](#provider-quota-failover)
  can trigger failover before the gateway forwards an answer.

An optional [planner](planning.md) can split a task into smaller requests.
An [exceptional pool](#exceptional-pool) handles separately authorized Chat
promotions and overflow. Use `cli --show-route` or [routing logs](operations.md#routing-logs)
to see which path a request took.

## Classification labels

`simple`, `standard` and `complex` are enabled by default. `classification.labels`
adds labels or updates their definitions. Set `"disabled": true` inside a
label to omit it from the allowed output. Give new labels a `description` for
the generated prompt. `examples` lists tasks for that label and replaces its
built-in examples; `[]` removes them. Pool names and labels use lowercase
letters, digits, underscores and hyphens, start with a letter and have at
most 64 characters. `classification` and `exceptional` are reserved roles.

For full prompt control set `classification.prompt` to a nonblank system
message. The `{labels}` placeholder inserts the enabled labels and their
descriptions. With that placeholder, explicit examples for the built-in labels
follow the original interleaved order. Without it, describe all labels in
the prompt yourself. A custom prompt suppresses implicit built-in examples.
Explicit examples still apply. Both classifier attempts use the same strict
JSON schema, generated from enabled labels. A prompt cannot authorize a
different routing policy or an unlisted label.

Built-in pools exist even if omitted. Missing ordinary `classifications`
default to the built-in's own name. Custom pools specify their labels
explicitly. Use `classifications: []` on a custom pool to keep it out of
workload matching. It remains available by name, for example to a workflow
or as a configured classifier retry pool. Disabling or removing the workflow
does not remove the pool or make it eligible for automatic classification.

All non-loopback workers (including LAN hosts) must be marked remote. Public
URLs require HTTPS. Credentials come from `key_env`, not incoming client
headers. Only use trusted local servers: a loopback proxy can itself forward
requests. No redirects are followed. Busy pools wait for capacity according
to `rules.queue`; no matching worker returns 503. Upstream errors are not
automatically retried on another provider.

## Task categories

Use workload for **how difficult** the task is and category for **what it is
about**. For example, a programming question can run directly, a routine
implementation can use `delegate`, and a complex redesign can use `review`.
Categories do not replace the workload labels that authorize ordinary pools.

Omit `classification.categories` to use the 36 built-in categories from
[OpenRouter's task rankings](https://openrouter.ai/rankings#task-spend).
Every profile inherits this list, including profiles with custom workload
labels. The [embedded definitions](../internal/gateway/prompts/messages.yaml)
are also visible in [setup --explicit-defaults](configuration.md#profile-files).
Rankings measure usage, not task quality. llmgw does not download rankings
or send prompts to OpenRouter for classification.

To turn off category classification while keeping workload classification,
remove any `rules.category` entries and set an explicit empty map:

```yaml
classification:
  categories: {}
```

For legacy `endpoints` profiles, first use [setup --output](configuration.md#profile-files)
to convert to the models and pools format. A nonempty `categories` map
**replaces** the built-in list. To keep all 36 categories and customize only
routing, leave the map out and use the built-in names in `rules.route`.

The [example policy](../examples/routing/categories.yaml) is a fragment for a
[keyed adaptive planner](planning.md#planner-pool), not a standalone profile.
Merge its keys into the corresponding profile sections. Replace `local` and
`local-large` with your model **registration names**, not upstream IDs. Put
the alternatives in the same ordinary pool to rank them against each other.
The example below defines just two custom categories:

```yaml
classification:
  categories:
    programming: {description: Write or debug software}
    general: {description: Other tasks}
rules:
  category:
    - when: 'text startsWith "[code]"'
      then: programming
  route:
    - when: '!component && category == "programming" && label == "complex"'
      then: {workflow: review}
    - when: 'category == "programming"'
      then: {prefer: [local-large, local]}
```

1. Normally the workload decision runs first. A matching role route avoids
  the workload model call. For [Agent worker pools](planning.md#agent-worker-pools),
  the category decision runs before any workload model call. An enrolled
  category selects its pool directly; only an unmapped task needs the
  fallback workload route.
2. The first matching `rules.category` supplies a category without another
  model call. Otherwise, when categories are enabled, the local classifier
  makes a separate decision for each eligible request or fresh component.
   It uses the latest user task or component assignment, not a tool result.
   Customize its limits with `rules.classify` and `pass == "category"`.
   The normal NPU stream checks apply. An invalid or unlisted category fails
   classification (HTTP 502); it never becomes a worker name.
3. The first matching `rules.route` can supply `workflow`, `prefer`, or both.
   Matching stops at that entry. With no match the existing workflow and
   scheduling policies apply. Without categories, `category` is empty and
   rules can still match the workload or role without an extra classifier call.
4. A workflow override applies only to an eligible fresh request reaching
  classification with an enabled planner. It cannot override direct-only requests or recursively
   plan components. New components are classified independently. A resumed
   plan retains its original category and workflow; pinned workers stay pinned.
5. Within each matching ordinary pool, the first eligible available model in
   `prefer` wins before affinity, member priority, round-robin or fastest.
   If none qualify, the pool's normal strategy runs. A preference is **not an
   allowlist**. Pool priority, remote permissions, API and capability checks,
   schedules, cooldowns, capacity and token budgets still apply. Preferences
   do not select the classifier, coordinator, compactor or exceptional worker.

Category names use the same spelling rules as workload labels. Give each
enabled category a `description` and optional `examples` (task strings).
`disabled: true` removes a category from the schema. The optional
`classification.category_prompt` replaces the embedded prompt; `{categories}`
expands to the enabled names and descriptions in name order. With a fully
custom prompt, specify the choices and the single `category` JSON field.

Use `cli --show-route` or inspect `X-LLMGW-Category` alongside
`X-LLMGW-Workload` and `X-LLMGW-Workflow`. For example, the sample routes a
standard research request to `parallel` and a translation to `direct`.

## Routing rules

The top-level `rules` object uses one ordered decision table per stage. See
[the bundled policy](../internal/gateway/rules.yaml) for the complete editable
defaults. Omit a stage to inherit it. Providing a list replaces that stage,
not the other stages. `[]` disables an optional stage. `queue` and `classify`
require a final unconditional action so every request has limits.

The first matching `when` wins. Omit `when` on the last entry for a default.
Conditions are [Expr](https://expr-lang.org/docs/language-definition) boolean
expressions compiled when loading the profile. Use comparisons, `&&`, `||`,
`in`, and `matches` with Go regular expressions. Built-in functions are
disabled. Request text is data, never evaluated as an expression.

For example, this policy waits less for Responses, promotes only on a new
user marker or four identical tool rounds, and disables capacity overflow:

```yaml
rules:
  queue:
    - when: api == "responses"
      then: {max_waiters: 2, timeout: 3s}
    - then: {max_waiters: 8, timeout: 15s, initial_backoff: 100ms, max_backoff: 2s, backoff_factor: 2}
  escalation:
    - when: first_word == "[review]"
      then: {promote: manual_review}
    - when: tool_repeats >= 4
      then: {promote: tool_stall}
  overflow: []
```

Every stage sees `api` (`chat/completions` or `responses`), `vision`, and
the requested `effort`. The stages have these additional inputs and actions:

| Stage | Additional facts | `then` |
|---|---|---|
| `queue` | None | `max_waiters` (zero disables waiting), `timeout`, and optional `wait_inactive`, `initial_backoff`, `max_backoff` and `backoff_factor`. |
| `classify` | `classifier` (registry name), `mode` (`history`, `delta`, `replay`), `pass` (`primary`, `retry`, `category`, `judge`) | `timeout`, `sample_runes`, `sample_separator`, `temperature`, `max_tokens`, `max_response_bytes`, optional `effort_order` for local retries, and optional `watch_npu` and `npu_retries` for managed classifiers. |
| `category` | Workload `label` (possibly empty before Agent category selection), sampled user or assignment `text`, `tools` (tools or functions offered), `component` (delegated task), `role` (empty if unnamed) | An enabled category. A final unconditional override makes category selection rules-only. |
| `route` | Same as `category`, plus `category`; `label` is the selected pool name for category-bound tasks | `workflow` (a named listener pipeline or `direct`, `delegate`, `parallel`, `review`) and/or `prefer` (ordered ordinary model registrations). |
| `specialty` | Routing facts below | A specialty name. Under `specialization`, prefer exceptional members listing that name. |
| `escalation` | Routing facts below | `{promote: reason}` or `{skip: true}`. Optional `deduplicate_by: answer` identifies repeats by the prior answer instead of the task. An optional `judge` requires a second local decision. |
| `promoted_label` | Routing facts below | An enabled classification to report after successful promotion. No match keeps the original classification. |
| `overflow` | `label`, `busy`, `unsupported`, `quota_exhausted` | `true` permits overflow for an eligible label. `false` or no match denies it. |
| `response_loop` | `label`, `endpoint` (registry name), `model` (provider ID) | `min_repeats`, `min_runes`, `similarity`, `retry_window`. No match disables inspection. |

### Waiting for capacity

Each classifier, planner or worker reservation has its own wait budget,
including a component resuming after a client tool call. The gateway checks
immediately, then waits 100 ms, 200 ms, 400 ms and so on by default, up to
2 seconds between checks. A shared model release can wake a waiter sooner.
In ordinary pools, if the first waiter cannot use the freed slot, the next
waiter gets a chance immediately. For example, a queued Responses request
does not keep a Chat-only worker idle when a Chat request is waiting.
The last wait is shortened to fit the original deadline (15 seconds by
default). Set `backoff_factor: 1` for fixed intervals. The request deadline
and client cancellation take precedence.

By default, a pool with no matching worker open under its schedule or
cooldown returns `pool_inactive` immediately. Set `wait_inactive: true` in
the matching queue action to wait for a slot to reopen. For example, to
allow one full 15-minute cooldown plus time for generation, merge these
settings into the existing profile:

```yaml
runtime:
  request_timeout: 30m
rules:
  queue:
    - then:
        max_waiters: 8
        timeout: 16m
        wait_inactive: true
```

This rule applies to all reservations, including the planner. A waiting
request appears in `queued` and holds no worker slot. When a tool continuation
leaves the queue, it reserves both capacity and any model-level allowance
before preparing the request. If only one allowance reopens, other requests
sharing that model must wait for another allowance or reach their own deadline.
A schedule closure
longer than the wait budget still times out. An unsupported request never
enters the queue. The client must keep the connection open; the gateway
does not run the request in the background after a disconnect.

Only the reservation is retried while waiting. Waiting does not repeat
classification, completed components, tool execution or a provider request.
If capacity recovery is unavailable, the gateway returns `gateway_busy`
with HTTP `503` by default, `Retry-After`, and a JSON error containing
`pool`, `reason`, `retryable: true` and `retry_after_seconds`. The retry
delay is a hint, not a reservation. Check the indicated pool in `status`:

- `queue_timeout`: no eligible slot became available before the configured
  wait expired. The message includes the timeout.
- `queue_full`: all waiting positions are taken (eight per pool by default).
  Increasing the timeout does not create more waiting positions.
- `queue_disabled`: `max_waiters: 0` rejects busy requests immediately.
- `pool_inactive`: matching workers are outside their schedules or cooling
  down and waiting is disabled for inactive pools. The schedule and cooldown
  are also checked on model sends, even after a successful reservation.

### Promotion conditions

Routing facts include `label`, `last_role`, `first_turn`, `text` (the latest
user task sampled with the judge's limit), and `runes` (its sampled length).
`first_word` is the complete first word of the final user message, empty on a
tool follow-up. `tool_repeats` counts consecutive identical, paired tool
calls and outputs. `answer_repeats` counts identical trailing assistant
answers before a new user turn, `answer_runes` is their trimmed length,
and `same_request` compares the new and previous user message contents.

A `judge` supplies a `prompt`, distinct `ordinary` and `specialist` decision
names, and ordered `examples` with `task` and `solver`. These names are
decisions, not model IDs. A rule with a judge promotes only on an affirmative
specialist decision by a dedicated local classifier.
`skip` stops proactive promotion; overflow is a separate decision. No rule
can override pool membership, remote opt-in, Chat-only specialist routing,
capacity, schedules, cooldowns, repeat protection or token budgets. No rule
changes which provider errors trigger a retry. Approve pending rule changes in `serve`.

## Classifier input

By default the local classifier gets at most 2,000 characters of conversation text,
keeping both ends of long samples. Each `rules.classify` action can set
`sample_separator` (default `"\n...\n"`, included in `sample_runes` with at
least one character left on each side) and `temperature` (0 through 2, default
0). `classification.media_placeholder` and `classification.tool_placeholder`
set classifier text for media without accompanying text and empty tool results.
They do not replace the user's instructions or modify the generation body.
The route log shows `classify_input`:

- `history`: No previously classified request matches the start of this
  conversation. Sample user, assistant and tool-result text together.
- `delta`: A prefix matches. Classify only user messages and tool results
  added after the longest matching request. Skip the previous model's replies.
  A new tool result can change the workload and thus affect overflow eligibility.
- `replay`: The normalized input matches a previous request exactly. Classify
  the same slice again, without reusing an old label or an earlier reservation.

For example, after classifying a design task, a tool continuation can send
just `tool: tests passed` to the classifier. A subsequent user turn saying
`thanks` is classified on its own. The answering worker always receives the
original history. Vision checks, stall detection and provider token limits
still use that history. Tool results cannot set the user-only `[rescue]` marker.

Chat and Responses are matched separately, by normalized text and role at
message boundaries. For VS Code user messages ending
in `<userRequest>...</userRequest>` or `<user_query>...</user_query>`, only
the enclosed request is used. Copilot Chat also sends turns starting with a
`<current_datetime>` timestamp. For those turns the gateway omits the timestamp
and any trailing `<tagged_files>` block from the classification text.
When automatic classification can select
`agent`, the classifier uses the latest user turn rather than sampling
earlier workspace messages along with it. This does not change the history
sent to the selected workflow or the handling of tool continuations.
System and developer messages, image bytes, tool definitions and call arguments
are excluded from the classifier sample. Without authentication all clients
share one history. With listener keys the gateway separates histories, loop
retries and escalation deduplication by authenticated identity, not client-supplied
user fields. It remembers fingerprints and slice offsets, not contents, for up
to 512 classified inputs per identity and 128 recently active identities by default.
Restarting, eviction or a changed prefix can cause a new `history` sample.

### Key affinity

In ordinary pools using the default `priority` strategy, authenticated requests prefer the physical
worker that last handled the matching prefix for that user, then the user's
most recent worker, then unused or least recently used workers. This preference
can choose an enabled LAN worker ahead of a higher-priority local worker. Ties
use the pool strategy. Membership, pool order, API and capability checks,
remote policy, schedules, cooldowns, capacity and specialist rules still apply.
Busy workers are skipped. This is a best-effort hint across pool changes, not
reserved GPU memory: the full history is sent and the provider decides whether
its KV cache can be reused. The gateway does not partition provider memory.

## Classifier pool

At least one enabled `classification` endpoint and one answering endpoint are
required. Register another model and reference it in the `members` list of
the `classification` pool. Classifiers must be local, dedicated to
classification and support `chat/completions`. A shared template can also
advertise `responses`, vision and supported reasoning levels. The pool uses
fixed text-only Chat requests regardless of those capabilities or the client
API. Configure classification limits in the classifier rules, not with model
generation controls.

Classifiers use the same priority, utilization and tie rotation as normal
workers, but rotate independently. One slot covers the initial classification
and any second judgment, then releases before answer generation. By default when every
open classifier is busy, up to eight requests wait in arrival order for up
to 15 seconds each. A disconnect removes the request from the queue. A full
queue, an expired wait, or all classifiers being closed or on cooldown returns
`gateway_busy` with `Retry-After: 1` by default. Contention never triggers a classification retry
or sends the task to an answering worker. Route logs show `classifier="name"`.
`--classifier-url` and `--classifier-model` update a single configured
classifier. With multiple classifiers, use `--model` to update one by name.

### NPU retries and local fallback

[Managed NPU classifiers](npu.md#managed-classifier) stream their decisions internally by default. As soon
as a fragment cannot form a single JSON `workload` decision with an enabled
label, the gateway cancels that generation. Prose, reasoning, tool calls,
extra fields, incomplete decisions and oversized output are rejected. The
same checks apply to a complete JSON reply if the runtime ignores streaming.
An HTTP 200 response can also contain an SSE `event: error` or a JSON
`error` object. These generation failures share the invalid-output retry
budget, including when classifying a delegated component. A successful
retry or local fallback continues that component without restarting the plan.

The gateway retries the same sample on the same NPU **twice** by default
(three attempts total). All attempts share the classification slot and the
pass's `timeout`. Each has its own `max_tokens` and `max_response_bytes`
limits, including SSE framing in the byte limit. `runtime.event_bytes` also
limits individual events. Each attempt counts as a model call. Logs show
`retry=npu` and the failed attempt number without the model's output.

Override `watch_npu: true` and `npu_retries: 2` in the matching
`rules.classify` action's `then` block. Set `npu_retries: 0` to go straight
to local fallback on a bad decision, or `watch_npu: false` to restore the
non-streaming behavior. Omitted settings inherit the defaults, including
in existing custom rules. The optional `judge` pass checks its configured
`solver` names instead. Exhausted judgments never authorize a specialist.

After the configured NPU retries are exhausted, the gateway releases the classifier and
retries classification **once** on the first available local Chat worker
in `classification.retry_pool` (default
`standard`). It sends the same input with the retry sample limit
and decision schema, not the original request. Normal priority, capacity,
cooldowns and schedules apply. A context-limit rejection or
`finish_reason: "length"` goes directly to this local fallback without
NPU retries, including context errors reported inside a stream. The
dedicated classifier defaults to 64 tokens.

The default retry allows up to 512 tokens for reasoning and the JSON decision, subject
to the worker's output and context limits. For this call only, the gateway
uses the first level advertised in `reasoning_efforts` from this preference
list: `none`, `off`, `minimal`, `low`. Otherwise the worker keeps its normal
settings. The worker is released before answer routing. The answer retains its
own reasoning and token settings. Only dedicated classifiers can give the
optional specialist judgment.

The retry never uses remote or exceptional workers. No matching local worker
returns 503 without retry advice; busy or closed workers return `gateway_busy`
with `Retry-After: 1` by default. A failed
retry returns 502. Logs show `retry=local_standard` and a reason without the
prompt or provider response. Generic non-200 HTTP errors, transport failures, timeouts,
caller cancellations and valid but inaccurate labels do not trigger retries.
Malformed JSON from an unmonitored classifier still fails without retrying.

For `qwen2.5:0.5b`, check the classifier's accuracy after changing Ollama's
KV cache precision. In local testing `q4_0` caused incorrect labels even for
short inputs; `q8_0` passed the same calibration. `OLLAMA_KV_CACHE_TYPE`
affects all models on that Ollama server, including large-context workers.

## Provider quota failover

An upstream HTTP `402` or recognized [billing error](clients.md#provider-credits)
puts that model registration on cooldown across all its pools. A plain `429`
does not. The gateway tries a compatible member of the same pool first, then
other eligible ordinary pools. It uses the pool's normal selection strategy
and the replacement model's input and output limits. A failed
registration is not tried twice for the same operation, even if the cooldown
expires. Unrelated registrations, including others at the same provider, stay
eligible. The configured duration applies to subsequent requests too.

Once ordinary candidates are exhausted, eligible Chat routes can use the
[exceptional pool](#exceptional-pool). The default `rules.overflow` condition
is `busy || unsupported || quota_exhausted`. An explicit rule list replaces
that default. For example, to allow only quota overflow and cool a failed
registration for 30 minutes:

```yaml
runtime:
  quota_cooldown: 30m
rules:
  overflow:
    - when: quota_exhausted
      then: true
```

The exceptional pool must still accept the workload label. Agent category
routes use their mapped pool name as the label. Fixed `pool` or `pool_from`
stages, the planner and classifiers fail over within their own pools only.
If an optional escalation judge runs out of alternatives, the ordinary route
remains available. Context editors retry only the unfinished round within the
configured compaction pools, subject to the same edit and request limits.
`rules.overflow: []` disables automatic exceptional fallback, not retries
inside the ordinary pools. Existing locality, capability, schedule, request
allowance and task repeat protections still apply.

## Exceptional pool

Models in the `exceptional` pool must support `chat/completions` but may
also advertise `responses`. Direct exceptional requests use Chat only.
This does not restrict a separate planner membership. The pool's
`classifications` list controls eligibility for automatic overflow (default
`["complex"]`, `[]` disables overflow). Adding a label to this list does not
enable first-turn promotion for it.

The bundled first-turn rule considers `complex` and `agent-complex` only.
The request must match both evidence checks and the local judge must choose
`specialist`. A retry after a detected response loop, three identical tool
rounds, an explicit `[rescue]` or a retry after three identical long answers
can request a specialist without the judge. `rules.overflow: []` prevents a
busy, unsupported or quota-exhausted pool from triggering overflow but keeps
these recoveries.
On promotion, `simple`, `standard`, `agent-simple` and `agent-standard` report
`complex` when that label is enabled. Omit `rules.escalation` and
`rules.promoted_label` to inherit these defaults.

Do not also attach these models to ordinary pools. By default, members share
one 15-minute cooldown across
[rescues, stalls, exceptional first turns and overflow](../examples/qwen4/README.md#optional-rare-escalation).
Repeat protection always spans the whole exceptional pool.
Ordinary overflow tries all eligible normal pools first regardless of the
specialists' priorities. A promotion reverses that order. Other upstream
errors do not trigger quota failover.

The optional [input compaction fallback](planning.md#specialist-summaries)
has its own `planner.compaction.specialist_escalation` settings. `enabled`
authorizes **internal editing only**, independently of `rules.escalation`
and overflow classifications. `pools` defaults to `[exceptional]`; a custom
order replaces that list. Separate source and destination filters apply
before reservation. The first eligible pool uses its own member strategy,
subject to Chat support, remote opt-in, locality, schedule, shared capacity,
cooldown and per-key task repeat protection across all destinations.
Each round consumes the
usual allowance, even if the specialist's own budget check fails. The gateway
reserves one specialist and rechecks its schedule and allowance before each
additional round. Multiple edits in one reply cost one round. It never queues
for a busy or inactive specialist while holding the original worker. The
specialist never takes over the original generation.

| Strategy | Selection among available, compatible specialists |
|---|---|
| `priority` (default) | Lowest numeric priority, then normal locality, load and tie rotation. |
| `round-robin` | Rotate by endpoint order, skipping unavailable workers regardless of priority. |
| `specialization` | Prefer a matching `specialties` entry, then use priority for ties or no match. |

For example, set `"specialties": ["debugging", "refactoring"]` on an
exceptional endpoint. The bundled policy uses English keyword rules on the latest
user task, checking `debugging`, `refactoring`, `math`, then `architecture`.
It cannot trigger escalation by itself. Vision and reasoning requirements,
remote opt-in, disabled state, capacity, credentials and token budgets still apply.

Legacy profiles with a top-level `classifier`, `escalation.cooldown_minutes`
or a single endpoint's `escalation_cooldown_minutes` are converted in memory
when loaded. `setup` writes the new form. Do not mix old and new forms of
the same setting.
