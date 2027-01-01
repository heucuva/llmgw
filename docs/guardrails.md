# Tool and generation guardrails

[Home](../README.md) | [Tool limits](#guard-repeated-reads-and-searches) | [Cached reads](#delegated-file-reads) | [Reasoning](#watch-reasoning-progress) | [Answer loops](#stop-a-looping-answer)

The gateway checks model output. **Only the client can approve and run
tools.** llmgw does not open workspace paths or run shell commands.

| Policy | Default | What happens when it triggers |
| --- | --- | --- |
| `read_loop` | Enabled | Repeated or excessive client tool requests are withheld. |
| `reasoning_watchdog.models` | Empty (off) | Selected ordinary workers can be monitored for stalled reasoning. |
| `rules.response_loop` | Off | Matching Chat workers can be checked for repeating output. |

Both generation monitors buffer responses before sending them to the client.
They can increase time to first output. Retrying a generation can incur
additional charges. Check [status and logs](operations.md) when tuning them.

## Guard repeated reads and searches

The default guard checks client function calls in Chat Completions and
Responses, including streams. By default it blocks the **third consecutive
identical read or search** or the **41st read or search** in a rolling
five-minute window. A different admitted read or search breaks the streak
for `max_identical` without resetting `max_reads`. For example, `A, B, A, C, A`
is allowed and counts as five calls, while `A, A, A` blocks the third call.

Only calls admitted for the client count. A merged read counts once. Blocked
requests, cache hits and gateway-local `llmgw_search` and `llmgw_read` calls
neither consume the client's read allowance nor change the streak or paging
sequence.

`read_ttl` sets the window for `max_reads`, `max_identical` and each worker's
`max_sequential`. Use a positive whole number of seconds, such as `30s` or
`2m`. Reads are grouped by wall-clock second. With `read_ttl: 3s`, all reads
in the `12:00:00` bucket stop counting at `12:00:03`, while those in
`12:00:01` still count. New calls do not extend earlier buckets. A new user
prompt or apparent edit success resets the read counts immediately.

`read_ttl` is independent of `cache_ttl`, which controls file reuse. It does
not replenish edit, command, background launch or correction allowances.

### Edits and commands

By default, a repeated edit or terminal command is
blocked on the second request. The gateway also rejects an unchanged text
replacement, a list of entirely unchanged replacements or an update patch
whose additions exactly reproduce the removed lines at each location. It
allows different changes to the same file. IDs and explanations do not count
as changes. A different working directory or environment matters for command
identity; changing a timeout or switching between sync and async does not.

A matching, nonempty edit result resets read and command counts unless it
reports failure or no change (for example, `+0 -0`, `changed: false` or
`isError: true`). A successful edit therefore lets tests run again. It does
not reset edit history or the background launch budget. The gateway can only
use the result the client sends, not a diff displayed just in the editor.

`max_background_starts` allows **one explicit background launch per user
turn** by default, shared across workers. It covers `mode: async` and the
legacy `isBackground: true` flag. This counts launches, not running jobs.
LLMGW cannot see terminal exits, stop existing jobs or count a foreground
command that the client later moves to the background. Set the limit to `0`
to block explicit background starts or `-1` to remove the launch limit.

### Native reads and merging

For file reads, the gateway looks for an advertised function in `read_tools`
with a compatible `filePath`, `startLine`, `endLine` schema (1-based inclusive
lines). It directs the planner and workers to search for a symbol first and
request a focused range. If both tools are declared, a simple foreground
PowerShell call such as `Get-Content 'D:\src\file.cpp' | Select-Object -Skip
3094 -First 75` becomes a native read of lines **3095 through 3169**. Quoted
absolute paths, including UNC paths, are supported. There is no conversion
for forced tool choices, missing or incompatible readers, shell expressions,
wildcards, compound commands or background execution.

Within one batch, consecutive reads from the same caller for adjacent or
overlapping ranges of the same file become one native call, up to
`max_merge_lines`. No gaps are filled and no extra lines are fetched. The
original worker receives the combined text once, with references for the
other call IDs. Batches never combine results between components. The bound
also limits conversion of individual shell reads, not explicit native reads.

### Delegated file reads

Within one authenticated plan, the coordinator and delegated workers can reuse
text previously returned by the client. For example, after the client returns
lines 3095-3169 to a worker, the coordinator can get lines 3100-3110 under
its own tool-call ID. Only misses go through the client read guard, including
in a mixed batch. A local
hit can trigger another model generation, but it does not count toward total
or identical reads, change the paging sequence, or spend a correction. Cached
ranges remain available even after the client read budget is exhausted.
Direct routing does not use this plan-local cache.

The gateway indexes only matched, client-executed reads using a compatible
declared reader, an absolute path and at most `max_merge_lines` lines. A
cuckoo filter quickly excludes absent paths. A possible match must also pass
an exact, case-sensitive path and reader check, and one fresh range must cover
every requested line. No paths are resolved on the gateway. Only plain text
or one text block with the requested line count qualifies. Empty results,
binary data containing NULs, recognized errors and truncation notices are
excluded. An exact hit preserves the original tool result. A smaller slice
preserves the line endings. There is no read-ahead.

The index references the [encrypted working documents](planning.md#encrypted-working-documents)
and shares their quota. A persistent outstanding tool handoff can therefore
survive a restart; the in-memory filter is rebuilt as needed. The gateway
never reuses this index across API keys, independent plans or new user turns.
Edits, unconverted shell commands and other potentially mutating tools bypass
and clear it for the whole batch. A failed read invalidates that file.
**External edits are invisible to the gateway.** `cache_ttl` limits age from
the original request, including downtime; hits never extend it. `cache_ranges`
limits the number of ranges retained in least-recently-used order. Set it to
`0` to disable reuse without disabling conversion or merging. These settings
control reuse, not retention of the original encrypted transcript.

Across turns, the third consecutive small forward page of the same file is
blocked by default, even when switching between native and recognized shell
reads. Each worker tracks its own sequence. A search, different file, disjoint
range or larger focused read breaks the sequence. The planner can correct the
worker without another client round trip, subject to `max_corrections`.

### Workflow read limits

Each named listener workflow can override the top-level `read_loop` limits.
For example, this direct workflow allows ten consecutive identical searches
and inherits the fleet's total read limit:

```yaml
workflows:
  research:
    read_loop:
      max_identical: 10
      read_ttl: 5m
    steps:
      - {name: answer, type: direct, workload: simple}
```

Add `read_loop` beside `steps` when editing an existing definition. The
available overrides are `max_identical`, `max_reads`, `read_ttl`,
`max_sequential`, `page_lines` and `max_corrections`. Omitted fields inherit
the fleet settings. Tool lists, cache settings, messages, edit and command
limits, and the enable switch remain fleet-wide.

Each new planned run starts with fresh read counts, even if the client
includes earlier tool calls. The coordinator and each delegated worker track
separate identical-read streaks and paging sequences. If two workers each
search for `A` once, each has a streak of one, not two. A different search by
one worker does not interrupt another's streak. All admitted reads still
count toward the run's shared `max_reads`. Returning tool results resumes
the same run. A successful edit clears the read counts for all its workers.

### Read policy settings

Optional top-level settings (shown with defaults):

```yaml
read_loop:
  enabled: true
  max_identical: 2
  max_reads: 40
  read_ttl: 5m
  max_corrections: 1
  max_identical_edits: 1
  max_identical_commands: 1
  max_background_starts: 1
  action_history: 256
  prefer_native: true
  cache_ranges: 64
  cache_ttl: 5m
  cache_view: preview
  max_merge_lines: 400
  max_sequential: 2
  page_lines: 100
  read_tools: [read_file, grep_search, file_search, read, grep, glob]
  shell_tools: [run_in_terminal, powershell, shell_command, exec_command, terminal, shell, execute_command]
  edit_tools: [apply_patch, replace_string_in_file, multi_replace_string_in_file, create_file, edit, write]
```

Tool names are case-insensitive. JSON key order, formatting and call IDs do
not affect identity. Array order, file ranges and search strings do. A new
user turn resets all counters. `action_history` bounds the number of recent
admitted fingerprints kept separately for edits and commands. It must be at
least as large as each identical-action limit. Set `max_identical_edits: 0`
to disable duplicate and unchanged edit checks, or `max_identical_commands: 0`
to disable duplicate command checks. The background limit is independent.

- **Planner enabled:** the encrypted handoff preserves each caller's streak
  and the run's total with their original timestamps,
  so time spent waiting for tool results counts toward expiry. A blocked call gets a local tool result
  telling the requesting model why it did not run. Only allowed calls reach the
  client. A local lookup or cache hit gives the model a result to use even
  when another call was blocked. Queued calls are screened before stopping.
  If a whole batch is blocked, `max_corrections` bounds extra rounds
  before returning a normal stop reply, even in until-complete mode. A round
  can involve multiple model calls and incur charges. Set `max_corrections: 0`
  to stop immediately on a fully blocked batch.
- **Direct routing:** send the conversation's tool calls and results on each
  request. The gateway matches replayed tool batches to their issuing workflow
  and time using bounded, in-memory history per listener key and API. Only
  the uninterrupted tail of batches from the current workflow counts. A
  workflow switch or new user prompt starts fresh. A named direct workflow
  cannot claim unknown batches, including after a restart or eviction. On
  unnamed routes, unknown batches are timed from first observation or the
  next known batch, whichever is earlier. Omitted history cannot be
  counted. The gateway includes a reminder when a limit is reached and screens
  the reply without an extra generation. A fully blocked batch returns a normal
  stop reply. Only requests declaring a monitored function are inspected.
  `runtime.reply_bytes` bounds JSON and buffered tool events.

`setup --read-loop JSON` updates the policy. `prefer_native: false` disables
reader guidance, conversion, merging and reuse. `max_sequential: 0` disables only
the paging limit; `page_lines` is the largest range considered a small page.
Use `setup --explicit-defaults` to see `file_guidance` (`{reader}`, `{lines}`),
`page_message`, `repeat_message` and `total_message` (`{limit}`), `guidance`,
`stop_reply` (`{rule}`, `{limit}` and `{matches}`), `edit_notice`, `command_notice`, `background_notice` and
`action_stop_reply`. `cache_reject` matches read errors and truncation text;
`edit_failure` matches unsuccessful edit diagnostics. Both are configurable
Go regular expressions and must not match empty input. Apply changes with a
[graceful reload](operations.md#reloading-profiles).
Set `read_loop.enabled: false` to disable the whole policy. Nonzero counters in
request logs show `reads_native` (shell requests converted), `reads_merged`
(redundant calls folded into another read), `reads_cached` (local hits),
`reads_missed` (eligible reads sent to the client), `reads_denied`,
`edits_denied` and `commands_denied`, without file names, arguments or contents.
When the last denial was a read or search, `read_limit` records the rule and
threshold, for example `read_limit=max_sequential:2`.

For `max_identical`, the default stop reply includes `{matches}`: the tool
used for comparison, the line range when recognized, the rolling window and
the UTC seconds llmgw counted for the current streak. Recognized PowerShell reads can
count as `read_file`. A suffix such as `(x2)` means two calls counted in one
second. Only the first four matching seconds are shown, with a note if
there are more. These are accounting times, not confirmation of client
execution; replayed history can have estimated times as described above.
Paths, search text and file contents are omitted. In a custom `stop_reply`,
put `{matches}` immediately after a sentence. It includes a leading space
for `max_identical` and is empty for the other limits.

## Watch reasoning progress

The optional reasoning watchdog runs locally, without another model call for
scoring. List ordinary **model registration names** to enable it. An empty list
(the default) leaves existing behavior unchanged. Planner, classifier and
exceptional reservations are never monitored, even for shared registrations.
Replace the example names with those in your profile. Start with
`observe_only: true` to inspect scores without enabling new interventions.

```yaml
reasoning_watchdog:
  models: [local, qwen-lan, qwen-lan-122]
  observe_only: false
  max_attempts: 2
  window_words: 48
  history_windows: 6
  sustained_windows: 2
  warn_score: 0.5
  stop_score: 0.7
  revision_words: [wait, actually, instead, reconsider, alternatively]
  weights:
    repetition: 0.45
    low_novelty: 0.35
    cycling: 0.2
    revision: 0.12
    budget: 0.08
```

Use `setup --reasoning-watchdog JSON` to update the policy. `setup
--explicit-defaults` also shows the configurable `rescue_message` sent to the
planner with a failed component. Changing the policy on a running build that
supports it uses the normal drain-and-reload flow.

The gateway requests upstream streaming and inspects exposed Chat `reasoning`
or `reasoning_content`, a leading `<think>...</think>` block, or Responses
reasoning text and summary deltas. It cannot inspect hidden or encrypted
reasoning. A provider returning JSON instead can only be checked after generation.
For monitored requests **client output is buffered**, including tool fragments.
Clients asking for a stream receive the successful stream after inspection;
JSON clients receive a complete reply. `runtime.reply_bytes` bounds the whole
upstream response and `runtime.event_bytes` bounds individual events. Invalid,
truncated or oversized streams do not trigger a second inference.

After the first window, the detector compares hashed words and adjacent word
pairs with recent windows. It scores the best pair overlap, fraction of familiar
words, extra overlap with an older window versus the previous one, presence of a
revision word, and reasoning words relative to the effective output token cap
(a rough pressure signal, not a token count). Scores are capped at one. This
detects lexical cycles, not factual correctness or arbitrary paraphrases.
Revision words and budget pressure alone cannot cause a stop. `weights` is a
complete set when supplied; a zero weight disables that signal. A window below
`stop_score` resets the consecutive-window count. The existing `response_loop`
rule can also independently identify strong repetition in reasoning and trigger
the same recovery immediately. `observe_only: true` reports scores without new
interventions; existing response and read guards still apply.

On a stall the gateway discards that attempt and releases its reservation. It
prefers another eligible monitored registration **in the same pool**, otherwise
the original if eligible. It keeps the classification, rechecks capacity,
schedules and model budgets, and never promotes this retry to the exceptional
pool. A retry is another generation and can incur charges. Both detectors share
`reasoning_watchdog.max_attempts`, even across client tool handoffs. By default
the second stall ends recovery (`max_attempts: 1` disables retries). A direct
call returns HTTP 422 with the final detector's code (`reasoning_stalled` or
`response_loop`). For delegated work, the planner gets a
failed tool result, retains successful siblings, and can answer or revise the
plan. No discarded
answer, tool call or reasoning text is sent to the planner or client.

`status`, `/status` and the web dashboard show per-model reasoning warnings and
stops. `reasoning_warnings` counts generations reaching the warning threshold,
including stops; `reasoning_stops` counts interrupted generations. Logs report
scores, word counts and recovery decisions, never the reasoning text.

## Stop a looping answer

`response_loop` is opt-in for ordinary Chat workers. Merge the stage into
your existing `rules` mapping. This example monitors three registrations:

```yaml
rules:
  response_loop:
    - when: endpoint in ["local", "qwen-lan", "qwen-lan-122"]
      then:
        min_repeats: 3
        min_runes: 144
        similarity: 0.85
        retry_window: 20m
```

The bundled `escalation` stage promotes a subsequent client retry when the `response_loop`
fact is true. If you replaced that stage, insert this entry at the beginning
of your existing `escalation` list:

```yaml
- when: response_loop
  then: {promote: response_loop}
```

LLMGW inspects the first choice's text, reasoning and tool arguments
separately. Exact loops must cover at least `min_runes` normalized characters
and repeat at least `min_repeats` times (minimum 2). Set `period_runes`
(default 2048, at least `min_runes`) and `stride` (16) to tune the search.
`max_tools` (16) and `tool_bytes` (8192) bound tracked calls. For sentences of
at least `min_words` (8) without numbers, `similarity` (above 0 through 1) sets the minimum word overlap
between consecutive sentences. This catches small wording changes, not
arbitrary paraphrases. Repeated complete function calls with the same name
and arguments count even if short or assigned new IDs. For monitored reads,
the [read guard](#guard-repeated-reads-and-searches) handles complete call
duplicates instead. Raise the thresholds
for intentionally repetitive output, or set `response_loop: []` to disable.

Matching Chat replies are buffered before delivery, even if the reasoning
watchdog's `models` list is empty. `runtime.reply_bytes` bounds each attempt and
`runtime.event_bytes` bounds each SSE event. On a loop the gateway discards the
entire attempt, including tool fragments. It retries on another eligible worker
matching `response_loop` in the same pool, or the same worker if necessary.
No reclassification or automatic specialist promotion occurs.

On exhaustion, a delegated component returns a `response_loop` failure to the
planner with the attempt count and configurable `reasoning_watchdog.rescue_message`.
It does not set a specialist marker. A direct call, even one requesting SSE,
gets a single HTTP 422 JSON error before any stream starts. Only this exhausted
direct response loop can set a marker for a later client retry.

To request that retry, send the same `messages` array, including system messages
and tool history. Matching ignores JSON formatting
whitespace. Only a digest and deadline are retained in memory for the positive
`retry_window` (up to `runtime.loop_retries` markers). A successful specialist reservation
consumes the marker. If the specialist is busy or cooling down, the retry
returns `gateway_busy` and the marker remains valid until its deadline. Schedules,
compatibility, per-task limits and token preflight still apply. Restarting the
gateway clears pending markers. Logs show `response_loop_retry` for a worker
retry, `response_loop_rescue` for planner handoff, `stage=response_loop` for a
direct interruption and `reason=response_loop` on the bundled promotion path.
