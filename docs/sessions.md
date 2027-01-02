# Private conversations and recovery

[Home](../README.md) | [Clients](clients.md) | [Security](security.md#listener-permissions)

Sessions are optional. Create them explicitly through `/v1/sessions`.
Ordinary Chat, Responses, Messages and terminal history do not enroll a user,
and the gateway never imports planner checkpoints into a session. Existing
client history, planner caching and provider retention are separate policies.

## Enable sessions

Merge these top-level settings into a profile with [listener keys](security.md#listener-api-keys).
Use unique absolute paths in a private directory. Enabling `listener_access`
denies every unlisted scope, including for existing keys.

```yaml
assistant_vault:
  vault: 'C:\LLMGW\private\assistant.vault'
  unlock_file: 'C:\LLMGW\private\assistant.unlock'
sessions:
  idle_ttl: 30d
  quota_bytes: 16777216
listener_access:
  users:
    alice: [models:read, chat, sessions:read, sessions:write]
```

Run the local administrative command once for a **new** vault:

```powershell
.\llmgw.exe -c $pool assistant init --assistant-passphrase
```

This creates the independent vault, the configured file slot, a recovery
passphrase slot and an empty encrypted state file. Without the flag a
configured unlock file suffices. Omit `unlock_file` for passphrase-only use.
The hidden prompt requires an interactive terminal. Use `--assistant-passphrase`
on `serve` or `assistant` commands to choose the passphrase instead of a file.
`assistant rekey file|passphrase` adds or replaces a slot; `assistant remove-slot
file|passphrase` refuses to remove the last one. Back up the updated vault
after changing slots. Existing copies retain their previous unlock methods.

Configuring `assistant_vault` alone does not enable sessions. If the vault
already exists and has never held data, use `assistant init-state` after
configuring `sessions`. Never initialize missing state as a substitute for
recovery. Restart the serving process after storage configuration changes.

## Client requests

For an existing listener, [durable terminal sessions](clients.md#durable-terminal-sessions)
support `cli --session new` and `cli --session ID` without an operator profile.

Use the listener bearer key. Session routes require `sessions:read`. Mutations
also require `sessions:write`, and generating a turn additionally requires
`chat` and consumes the usual request allowance. Each user can see only their
own sessions. Turns are text-only by default. Additional native features
below require explicit policy, permission and client opt-in.

1. `POST /v1/sessions` with `{"title":"Release notes"}` or `{}` returns
   HTTP 201, a session `id`, a `revision` and a quoted `ETag` response header.
2. `POST /v1/sessions/ID/turns` with `{"id":"client-1","user":"Draft an outline"}`
   and `If-Match` set to that ETag, including quotes. A successful response
   contains `id`, `user`, `assistant` and a new ETag. Use a unique turn ID of
   1-64 characters: alphanumeric first, then alphanumeric or `_.@-`.
3. `GET /v1/sessions/ID` retrieves the transcript and current ETag. The next
   turn includes the previously committed conversation as direct Chat input.

| Request | Effect |
| --- | --- |
| `GET /v1/sessions` | List metadata, pinned first and then recently updated. |
| `POST /v1/sessions/search` | Search titles and turns with `{"query":"outline"}`. Results omit turns. |
| `PATCH /v1/sessions/ID` | Set `title`, `pinned` or `archived`. `{"reset":true}` clears turns. |
| `POST /v1/sessions/ID/fork` | Create an independent copy with `{}` or set new metadata. |
| `DELETE /v1/sessions/ID` | Delete this session from live state, not existing backups. |

Send the current `If-Match` for changes to the conversation above, including
fork. Stale writes return 412. A simultaneous turn, archived conversation or
changed input for an existing turn ID returns 409. Repeating a committed turn
ID with identical text and the same [reviewed note selection](#attach-notes-to-one-turn)
returns its saved answer without generating again.
This only deduplicates retained turns. A crash or failed commit after a
provider request can still incur cost. Read the session before retrying.

## Reviewed skills

The operator can customize [model prompts](configuration.md#model-prompts)
for generating a draft (`prompts.skill_draft`) and framing a reviewed skill
for one turn (`prompts.skill_context`). These do not activate a skill or
save its instructions in the conversation.

Optional recommendations: set `sessions.skills.suggestion_space` to a
numeric-loopback embedding space. Synchronous session chat and WebChat show
up to three suggested **names only** for users with `skills:read`,
`skills:use` and `embeddings` access to that space. The local embedder
receives the current prompt and eligible names and reviewed descriptions,
not skill bodies or resources. This can add embedding requests and latency.
The gateway rechecks visibility and revisions before returning the transient
`skill_suggestions` list. Suggestions never activate skills, appear in model
history or grant WebChat access to the native library. Omit the setting to
disable suggestions.

Use a direct native client with the [skill library](configuration.md#reviewed-skill-library)
enabled. All operations below POST JSON to `/v1/skills/ACTION`:

1. `list` with `{}` or `{"session":"ID"}` for that owned session's agent
   and project. Check `skipped` reasons. Use `preview` with `id`, `revision`
   and the same optional session to review exact instructions and resources.
2. For a single synchronous send, add `skills:[{"id":"...","revision":"..."}]`
   and `allow_skill_routing:true` to the ordinary turn. Only the request
   and answer appear in the transcript; instructions are not an extra turn.
3. For persistent selection, `auto` takes a named-agent `session`, `id`,
   `revision`, literal case-sensitive `trigger` and `allow_routing:true`.
   This authorizes routing on matching native synchronous turns, not
   detached jobs, browser requests or OpenAI calls. Changing the agent,
   permission binding or skill revision requires renewed consent. `off`
   takes `session` and `id`. `list` also returns the owner's rules.
4. `draft` with `name` and `text` creates a private candidate. Alternatively
   supply `session` and either a committed `turn` ID or a nonempty `turns`
   array of distinct IDs. A local draft starts from the selected answers in
   the order supplied. For a metered model draft, use `generate` with that
   selection and `allow_routing:true`, for example:

   ```json
   {"name":"brief","session":"SESSION_ID","turns":["outline","revision"],"allow_routing":true}
   ```

   Only the selected user/assistant pairs from that owned session are
   quoted, not intervening turns or private tool history. The encoded
   selection and the resulting draft must each fit `max_bytes`. The
   gateway checks ownership, name, current revision and available skill
   slots before inference. It rechecks the selection and destination before
   saving. Concurrent edits can prevent saving a metered result. Generated
   text is never automatically published.
5. `history` with `id` shows the owner's draft, provenance, versions and
   readers. To edit use `draft` with `id`, current `revision` and new `text`.
   To regenerate, replace `name` in the example with `id` and the current
   draft revision (or published revision if there is no draft).
   Use the **draft** revision for `publish` or `discard`; use the **published**
   revision for `share` or `revoke` with a named `recipient`. Sharing grants
   read-only access to the current version, not the draft or source turns.
6. `undo` with the current published revision and ID restores the preceding
   retained version with a new revision or removes the last version. Resolve
   outstanding drafts first. Publication and undo clear prior shares.

Draft and version data, rule bindings and shares use the same encrypted
assistant store and quota as sessions. A skill never grants tools or scopes.

## Incognito conversations

For native connections directly to the listener's numeric loopback address,
enable `sessions.incognito` with a **named ordinary model**, not a pool or
agent. For example, merge this into an existing session-enabled profile:

```yaml
sessions:
  incognito:
    model: local-text
    ttl: 10m
    max_sessions: 4
    max_turns: 12
    max_bytes: 65536
```

Grant `sessions:incognito` and, for inference, `chat`. Use an empty
`POST /v1/incognito` to create a conversation. Keep its `Location` and
quoted `ETag`. Use `GET LOCATION` to read it and `POST LOCATION/turns`
with `If-Match` and only `{"id":"first","user":"Question"}` to send.
`DELETE LOCATION/turns/first` cancels an active send. `DELETE LOCATION`
forgets the conversation. No listing, sharing, exports or background sends.

Only the **exact active key** can use it. The lifetime is absolute (at most
15 minutes), not extended on use. `max_sessions` is listener-wide. `max_bytes`
limits each serialized model request and each conversation's saved turns in
RAM. A large answer can exceed the limit after generation and is then discarded.
Disconnect cancels generation. Restart, routing replacement, key loss or
expiry discards access. The gateway bypasses the planner, classifier, cache,
tools, memory, durable transcripts and remote fallback. Normal request and
model capacity limits and aggregate usage accounting still apply. The pinned
server must be a trusted numeric-loopback Chat endpoint; **its** logging,
OS paging and the client's own records are outside this guarantee.

## Owner-only thread links

Enable `sessions.allow_thread_links` with [identity pairing](security.md#access-profiles-and-pairing).
Use a direct native connection, `sessions:link`, `identity:pair` and session
read permission; mutations also need write permission. The owner must have
confirmed the registration. Use the same body for these operations:

```json
{"registration":"inbox","thread":"release"}
```

- `PUT /v1/sessions/ID/thread` with `If-Match` binds an idle private
  conversation already pinned to the exact resolved agent and project.
  The registration supplies the account and peer. Only one conversation
  per owner can hold that registration/thread. The thread is nonblank and
  at most 256 UTF-8 bytes.
- `POST /v1/session-links/resolve` returns the owned session metadata and
  ETag, not the transcript. Resolution rechecks the registration, exact bridge
  key, confirmation, routing policy and current agent revision.
- `DELETE /v1/sessions/ID/thread` with `If-Match` removes a binding even
  after policy removal (owner read and write suffice). Unlink before rebinding.

The bridge's `/ask` stays stateless. It gains no session access. Revoking
or replacing a pairing removes its bindings. Restart or restore requires
owner confirmation again. Ordinary private history remains available by ID.
Forks, transfers and grants never carry a binding. Reset and owner recovery
clear it.

## Client-executed tool history

Set positive `sessions.tool_history_bytes` and grant `sessions:tools` in
addition to normal turn permissions. On a direct native synchronous or
immediately detached turn, supply **already executed** Chat groups:

```json
{
  "id": "lookup-1", "user": "Summarize the result",
  "allow_tool_routing": true,
  "tool_messages": [
    {"role":"assistant","tool_calls":[{"id":"a1","type":"function","function":{"name":"lookup","arguments":"{}"}}]},
    {"role":"tool","tool_call_id":"a1","content":"Release ready"}
  ]
}
```

Each assistant group must contain function calls with unique turn-style IDs,
non-reserved function names and JSON object arguments encoded as strings.
Follow with one text result per call before starting another group. Call IDs
cannot repeat across the retained conversation. No pending calls, model tool
handoffs or automatic tool execution. Retrying a completed ID requires the
same selection, consent and group contents.

`allow_tool_routing:true` includes previous groups inside the retained context
even if no new group is supplied. The byte limit covers those serialized
groups plus new ones. Omitting consent sends **no** groups. Compaction drops
whole turns from context, never half a pair. Read a private group via
`GET /v1/sessions/ID/turns/TURN/tools` with read and tools permission.
Groups are encrypted with the session and included in data backups, but not
ordinary reads, searches, forks, grants or single-session transfers. Reset
and ownership recovery clear them. Answers may quote results; review the
visible transcript before sharing it.

## Browser sessions

[WebChat](clients.md#webchat) lists, searches and reads the same private
conversations as the terminal. Create a conversation with an optional title.
An existing pinned agent still governs its session; binding changes are not
available here. Archived conversations and child tasks are read-only in the UI.

Typing edits only the current page. **Save draft** writes a [private draft](#private-drafts)
without sending. **Load saved draft** retrieves the current text and its own
revision. Sending that exact text submits the reviewed revision. Editing the
text before sending leaves the previously saved draft intact unless you save
the replacement first. A stale revision cannot overwrite a newer draft.
Refresh the conversation or explicitly load the latest draft after a conflict.

Ordinary sends are attached to the browser request. Stopping, disconnecting, signing
out or grant expiry cancels pending generation, but a provider may already
have billed for it or a reply may already have committed. Check the transcript
before sending again. The page never automatically retries a send.

### Daily operations and recovery

Enable `sessions.daily` and grant `chat:daily` plus `sessions:read`. The
[daily clients](clients.md#daily-chat) share the primary owner's history.
Use `POST /v1/daily/capabilities` with `{}` for the allowed methods, then
`POST /v1/daily/METHOD` with JSON. The primary listener requires a direct
native request; WebChat uses its current tab grant. Paired clients use
the same method names over the control socket and must hold the corresponding
device scopes as well. The ordinary WebChat login is not an admin credential.

For example, `sessions.get` takes `session`; `sessions.create` accepts
`title` and an optional `agent` with the exact `agent_revision` from
`agents.list` and an optional `project`. `sessions.fork` requires the
original `session` and `revision`. `sessions.send` takes these plus a
new `turn` and `user` text. An attachment needs `allow_file:true`,
`attachment` and `file_revision`; its contents are not copied into history.
Use fresh request IDs for mutations. The paired protocol remembers the
latest 128 mutation IDs per device and rejects repeats, including changed
payloads. This is not an unlimited exactly-once guarantee.

For **explicit** `resume:true` sends, `sessions:detach`, `sessions:live`,
detached capacity and live replay must be enabled. The turn can continue
after disconnect. WebChat keeps the turn and session IDs in the tab and
rechecks them after reload. `sessions.resume` returns bounded provisional
text only for the original key and turn. `gap:true` means some earlier
text was evicted. Use `sessions.activity` and reload committed history to
resolve uncertainty; never infer success from provisional text.

`sessions.steer` takes `session`, `revision`, `after` (active turn ID),
a new `turn`, `user` and `mode` (`steer`, `queue`, `stop_and_send` or
`fork`). Read the returned `location` to identify the destination. Paired
follow-ups retain the submitting device's restricted scopes. Revocation or
re-enrollment before dispatch holds the work for owner review; it does not
transfer the submission to the replacement registration. Review the held
item through the primary listener before confirming its current revision.

`usage.session` reports `turns`, `user_bytes`, `assistant_bytes`,
`input_tokens`, `output_tokens` and `measured_turns` for retained history.
These are not account-wide billing totals. `sessions.activity` includes
`task`, `pending`, the active turn ID if present, and authorized thread
details. `sessions.share` takes `session`, `revision` and `recipient`.
When independent review is required, a different authorized user decides
via `approvals.decide` with `approval` and `decision`. Repeat the original
share with the approved ID. Only the reviewed snapshot is shared.

**Encrypted browser draft** is separate from the server draft. Enable
`offline_drafts`, then explicitly encrypt the composer text in Dashboard.
This works from a loaded dashboard even if connectivity is interrupted.
Web Crypto uses PBKDF2-SHA256 and AES-GCM with fresh salt and IV, bound to
the signed-in key and conversation. Only ciphertext and encryption parameters
persist in local storage. Recover after reconnecting with that identity and
entering the independent passphrase. Remove the copy before rotating keys
or retiring a browser. There is no background sync or password recovery.

`interactive_widgets` separately enables reviewed worker code in an opaque
sandbox, not in the main WebChat origin. Scripts are limited to 8,192
characters and the view accepts up to 64 render messages of up to 8,192
characters each. The frame has no gateway credentials, navigation bridge or
external resources. Close, logout, expiry or a failed grant check tears it down.

## Pinned agents

`GET /v1/models/agent:review` returns the current `agent_revision` for an
[authorized agent](configuration.md#named-agents). To assign it at creation,
send `{"agent":"review","agent_revision":"REVISION"}` with the actual revision
to `POST /v1/sessions`. The stored binding contains the name and revision,
not a copy of the instructions. A fork inherits the binding unless explicitly
assigned another agent. A single-session transfer copies only text and title.

A changed profile, removed agent or lost agent access blocks new turns with
409. Authorized owners can still read the transcript. After reviewing the
intended agent, send both fields to `PATCH /v1/sessions/ID` with the current
session `If-Match`. This explicitly allows future sends to use the existing
transcript with the new agent. Rebinding changes the session ETag and
invalidates the previous Responses ID. No inference occurs during rebind.

To associate a session with an allowed project, include `"project":"release"`
alongside `agent` and `agent_revision` at creation or in a conditional patch.
Use `"project":""` with the same fields to remove the binding. Changing to
another agent on a project-bound session requires an explicit project choice
or removal. The binding alone never grants filesystem access or sends
project contents to a model.

## Workspace and preference turns

With [resident agent settings](configuration.md#resident-agent-settings),
`workspace:read` and session read access, use a native direct loopback client:

1. `GET /v1/sessions/ID/workspace` lists allowed file aliases and any pinned
   guidance digests, not host paths. `GET /v1/sessions/ID/workspace/notes`
   returns `name`, exact `text` and the SHA-256 `revision`.
2. Review each file. With normal turn permissions, send a conditional
   `POST /v1/sessions/ID/turns` using the current session `If-Match`, e.g.:

```json
{
  "id": "review-1",
  "user": "Which claims need evidence?",
  "workspace": {
    "files": [{"name": "notes", "revision": "REVIEWED_SHA256"}],
    "guidance": true
  },
  "allow_workspace_routing": true
}
```

`files` and `guidance` can be used separately. Guidance selects **all**
operator-pinned files for this project, in alias order, after manual files.
Do not select an alias twice. A changed hash rejects the turn with 412;
review manual files again or have the operator update the guidance pin.
Unavailable files, disallowed paths, invalid UTF-8, NUL bytes, suspected
credentials and excess bytes fail closed. The filter cannot detect every
secret. Keep roots and their parent directories under trusted control.

For private preferences add `"include_preferences":true` and
`"allow_note_routing":true` on a native turn. This uses existing
[attachment permissions](#attach-notes-to-one-turn), recall consent and
pause state. It selects the owner's eligible `preference` notes for this
agent and unbound preferences in ID order, subject to the configured count,
memory and preference limits. Oversize selections fail rather than being
truncated. Use this instead of `notes` or `recall`, not alongside them.

Both features are off per turn. Consent includes the configured classifier
and any eligible remote worker. Inputs are untrusted user-level data, not
operator instructions. Only the original question and answer enter history;
the answer could quote supplied data. Retry the same turn with the same
selection, or use a new ID for changes. Neither feature is available on
queued sends, child tasks, WebChat, OpenAI session requests or paired chat.

## OpenAI session turns

Set `X-LLMGW-Session: ID` **on every stateful call** to `/v1/responses` or
`/v1/chat/completions`. Use the session ID from creation, the same listener
permissions as a session turn, and model `llmgw` or the pinned alias such as
`agent:review`. Without this header there
is no local transcript lookup or write. Neither `user` nor `store` selects
an owner or creates a session.

With the OpenAI JavaScript SDK, `session` is the JSON from session creation
and `etag` is its quoted ETag header:

```js
const headers = { 'X-LLMGW-Session': session.id };
const first = await client.responses.create(
  { model: 'llmgw', input: 'Draft a short outline.' },
  { headers: { ...headers, 'If-Match': etag } }
);
const next = await client.responses.create(
  { model: 'llmgw', input: 'Expand the first point.', previous_response_id: first.id },
  { headers }
).withResponse();
const chat = await client.chat.completions.create(
  { model: 'llmgw', messages: [{ role: 'user', content: 'Summarize it.' }] },
  { headers: { ...headers, 'If-Match': next.response.headers.get('etag') } }
);
```

Send only the new user text. Chat requires the current `If-Match`. Responses
can use the latest local `previous_response_id` instead; if both are given,
both must match. An inaccessible session or unavailable response ID gives
404, a missing or stale ETag gives 412, and a busy session gives 409.
The ID survives a listener restart but cannot cross a fork, owner recovery,
conversation edit, subsequent turn, reset, deletion or expiry. After a lost
response, read the current transcript before retrying. The gateway does not
offer a separate remote response store or forward local IDs to providers.

These are direct, non-streaming text turns. Omit `store` or set it to `true`
for local storage; `false` conflicts with the session header. The gateway
requests `store: false` upstream. Provider retention policies still apply.
Responses `instructions` apply only to that request. Only a complete user
and assistant pair is persisted. Use ordinary full-history requests for
tools, streaming, attachments, or workflows.

## Private drafts

Each session has one optional encrypted draft. Saving a draft while another
turn runs neither interrupts it nor schedules a model call. Drafts have their
own revision and do not extend the conversation's idle lifetime.

1. `PUT /v1/sessions/ID/draft` with `If-None-Match: *` and
  `{"user":"Check the conclusion"}` creates a draft. A 412 means the
  precondition failed. Use `GET` on the same URL to read the current draft.
2. Replace it with `PUT` or discard it with `DELETE` using `If-Match`
  and the quoted **draft** ETag. These operations need session write access.
3. To submit explicitly, `POST /v1/sessions/ID/turns` with the current
  **conversation** ETag and `{"id":"client-3","user":"Check the conclusion","draft_revision":"REVISION"}`.
  The text and draft revision must match. A successful commit clears only
  the submitted revision. Failure or a newer draft edit leaves the draft intact.

Drafts survive restart and are included in encrypted data backups. They are
excluded from transcript reads, searches, shared snapshots and forks. Reset,
deletion, expiry and administrative ownership relinking clear the draft.

## Detached turns

By default, disconnecting cancels an unfinished send. For clients that need to
reconnect, set `sessions.max_detached` to a positive concurrency limit, and
grant the sender `sessions:detach` in addition to `chat`, `sessions:read` and
`sessions:write`. Omitted or zero capacity disables detached work.

Send `{"id":"client-2","user":"Expand the outline","detach":true}`
to the usual turns endpoint with `If-Match`. Only explicit `detach: true`
permits continued inference and potential provider charges after disconnect.
HTTP 202 includes a `Location` such as `/v1/sessions/ID/turns/client-2`.

- `GET` that location using a current owner key with read access. HTTP 202
  includes `running`, `queued` or `held` as the `state`. HTTP 200 returns
  a committed turn and current ETag. HTTP 404 means no accessible pending,
  running or saved turn. This includes failed and
  canceled sends. A missing turn does not prove a provider did not bill it.
- `DELETE` that location with owner read and write access to cancel. HTTP 204
  signals cancellation. A committed turn returns 409 and is not deleted.
- HTTP 429 on admission indicates the request allowance or detached capacity
  is exhausted, or earlier turns are waiting. A session runs one turn at
  a time. Only the [follow-up controls](#steering-and-follow-ups) below
  can add messages while it runs.

The earliest of `runtime.request_timeout`, session expiry and submitting-key
expiry bounds generation. Profile reload drains admitted work; shutdown
cancels unfinished work. The listener rechecks the original key and session
revision before committing an answer.

### Detached task receipt

`GET /v1/sessions/ID/task` with owner read access returns the latest detached
turn's `id`, `started_at`, `updated_at` and `state`. It returns 404 if there
is no accessible receipt. States are `queued`, `held`, `running`, `completed`,
`failed`, `timed_out`, `canceled` and `interrupted`. `started_at` records
admission, not necessarily provider dispatch. Use the turn URL for the answer.
The receipt holds no prompt, partial reply or provider error. Saving it
uses encrypted storage quota but does not change the conversation ETag or
extend the idle lifetime. Admission must save the receipt before dispatch.

Only the latest detached receipt is retained per session. Completed answers
remain in the transcript. Reset, deletion, expiry and ownership relinking
clear the receipt. Forking and single-session transfers exclude it. Data
backups include it: the next listener startup marks any stranded `running`
receipts `interrupted`, including after restore. An interruption does not
prove a provider did not bill the request. No work is automatically replayed.

### Queued detached turns

To let a detached send wait for a slot, merge these settings into the
[session configuration](#enable-sessions) and restart:

```yaml
sessions:
  max_detached: 2
  detached_queue:
    max_waiting: 8
    max_per_owner: 2
listener_access:
  users:
    alice: [chat, sessions:read, sessions:write, sessions:detach, sessions:queue]
```

Send this body to `POST /v1/sessions/ID/turns` with the conversation's
current `If-Match`:

```json
{"id":"outline","user":"Expand the outline","detach":true,"queue":true}
```

HTTP 202 returns `running` if a slot is free and nobody is waiting, or
`queued` otherwise. **A queued turn can incur charges after disconnect.**
The normal listener allowance applies at submission and confirmation. The
gateway checks the submitting key, owner, agent and agent allowance before
dispatch. A rate-limited agent at the front waits for its allowance. New
detached sends and child tasks cannot jump the line. Without `queue: true`
they return 429 instead of waiting. Child tasks cannot opt into this queue.

Both `queued` and `held` prompts count toward the global and per-owner
waiting limits (429 when full) and encrypted storage quota (507 when full).
Neither extends the session lifetime. Other turns and metadata edits return
409 while a prompt is pending. Editing a draft does not change the submitted
text. A successful send clears only the exact submitted draft revision.

**Review before sending again.** On restart, restore or a routing reload,
unstarted turns become `held`. If the original key has expired or been
revoked when checked for dispatch, the turn is also held. Held turns skip
the dispatch line until confirmed. Using the `Location` from the 202 response:

1. `GET LOCATION/pending` with owner read access to review `id`, `state`
   and `user`. The response has a separate quoted review `ETag`. The turn
   status URL and task receipt never expose the waiting prompt.
2. To authorize a **held** turn, `POST LOCATION/confirm` with an empty body
   and the review `ETag` in `If-Match`. Use a current key for the same owner
   with all five scopes above. A stale or missing review tag returns 412.
   HTTP 202 puts the turn at the back of the queue under the confirming key.
3. To discard the prompt instead, `DELETE LOCATION` with owner read and
   write access. The receipt becomes `canceled`. Disabling `detached_queue`
   preserves review and cancellation but prevents submission and confirmation.

Waiting text is encrypted separately from the transcript in the assistant
snapshot. It is included in backups but not searches, forks, shares or
single-session transfers. Reset, deletion, expiry and ownership relinking
remove it. Before dispatch, the gateway replaces the waiting prompt with
a `running` receipt in one transaction. An interrupted send is never retried.

### Steering and follow-ups

Set `sessions.detached_queue.max_followups` between 1 and `max_per_owner`.
Grant `sessions:steer` plus the five queue scopes above. Use a direct native
loopback connection, not WebChat, a proxy or an OpenAI session header.
During an owned **running detached turn**, send a new message to
`POST /v1/sessions/ID/followups` with the current conversation `If-Match`:

```json
{"id":"next-1","after":"outline","mode":"steer","user":"Focus on pricing"}
```

`after` must name the active turn. Select the mode in the client:

| Mode | Behavior |
| --- | --- |
| `steer` (default) | Finish the current response. Send this at the next turn boundary ahead of ordinary queued messages. Multiple steering messages keep their order. |
| `queue` | Append a normal follow-up at the back. |
| `stop_and_send` | Save the replacement before canceling the current turn. Do not commit the interrupted question or partial answer. Hold other waiting messages for review. Both requests may incur charges. |
| `fork` | Create a separate conversation from the last committed transcript and queue the new message there. The original keeps running. |

HTTP 202 gives the destination turn in `Location` (on the **new session**
for a fork). Poll that URL or follow committed-turn events. Each follow-up
is a separate detached text generation, with no inherited note, workspace or
tool selection. Use `live:true` to opt into [live text](#live-answer-attachment)
on this follow-up. Retries should use the same ID, mode, target and content.
Waiters count against both detached queue ceilings and encrypted quota.
Another session may consume an available slot while this one is busy.

`GET /v1/sessions/ID/followups` shows ordered private messages, each with
`held` and `revision`. Waiting messages are not transcript entries. They
advance after successful commits. Failure, cancellation, loss of submitting
authority, restart, restore or routing reload holds unstarted work. Review
the first held item, then `POST /v1/sessions/ID/followups/TURN/confirm`
with an empty body and that item's **quoted revision** in `If-Match`.
Confirmation authorizes only that item. To discard a waiting item, use
`DELETE /v1/sessions/ID/followups/TURN` with its quoted revision. Cancel
running turns through the ordinary turn URL. An interrupted generation is
not reinserted into the queue.

## Supervised work and jobs

Use this opt-in native API for nested tasks, specialist queues and unattended
jobs. The [existing detached queue](#queued-detached-turns), [single-level
session delegation](#delegated-tasks) and [reminders](#private-reminders) are
independent. Enabling work does **not** enroll existing sessions or turn a
reminder into an inference request.

### Enable the board

Merge into a [session profile](#enable-sessions) with a sufficiently large
encrypted assistant quota. Here `local` is an existing enabled, non-remote,
OpenAI-compatible Chat model in an ordinary pool at a numeric loopback URL.
Name a model, not a pool or public alias. No managed process, provider
account, native translation, classifier, remote failover or planner is used.
The gateway still reserves the actual pool and model capacity and records
generation statistics. Only configure a trusted local worker that honors
token caps and does not forward prompts.

```yaml
sessions:
  work:
    max_items: 200
    max_per_owner: 40
    max_depth: 3
    max_children: 6
    max_events: 500
    max_tokens: 200000
    max_micros: 400000
    max_duration: 30d
    max_retries: 2
    backoff: 5s
    lanes:
      general:
        model: local
        agents: [lead, review]
        parallel: 2
        capacity: 12
        input_tokens: 4096
        output_tokens: 512
        micros_per_token: 2
      specialist:
        model: local
        agents: [review]
        parallel: 1
        capacity: 4
        input_tokens: 2048
        output_tokens: 256
        micros_per_token: 2
    sources:
      changes: {kind: webhook, users: [alice], bridge: relay, key_name: changes}
      mail: {kind: gmail, users: [alice], bridge: relay, key_name: gmail}
      inbox: {kind: imap, users: [alice], bridge: relay, key_name: imap}
      docs: {kind: mcp, users: [alice], bridge: relay, key_name: docs}
      finished: {kind: lifecycle, users: [alice]}
    webhooks:
      report:
        url: https://reports.example.com/receive
        key_env: LLMGW_REPORT_BEARER
        users: [alice]
agents:
  lead:
    users: [alice]
    instructions: "Coordinate the requested work."
    delegates: [review]
  review:
    users: [alice]
    instructions: "Review only the supplied text."
listener_access:
  users:
    alice: [models:read, chat, sessions:read, sessions:delegate, work:read,
            work:write, work:schedule, work:deliver]
    relay: [work:events]
```

Restart after policy changes. Omit unneeded sources, targets and permissions.
No destination is contacted during setup. Use native loopback requests with
the exact listener host and a named listener bearer key. Browser, WebChat,
forwarded and query-string requests are denied. All owner routes require
`work:read`; changes add `work:write`, and execution requires `chat`.

### Submit and supervise

Fetch the current agent revision from `GET /v1/models/agent:lead`. Send
`POST /v1/work/tasks` with:

```json
{
  "goal":"Summarize the two reviews.",
  "agent":"lead","agent_revision":"REVISION","lane":"general",
  "tokens":20000,"micros":40000,"duration":"1h","hold":true
}
```

The response is 201 with `id`, `Location` and a quoted ETag. Without
`hold`, work is immediately eligible. To construct a tree:

1. Create the coordinator held. Create tasks with `parent` set to its ID,
   each with its own explicit goal, current agent revision, lane and limits.
   Children require `sessions:delegate`, direct access to their own agent
   and permission from **every** ancestor's `delegates`. The parent session
   association is inherited; children cannot add delivery targets. They
   have no tools, files, memory, transcript, workflows or host permissions.
2. Optional `after` names an existing task at the same level. The task waits
   for its successful result. Submit a child with `side: true` for an
   independent side question excluded from the parent's join.
3. Use `POST /v1/work/items/ID/wait` on the held coordinator to run it
   after all non-side children succeed. Results are untrusted reference
   data in the user message. A failed or interrupted dependency blocks the
   join; it never silently becomes an empty result.
4. A result of the form
   `{"propose":[{"agent":"review","lane":"specialist","goal":"Check totals"}]}`
   may produce **drafts only**. Review `proposals` on the item. To approve
   one, create a child with `parent`, zero-based `proposal`, the exact
   proposed fields and fresh revision and budget values. A consumed or
   changed proposal cannot be silently reused. No model output creates a
   task, subscription, permission or ongoing order.

| Native request | Result |
| --- | --- |
| `GET /v1/work` | Private board of progress cards: IDs, parent/job, lane, agent, state, blocked status, timing, usage, alerts and delivery state. |
| `GET /v1/work/items/ID` | Review the goal, current result, limits, proposals, event metadata and schedule. Returns the latest `ETag`. |
| `GET /v1/work/items/ID/history` | Direct children or runs of this job, newest updates first. |
| `GET /v1/work/inbox` | Unacknowledged completion and alert cards. Each child has one stable result ID, not a new announcement on every poll. |
| `GET /v1/sessions/SESSION/work/inbox` | Same inbox filtered to an owned session; requires `sessions:read`. Read the result by item ID. |
| `POST /v1/work/items/ID/pause` or `/yield` | Hold an active schedule or queued/waiting step without occupying a worker. Does not rewind an in-flight call or cancel already accepted runs. |
| `POST /v1/work/items/ID/steer` | Replace a held task or schedule goal with `{"goal":"New goal"}`. Existing runs keep their accepted goal. |
| `POST /v1/work/items/ID/resume` | Reauthorize one held item or pending delivery after review. Preserves dependencies, time and spending already used. |
| `POST /v1/work/items/ID/cancel` | Stop this tree, including waiting descendants; cancel active requests and release model slots. Already committed effects cannot be retracted. |
| `POST /v1/work/items/ID/ack` | Acknowledge a terminal card without removing history. |
| `DELETE /v1/work/items/ID` | Purge acknowledged terminal work, dependents first. Pending deliveries must be resolved or canceled. |

Changes to an existing item require current `If-Match` and an empty body
except for `steer`. Fetch a fresh revision after progress or a child charge.
Stale revision: 412. Blocked transition: 409. Other owner's ID: 404.
Insufficient authority or changed binding: 403. Invalid input: 400.
Full lane, history, event ledger or encrypted storage: 507. No silent
eviction. A goal runs as one bounded text generation; steer or yield
between calls, not mid-token. Use cancellation to interrupt generation.

### Clocks, conditions and standing orders

`POST /v1/work/jobs` needs `work:schedule` as well. Supply the same goal,
agent, lane and lifetime limits and add exactly one `trigger`. Examples:

```json
{"at":"2030-06-20T15:00:00Z","misfire":"once","overlap":"skip"}
```

```json
{"at":"2030-06-20T15:00:00Z","every":"15m","misfire":"skip","overlap":"coalesce","quiet":true}
```

```json
{"cron":"30 8 * * 1-5","zone":"America/New_York","misfire":"once","overlap":"skip"}
```

```json
{"source":"changes","overlap":"coalesce","quiet":true}
```

Use actual future dates **inside** the job duration. The duration starts at
submission, including time held. Intervals are anchored to `at` and at least
one minute. Cron fields are numeric minute, hour, day, month and Sunday-based
weekday (0-6) with `*`, lists, ranges and steps. Restricted day and weekday
match either. IANA timezone required. Missing spring minutes never fire;
both real occurrences of a repeated fall minute are eligible.

A deadline at least one minute late is skipped (`skip`) or caught up once
(`once`), then advances beyond now. While another run remains outstanding,
`overlap` either skips or coalesces to a single pending occurrence.
Optional `condition` is `session_idle` (requires `session`), `previous_failed`
or `previous_completed`. Previous-outcome conditions allow one initial baseline
run. A `quiet` monitor suppresses unchanged successful
output in the inbox and at delivery targets, not failures or run history.
Heartbeats are ordinary interval jobs. All runs consume the job's shared
lifetime budget. No separate permanent scheduler grant exists.

### Event subscriptions

Only the owner can create a job subscribed to a named allowlisted source.
The local bridge manages the external subscription, authentication,
renewal, mailbox selection and upstream acknowledgement. Give it **only**
`work:events` on the configured username and key name. Push a normalized
envelope to `POST /v1/work/events/SOURCE/JOB_ID`. Each source is separately
configured; one key is not inherently authorized for another source.
Use stable upstream IDs. HTTP 200 returns `duplicate: false` on acceptance
and `true` on replay, including after a restart. A held job rejects new
events with 409. Keep unaccepted events at the bridge.

| Kind | Bridge contract |
| --- | --- |
| `webhook` | `{"id":"event_123","type":"changed","count":1}`. Types: `changed`, `alert`, `ready`, `heartbeat`; count 1-1000000. |
| `gmail` | Pub/Sub `subscription` and `message` with `messageId`, optional `publishTime` and base64 `data` containing Gmail `emailAddress` and `historyId`. |
| `imap` | `{"uidvalidity":7,"uid":123}` for one configured mailbox. |
| `mcp` | `{"event_id":"id1","notification":{"jsonrpc":"2.0","method":"notifications/resources/updated","params":{"uri":"urn:doc"}}}`. Resource updates and resource/prompt/tool list changes only. |
| `lifecycle` | Internal completion hook for the same owner's manual root tasks. No bridge or external POST. Generated runs do not recursively trigger it. |

The restricted reader rejects unknown fields. Only the event kind, a fixed
type and a count reach the model. No message bodies, links, credentials,
recipient names, event IDs, arbitrary instructions or tool arguments are
forwarded. The encrypted job retains event ID digests up to `max_events`
for its lifetime. At capacity, provision a replacement subscription rather
than evicting replay protection.

### Delivery, limits and recovery

The durable owner inbox is always available. Optional `session` targets
the private session inbox, **never** the transcript. Archival, deletion,
expiry or loss of ownership blocks further work for that session. Choose
at most one additional target:

- `notify`: exact, currently paired client ID for the same key with
  `notifications:send`. Pairing, expiry and message limits still apply.
- `webhook`: fixed target name with `work:deliver`. External HTTPS
  additionally requires `allow_external: true` on the task or job. Review
  the complete destination and result disclosure first. Public HTTPS uses
  port 443 with address filtering; numeric loopback also permits HTTP.
  No redirects or proxy. The gateway POSTs `{"id":"...","result":"..."}`
  with a bearer credential from the target environment variable and the
  item ID as `Idempotency-Key`. There is **one** attempt, not a guarantee
  of remote receipt. Check `delivery` and `alert` before any manual follow-up.

For a [protected webhook](security.md#access-profiles-and-pairing), the
completed **run** waits with `delivery: "held"`. Read the result first.
To disclose the exact JSON body and URL to the configured reviewer, send
`POST /v1/work/items/ID/review` with an empty body and the item `If-Match`.
Forward the returned `approval` ID to the [independent reviewer](clients.md#independent-action-review).
After approval, use the same owner key to `POST /v1/work/items/ID/resume`
with `{"approval":"ID"}` and the current ETag. Approval does not send
anything by itself. Each run needs a separate decision. Restart, restore,
expiry, lost authority or routing reload requires fresh review before a
held send. Cancellation remains available without approval.

`parallel` limits concurrent lane operations; `capacity` bounds outstanding
tasks including held work. Lane selection is independent, with oldest
eligible work first and shared model capacity underneath. `max_items` and
`max_per_owner` count schedules and retained history too. `max_depth` is
1-32 edges. Before dispatch, reserve lane input plus output tokens and
their cost on the item and every ancestor, including its job. The input
check uses serialized request bytes as a conservative token bound. All
ancestor output ceilings apply. `micros_per_token` is an operator-supplied
local accounting rate, not a provider invoice. Consistent positive final
usage releases the unused amount. Missing usage or uncertain side effects
retain the full reservation. Listener and agent request limits also apply.

Leases end at the earliest request timeout, task/tree deadline or key
expiry. Known pre-send capacity and rate failures back off exponentially
from `backoff` (1s-1h) for at most `max_retries` (0-16). Provider errors,
lost leases and ambiguous sends are not retried. Restart, restore and
routing reload hold unstarted work, schedules and pending deliveries.
Review and resume each separately. Interrupted attempts cannot be resumed.
Revocation stops new execution under the lost key; a surviving owner key
can review held work, but cannot bypass changed agent or destination
bindings. Disabling work stops dispatch without deleting records. Older
backups may contain goals, events, results and previously acknowledged work.

## Delegated tasks

An owner can explicitly start an isolated task under an agent-bound parent.
The operator must enable both capacities, grant the scopes and allow the
parent to delegate to the selected child. For example, merge these settings
with the vault and listener configuration above:

```yaml
sessions:
  idle_ttl: 30d
  quota_bytes: 16777216
  max_detached: 2
  max_children: 4
listener_access:
  users:
    alice: [models:read, chat, sessions:read, sessions:write, sessions:detach, sessions:delegate]
agents:
  lead:
    users: [alice]
    instructions: "Coordinate the release."
    delegates: [review]
  review:
    users: [alice]
    instructions: "Review the submitted text."
```

1. Bind the parent to `lead`. Fetch `GET /v1/models/agent:review` for the
   approved child revision. Both agents must be directly available to you.
2. `POST /v1/sessions/ID/children` with the parent `If-Match` and
   `{"id":"check-1","agent":"review","agent_revision":"REVISION","user":"Review this outline: ..."}`.
   The child receives only its instructions and the submitted text, not
   the parent transcript, project, instructions, or draft. No tools or
   nested delegation are available. This is an explicit detached send.
3. HTTP 202 returns the child `session` ID and a `Location` for its turn.
   Read the result there or use `GET /v1/sessions/CHILD/task` for status.
   The session list includes `parent` on each child. Answers are not posted
   to the parent. Reusing a retained child task ID under one parent gives 409.
4. Cancel one active turn with `DELETE` on its `Location`, or signal all
   running children with `POST /v1/sessions/ID/children/cancel` and the
   current parent `If-Match`. The response reports `canceled`. This leaves
   the parent's own turn, transcript and completed children alone.

The caller's listener limit, both agent request limits, the smaller applicable
output cap, provider quotas and global detached capacity still apply.
`max_children` caps all retained children per parent, including completed or
canceled tasks. Zero or omission disables new delegation. To release a slot,
delete a child with its own ETag. Child sessions otherwise remain read-only:
no edits, further sends, shares, exports or forks. A child cannot outlive
its parent. Parent reset or deletion cancels unfinished tasks and removes
children. Relinking a parent removes children too; the offline preview
reports `children_removed` and must be repeated if a child outcome changes.

## Session events

`GET /v1/sessions/ID/events` returns a server-sent event stream for the
owner. Each `turn` event identifies a committed turn and carries an opaque
SSE `id`. The `session` event reports the latest revision and turn count.
Events exclude titles, drafts, prompts and replies. Retrieve the content
with `GET /v1/sessions/ID/turns/TURN_ID`. This is a commit stream, not a
live token stream.

Send the last SSE ID as `Last-Event-ID` to resume **after** that turn,
including after a restart. Without a cursor the stream starts with all
retained turns. Forks get independent cursors. For a stale or foreign
cursor, HTTP 410 means to read the session again. The listener rechecks
key and session ownership at `runtime.progress_interval`, ends the stream
on loss of access, and bounds each connection by `runtime.request_timeout`.
Closing a viewer does not cancel a detached send.

## Local live control

The optional `llmgw.session.v1` WebSocket observes **one owned session**.
It is an llmgw protocol, not an OpenClaw-compatible handshake or an admin
channel. Set `sessions.max_control_connections` to a positive listener-wide
connection cap and grant both `control:read` and `sessions:read`. Restart
the listener after changing the profile. Zero or omission disables the route.

Use a native WebSocket client with a direct connection to the configured
numeric loopback address. Upgrade `GET /v1/sessions/ID/control` with these
headers in addition to the standard WebSocket handshake:

```http
Authorization: Bearer LISTENER_KEY
Sec-WebSocket-Protocol: llmgw.session.v1
```

Do not put credentials in the URL. Query strings, browser origins and
forwarding headers are rejected. Do not expose this listener via a proxy.
The endpoint accepts exactly the protocol above. An unknown protocol returns
400, insufficient permissions 403, an unavailable session 404 and exhausted
connection capacity 503. Client application messages close the connection
with code 1008. Standard WebSocket ping, pong and close frames are supported.

Without a cursor, the first text frame is a current JSON snapshot. On later
commits, `turn` frames precede the updated `session` frame. For example:

```json
{"type":"turn","cursor":"CURSOR"}
{"type":"session","revision":"REVISION","turns":2,"cursor":"CURSOR","task":null}
```

`cursor` is empty before the first retained cursor. `task` is null or the
latest [detached receipt](#detached-task-receipt) with `id`, `state`,
`started_at` and `updated_at`. Task changes can produce a new snapshot with
the same session revision. No titles, transcripts, drafts, notes or other
sessions are sent. Read text through the authorized HTTP endpoints.

On reconnect, send `Last-Event-ID: CURSOR` to receive later committed
cursors followed by the current snapshot. These are the same cursors as
[session events](#session-events). HTTP 410 means to read the session again.
Only the latest task state is retained, not a history of intermediate states.
Access and changes are checked at `runtime.progress_interval`. Connections
end on loss of access, drain, shutdown or `runtime.request_timeout`.
`runtime.event_bytes` limits each frame and `runtime.idle_timeout` bounds
writing one batch. A disconnected viewer never cancels submitted work.

## Live answer attachment

For native detached sends, enable positive `sessions.live_replay_bytes`
(up to 16 MiB), `max_detached` and `max_control_connections`, and grant
`sessions:live` in addition to the detached scopes. Send `live:true` on
an immediate `detach:true` turn. Do not combine it with `queue:true`.
This does not change the read-only WebSocket or committed-turn event stream.

While running, use the **same listener key** on a direct native connection
to `GET /v1/sessions/ID/turns/TURN/live`. The SSE stream shares the WebSocket
connection ceiling. Each `delta` contains `{"text":"..."}` and an opaque
event ID. Resume with `Last-Event-ID` from that generation. The in-memory
window holds at most 1,024 events and the configured number of text bytes.
An initial `gap`, HTTP 410 or a truncated connection means to check the
committed answer rather than assuming a complete stream. No new generation
is started by attaching. Disconnecting a viewer does not cancel the send.

An `end` event gives the committed turn `cursor` or an empty cursor if not
committed. Partial text is provisional and never stored as a transcript.
Only a complete stopped text answer commits. Providers returning plain JSON
may supply only a final answer. After a turn leaves memory, use `GET` on
the turn URL (without `/live`) or resume [session events](#session-events).
Do not reuse a live cursor there.

## Read-only snapshots

To share a fixed set of completed turns, add `sessions.sharing` and enable
the [independent approval queue](workflows.md#independent-sharing-approval).
The same queue also gates personal workflow additions. Merge the following
into your profile; keep the vault and listener settings above.

```yaml
sessions:
  idle_ttl: 30d
  quota_bytes: 16777216
  sharing: {ttl: 1h, max_grants: 16}
listener_access:
  users:
   alice: [chat, sessions:read, sessions:write, sessions:share]
   bob: [sessions:read]
   reviewer: [approvals:decide]
  share_approval: {ttl: 5m, max_pending: 32}
```

1. The owner sends `POST /v1/sessions/ID/shares/bob` with the current
  `If-Match` and no body. The session must contain a completed turn. A 202
  approval receipt is **not** a grant. Give its ID to the reviewer.
2. The independent reviewer checks `GET /v1/approvals/APPROVAL_ID`. Verify
  the `sessions.snapshot` action, requester, destination, revision, turn
  count and lifetime. The receipt omits titles and messages. Send
  `POST /v1/approvals/APPROVAL_ID` with `{"decision":"approve"}` or
  `{"decision":"deny"}`.
3. The original owner key repeats the POST with the same `If-Match` plus
  `X-LLMGW-Approval: APPROVAL_ID`. The 200 response contains a new grant
  `id`, recipient, turn count and expiry. Give the grant ID to Bob.
4. Bob authenticates with his own key and calls `GET /v1/session-shares/GRANT_ID`.
  The result contains only the approved turns and expiry. The grant cannot
  open or modify the source, send turns, fork or reshare it. Refreshing the
  snapshot requires fresh approval and replaces the previous grant.

The owner lists grants with `GET /v1/sessions/ID/shares`. To revoke a grant
and cancel pending refreshes, send `DELETE /v1/sessions/ID/shares/bob`.
Revocation needs no ETag, approval or `sessions:share` grant. The owner still
needs read and write access. Reset and deletion revoke shares. Copies already
read by a recipient cannot be recalled.

The grant lifetime cannot extend beyond the original session expiry. Grants
are bounded, process-local references, not copies of the transcript. Restart,
profile reload and offline recovery clear them. Backups never restore grants.
Reusing a deleted username does not inherit a grant. A full queue or grant
limit returns 429; ask for a fresh approval if the apply step failed.

## Encrypted transfers

Grant `sessions:transfer` separately to an owner with `sessions:read`.
Import also requires `sessions:write`. Neither operation needs `chat` or
calls a model. These archives work only with **the same assistant vault and
the same active owner link**. Sibling and rotated keys work. Reissuing a
username after losing its last key, or replacing the listener vault, does not.

1. `POST /v1/sessions/ID/export` with the quoted current `If-Match` and
  no body returns `application/octet-stream`. Keep the response as binary.
2. `POST /v1/sessions/import` with those exact bytes as the request body
  creates a new private conversation. HTTP 201 returns metadata, `Location`
  and a fresh `ETag`. Each successful import makes a separate copy.

Only the title and completed user/assistant pairs travel. Turn IDs, cursors,
timestamps and the idle lifetime start fresh. Drafts, shares, pins, archive
status, credentials and continuation IDs do not transfer. The encrypted
file remains independent of later changes, deletion and expiry of the source.
Protect and delete copies separately. There is no plaintext transfer format.

The file must fit `sessions.quota_bytes` and `runtime.request_bytes`; export
also checks `runtime.reply_bytes`. The resulting store must fit its quota.
Invalid, damaged and inaccessible files return the same 400. This is not an
instance backup or ownership recovery mechanism; use [backup and restore](#backup-and-restore)
and [owner recovery](#recover-an-owner) for those operations.

## Private notes

Personal memory is optional. The gateway saves owner-written notes by
default when enabled. [Draft capture and knowledge imports](#agent-memory-and-knowledge)
require additional opt-ins. It never learns from model responses, tools or
the planner cache. Substring search is local. You can [attach reviewed notes
to one turn](#attach-notes-to-one-turn) or copy text into a prompt yourself.
Copied text becomes part of the request and is subject to its normal
storage and provider policies.

Merge `memory` into the [session storage settings](#enable-sessions) and add
the relevant listener scopes. A notes-only user needs no chat or session
permissions. Restart the listener after changing the profile.

```yaml
sessions:
  idle_ttl: 30d
  quota_bytes: 16777216
  memory:
    max_notes: 100
    max_bytes: 65536
listener_access:
  users:
    alice: [memory:read, memory:write]
```

All note routes require `memory:read`. Create, replace and delete also
require `memory:write`. Use the listener bearer key. No session ID is needed.

| Request | Result |
| --- | --- |
| `POST /v1/memory/notes` with `{"text":"Use SI units for reports."}` | 201, the note, `Location` and a quoted `ETag`. |
| `GET /v1/memory/notes` | Owner's IDs, revisions and timestamps in `data`, newest update first. |
| `POST /v1/memory/notes/search` with `{"query":"SI units"}` | Same metadata for case-insensitive substring matches. No text in the URL or results. |
| `GET /v1/memory/notes/ID` | The note including `text` and the current `ETag`. |
| `PUT /v1/memory/notes/ID` with `{"text":"Use metric units."}` | Replace the text with the current `If-Match`; returns a new `ETag`. [Enrolled notes](#note-evidence-and-correction-history) also require `sources`. |
| `DELETE /v1/memory/notes/ID` | Delete from live storage with the current `If-Match`; returns 204. |

Missing or stale edit and delete preconditions return 412. Unknown and
other owners' IDs both return 404. Both limits must be positive. `max_bytes`
counts the combined UTF-8 bytes of the owner's note text and cannot exceed
`sessions.quota_bytes`. The encrypted file quota also applies. Exceeding a
limit returns 507; no notes are evicted. Lowering note limits still permits
reads, replacements that do not increase text size, and deletions.

Approved notes have **no idle expiry**. Disabling `sessions.memory` removes the routes
but retains existing notes. Conversation reset, deletion, sharing, forks,
transfers and relinking do not affect or include them. Sibling and rotated
keys share the same owner and allowance. Once the last active key is lost,
a reissued username cannot read the old notes, even after session recovery.

### Note evidence and correction history

To keep citations and earlier versions of selected notes, merge these
settings into the existing profile and restart the listener:

```yaml
sessions:
  memory:
    max_notes: 100
    max_bytes: 65536
    evidence:
      max_revisions: 3
      max_bytes: 131072
listener_access:
  users:
    alice: [memory:read, memory:write, memory:evidence]
```

Use a direct native loopback connection with no query string. Browser and
forwarded requests are refused. Review requires `memory:read` and
`memory:evidence`. Enrollment, correction, purge and deletion of an enrolled
note also require `memory:write`.

**Supplying `sources` enrolls that revision.** Use `POST /v1/memory/notes`
to create a note or `PUT /v1/memory/notes/ID` with the current quoted
`If-Match` to enroll an existing note:

```json
{
  "text": "Use metric units for reports.",
  "sources": [
    {"label": "Reporting guide", "locator": "Section 3", "quote": "Use SI units."}
  ]
}
```

Only `label` is required and cannot be blank. Locators and quotes are
owner-entered text. The gateway never opens, fetches or verifies them.
Enrollment does not copy earlier, unapproved text into history.

| Request | Result |
| --- | --- |
| `GET /v1/memory/notes/ID/evidence` | Current note and `ETag`, `sources` and newest-first `history`. Each prior version has `revision`, `updated_at`, `text` and `sources`. An unenrolled note returns 404. |
| `PUT /v1/memory/notes/ID` | With the current `If-Match`, replace the entire text and citation list. Omitting `sources` on an enrolled note returns 409. `sources: []` clears current citations but keeps history enabled. |
| `DELETE /v1/memory/notes/ID/evidence` | With an empty body and current `If-Match`, remove all citations and history, end enrollment and turn off recall. Returns the unchanged current text with a fresh revision and `ETag`. |
| `DELETE /v1/memory/notes/ID` | With the current `If-Match`, remove the entire note, including evidence. |

`max_revisions` counts **prior** versions per note. Each successful correction
keeps the newest ones up to that count. `evidence.max_bytes` counts the
combined UTF-8 bytes of the owner's current and historical citation fields
and historical note text. Current note text still counts toward
`memory.max_bytes`. If the new state after trimming exceeds a byte limit,
the request returns 507 without changing the note or dropping history.

Ordinary reads, searches, recall and model attachments never include
citations or old versions. Each correction needs a fresh `recall: true`
to be eligible for recall. Removing `evidence` disables review and
correction without erasing records. Authorized local purge and whole-note
deletion still work while `memory` is enabled. Encrypted backups can
restore earlier citations, history and enrollment, even after a purge.

### Ranked note recall

Recall returns whole private notes for **owner review only**. It does not
read conversations, call an embedding service or model, or add text to a
prompt. Ordinary substring search still returns metadata only.

To enable recall, merge these fields into the session configuration and
restart the listener:

```yaml
sessions:
  memory:
    max_notes: 100
    max_bytes: 65536
    recall:
      max_results: 5
      max_bytes: 4096
listener_access:
  users:
    alice: [memory:read, memory:write, memory:recall]
```

1. Mark a note with `POST /v1/memory/notes` and
   `{"text":"Use metric units for reports.","recall":true}`. To mark an
   existing note, `PUT` the full text and flag to its URL with the current
   `If-Match`. Marking requires all three scopes above.
2. Send `POST /v1/memory/notes/recall` with `{"query":"metric reports"}`.
   This requires `memory:read` and `memory:recall`, not write access.
   Both marking and recall require a direct native loopback connection.
   Browser, forwarded and query-string requests are refused.
3. Each entry in `data` includes the complete note, its `id`, `revision`
   and `matched_terms` (here `["metric","reports"]`). To check a citation,
   read the note by ID and compare its current revision. Only explicitly
   [enrolled notes](#note-evidence-and-correction-history) retain prior text.

Words are runs of Unicode letters or numbers. Matching ignores case. A
note qualifies if it matches any whole query word. More distinct matches
rank first; ties use newest update first, then ascending note ID. Repetition
does not increase rank. Notes too large for the remaining UTF-8 text budget
are skipped, not truncated. Metadata and JSON encoding do not count toward
that budget. No matches return an empty `data` array.

**Consent applies to one revision.** Existing notes start excluded. Replacing
a note without `recall: true` excludes the new text. Never mark secrets for
recall. Results use the current encrypted notes, with no derived index to
clear. Deleting a note removes it from live recall, but restoring an older
backup can bring back the text and its eligibility. Remove `memory.recall`
and restart to pause recall without changing stored flags.

### Attach notes to one turn

**Keyword review does not send notes to models. Attaching them does.** Normal
routing applies, so configured classifiers, other processing models and
generation providers, including remote providers, may receive the text.
Their billing and retention policies apply. Never attach secrets.

To enable attachments, set `allow_attach: true` inside the existing
`sessions.memory.recall` block and restart. In addition to `chat`,
`sessions:read` and `sessions:write`, the sender needs `memory:read`,
`memory:recall` and `memory:attach`. Writing a note is not required.

Review the exact text and revision of each eligible note. From a direct
native loopback client, send `POST /v1/sessions/ID/turns` with the current
conversation `If-Match`. Replace the example IDs and revisions with those
from [recall](#ranked-note-recall) or the individual note:

```json
{
  "id": "report-1",
  "user": "Which units should I use in this report?",
  "notes": [{"id": "NOTE_ID", "revision": "NOTE_REVISION"}],
  "allow_note_routing": true
}
```

`allow_note_routing: true` is required for every selection. The gateway
checks the entire set before inference. Duplicate IDs, an empty selection
or missing consent return 400. Unavailable, foreign or unmarked notes return
404. A stale eligible revision returns 412. Exceeding the recall count or
combined UTF-8 text budget returns 413; no note is skipped or truncated.

The gateway supplies the accepted text in order as reference data in the
current user message, never as system instructions. Later edits and deletion
do not retract an accepted send. An immediate [detached turn](#detached-turns)
can include notes with `sessions:detach`. Queued turns, child tasks, WebChat
and the OpenAI session header do not support note attachments.

Only the original question and the answer appear in the transcript.
**The answer may quote a note**, making that content part of later context,
shares, exports and backups. The encrypted session keeps a private fingerprint
of the ordered IDs and revisions for retry checks, not another copy of the
notes. Retrying with changed, reordered or missing references returns 409.
Use `GET /v1/sessions/ID/turns/TURN` to read a saved answer without resending
the selection.

## Agent memory and knowledge

All additions below are optional. Merge the blocks you need into an existing
encrypted session profile and restart. This example assumes `local-docs` is
an existing [embedding space](configuration.md#embedding-spaces) with only
numeric loopback replicas. Without `embedding_space`, keyword search still
works. Without `allow_active`, review and explicit selection still work.

```yaml
sessions:
  memory:
    max_notes: 100
    max_bytes: 65536
    maintenance_interval: 30m
    capture: {keep_turns: 12, draft_ttl: 7d}
    recall:
      max_results: 5
      max_bytes: 4096
      allow_attach: true
      allow_active: true
      embedding_space: local-docs
    knowledge:
      max_facts: 100
      max_bytes: 262144
      max_revisions: 3
      groups:
        team:
          readers: [alice, bob]
          editors: [alice]
listener_access:
  users:
    alice: [chat, sessions:read, sessions:write, memory:read, memory:write,
            memory:recall, memory:attach, memory:capture, knowledge:read,
            knowledge:write, attachments:read, embeddings]
    bob: [knowledge:read, memory:recall]
```

Use a direct native client on the listener's loopback address: no browser
origin, proxy headers, query strings or WebChat grants. Send JSON bodies and
the listener bearer key. Use the returned quoted `ETag` as `If-Match` for
conditional changes. Treat every publication or model send as a disclosure.
The gateway rejects common credential patterns in new entries and evidence,
skips suspicious drafts and excludes detected secrets from recall. Detection
is heuristic, not a guarantee. Do not enter credentials or sensitive material
that should never reach the intended readers or providers.

### Daily entries, preferences and drafts

On normal note create or replacement, supply `kind: "daily"` with a valid
`date: "2027-01-01"` (UTC), `kind: "preference"` without a date, or neither
for an ordinary note. Optional `category` is an owner label up to 128 UTF-8
bytes. Optional `agent` names an authorized agent. A bound note can be
reviewed by its owner, but can only be sent to a session bound to that
agent. Include all intended metadata on replacement. Use any combination
of `kind`, `date`, `category` (case insensitive), `agent` and optional
`query` in `POST /v1/memory/notes/search`. Results are metadata only.

`POST /v1/sessions/ID/compact` with the session `If-Match` and
`{"capture":true}` moves all but the newest `keep_turns` complete pairs
out of future model context. It returns `context_start`, `drafts`, `excluded`
and the session ETag. `{"capture":false}` moves the boundary without
creating drafts. Alternatively add `"auto_capture":true` to a native turn
to apply that window to existing pairs before generation. This is per send,
not a persistent switch. Both paths require session and memory read/write
plus `memory:capture`. No queued, child, WebChat or OpenAI capture.

Capture creates one draft per newly excluded non-secret **user** message,
dated at capture, not one per answer or injected reference. The encrypted
write and boundary advance are atomic: insufficient note or assistant space
returns 507 without advancing. Successful compaction survives a later
inference failure; refresh the session ETag before retrying. A fork preserves
the boundary; reset clears it. The complete transcript remains available for
review, retry, sharing and export. Compaction is **not** erasure; importing a
transcript creates a new session without the original private boundary.

List with `POST /v1/memory/notes/search` and `{"drafts":true}`. Read by ID,
then `PUT` the complete reviewed note with the current ETag to approve it,
or `DELETE` it. Drafts count against note limits but never enter ordinary
lists, ranked results or prompts. Approval does not imply `recall: true`.

### Retrieval, pause and active turns

- `GET /v1/memory/pause` reports `paused`. `PUT` the same path with
  `{"paused":true}` or `{"paused":false}`. Requires `memory:read` and
  `memory:recall`, plus `memory:write` for changes. The switch follows
  the verified owner across keys and restarts. While paused, new recall,
  knowledge search, group questions and even explicit note sends return
  409. Review, correction, deletion and capture are separate. It cannot
  retract a request already sent.
- `POST /v1/memory/retrieve` with `{"query":"report units","mode":"hybrid"}`
  requires `memory:read` and `memory:recall`. Only current, approved,
  recall-enabled revisions qualify. Optional `agent` includes that agent's
  bound notes alongside unbound notes. `kind`, `date` and `category` filter
  notes. Add `include_knowledge: true` and `knowledge:read` to include
  undisputed **private** facts. No group library is searched.
- `keyword` scores the fraction of distinct query words matched. `vector`
  uses positive cosine similarity, and `hybrid` averages the two. After
  excluding zero matches, an exact multiword phrase adds 0.1 and a relevant
  preference adds 0.05. Ties use newest update then ID. Responses include
  `source` (`note` or `fact`), `id`, `revision`, matched terms, keyword
  count, score and applicable bonuses or similarity. Use ID and revision to
  verify against the source. No evidence fields or prior versions are sent
  for ranking.
- Vector modes require `embeddings` and an accessible configured local space.
  The gateway embeds the query and eligible candidate texts in batches on
  demand. Set `sessions.memory.recall.index_bytes` to a positive byte budget
  (for example `1048576` within the assistant quota) to persist candidate
  vectors in the encrypted assistant state. Queries are always embedded anew.
  The index is scoped by owner, user, library, embedding configuration,
  revision and content. Changed or forgotten entries are discarded; primary
  assistant state takes precedence over cached vectors. Use a new space
  alias when replacing a model in place. The default `0` disables persistence
  and removes cached entries on the next state access. No public embeddings
  HTTP hop is used. Normal
  account visibility, reservations, usage, listener limits per batch, request
  sizes and deadlines apply. An unavailable space or permission returns 403,
  rate exhaustion 429, excessive batch bytes 413 and provider failure 502;
  there is no silent fallback. Trust the local service independently: a
  loopback URL alone does not control what that service logs or forwards.

For active recall enable both routing switches and use the same permissions
as [one-turn attachment](#attach-notes-to-one-turn). Example native turn:

```json
{
  "id": "units-1",
  "user": "Which report units should I use?",
  "recall": {"mode": "keyword", "include_knowledge": true},
  "allow_note_routing": true
}
```

The question is the query and the session selects the agent. Do not combine
`recall` with `notes` or queueing. The result and UTF-8 byte caps apply to
whole entries. Active sends charge the serialized JSON reference array
including IDs, revisions and escaping, not just raw text. Oversized entries
are skipped. With no match a private turn proceeds without references.
Only the transient user message carries the untrusted reference data;
normal configured routing (including remote inference) and answer retention
apply. A changed selection during ranking fails closed. A replay of an
identical committed turn returns the saved answer without searching again.
`GET /v1/sessions/ID/turns/TURN/recall` returns the private ranking reasons
for still-current references with session read, memory read and recall
permissions; facts also require `knowledge:read`. No source text or reasons
appear automatically in session reads, transfers or shares.

### Doctor gateway recall

On a temporary gateway started by [doctor](operations.md#browser-doctor),
the built-in llmgw product reference is separate from your private library.
Private recall uses the authenticated owner's eligible notes, keyword ranking,
the selected agent's limits, pause status and current revisions. It requires
`sessions.memory.recall.allow_attach` and `allow_active`, `memory:read`,
`memory:recall` and `memory:attach` alongside the normal chat permissions.
It does not enable group lookup, draft access or automatic capture.

- For a direct native loopback request to `/v1/chat/completions` or
  `/v1/responses`, send `X-LLMGW-Use-Notes: once` **on that request only**.
  Do not set this as a client-wide default. Do not combine it with a session
  header or workflow. Ordinary chat does not search the private vault.
- Doctor's in-process WebChat can request the same keyword selection on
  a saved turn with **Use my notes**. The standalone WebChat listener still
  cannot request recall. Native saved turns use the existing `recall` and
  `allow_note_routing` fields above.

Only the transient request contains the selected reference text. A model
can quote it in a reply, including replies retained in conversation history.

### Evidence libraries and group questions

Use `/v1/knowledge/private` for the verified owner or
`/v1/knowledge/groups/NAME` for one operator-defined group. Each path needs
`knowledge:read`. Group readers are listener **usernames**, not owner links.
Editors must also be readers. Ingestion, correction and deletion require
`knowledge:write` and, for groups, editor membership. Removing a group
disables access without deleting it; reusing its name reopens the same
library. Review membership before reissuing usernames or restoring data.

Append these paths to a library base:

| Request | Behavior |
| --- | --- |
| `POST /ingest` | Atomic `facts` array, 201 with new facts in `data`. Marking for recall requires `memory:recall`. |
| `GET /wiki` or `/wiki/TOPIC` | Ordered pages grouped by topic and key, with current claims, citations and a `conflict` flag. |
| `GET /facts/ID` | Current fact, sources, newest-first history and ETag. |
| `PUT /facts/ID` | With current `If-Match`, replace the entire fact at the same topic/key. Repeat `recall: true` to renew consent. Stale revision: 412. |
| `DELETE /facts/ID` | With current `If-Match`, erase the fact, history and any linked derived note. |
| `POST /facts/ID/derive` | **Private only**. Empty body and current `If-Match`, plus memory read/write. Create or return a read-only note mirroring this fact. Correct the fact to refresh it, or delete the note separately. It is never ranked twice. |
| `POST /search` | `{"query":"units","mode":"keyword"}` with `memory:recall`. Only eligible facts from this library. |
| `POST /ask` | **Group only**. Add `allow_note_routing: true` to the search body. Requires active routing enabled, `chat`, `memory:attach` and `memory:recall`. Returns cited matches and `answer`, or 404 without inference if none fit. |

Example ingestion (use one or both records):

```json
{
  "facts": [
    {"topic":"reports","key":"units","text":"Use SI units.","recall":true,
     "sources":[{"label":"Handbook","locator":"Section 3","quote":"Use SI."}]},
    {"topic":"reports","key":"guide",
     "attachment":{"id":"FILE_ID","revision":"FILE_REVISION"}}
  ]
}
```

Topic and key are lowercase identifiers starting with a letter (up to 64
letters, digits, `_` or `-`). Supply pasted text with at least one labeled
source, or an exact owned text attachment with `attachments:read` and
attachment storage enabled. Nothing reads arbitrary files or follows links.
An import publishes an **independent copy** of the text, filename and source
reference to the library. Deleting the original does not remove published
copies; forget them individually.

Different current values for the same topic/key quarantine the whole claim
from retrieval and derivation. Review the wiki, then correct or delete the
conflicting records. The gateway never chooses the newest assertion as truth.
Group questions are stateless. They reject session headers, agent selectors
and private-library options. Only that group's approved facts can reach
ranking or inference, even if the caller owns matching private memories.

`max_facts` and `max_bytes` apply separately to each library. Bytes include
topic/key, current and historical text and citation fields. `max_revisions`
limits prior versions per fact. Derived notes also consume private note
quota. Failed edits roll back together, including any derived refresh.
Maintenance runs at startup and every `maintenance_interval` (minimum `1m`).
It expires unreviewed drafts at `draft_ttl` and trims configured evidence
and fact histories. It never sends data, calls models or expires approved
facts. Disabling a policy retains its records and suspends its maintenance.
Deleting data removes live matches, not already routed requests, answers,
independent publications or [older backups](#backup-and-restore).

## Private reminders

Reminders are optional, private and independent of conversations. They are
one-time unless you explicitly enable and request [recurrence](#recurring-reminders).
Merge these fields into the existing [encrypted session configuration](#enable-sessions)
and the intended user's listener scopes:

```yaml
sessions:
  reminders:
    max_reminders: 50
    max_bytes: 32768
listener_access:
  users:
    alice: [reminders:read, reminders:write]
```

Use the listener bearer key on a direct native loopback connection. No
conversation ID, session permissions or chat access are needed. All routes
require `reminders:read`; creation, acknowledgment, pause, resume and deletion
also require `reminders:write`. Browser, forwarded and query-string requests
are refused.

| Request | Result |
| --- | --- |
| `POST /v1/reminders` with `{"text":"Check release notes","due_at":"2030-06-20T09:00:00-04:00"}` | 201, reminder with text, `Location` and a quoted `ETag`. |
| `GET /v1/reminders` | All owner metadata in `data`, earliest due time first. One-time states are `scheduled`, `due` and `acknowledged`. |
| `GET /v1/reminders/inbox` | Only due, unacknowledged metadata. Reading does not dismiss reminders. |
| `GET /v1/reminders/ID` | Full reminder including text and the current `ETag`. |
| `POST /v1/reminders/ID/acknowledge` | Empty body and exact `If-Match`. Returns a new `ETag` and either `acknowledged_at` for a one-time item or the next due time for a series. |
| `DELETE /v1/reminders/ID` | Empty body and exact `If-Match`. Cancels or removes a record in any state; returns 204. |

Choose a **future** RFC 3339 timestamp with seconds and an explicit `Z` or
numeric offset. Times are stored in UTC. One-time deadlines are evaluated
when the inbox is read, including after downtime. Neither type sends
messages or external notifications, calls a model or runs workflows or tools.
To change a reminder, delete it and create a new one.

Blank text and invalid times return 400. Missing or foreign records return
404, early or repeated acknowledgment returns 409, and stale or missing
`If-Match` returns 412. All retained records count toward the owner's
positive `max_reminders` and `max_bytes` (combined UTF-8 text bytes). The
latter must fit `sessions.quota_bytes`. A full quota returns 507 without
eviction. Acknowledgment does not free space; deletion does.

There is no idle expiry. Disabling `sessions.reminders` removes the routes
without deleting records. Sibling and rotated keys retain access. A reissued
username cannot inherit reminders. No conversation operation, including
sharing, transfer or relinking, includes them.

### Recurring reminders

Set `sessions.reminders.min_interval` to a duration of **at least one minute**
and restart the gateway. For example, to allow intervals of five minutes or longer:

```yaml
sessions:
  reminders:
    max_reminders: 50
    max_bytes: 32768
    min_interval: 5m
```

Create a series with `POST /v1/reminders`:

```json
{"text":"Check the queue","due_at":"2030-06-20T09:00:00Z","interval":"30m"}
```

`due_at` is the first slot. `interval` is elapsed time, not a calendar
schedule: `24h` does not adjust for daylight saving time. Omitting `interval`
creates a one-time reminder. An invalid, disabled or too-short interval
returns 400.

The gateway records overdue occurrences in encrypted assistant storage
before accepting requests at startup. One background worker then wakes at
the next scheduled time or when a series changes. There is **one outstanding
item per series** even after downtime. Its `due_at` stays at the first
missed slot until acknowledgment. Each series counts as one record toward
the owner's quota.

Use the same ID for the life of the series. Get the latest quoted `ETag`
from the individual reminder and send it as `If-Match` with an empty body
for each operation. Successful edits return the updated series and a new
`ETag`; a repeated edit with an old tag returns 412.

| Operation | Result |
| --- | --- |
| `POST /v1/reminders/ID/acknowledge` | Advances a `due` item to the first original slot strictly after now. At 10:10, the example above advances to 10:30, not 10:40. |
| `POST /v1/reminders/ID/pause` | Hides a scheduled or due series from the inbox and preserves its schedule as `paused`. |
| `POST /v1/reminders/ID/resume` | Resumes a paused series at the next future slot, skipping missed occurrences. |
| `DELETE /v1/reminders/ID` | Permanently cancels the series and removes its outstanding occurrence. |

Removing `min_interval` stops the worker and removes the pause/resume routes.
Removing it or raising it above a series' interval makes that series
`suspended`: the owner can inspect and delete it, but it is not in the
inbox. When the policy allows it again, it catches up once unless it was
manually paused. Restoring a backup also restores the saved series state;
review the recurrence policy before starting a restored instance.

## Private media and spoken turns

The [media library](clients.md#media-and-talk) is separate from legacy text
attachments and conversation history. Files belong to the durable owner and
username, not a session. They are encrypted with assistant state and included
in assistant backups, never copied into a fork, share, transfer or relink.
Uploading or generating a file does not attach it to a model request. A new
conversion or edit has its own ID and expiry. Deleting the original neither
deletes derivatives nor recalls provider disclosures.

Staged Talk recognizes audio without saving it. Explicitly sending reviewed
text uses normal session generation, including the existing routing and
accounting policy. Queue and child handoff use the same durable receipts,
authorization, budgets and capacity limits as typed work. Realtime instead
claims one ordinary, unarchived, non-agent parent session and opens one
provider connection. It sends no previous turns unless separately authorized;
only prior user and assistant text from the selected context is eligible.
It commits the final transcript pair under the original session revision,
not a second chat generation. Partial output and microphone bytes stay out
of durable session state. Refresh after interruption to check for a commit.

## Private text attachments

An owner can keep named UTF-8 text files in the encrypted assistant store,
independent of any conversation. Add these settings to an existing keyed
sessions profile, retaining any other scopes the user needs:

```yaml
sessions:
  attachments:
    max_files: 20
    max_file_bytes: 65536
    max_bytes: 524288
listener_access:
  users:
    alice: [attachments:read, attachments:write]
```

Use the original listener bearer key on direct numeric loopback. Browser,
forwarded and query-string requests are rejected. All routes require
`attachments:read`; POST and DELETE additionally require `attachments:write`.
No session ID, conversation access or model permissions are required.

| Request | Result |
| --- | --- |
| `POST /v1/attachments` with `{"name":"draft.txt","text":"First draft"}` | 201, metadata, `Location` and quoted `ETag`. No text echoed. |
| `GET /v1/attachments` | `data` array of metadata sorted by filename. |
| `GET /v1/attachments/ID` | Metadata, exact `text` and `ETag`. Unknown or inaccessible IDs return 404. |
| `DELETE /v1/attachments/ID` | Empty body and the exact `If-Match` tag. Returns 204 or 412 for missing or stale tags. |

Metadata includes `id`, `revision`, `created_at`, `name` and UTF-8 `bytes`.
The name is a case-sensitive label, never a filesystem path. Use 1 to 255
printable UTF-8 bytes without surrounding spaces, path separators or colons.
`.` and `..` are invalid. Only the two JSON fields shown are accepted;
`text` may be empty but cannot contain NUL. No paths or URLs are opened.

The three limits are positive and apply per original owner. The size caps
count text bytes. Keep `max_file_bytes` within `max_bytes` and `max_bytes`
within `sessions.quota_bytes`. The whole JSON request must also fit
`runtime.request_bytes`. A single oversized request or file returns 413.
Exceeding the count, combined text bytes or encrypted state quota returns
507 without evicting other data. An existing name returns 409. To replace
a file, delete it and upload a new one with a new ID and revision.

Attachments have no idle expiry. Reducing limits leaves existing files
readable and removable. Disabling the policy preserves data and backups.
Active sibling and rotated keys retain access. Reissued usernames do not.
No automatic inclusion in messages, search, prompts, workflows, WebChat,
forks, shares, session transfers or ownership relinks occurs.

## Storage limits

The versioned encrypted snapshot is `<assistant vault>.state`. One serving
process holds `<assistant vault>.state.lock`. Updates replace the whole
snapshot atomically, so size the store for a small local deployment. Both
`idle_ttl` and `quota_bytes` are required. Expiry is measured from creation
or the last successful change, not reads. Pinning or archiving does not exempt
a session. Expired entries are filtered at access and pruned on startup,
successful access or backup. This is not a background secure-erasure timer.
The quota covers the encrypted file. A write that would exceed it returns
507 without evicting active sessions or committing a partial turn.

## Backup and restore

Use the [offline recovery inventory](operations.md#recovery-inventory) to
check for missing core files without opening vaults. To preserve the profile,
owner links, sealed vaults and assistant state together, stop the instance
and use [core backup and restore](operations.md#core-backup-and-restore).
The following commands cover assistant data only.

Back up the **original assistant vault separately** and retain an unlock
method in a different secure location. Data archives contain no vault, unlock
file, profile, listener or provider credentials. This is not a whole-instance
backup. Backups and restore previews can run while serving.

```powershell
.\llmgw.exe -c $pool assistant backup D:\Backups\sessions.enc
.\llmgw.exe -c $pool assistant restore D:\Backups\sessions.enc
```

The preview authenticates the archive, validates its format and reports counts
for unexpired `sessions`, `notes` (including drafts and derived notes),
`private_facts`, `shared_facts`, `work_items`, `reminders` and `attachments`, whether state
exists and a revision. Restore replaces **all collections**, even when
their routes are disabled. An older archive missing a collection replaces it
with an empty one. Restoring an unacknowledged overdue reminder puts it back
in the inbox.
Stop the listener before applying. Review a new preview if the archive or live
state changed.

```powershell
.\llmgw.exe -c $pool assistant restore D:\Backups\sessions.enc --apply REVISION --rollback D:\Backups\previous.enc
```

The rollback file must be new and is verified before replacing existing
state. For an empty destination, configure the restored assistant vault and
omit `--rollback`. To revert, preview and restore the previous file using the
same procedure. Existing backups and rollback files may retain subsequently
deleted sessions, notes, facts, history, reminders and attachments. Restoring
one can bring them back, including prior recall consent, pause settings and
group data. Encrypted core archives also preserve assistant state. Apply
your retention policy to every copy, including offline and rollback files;
live deletion and maintenance never rewrite them.

## Recover an owner

The listener stores an encrypted ownership record in `<listener vault>.owners`.
Keep that file with its matching listener vault. Active sibling keys and key
rotations retain session ownership, but deleting or expiring every key ends
that identity. A new listener vault or a missing ownership file also requires
explicit recovery. Do not mix an old ownership file with a new listener vault.
Only sessions can be relinked. Notes, reminders and attachments stay with the original owner;
username-owned personal workflows are separate.

An administrator can preview former sessions for the same verified username
and relink **one** to its current active keys. Check the identity out of band
before proceeding. The preview shows IDs and dates without titles or messages.
Stop the listener before applying. The selected user's current keys and the
session revision must still match the preview. `--passphrase` unlocks the
listener vault; `--assistant-passphrase` unlocks the assistant vault.

```powershell
.\llmgw.exe -c $pool assistant relink alice
.\llmgw.exe -c $pool assistant relink alice SESSION_ID --apply REVISION
```