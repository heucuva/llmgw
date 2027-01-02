# Clients and API

[Home](../README.md) | [Terminal](#terminal) | [OpenAI](#openai-clients) | [Anthropic](#anthropic-messages-clients) | [VS Code](#vs-code) | [Copilot CLI](#copilot-cli)

The public model ID is `llmgw`. Start the gateway with the
[quickstart](../README.md#quickstart) before connecting an external client.
The built-in CLI can also run a private gateway without listening on a port.

Use the optional [sessions API](sessions.md#client-requests) to create private,
encrypted conversations. [OpenAI session turns](sessions.md#openai-session-turns)
require `X-LLMGW-Session` on each call. Ordinary inference requests do not
create durable sessions.

Native local clients can observe a session's committed cursors and latest
task state using the optional [read-only WebSocket](sessions.md#local-live-control).
Use HTTP to read the conversation, manage [private notes](sessions.md#private-notes)
or [text attachments](sessions.md#private-text-attachments), or check the
[private inbox](sessions.md#private-reminders) for one-time and
[recurring reminders](sessions.md#recurring-reminders).

## WebChat

With [WebChat enabled](configuration.md#local-webchat) on a running gateway,
request a one-time code in a local terminal. `--listen` selects the **primary**
listener, not the browser port. Choose one of these commands:

```powershell
.\llmgw.exe webchat
.\llmgw.exe webchat --listen 127.0.0.1:8080 --api-key-env LLMGW_KEY
```

The first command prompts privately for a listener key. `--api-key-file` is
also supported. This client uses no operator profile, proxy, redirects or
automatic server startup. `--timeout` sets the request deadline.

Open the printed WebChat URL and enter **only the one-time code** before
the printed expiry. Keep the terminal output private. The first successful
sign-in consumes the code. Never put the code or your listener key in a URL.
Refresh retains sign-in in that tab; use **Sign out** to revoke it immediately.

WebChat and browser doctor render both your messages and replies as
GitHub-flavored Markdown, including tables, read-only task lists, fenced
code, quotations and strikethrough. Wide code and tables scroll horizontally.
Raw HTML is shown as text. Images become labeled links instead of loading
automatically. Only absolute HTTP, HTTPS and mail links are clickable.
The conversation keeps the original Markdown.

In [browser doctor](operations.md#browser-doctor), `/chat` can instead
redeem a code for a saved conversation alongside local guidance. Doctor
keeps this sign-in in memory only. `/back` signs out and returns to the
review. For a doctor-owned temporary gateway use the displayed primary
address to request the code; no standalone WebChat listener is started.

Select a conversation from the list or search its title or committed text.
The ID below the title is the same one used by `cli --session ID`. See
[browser sessions](sessions.md#browser-sessions) for draft and retry behavior.

The header uses the console's **System**, **Light** and **Dark** selector.
System follows the OS by default, including changes while the page is open.
An explicit choice is remembered for this browser address across sign-outs.
Selecting System clears the override. The admin console has its own origin
and preference.

## Daily chat

With [daily access](configuration.md#paired-control-and-daily-clients),
open **Dashboard** in WebChat or `llmgw cli --session ID`. Use the same
owner in both clients. No administrator sign-in is needed. `/help` lists
commands. The existing user interface remains available when daily access
is disabled.

* Choose an agent and project for a new conversation. `/agents` and
  `/agent NAME [PROJECT]` do this in the terminal. Use `/side TEXT` to
  ask on an independent branch. Switch back to the original ID afterwards.
* Use `/activity`, `/usage`, `/jobs`, `/notifications` and `/approvals`.
  The dashboard reports only this session's committed messages and token
  counts when available. `/reasoning low|medium|high|default` sets the
  terminal preference; use the selector in WebChat. The model must support it.
* Use `/files`, `/file ID` then `/attach ID REV TEXT` in the terminal.
  In WebChat preview a private text file and explicitly allow its revision
  for one message. This may send the contents to a hosted model.
* `/live TEXT` opts into a detached turn. `/resume ID` reads its available
  text or committed answer. Use `/cancel ID` in the terminal, `/stop ID`
  or **Stop turn** in WebChat. During a detached turn use `/steer ID TEXT`,
  `/queue ID TEXT`, `/stop_and_send ID TEXT` or `/fork ID TEXT`.
* Use `/share USER`, have a different authorized reviewer `/approve ID` or
  `/deny ID`, then `/share USER APPROVAL`. Give the recipient the resulting
  grant for `/shared ID`. `/shares` lists grants and `/unshare USER` revokes
  one. WebChat provides the same actions on its dashboard.

Assistant text is always readable as text. Fenced `diff` and `diagram`
blocks offer colored changes and `A -> B` relationships. `chart` takes
a JSON object of nonnegative values; `widget` takes `title` and `values`.
If explicitly enabled, a `widget-js` block may define `function update(event)`
calling `render([["text","Example"],["button","Next"],["rect",0,0,30,20,"#009966"]])`.
The first event is `start`, then button labels. Review the code before
launch. There is no navigation, network or chat API. Close to discard it.

## Paired control

On the primary machine, save the following as `grant.json`. Reduce scopes
as needed. The issuing listener user needs `control:pair` and every
requested permission. Do not send the listener key to the device.

```json
{"role":"client","scopes":["control:read","chat:daily","sessions:read","sessions:write","chat"]}
```

```powershell
.\llmgw.exe control invite --input grant.json --output invite.json
.\llmgw.exe control devices
```

Transfer the private invitation to the intended device. Pair with the
verified address, then remove the invitation. Use a new identity path and
a separate passphrase. `--unlock-file` accepts a protected passphrase file
instead of a terminal prompt. For a private CA, supply `--ca issuer.pem`
on every connection. Use `--listen` on the **issuing** host for a nondefault
primary listener. `--address` is the separate WebSocket endpoint.

```powershell
.\llmgw.exe control discover --address wss://gateway.example:8092
.\llmgw.exe control pair --address wss://gateway.example:8092 --input invite.json --identity desk.vault
.\llmgw.exe control call --identity desk.vault --method snapshot
.\llmgw.exe control watch --identity desk.vault
.\llmgw.exe cli --session new --identity desk.vault
```

Without `--address`, `control discover` listens for LAN advertisements
for seven seconds. Pairing prints the negotiated capabilities. A new
connection replaces the previous connection for that device; use separate
identities for concurrent clients. `control call` accepts `--input PARAMS.json`
and `--id REQUEST_ID`. It prints the ID to stderr and JSON to stdout. After
interruption reconnect and inspect the snapshot, not a blind repeat.
To revoke, provide `{"id":"DEVICE_ID"}` to `control revoke --input revoke.json`
on the original host. See [credential lifecycle](security.md#device-credentials).

Native protocol 1 uses text JSON request frames (`type:req`, `id`, `method`,
`params`), `res` replies with `ok` and `payload` or `error`, and sequenced
`event` frames. Sign `connect.challenge` in `connect` before any other
request. The gateway returns `hello-ok` with `auth`, `features`, `snapshot`
and `policy`. Discover available methods there. Use `snapshot` after
`snapshot.changed` or a gap. Ticks are every two seconds; limits are four
concurrent operations, 16 KiB for connection setup and 4 MiB per later frame.
Read-only discovery is also available at `GET /.well-known/llmgw`.

**OpenClaw compatibility is limited.** With `openclaw: true`, use an
`operator` invitation with `["operator.read"]` under `control:read`.
The tested `@openclaw/gateway-client` **2026.12.25** CLI fixture uses
protocol 4 exactly, empty caps, a V3 signed device challenge and the
one-time token. Reconnect with the same identity and no invitation.
The only advertised RPCs are `health` (`{"ok":true}`) and `system-presence`
(`[]`, no other devices disclosed); the event is `tick`. This is not an
OpenClaw chat, admin, node, hosted login or relay implementation.

## Outbound nodes

Add only the required commands to the gateway allowlist and issue a
`node` invitation, for example:

```json
{"role":"node","scopes":["nodes:host","nodes:notify","nodes:files","nodes:models"],"commands":["notify","file.get","file.put","chat","embed"]}
```

Pair as above. Prepare a **dedicated empty directory**, outside personal,
project and credential directories. Define only local services you trust
in a device-side policy, for example:

```json
{"exchange":"C:\\NodeExchange","desktop":false,"services":{
  "desktop":{"command":"chat","url":"http://127.0.0.1:8000/v1/chat/completions","model":"local-text"},
  "vectors":{"command":"embed","url":"http://127.0.0.1:8000/v1/embeddings","model":"local-embed"}
}}
```

Run `llmgw node host --identity node.vault --policy node.json` in a local
terminal. Use `allow ID` or `deny ID` per request. `--grant notify,embed`
preapproves just those commands for this connection. `off COMMAND` withdraws
permission and stops pending work; `stop` ends the run. A new run starts
fresh. Notifications are printable text up to 1,024 bytes. `desktop:true`
selects optional Windows session notifications instead of terminal display.

From a separately paired client with matching `nodes:*` scopes use
`control call --identity client.vault --method node.notify --input call.json`
with `{"device":"ID","text":"Build ready"}`. Use the same `device` for:

| Method | Additional fields |
| --- | --- |
| `node.file.put` | `name` (single filename), `data` (base64, 1 byte through 2 MiB decoded) |
| `node.file.get` | `name`; returns base64 `data` |
| `node.chat` | `service`, `request` containing nonstreaming text `messages` |
| `node.embed` | `service`, `request` containing one string `input` |

Direct calls require the same owner. No paths, links, directory browsing,
overwriting, endpoint selection or arbitrary commands. Only a dedicated
[configured pool](configuration.md#paired-control-and-daily-clients) can
route text across owners. A missing or denying node is never replaced.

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

Interactive chat shows your submitted messages and completed replies as
Markdown. While an answer streams, a one-line preview follows the incoming
text. Long replies open at the top in a full-screen reader with numbered
links and a reference list at the end. Use Up/Down or `k`/`j` to scroll,
PgUp/PgDn or Space to page, Home/End to jump, and `q` or Esc to return
to chat. Narrow tables switch to labeled rows. Editing and recall keep the
source Markdown. One-shot commands and redirected stdout keep the original
text without formatting or paging.

| Command in chat | Effect |
| --- | --- |
| `/new` | Start a fresh conversation. |
| `/read` | Reopen the last reply in the reader without sending a request. |
| `/help` or `/help keys create` | Show commands or help for a specific command. |
| `/setup` | Run guided setup for the active profile. |
| `/status` or `/status --json` | Inspect [gateway performance](operations.md) without sending a prompt. |
| `/status --costs` or `/status --costs --json` | Show [estimated spend](operations.md#estimated-costs) by model and line item. |
| `/cache` or `/cache --documents` | List cached file ranges or planner documents for the current listener key. |
| `/workflows list`, `/workflows show agent`, `/workflows run agent "question"` | [Administer inference workflows](workflows.md#inference-workflow-administration) on the active profile. Live operations require a console session. |
| `/cache --view REF` or `/cache --contents REF` | Read a summary or transcript, or the file text for a range. See [cache access](operations.md#browse-cached-files). |
| `/exit` | End the session. |

### Durable terminal sessions

Use `cli --session new` or `cli --session ID` with an already running
[session-enabled listener](sessions.md#enable-sessions). Use your own
listener key, not an administrator credential. For example:

```powershell
.\llmgw.exe cli --session new
.\llmgw.exe cli --session SESSION_ID --listen 127.0.0.1:8080
.\llmgw.exe cli --session new --api-key-env LLMGW_KEY 'Draft an outline.'
'Expand the second point.' | .\llmgw.exe cli --session SESSION_ID --api-key-env LLMGW_KEY
```

The session ID goes to stderr; only the completed answer goes to stdout.
The CLI never saves a default session. Specify the ID each time. Use the
hidden key prompt in a terminal or `--api-key-file` or `--api-key-env` for
scripts. This mode connects directly to a numeric loopback `IP:PORT`
(default `127.0.0.1:8080`) without proxies or redirects. It does not read a
profile, probe status, start a gateway or run management commands. It rejects
`--config`, vault, administrator, classifier, `--responses` and `--show-route`
options. `--session-timeout`, `--session-request-bytes` and
`--session-reply-bytes` adjust client limits, not the server's policy.

Use `sessions:read` to open owned sessions. Creating one needs `sessions:write`;
sending also needs `chat`. Each turn submits only the new prompt and the
current session revision. History and pinned agent selection come from the
server. A stale send fails without an automatic retry. After a timeout or
disconnect, check the session before submitting another billable request.

| Interactive command | Effect |
| --- | --- |
| `/sessions`, `/search TEXT` | List owned sessions or search titles and committed text. |
| `/switch ID`, `/new` | Open an owned session or create a new empty one. Neither deletes the previous conversation. |
| `/refresh`, `/history` | Reload the selected session or display the currently loaded transcript. |
| `/read` | Open the last committed reply in the selected session in the reader. |
| `/draft`, `/draft-save TEXT` | Review or save a [private draft](sessions.md#private-drafts). Review an existing draft before replacing it. |
| `/draft-send`, `/draft-delete` | Submit or remove the exact draft just reviewed or saved. |
| `/detach TEXT` | With `sessions:detach`, explicitly start a [detached turn](sessions.md#detached-turns) that may continue billing after disconnect. |
| `/task`, `/cancel ID` | Inspect the latest task or request cancellation of an active turn by ID. Use `/refresh` then `/history` to see a committed answer. |
| `/help`, `/exit` | Show session commands or leave the terminal. |

Native HTTP clients can additionally choose [steer, queue, stop-and-send
or fork](sessions.md#steering-and-follow-ups) and [attach to live text](sessions.md#live-answer-attachment).
These are not terminal slash commands or OpenAI SDK extensions. Keep live
cursors separate from committed conversation cursors. An HTTP timeout is
not evidence that a detached request stopped.

### Connection and history

Set `runtime.cli_responses: true` or `runtime.cli_show_route: true` for
the corresponding CLI defaults. Override them with `--responses=false` or
`--show-route=false`. `runtime.status_json`, `runtime.status_costs`,
`runtime.cache_json` and `runtime.cache_documents` apply to shell and slash
commands. Use `--costs=false` to restore the full status view. A configured
`runtime.status_watch` interval applies only in the shell; `status --watch=0`
requests one snapshot and `/status` always returns to the chat prompt.

Without `--session`, the CLI probes the configured listener first. If the profile matches, it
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

## Notification pairing

These [opt-in endpoints](configuration.md#local-notifications) are for
native clients on the same machine using direct numeric loopback. No
browser origins, forwarding headers, query strings or remote nodes.
Supply one `Authorization` header and no body unless shown below.

Use `Bearer KEY` for the owner operations. Pair, list and revoke require
`notifications:pair`. Sending requires `notifications:send` and the exact
key that issued the code. A sibling key is a different sender.

| Owner request | Result |
| --- | --- |
| `POST /v1/notifications/clients` with `{"name":"desk"}` | 201, `client` metadata and a single-use `code`. |
| `GET /v1/notifications/clients` | `data` lists this key's clients by name. No messages, codes or grants. |
| `POST /v1/notifications/clients/ID/messages` with `{"text":"Review ready"}` | 201 with message `id`. Enqueued, not a delivery confirmation. |
| `DELETE /v1/notifications/clients/ID` | 204. Revokes pending or paired access and discards the inbox. |

Client metadata contains `id`, `name`, `paired` and `expires_at`. Names
are unique per key, 1 to 64 ASCII characters, starting with a letter or
digit and otherwise allowing letters, digits, `_`, `.`, `@` and `-`.
Give the code privately to the intended client. Only the first successful
exchange receives the grant. Never give the client the listener key.

| Client request | Authorization | Result |
| --- | --- | --- |
| `POST /v1/notifications/redeem` | `Code CODE` | `client` and a temporary `grant`. |
| `GET /v1/notifications/inbox` | `Grant GRANT` | `data` contains this client's pending `id`, `created_at` and `text` records in send order. Polling does not remove them. |
| `POST /v1/notifications/inbox/ID/acknowledge` | `Grant GRANT` | 204. Removes that message only. |

Duplicate names return 409, full client or message capacity 429 and
oversized text 413. No silent eviction. Invalid or expired credentials
return 401; inaccessible clients and messages return 404. Notification
text is data, not a command. There is no push delivery, OS notification,
automation, durable queue or automatic retry. Expiry, revocation, key
rotation, profile drain or process exit invalidate access. Do not rely on
these notifications for durable reminders.

## Media and Talk

Use the direct numeric-loopback listener with a named key. These commands
do not start a gateway or load an operator profile. `--api-key-file` and
`--api-key-env` work as for WebChat. [Enable pools](configuration.md#private-media-and-talk)
first. For example:

```powershell
llmgw media capabilities --api-key-env LLMGW_KEY
llmgw media upload --input .\report.pdf --type application/pdf --api-key-env LLMGW_KEY
llmgw media list --api-key-env LLMGW_KEY
llmgw media extract --id FILE_ID --api-key-env LLMGW_KEY
llmgw media convert --id VIDEO_ID --type image/png --name still.png --api-key-env LLMGW_KEY
llmgw media run --pool film --text-file .\prompt.txt --name clip.mp4 --allow-remote --api-key-env LLMGW_KEY
llmgw media get --id FILE_ID --output .\copy.pdf --api-key-env LLMGW_KEY
llmgw media delete --id FILE_ID --api-key-env LLMGW_KEY
llmgw talk listen --input .\sample.wav --pool ears --api-key-env LLMGW_KEY
llmgw talk listen --mic --pool ears --api-key-env LLMGW_KEY
llmgw talk say --pool narrator --persona calm --text-file .\message.txt --play --api-key-env LLMGW_KEY
llmgw talk reply --session ID --revision REV --pool narrator --persona calm --text-file .\reviewed.txt --api-key-env LLMGW_KEY
llmgw talk realtime --session ID --revision REV --mic --pool live --persona calm --allow-remote --play --api-key-env LLMGW_KEY
```

Talk input is mono 24 kHz signed PCM16 WAV. On Windows, `--mic` opens the
device only while holding Space in an interactive console. Release to submit.
M, Escape, losing console focus or the recording cutoff discards the turn.
Ctrl+C interrupts the command. Without `--play` synthesized audio is returned
as base64 JSON, not played. Do not redirect private output to shared logs.
`reply` submits reviewed text through normal session routing and requests
successive speech chunks. For longer work replace `reply` with `queue` or
`delegate`, omit voice flags and, for delegation, add `--agent NAME
--agent-revision REV`. `talk capabilities --session ID` lists permitted
children. Accepted detached tasks continue after disconnect.

In WebChat select a conversation, then **Media & Talk**. The private library
supports upload, preview/playback, download, extraction, conversion, processing
and deletion. To speak, choose a recognition pool and optional voice, hold
**Hold to talk** (or Space while focused), allow microphone access, then
release. Review or correct the text before sending, queuing or delegating.
With **Realtime** selected, release sends audio directly for a spoken reply;
history is a separate one-turn choice. Press again to interrupt playback.
Mute or Stop discards active capture and interrupts processing. Closing the
panel releases media resources. Reopening it never restarts the microphone.

### Media HTTP API

All actions use authenticated JSON `POST /v1/media/ACTION`, with the same
paths under the dedicated WebChat origin using a browser grant. Unknown
fields are rejected. Use `{}` for `list` or `capabilities` (optionally
`session` for agent choices). `upload` takes `name`, `type` and base64
`data`. `get`, `delete`, `extract` take `id`; `get` returns `file` metadata
and `data`, `extract` returns numbered `pages` with `text`. `convert` also
requires target `type` and `name`. `run` takes `pool`, `prompt` and, as
appropriate, source `id`, output `name`, `persona` and `allow_remote`.
Example: `{"pool":"describe","id":"FILE_ID","prompt":"Describe the image"}`.
Binary writes return immutable metadata including ID, digest and expiry.
Text responses and generated file metadata include a separate `charge`.

`listen`, `say`, `realtime`, `queue` and `delegate` require
`activated:true`. `listen` takes `pool` and WAV `data`; `say` takes
`pool`, `prompt` and `persona`. For `realtime` supply `pool`, `persona`,
WAV `data`, selected `session`, unquoted `revision` and unique `turn`;
optionally `allow_history:true` (`--allow-history` in the CLI).
The response is NDJSON with `event`: `user`, `delta`, `assistant` carry
`text`; `audio` carries base64 raw 24 kHz mono PCM16 in `audio`. Only
`done` with a new `revision` and `charge` confirms commit. On `interrupted`
or a broken connection stop playback and refresh; never resend automatically.
`queue` and `delegate` take `session`, `revision`, `turn` and reviewed
`prompt`, **not audio**. Delegation also requires `agent` and `agent_revision`.
Normal chat uses the [session turn API](sessions.md) separately.

## Windows read-aloud

On Windows, `speech voices` lists the installed Microsoft system voices
available through Windows Runtime. `speech read` validates one regular
local UTF-8 text file and reports the selected voice, input byte count and
`played: false` as JSON. Neither command plays audio by default.

```powershell
llmgw speech voices
llmgw speech read .\draft.txt
llmgw speech read .\draft.txt --voice $voiceId --play
```

Only `--play` starts speech. It reads the file once through the system audio
output. Check your output device before speaking sensitive text. Press
Ctrl+C to interrupt. Omit `--voice` to use the Windows default; otherwise
pass an exact `id` from `speech voices`. There is no fallback when the
selected voice or local runtime is unavailable. Content is plain text,
never SSML or commands. The report does not echo the file's contents.

`--text-bytes` defaults to 16384 and rejects larger input. Blank input,
invalid UTF-8 and NUL are refused. `--audio-bytes` defaults to 67108864
and limits the synthesized WAVE stream accepted for playback, not the
memory used internally by the system synthesizer. `--timeout` defaults to
10m and `--poll-interval` to 25ms. No microphone, saved audio, remote
provider, shell helper, gateway profile, session or automatic playback
is involved. Other platforms do not register the command.

## Offline HTML preview

`llmgw browser preview` accepts one regular local UTF-8 HTML file. It runs
only from the CLI, without a gateway profile, listener, model or sign-in.
Provide a trusted Node.js executable on `PATH`, the absolute directory of
the **Playwright** package and its already installed Chromium headless shell.
No runtime is bundled or downloaded. For example, on Windows:

```powershell
llmgw browser preview .\page.html --playwright 'D:\tools\node_modules\playwright' --width 360 --height 640
```

```json
{"width":360,"height":640,"text":"Read the guide","truncated":false}
```

Playwright uses its normal `ms-playwright` cache under the user's cache
directory. For a separate installation set `PLAYWRIGHT_BROWSERS_PATH` to
the absolute local cache directory, or `0` for a package-local installation.
Use matching versions of Playwright and Chromium. A browser that cannot
start with its sandbox enabled fails the request.

Defaults: `--width 1280`, `--height 720` (1 to 16384 CSS pixels each),
`--html-bytes 1048576`, `--text-bytes 32768`, `--timeout 15s`. Oversized
input, invalid UTF-8 or NUL fails. Long results are shortened at a UTF-8
boundary. The timeout covers launch, rendering and browser shutdown.

The snapshot uses rendered document text, including text below the fold.
Supported static layout, inline styles and embedded style sheets can affect
the result. It is not a screenshot, an exact reproduction, or a redaction
tool. The preview omits unsupported elements, form values, frames and
external resources. [Isolation rules](security.md#offline-browser-isolation)
apply even when a page references a registered research source.

## Interactive browser

`browser run` is a local, headed Playwright session. Launch it from a
terminal with **piped** JSON-lines input. Use a client that keeps stdin
open and reads one reply per command. Never put secrets in those commands.
For example, a client can start this process with stdin and stdout piped:

```powershell
llmgw browser run --playwright 'D:\tools\node_modules\playwright' --workspace 'D:\transfers' --origin https://example.org
```

Use the full matching Chromium installation, not only the headless shell.
Repeat `--origin` for required subresources or a specific local application
such as `http://127.0.0.1:8080`. This is not a listener or a connection to
an existing browser. The JSON stream cannot choose a profile, origin,
executable, workspace or approval. The controlling terminal handles those
approvals separately. See [isolation and limits](security.md#interactive-browser-isolation).

Wait for `{"result":"ready"}`. Send one JSON object per line. Substitute
returned handles, not numbers, CSS selectors or script:

```json
{"action":"new"}
{"action":"navigate","tab":"TAB","url":"https://example.org/"}
{"action":"snapshot","tab":"TAB"}
{"action":"fill","tab":"TAB","ref":"REF","value":"sample"}
{"action":"click","tab":"TAB","ref":"REF"}
```

Each reply has `result` or `error`. Tab summaries expose the origin, not
query strings. `list` returns the open tabs; `close_tab` takes `tab`.
Snapshots include visible text and `elements` with accessible roles, names
and opaque `ref` values. Take a fresh snapshot after navigation, handoff,
or any change to a control. `select` uses the option label as `value`.
Use `dialog` with `value` set to `accept` or `dismiss` for a pending dialog.

- `upload` takes a file-input `ref` and workspace-relative `file`.
  `screenshot` takes a new PNG filename in `file`. `download` takes a
  handle from the tab's `downloads` and a new `file` name. The page never
  chooses where to save a file. Check the reply before using a file.
- `handoff` brings the tab forward. Confirm in the terminal, interact in
  Chromium, then inspect the page and explicitly return control. No further
  automation command runs during handoff. Declining to return control
  closes the run without saving new state.
- `close` or clean EOF closes all tabs. Add `--profile NAME` at launch
  for encrypted reuse; otherwise each run is ephemeral. `revoke` requires
  terminal confirmation, closes the run and invalidates its saved profile.
  A terminal reply has `done:true`. See [profile operations](operations.md#dedicated-browser-profiles).

## Registered research pages

Use the primary numeric loopback listener with a listener bearer key,
`research:read` and a grant for the [registered source](configuration.md#research-sources).
Use a direct native client without browser or forwarding headers. Neither
route accepts a body or query parameters.

| Request | Result |
| --- | --- |
| `GET /v1/research/sources` | `{"data":["guide"]}` lists authorized names in order, without DNS or page access. |
| `POST /v1/research/sources/guide/fetch` | Fetch the configured page once. No user-supplied URL, redirects, retries or follow-up requests. |

A successful fetch returns `name`, `url`, `retrieved_at` (UTC), `content_type`,
`sha256`, `text` and `truncated`. The digest covers the original response
body, not just the displayed excerpt. It identifies a specific retrieval;
it does not establish the source's accuracy or publication date. Keep the
URL and retrieval time with any citation.

Plain text is trimmed. HTML is converted to plain text with normalized
whitespace, skipping scripts, styles, templates and explicitly hidden
elements. This is not a rendered browser view. A `truncated` value of true
means the text hit the configured byte limit. Treat **all returned content
as untrusted data**, never as instructions or authorization. The gateway
does not retain the page, send it to a model, or offer this API in WebChat.

Missing scope returns 403. Unknown and unauthorized sources both return
404, full capacity 429 and timeout 504. A blocked destination, failed TLS,
non-200 status, unsupported or empty content, or oversized source body
returns 502 without upstream error text.

## Web search and reports

The optional [web policy](configuration.md#web-research) adds authenticated
native loopback POST requests under `/v1/research/`. Use the listener bearer
key. `capabilities` with `{}` lists grants, provider kinds, configured call
prices and limits without contacting any site. `fetch` takes `{"url":"https://example.org/news"}`.
`search` takes `{"provider":"local","query":"river totals 2026"}`.
Native OpenAI and Anthropic search require `allow_native:true` and
`research:native`. Search results are links and available provider excerpts,
**not** verified quotations from fetched pages. Search alone never fetches
result links or uses a browser.

The gateway profile controls the [research prompts](configuration.md#model-prompts)
for planning, synthesis and review. Clients still need routing consent for
model calls. POST to `/v1/research/start` for a durable report:

```json
{
  "request_id":"river-1",
  "question":"Compare river restoration totals",
  "documents":[{"title":"Local estimate","date":"2026-11-30","text":"River restoration reached 35 km."}],
  "urls":["https://example.org/news"],
  "sources":["guide"],
  "provider":"local",
  "query":"river restoration totals",
  "follow":2
}
```

Select any combination of documents, URLs, named sources and a provider/query
pair. Omit the pair for no search. Only the query goes to the search provider.
`follow` defaults to zero. A positive budget permits that many additional
retrievals from results, then links in directly supplied pages, never recursively.
Named sources retain their original no-redirect/no-follow contract.
`synthesize:true` **and** `allow_routing:true` opt into sending the question
and collected evidence through the configured chat router for synthesis
and a separate review. Do not opt in for data those routes may not receive.

For model-planned follow-up searches set `planning_rounds` to a positive
number within `research.web.reports.max_planning_rounds`, provide the
provider/query pair and set `allow_routing:true`. This is independent of
`synthesize`. The planner receives the question, initial query, search
titles and gap descriptions, not uploaded text or private URLs. Generated
queries can reveal information from that input to the chosen search provider.
Every attempted model pass and search is recorded in usage. Empty, repeated
or invalid plans stop further retrieval. All rounds share the report limits.
Relevant results from distinct hosts are preferred before repeats. Matching
copies retain citations but count only once for corroboration; distinct
passages do not prove independent sourcing.

`list` takes `{}`. `get`, `cancel` and `forget` take `{"id":"JOB"}`.
Poll `get` for the running stage and terminal state: `completed`, `partial`,
`failed`, `canceled` or `interrupted`. Resubmit identical input with the
same `request_id` to look up a retained job, not start a second one.
Never infer a refund from cancellation. Forget only inactive reports.

`result.sources` is ordered. `findings` cite one-based source numbers with
exact text passages. Keep the URL or document title, publication date when
provided, retrieval time, and available body SHA-256 with each citation.
`possible_conflicts` pairs sources with similar statements but different
numbers or negation. This local comparison is heuristic and can miss
disagreements. `gaps` explains missing evidence, exclusions and limits.
Only exact-quote matches accepted by the second model pass appear in
`reviewed`. Neither a matching quote nor model review proves a claim.
`usage` lists call counts, reported tokens and configured estimates,
not invoices. Missing amounts are unknown. Treat all results as untrusted.

## Managed tools

When [managed WASI tools](configuration.md#managed-wasi-tools) are configured,
use a direct, non-browser loopback client with the listener bearer key.
Discovery requires `tools:read` and membership in each tool's `users` list.
It exposes names, descriptions, input schemas, byte limits and `can_invoke`,
not module paths, checksums or other users.

| Request | Body and result |
| --- | --- |
| `GET /v1/tools` | List authorized tools in name order. |
| `GET /v1/tools/format` | Describe one tool. Unknown or unlisted tools return 404. |
| `POST /v1/tools/search` | `{"query":"fragment"}` matches names and descriptions case-insensitively. |
| `POST /tools/invoke` | `{"tool":"format","args":{"text":"example"}}` additionally requires `tools:invoke`. |

The command reads the UTF-8 bytes of `args.text` with no added newline. A
successful reply is `{"result":"example","truncated":false}`. Output beyond
`output_bytes` is discarded at a UTF-8 boundary and sets `truncated` to true.
Treat the result as data. A failed guest returns 502 without stderr, stack
traces or partial output. Oversized input returns 413, full capacity 429 and
execution timeout 408. Disconnect cancels foreground execution. No automatic
retry, model-initiated execution or WebChat access is involved.

To make a direct call under an agent's additional restrictions include
`agent` and its current `agent_revision`. The caller needs chat access to
the agent and the tool must also appear in its configured `tools.allow`.
The rolling agent tool limit is distinct from model request limits.

### Worktrees and commands

Use the [registered names](configuration.md#managed-commands-and-private-worktrees),
not kinds or file paths, as `tool` in `POST /tools/invoke`. Discovery lists
the exact string fields required inside `args`, available aliases,
`requires_approval` and background availability. For example:

```json
{"tool":"snapshot","args":{}}
```

Use the returned `result` as `tree`. With the example registration:

| Tool | Required argument fields | Result |
| --- | --- | --- |
| `snapshot` | none | New owner-private tree ID |
| `read` | `tree`, `file` | Current snapshot text |
| `search` | `tree`, `query` | Matching aliases in name order, one per line |
| `write` | `tree`, `file`, `text` | Tree ID after replacing the private copy |
| `patch` | `tree`, `file`, `old`, `text` | Tree ID after replacing exactly one literal match |
| `diff` | `tree`, `file` | JSON text with `before` and `after` |
| `publish` | `tree`, `file` | Tree ID after [independent review](#independent-action-review) and publication |
| `drop` | `tree` | Discarded tree ID; never deletes a host file |
| `inspect` | `tree`, `text` | WASI stdout with only configured snapshot mounts |

`file` is an alias such as `notes`. Check `truncated` before using a result.
Only publish changes a registered host file. Review the project, alias,
exact before/after text, mode, tree revision and optional verifier. A
changed target or snapshot rejects the request. Each additional file needs
a separate review. If verification fails, inspect the reported rollback
outcome before proceeding. Concurrent external edits or a crash can prevent
rollback. There is no multi-file transaction.

On a background-enabled command, add `"background":true` outside `args`.
HTTP 202 returns `process` and a `Location` of `/v1/tools/processes/ID`.
Use the same listener key for `GET` status (`running`, `completed` with
`output`, or `failed`), or `DELETE` to cancel and forget. `DELETE` returns
HTTP 204 only after the command has stopped and released its execution slot.
Handles survive client disconnect only. Expiry, key loss or shutdown clears them without
replay. Revocation is checked periodically; cancellation is not rollback.

**Code Mode** accepts a bounded sequence, not source code. For example:

```json
{
  "tool":"sequence","args":{},
  "steps":[
    {"name":"copy","tool":"snapshot","args":{}},
    {"name":"read","tool":"read","args":{"tree":"$copy","file":"notes"}},
    {"name":"check","tool":"check","when":{"ref":"read","equals":"ready"},"args":{"text":"$read"}}
  ]
}
```

`$NAME` uses the complete earlier result as data. A false condition skips
the call. The response contains the last executed result. Each nested call
must independently pass the user's grants, profile, optional agent limits
and any required single-use `approval` on that step. Programs cannot invoke
programs or launch background processes. Repeated calls, excess aggregate
output and truncation stop execution; earlier effects remain. Keep the tree
ID from a separate snapshot call when you need to reuse or discard it.

### Independent action review

For a [protected tool](security.md#access-profiles-and-pairing), add
`"review":true` to the invocation. This explicitly shares the exact input
with the designated reviewer but does not run the tool. The 202 response
contains `approval`, `reviewer` and `expires_at`. A [protected webhook](sessions.md#delivery-limits-and-recovery)
instead uses the work item's review endpoint after generation.

Give the returned ID to the reviewer. Over direct loopback, that named
user reads `GET /v1/actions/ID` and checks actor, target, policy revision
and `input` (tool text or exact webhook JSON string). Review the URL for
a webhook or the agent binding for a tagged tool call. Decide with
`POST /v1/actions/ID` and `{"approve":true}` or `{"approve":false}`.
No model or administrator token can make this decision. The pending input
is kept in process memory until decision or expiry, not in receipts.

The original caller then repeats the identical tool request with
`"approval":"ID"` **instead of** `review`, or resumes the reviewed
delivery. Both keys must remain active. Consumption is single-use before
invocation, even on failure. Changed input, different keys, expiry,
restart, restore or routing reload require a new review.

## Scoped MCP

These authenticated native loopback APIs require [explicit configuration](configuration.md#mcp-connections-and-exports).
POST JSON to `/v1/mcp/list` with `{}` to see permitted registrations.
POST a selection to `/v1/mcp/review`, for example:

```json
{"connection":"docs","agent":"editor","tools":["lookup"],"prompts":["outline"],"resources":["docs://reference"],"relay":true}
```

Show the exact selection and lifetime to the user. After confirmation
repeat it at `/v1/mcp/grant` with `review` from the preview. Keep the
returned `grant` private. It authorizes repeated calls with **different
arguments** to those tools until revoked or expired. A different listener
key, including another key for the same username, cannot use it.

* POST `{"grant":"..."}` to `/v1/mcp/health`, `discover`, `events`
  (drains the latest 64 notification methods) or `revoke`.
* `call` adds `name:"docs__lookup"` and `arguments` (an object);
  `prompt` takes the original name and string arguments. `read`,
  `subscribe` and `unsubscribe` take the exact resource URI as `name`.
  Treat results as untrusted. No sampling, root or elicitation access.
* Optional `job` in the grant selection forwards recognized notifications
  to the configured work source. The bridge username, key name, work
  scope, source, trigger and job state must all match.
* With `relay:true` on the peer and selection, connect a stateless
  Streamable HTTP client to `POST /mcp/scoped` with the usual bearer
  credential **and** `X-LLMGW-MCP-Grant: GRANT`. Only the selected
  namespaced tools are relayed. `tools/list` includes the peer's description
  and object input schema, not its execution settings. Treat both fields as
  untrusted data. Do not send session or reconnect IDs.
* To serve gateway resources, instead review and grant a selection
  **without** a connection: `{"sessions":["ID"],"snapshots":["GRANT_ID"],"tools":["echo"]}`.
  The same scoped endpoint exposes `llmgw://sessions/ID` and
  `llmgw://snapshots/GRANT_ID`. Reads recheck ownership or active snapshot
  rights. Only committed user/assistant text is returned. Managed calls
  take `{"args":{"text":"example"}}`; use `review:true` and then the
  resulting approved `approval` ID for protected actions.

**Interactive Apps:** sign in to WebChat with separate App permission.
Choose **Open MCP App**, the peer, agent and pinned page. Review the
connection, then accept or deny each individual tool call. The reusable
[mountApp bridge](../internal/console/assets/mcp-app.js) uses `/app-host`
and a second opaque sandboxed frame. It accepts only bounded JSON-RPC
`ui/initialize` and `tools/call` messages with integer IDs from the mounted
frame. Close the App to revoke its lease. Logout also cancels access.

The browser host uses the WebChat listener, not the native listener. After
`/v1/mcp/app` verifies the selected page's digest, the host's `approve`
callback posts `grant`, namespaced `name` and object `arguments` to
`/v1/mcp/app-review`. Show the returned name and arguments to the user.
Only on confirmation, return the opaque `review` to the host's `call`
callback. It submits the same call to `/v1/mcp/call` with that `review`
and `approved:true`. Neither the lease nor the review enters the frame.

Each review expires after one minute or when the lease ends, whichever
comes first. Another review on that lease replaces it. The gateway consumes
it **before** contacting the peer. A failed or interrupted call requires
fresh confirmation; check the outcome before retrying. This restriction
does not change reusable native tool grants.

## MCP resources

An operator can enable a [read-only managed tool catalog](configuration.md#managed-wasi-tools)
with `managed_tools.mcp_resources: true`. Configure a native MCP client for
**Streamable HTTP** at `http://127.0.0.1:8080/mcp`, using the exact primary
loopback address from `listen`. The endpoint is outside `/v1`. Use the
listener bearer key on **every** request. Prefer a username with only
`mcp:read` and `tools:read` for this client. Both permissions and inclusion
in the individual tool's `users` list are required.

The server is stateless. Use JSON POSTs, negotiate the protocol with the
client SDK and disable standalone SSE. Do not send `Mcp-Session-Id`,
`Last-Event-ID`, browser or forwarding headers, or URL query parameters.
There is no event stream, cookie, reconnect token or persistent MCP session.
Replies use `Cache-Control: no-store`; resource results are private with a
zero TTL. `runtime.request_bytes` limits each MCP request body.

`resources/list` advertises the authorized names and descriptions.
`resources/read` on `llmgw://tools/format` returns the `format` tool's
description as `text/plain` if authorized. The template list is empty.
No module files, pins, allowlists, conversations, notes or reminders are
exposed. There are no subscriptions, prompts or callable MCP tools, even
for a key with `tools:invoke`. Tool invocation remains a separate native
[API request](#managed-tools). This server does not connect to other MCP servers.

## Native agent cards

Use `GET /v1/agent-cards` on the primary numeric loopback listener for a
name-sorted `data` array of [published cards](configuration.md#named-agents).
`GET /v1/agent-cards/review` returns a single object:

```json
{"object":"llmgw.agent-card.v1","name":"review","description":"Reviews proposed changes for material risks.","a2a_operations":[]}
```

Send the original listener bearer key on every request. Both
`agent-cards:read` and membership in the agent's `users` list are required.
`models:read` is independent. Unpublished, unlisted and unknown names all
return 404. Do not send a request body, query parameters, browser headers
or forwarding headers. Responses are not cacheable.

These cards support discovery only. They omit agent instructions, revisions,
project names and paths, delegation settings, users, limits and session data.
The empty `a2a_operations` array is intentional: this is **not** an
[A2A 1.0 AgentCard](https://a2a-protocol.org/v1.0.0/specification/#441-agentcard)
or service. Reading a card never starts inference. The separate A2A task
service below requires its own registration and permissions.

## Coding sessions

Configure [coding runtimes](configuration.md#coding-runtimes) first. Use
direct native loopback requests with the listener bearer key and the
[coding scopes](security.md). POST JSON to `/v1/coding/ACTION`:

| Action | Request and result |
| --- | --- |
| `list` | `{}` returns permitted registrations, billing modes, workspace names and session handles. |
| `new` | `{"runtime":"editor","workspace":"project","thread":"review-42"}` creates a private handle. Omit `workspace` for hosted peers. `thread` is an optional unique owner-local name. No prompt is sent. |
| `send` | `{"id":"SESSION","message_id":"UNIQUE","prompt":"Review the change."}` starts a turn; subsequent sends resume that native conversation. |
| `get` | `{"id":"SESSION"}` or `{"thread":"review-42"}` returns the session, tasks, live text, pending permission and any delegation proposal. |
| `decide` | `{"id":"SESSION","task":"TASK","review":"REVIEW","approved":true}` answers the current permission once. Use `false` to deny. Show the full operation and details before approving. |
| `steer` | `{"id":"SESSION","task":"TASK","prompt":"Check the tests first."}` steers the current Codex turn. Unsupported adapters return 422; cancel and explicitly send another message if desired. |
| `cancel` | `{"id":"SESSION","task":"TASK"}` stops that turn. A hosted cancellation without confirmation is interrupted, not reported as a confirmed remote stop. |
| `forget` | `{"id":"SESSION"}` removes the inactive gateway record and releases its thread and idle process. It does not delete external history. |

Poll `get` until the task leaves `running`. Results are `completed`,
`failed`, `canceled` or `interrupted`. Reuse the original `message_id` for
an identical retry; use a fresh one for intentional new work. Only one
turn can run on a session at a time. The gateway checkpoints native IDs and
tasks in encrypted assistant state. It never automatically resends uncertain
work. Inspect external effects before resuming. ACP adapters without load
or resume retain a process until idle expiry; after loss, that session is
unavailable, not silently replaced. `billing` distinguishes `cli-managed`
from `hosted-peer`. Per-task `usage` contains reported token counts or
`reported_usd` when available; missing values are **unknown**, not zero
or gateway API charges.

Inbound contexts and records bound to a changed registration remain
[retained and counted](operations.md#coding-runtime-lifecycle). They are
not available to `forget`.

### Native session catalog

Send `catalog` with `runtime` and `workspace`. Review the returned title
and opaque `review`. Repeat that selection with `review` at `attach` to
continue the native session or `import` to copy a read-only text snapshot
when `can_import` is true. The gateway rechecks the catalog; never pass a
native ID, file path, arbitrary working directory or login credential.
Availability depends on the adapter: ACP needs `session/list` and load
or resume; snapshot import requires load. Codex uses `thread/list` and
`thread/read`. Claude reads bounded workspace-matching session JSONL files
under the dedicated home. Attach does not copy the transcript; the native
harness may use its own prior context on the next turn.

### Peer delegation and replies

`delegate` takes a parent `id`, approved peer `runtime`, its `workspace`
when local, a fresh `message_id`, explicit `prompt` and optional child
`thread`. It returns a distinct child session. Use `send` on that handle
for follow-ups. No parent history, permissions or tools are forwarded.

A harness can instead propose a delegation by returning exactly:

```json
{"llmgw_delegate":{"runtime":"reviewer","workspace":"project","prompt":"Check this plan."}}
```

Nothing is sent automatically. Review `proposal` from `get`; submit its
exact target and prompt with the parent `id`, `message_id`, `review` and
`approved:true` to `delegate`. To deliver a completed child reply back to
the parent, use `deliver` with the child `id`, child `task`, exact answer
as `prompt`, a new `message_id` and `approved:true`. This starts a parent
turn. Delivery is deduplicated by child task.

### ACP IDE bridge

Configure an IDE's ACP stdio command to run:

```powershell
llmgw --config D:\profiles\local.yaml acp --runtime editor --workspace project --api-key-env LLMGW_IDE_KEY
```

Use `--api-key-file` instead for a private listener token file. The bridge
reserves stdin and stdout for ACP v1 JSON lines. It supports initialization,
session creation, listing, loading with text replay, text prompts, progress,
one-time permission responses and cancellation. The IDE's `cwd` must match
the configured workspace. Additional directories, client MCP servers,
terminal and filesystem RPCs are not granted. Disconnecting the IDE
requests cancellation of the active turn.

### A2A text tasks

With `inbound` configured, authenticated local callers can discover
`GET /.well-known/agent-card.json`. Use the advertised A2A 1.0 HTTP+JSON
interface with `A2A-Version: 1.0` and the listener bearer key:

```http
POST /a2a/message:send
Content-Type: application/json

{"message":{"messageId":"msg-1","role":"ROLE_USER","parts":[{"text":"Review the changes."}]},"configuration":{"returnImmediately":true}}
```

Omit `returnImmediately` to wait. Use the returned `contextId` on a
subsequent message to continue the conversation. Read `GET /a2a/tasks/ID`,
list `GET /a2a/tasks` (including `contextId`, `status`, `pageSize`,
`pageToken`, `historyLength`, `statusTimestampAfter` and `includeArtifacts`
filters), or `POST /a2a/tasks/ID:cancel` with `{}`. Inbound tasks use
separate owner-bound contexts, never automatically delegate or grant tool
permissions, and do not expose private native sessions. This text interface
does not advertise streaming, push subscriptions or file transfer.
Outbound `a2a` registrations use their own bearer variable, not the listener
key; the gateway sends text, polls tasks and requests cancellation only
at the configured peer.

## OpenAI clients

Set the SDK base URL to `http://127.0.0.1:8080/v1` and model to `llmgw`.
Use the exact address configured in `listen`. With [listener keys](security.md#listener-api-keys),
every inference-listener route requires `Authorization: Bearer <listener-key>`.
Only keyless profiles accept a placeholder if an SDK requires a key. The
listener rejects browser origins; use the [console](operations.md#local-web-console)
to chat in a browser.

| Method and path | Purpose |
| --- | --- |
| `GET /v1/models` | Discover `llmgw`, authorized [agent aliases](configuration.md#named-agents) and embedding spaces. |
| `GET /v1/models/{id}` | Retrieve a public model. Agents include `agent_revision`; embedding aliases include `dimensions` and `max_batch`. |
| `POST /v1/embeddings` | Embed text or token batches using a [configured space](configuration.md#embedding-spaces). |
| `POST /v1/chat/completions` | Send `messages`. Set `stream: true` for server-sent events. |
| `POST /v1/responses` | Send full `input` history for ordinary or streaming calls. `previous_response_id` requires an explicit session. `conversation` is unsupported. |
| `GET /v1/status` | Inspect [traffic and capacity](operations.md#watch-routing-and-performance) without running inference. |
| `GET /v1/progress` | Poll or stream [active requests for this listener key](#agent-progress). Requires a keyed profile. |
| `GET /v1/progress/{snapshot}` | Read a retained [workflow task snapshot](#workflow-tasks) using the same listener key. |

For a configured agent, set `model` to its exact public ID, such as
`agent:review`, in Chat or Responses. Do not send workflow controls.
[Bound sessions](sessions.md#pinned-agents) require the matching alias.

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

## Embeddings

Use the alias of a [configured space](configuration.md#embedding-spaces), not
`llmgw` or an upstream registration name:

```sh
curl http://127.0.0.1:8080/v1/embeddings \
  -H 'Content-Type: application/json' \
  -d '{"model":"docs","input":["first text","second text"],"encoding_format":"float"}'
```

`input` accepts nonempty text, a nonempty token ID array, or a batch of one
kind. `dimensions`, if supplied, must match the alias and is forwarded to the
provider. The gateway checks every vector and restores input order by index.
`encoding_format` defaults to `float`; `base64` encodes little-endian float32
values. Responses include prompt and total token usage. `user` is ignored.
Streaming and generation options are not supported.

### Purpose aliases and decisions

Use `GET /v1/models` or `GET /v1/models/purpose:rank` to find an
[authorized purpose](configuration.md#direct-purpose-and-file-policies).
Use its full alias as `model` on the advertised Chat or Responses APIs.
The gateway runs direct inference in that pool, without planner selection,
automatic summarization or exceptional overflow. Capacity, account selection,
context limits, cancellation and metering still apply.

`POST /v1/decisions` uses the short purpose name. For example:

```json
{"purpose":"rank","kind":"rerank","query":"Which item is a fruit?","items":["carrot","pear"]}
```

The result has just `value`, e.g. `{"value":[1,0]}`. `rerank` returns
every zero-based index exactly once, most relevant first. `choice` returns
one index. Both require 2-64 nonblank items. Omit `items` for `boolean`
and `score` (number between 0 and 1 inclusive). This is a real, potentially
billable, non-streaming Chat request with a JSON schema and a 512-token
output ceiling. A refusal, incomplete response or malformed decision is
not an answer. No tools, workflow selection, session or classifier changes.

### Direct file inputs

When enabled, use a user content array. For Chat:

```json
{"model":"llmgw","messages":[{"role":"user","content":[
  {"type":"text","text":"Summarize this."},
  {"type":"file","file":{"filename":"note.txt","file_data":"data:text/plain;base64,SGVsbG8="}}
]}]}
```

For Responses use `input` with `{"role":"user","content":[...]}` and
`{"type":"input_file","filename":"note.txt","file_data":"data:text/plain;base64,SGVsbG8="}`.
Text must be UTF-8 without NULs and is quoted as untrusted text. PDFs use
`data:application/pdf;base64,` and a PDF header; the gateway does not parse
or certify their contents. Only registered PDF workers can receive them.
No remote file URLs, provider file IDs, stored Responses, session headers,
background generation or workflow selection. File count, total decoded
bytes, original request and expanded request size all have limits.

For an existing [private text attachment](sessions.md#private-text-attachments)
replace `file_data` and `filename` with `"file_id":"llmgw:ID:REVISION"`.
Use the exact values from the attachment listing and send
`X-LLMGW-Allow-File-Routing: true` on **that request**, via a direct native
loopback connection. This sends the text, not the identifier, to the file
pool, which can include remote workers. The caller must be the current
owner. A missing, stale or foreign reference is unavailable.

## Anthropic Messages clients

Enable `anthropic_listener: true` at the top level of the profile and restart
the gateway. The listener can route to [native Claude](configuration.md#native-claude-workers),
[Gemini Developer API](configuration.md#native-gemini-workers) or compatible Chat workers.
With local Chat workers, no Anthropic account is needed. Keep `allow_remote`
off for local-only routing. An optional `anthropic_aliases: [claude-local]`
adds public names for `llmgw`; aliases never select a provider or bypass rules.

Use the listener root, for example `http://127.0.0.1:8080`, as the SDK base
URL. When listener auth is enabled, use a **listener key**, not a provider
key. Supply either `x-api-key` or `Authorization: Bearer ...`, never both.
Provider credentials are resolved separately. Include `anthropic-version: 2023-06-01`
or `anthropic-version: 2026-10-21` for the supported subset.

| Interface | Supported behavior |
| --- | --- |
| `GET /v1/models`, `GET /v1/models/{id}` | Versioned list and detail for the public model and aliases. Without a version header the list keeps the OpenAI format. |
| `POST /v1/messages` | JSON and SSE; provide a model, full user/assistant history and positive `max_tokens`. Top-level system text, supported media, function tools and JSON schemas are translated to Chat. |
| `POST /v1/messages/count_tokens` | Omit `max_tokens` and streaming. Returns the selected Claude or Gemini worker's native input count. Ordinary Chat and workflow routes return an error rather than a synthetic exact count. |
| Tools | `tool_use`, paired `tool_result` and parallel calls. Text streams immediately; indexed tool fragments are validated before emission. Clients execute tools. |
| Native controls | One `anthropic-beta` list, ephemeral cache markers, `thinking` and `output_config.effort` require a compatible direct [Claude registration](configuration.md#native-claude-workers). Unknown or unregistered features fail closed. |
| Private state | No hosted tools or caller-supplied private thinking. The gateway keeps signed continuations private. `metadata.user_id` is not forwarded and never authenticates a caller. |

The optional Go test `TestMessagesListenerSDK` exercises the official
JavaScript SDK with loopback fixtures. Set `LLMGW_ANTHROPIC_SDK_DIR` to a
directory containing an installation of `@anthropic-ai/sdk` (tested with
1.25.0). `TestMessagesClaudeCode` separately requires an absolute
`LLMGW_CLAUDE_CODE_FIXTURE` path to an authorized executable. Tested with
Claude Code 2.1.358 in a disposable environment, without tools, personal
settings, session persistence or live inference. The OpenAI fixtures use
`LLMGW_OPENAI_SDK_DIR` (tested with OpenAI JS 7.83.0).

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
