# Operating llmgw

[Home](../README.md) | [Status](#watch-routing-and-performance) | [Costs](#estimated-costs) | [Console](#local-web-console) | [Cache](#browse-cached-files) | [Reload](#reloading-profiles) | [Logs](#routing-logs) | [Troubleshooting](#troubleshooting)

## Profile services

Use one explicit absolute profile per service. Prepare it as the intended
service user; initialize vaults before registration. Supply unlock files for
the active listener, provider, assistant and operations stores. Run these
commands with the installed executable, not a temporary copy:

```powershell
$p = 'D:\LLMGW\config.yaml'
llmgw service check $p
llmgw service install $p
llmgw service start $p
llmgw service status $p
llmgw service restart $p
llmgw service stop $p
llmgw service uninstall $p
```

`check` validates profile, paths, required files and noninteractive policy,
not the service identity's effective permissions, upstream health or actual
unlock. A first start may precede owner-file creation. `install` registers,
but does not start, a profile-path-derived service. `uninstall` removes its
registration, not data. Moving a profile changes its service name; remove
the old registration first.

- Windows: use an elevated shell for SCM registration. Grant LocalService
  read/execute on the binary, read on configuration and unlock files, and
  modify on **only** designated state directories. The automatic service
  attempts two restarts after failure. No personal environment is inherited.
- Linux: `systemctl --user` installs and enables a user unit. Run as the
  intended user with a session bus. Login-independent startup requires
  separately administered lingering. macOS: use the logged-in GUI user;
  `launchctl` loads a per-user LaunchAgent. Both restart on failure.
- Allow the configured request timeout for graceful drain; set it below
  the supervisor's stop deadline (the supplied recipes use five minutes).
  Check [local health](#local-health-probes) separately. Web administration
  is off in service mode. Run `service run PROFILE` directly only on Unix;
  on Windows it is the SCM entry point.

For embedding, import `github.com/heucuva/llmgw/gateway` and call
`gateway.Serve(ctx, profilePath, logWriter, ready)`. It blocks until shutdown
or error and uses the same profile and request path. Supply a short readiness
callback after listener startup, or nil. Cancel the context to drain and wait
for the return. Nil logging discards output. See [deployment recipes](build.md#deployment-recipes).

### Signed updates

Use a dedicated binary directory **separate from the profile**. Run updates
from a trusted helper outside that directory, particularly on Windows.
Do not manage a package-manager-owned executable with this command.
Pass the same independently pinned key and channel on every invocation.

```powershell
$dir = 'D:\LLMGW\managed'
$manifest = 'D:\Reviewed\release.json'
$pin = @('--channel', 'stable', '--key', $publicKeyHex)
llmgw update check $dir @pin --manifest $manifest
$stage = llmgw update stage $dir @pin --manifest $manifest | ConvertFrom-Json
$stage
# Review the candidate, then choose install (first use) OR apply (upgrade).
llmgw update install $dir @pin --revision $stage.revision
llmgw update status $dir @pin
```

`check` reads only the local or HTTPS manifest; there is no polling.
`stage` downloads sibling artifacts and verifies signatures, platform,
size and SHA-256. Use `stable` or `preview`; keep distinct roots for
different channels or keys. Only increasing signed sequences are admitted.
If packages are included, pass `--publisher NAME=HEX` for each publisher
on staging and subsequent operations. Use `DIRECTORY/REVISION` as the
reviewed directory feed for [extension preview and upgrade](#extension-lifecycle).
The binary switch never activates extensions. Review native executable
pins separately and roll extensions back independently.

Before `update apply DIRECTORY --revision REVISION`, back up the profile
and stop every service using the binary. After switching, run preflight,
start and verify readiness. `update rollback DIRECTORY` swaps to the
previous verified release without lowering the sequence floor. If status
shows `interrupted`, `update recover DIRECTORY` finishes the journaled
transition. An unexpected binary or damaged stage requires manual review.
After unregistering, `update uninstall DIRECTORY` removes only the managed
executable. It retains pins, stages and the previous revision so `rollback`
can reinstate it. All examples require the same pin arguments.

## Diagnostics and usage

Start with `llmgw doctor` (or `go run . doctor` from source). It checks
the selected profile, access policy, storage dependencies, routing,
workflow definitions, local backends and the loopback gateway. The report
includes next steps and separate `PASS`, `WARN`, `FAIL`, `SUGG` and `SKIP`
counts. A stopped gateway or
a missing project directory is a warning, not a reason to stop checking.
Failed checks return a nonzero exit status. Use `--config PATH` to choose
a different profile. Persistent administrators must use local proof.

```powershell
llmgw doctor
llmgw doctor --interactive
llmgw doctor --web
llmgw doctor --offline --json
llmgw doctor --api-key-env LLMGW_MONITOR_KEY
llmgw doctor --deep
llmgw doctor --fix
llmgw doctor --fix --suggestions
```

- By default the only network check is the local `/v1/models` endpoint
  and its profile fingerprint. For authenticated liveness and readiness,
  explicitly supply a [health:read key](#local-health-probes) with
  `--api-key-env` or `--api-key-file`. `--offline` skips network checks.
- `--deep` contacts eligible configured provider catalogs using the
  registration's credentials and checks advertised model IDs. It never
  sends a prompt or requests inference. Unsupported registrations and
  OAuth accounts that could require refresh are skipped. Catalog access
  is not proof of inference capability.
- `--interactive` opens a full-screen report on a terminal. The command
  line stays at the bottom after checks finish. Scroll with PgUp/PgDn.
  Use Up/Down and Enter to choose a repair (**No** is selected initially).
  Esc or `/cancel` cancels a prompt without undoing earlier approvals.
  Exit with `/exit`, `/quit` or `/q`. With redirected streams, `TERM=dumb`
  or machine output, doctor uses the previous one-pass text review instead
  of opening a screen. Access setup and secret entry require the full
  screen or browser doctor.
- `--web`, `--interactive` and `--fix` offer to create a missing configured
  workflow directory with an existing, unlinked local parent. `--dir`
  overrides are never created.
- Request logging (when it can be disabled) and optional telemetry are
  suggestions, not warnings. They appear as `sugg` in JSON and count
  toward `suggestions` only. Add `--suggestions` to `--fix`, `--interactive` or `--web`
  to include them in that review. This still requires confirmation.
- Stop profile writers before approving changes. Each approved profile edit
  saves a private copy of the original bytes as `PROFILE.REVISION.bak`.
  Restart the gateway to apply changes. Doctor does not restart services.
- `--json` or `--output json` produces one local report on stdout;
  prompts and project warnings go to stderr. `--output quiet` is for
  exit status checks. Use the redacted bundle below for sharing, not the
  local report, which can contain paths and registration names.

### Browser doctor

`llmgw doctor --web` opens the default browser on a temporary loopback
port. No running gateway is needed for local checks or repairs. Complete
any administrator prompt in the terminal, or supply `--admin-key-file`.
Browser-based administrator approval (`--admin-browser`) is not supported here.
The terminal prints a **private link** that grants access to this doctor
session. Keep it private and use the full link to reconnect if the tab
closes, reloads or does not open automatically.

Doctor opens a WebChat conversation with local guidance. **Findings**
opens a left overlay with the full report and issue/suggestion filters.
Use **Close** or Escape to return without losing your draft or place in
the conversation. Review and approve changes on the current inline card.
Completed steps are read-only. Enter secrets only in masked fields, never
in the message box.

The composer starts in **Local commands** mode. Choose **Commands** or
type `/help`, `/check --deep`, `/fix`, `/fix --suggestions`, `/env` or
`/access`. Enter submits; Shift+Enter adds a line. `/chat` opts into
model messages through a running gateway, which may incur charges.
With [WebChat enabled](clients.md#webchat), enter a one-time WebChat
code and select a saved conversation, or choose **Use session-only chat**.
Without WebChat configured, `/chat` uses session-only chat directly.
`/help` also works **inside chat**: it shows commands locally without
leaving the conversation or sending a model request. Doctor does not
append checks, repair cards or credentials to your questions. `/back` leaves chat,
signs out of saved WebChat and resumes a pending repair. Reconnecting to
doctor restores local history, not a saved WebChat sign-in.

When doctor starts a **temporary gateway**, all clients using that gateway
get built-in reference notes for relevant questions like "Tell me more about
llmgw." These cover setup, model routing, diagnostics, permissions, WebChat
and memory. They describe the product, not your installation. No memory
vault is needed for those notes. A separately running `serve` is unchanged.

For [private recall](sessions.md#doctor-gateway-recall), check **Use my notes**
before sending a message in session-only or saved chat. In terminal doctor
use `/notes QUESTION` inside `/chat`. This option requires an active-recall
policy on the temporary gateway. It applies to one message, not the rest
of the conversation. **Matching notes can go to a remote provider and the
reply can quote them.**

`--offline` disables deep checks and model chat, not local guidance.
Use `--env-file PATH` to supply an existing provider file. Do not combine
`--web` with `--interactive`, JSON or quiet output.

Closing the tab does not shut down doctor. Choose **End session** or press
Ctrl+C in the terminal to stop the local server.

### Interactive doctor console

`/issues` shows only warnings and failures. `/all` restores the full report,
including suggestions. `/check` repeats the
startup checks. `/check --deep` also checks provider catalogs for that run
without sending inference requests. It cannot override `--offline`.
`/fix` reviews available repairs. `/fix --suggestions` includes optional
privacy changes for **one review** without changing later checks or `/fix`.
`/log` shows actions, backup paths and next steps. `/help` lists commands.
Restart doctor after editing the profile externally.

The terminal and browser offer these independent access repairs when applicable:

- **Listener permissions:** With listener authentication configured, choose
  **Listener access** in the browser or type `/access` in the terminal.
  Doctor also offers this during initial setup. Use a case-sensitive
  username, not a key name or key value. In the browser, select or type
  a username and check **Superuser** or choose individual roles, groups
  and permissions. In the terminal, Tab cycles through existing usernames.
  Enter opens the checklist. Type to filter, use Up/Down to move, Space to
  toggle and Enter to review. Superuser is first and never selected by
  default for a new user.

  For quick entry, type `alice=*` at the username prompt. For several
  users, enter `alice=*; bob=role:chat,group:staff; monitor=health:read`
  or use **Enter multiple users manually** in the browser. Each entry replaces
  that user's assignments; `bob=-` clears them. Other users and policy
  settings are preserved. When enabling the policy for the first time,
  **unlisted users and unassigned keys lose access after restart.**

  Review the resulting [permissions](security.md#listener-permissions)
  before confirming the backup and save. **Superuser includes future
  listener permissions**, not separate administrator access. Doctor does
  not create keys or remove limits, profiles or other dependencies to
  make a change valid. Restart the gateway to apply approved edits.
- **Inference limits:** Enter one request count and window, such as
  `60/1m` or `100/30s`. Review the affected usernames and backup before
  saving. Each user has a separate allowance, shared by that user's keys.
  Doctor includes users with effective chat or embedding access and no
  user or profile limit. It preserves existing limits and profiles.
  Restart the gateway to apply the change.
- **Administrator:** To replace ephemeral administration, review the
  new paths under `PROFILE.admin` beside the profile. Doctor creates a
  separate vault, unlock file and private `admin.key`, then verifies the
  saved key against the reopened vault before updating the profile.
  Protect these files. Future local administration needs the key, for
  example `llmgw doctor --interactive --admin-key-file "PROFILE.admin/admin.key"`.
  Doctor keeps the exact `--admin-key-file` option visible after enrollment
  and prints it in the terminal when you exit. Use `admin.key`, **not**
  `admin.unlock` (which unlocks the vault) or a listener key. For the
  default Windows profile, run
  `llmgw doctor --web --admin-key-file "$env:APPDATA\llmgw\config.yaml.admin\admin.key"`.
  Doctor does not display the key contents or automatically use the file.
- **Gateway:** After an authentication response, enter an existing
  `health:read` listener key in the masked field, or select **Generate
  temporary key** (F2 or `/generate` in the terminal). Generation requires
  a listener vault with an unlock file. Doctor uses only a dedicated
  `health:read` username. If none exists, review the proposed new username
  and backup before saving. Review the restart to activate the new grant.
  No existing permissions are broadened.

  Doctor remembers the generation choice for this session. Each check
  issues a fresh key for `/livez` and `/readyz`, then revokes it, including
  on a failed probe. The key expires after one minute if cleanup is
  interrupted. Neither generated nor manually entered health keys are
  used for chat or provider requests.

  If `/livez` or `/readyz` returns 404, doctor checks whether any user has
  effective `health:read` access. If not, review adding a dedicated user.
  Otherwise, review activation of the existing grant by restarting the
  gateway. If the listener refuses the connection, doctor offers to start
  it instead. Check the displayed listener and profile before approving:
  restarts apply all saved changes and may interrupt active work.

  - **Restart gateway** or **Start via console** (`/serve` at the terminal
    prompt): enter the private one-use doctor code printed by the running
    `serve`, `serve --web`, or stopped `serve --console-only` process. The
    code authorizes only that start or restart, not chat or administration.
    Keep the terminal output private. The separate loopback control verifies
    the operation, profile path, listener and saved configuration. A new
    code is issued when the gateway changes state. This reuses the running
    binary and environment; changes to console administration still require
    relaunching `serve`.
  - **Restart service** or **Start service** (`/service`): run doctor from
    the installed executable with permission to manage the matching native
    service. Doctor does not install services or stop arbitrary processes.
  - **Start for this session** (`/temporary` in terminal doctor): available
    at the top of doctor when there is no verified gateway. No separate
    `serve` process, restart code or service installation is needed. Review
    the prompt to run the full gateway on the configured loopback port.
    If that port is busy or another server answers without verifying the
    gateway, doctor offers a free `127.0.0.1` port instead. Confirm this
    separately. Checks and chat use the displayed temporary address, without
    changing the saved profile or stopping the other process. The gateway
    stops on **End session**, `/exit` or terminal cancellation.
    It uses the normal access policy, vaults,
    configured workers and provider credentials. Active vaults need file
    unlock. Local clients can connect and incur charges. Paired control,
    discovery, the management console and standalone WebChat stay off.
    Use `/chat` with a chat-capable listener key. Browser doctor can
    also use configured saved WebChat through its own private listener:
    request the code at the displayed primary address and enter it in
    doctor, not at the standalone URL printed by `llmgw webchat`. Closing
    the tab does not stop the temporary gateway. A separate `serve` process
    or installed service stays running when doctor exits.

  Doctor checks the listener after activation. For a newly added user, enter
  or generate that user's key. For older or unverified gateways, restart
  manually and choose **Retry health checks** (Yes in the terminal). This
  only probes the listener. Each retry shows its result in the guided panel
  and session activity. **Review repairs** or `/fix` revisits skipped steps.

`/chat` opts into model chat through the **running** local gateway. Chat
can incur inference charges and follows that gateway's routing policy.
Use a listener key with inference permission; a health-only key cannot
send messages. Doctor asks for a masked listener key when required and
not supplied by flag. `/back` returns to local commands. The report,
repair answers and masked fields are never added to chat history.
`--offline` disables chat and provider probes.

Both doctor interfaces render Markdown in your messages and model replies,
not in repair prompts. In terminal chat, long replies open in a full-screen
reader. Type `/read` to reopen the latest reply, page with PgUp/PgDn and
use End to see numbered link references. Press `q` or Esc to return to
chat without ending doctor.

### Temporary provider credentials

Doctor groups missing model and account `key_env` names. During review
or with `/env`, approve the offer to use `.env` beside the selected profile.
This **plaintext** file is a temporary alternative to a provider vault.
Enter each missing value once in the masked prompt, or choose **Skip**
in the browser (press Enter in the terminal).
Confirm before saving. Existing assignments and comments are preserved;
only missing names are added. A shared name covers all its models.

Doctor uses the values for this session only. It cannot change a running
gateway's credentials. Explicitly select the file on future runs, e.g.:

```powershell
$envFile = Join-Path $env:APPDATA 'llmgw\.env'
llmgw doctor --env-file $envFile
llmgw serve --env-file $envFile
```

The loader accepts literal `NAME=value` lines, optional quotes and `#`
comments. There is no shell expansion. Nonempty process variables take
priority. File values are scoped to configured model provider keys, not
the shell, listener keys or child tools. Keep the file private, outside
version control, and remove it when it is no longer needed.

### Offline diagnostics

`diagnostics doctor PROFILE` checks policy and local dependencies, with a
nonzero exit on gaps or errors. `diagnostics bundle PROFILE` emits the same
redacted JSON for support, including counts and manual checks, not raw
registrations, paths or logs. Neither contacts a provider. Use service
status and authenticated health probes to check the running instance.

Preview `diagnostics repair PROFILE`; stop writers before applying with
`--apply REVISION`. Safe changes disable optional telemetry and request
logging where compatible. Local admin proof is required. Restore the exact
`PROFILE.REVISION.bak` copy with the gateway stopped to undo the change.
Review secrets, service policy, running jobs and held sends manually.

After [configuring accounting](configuration.md#operational-accounting-and-telemetry),
run `diagnostics init PROFILE` once with local admin proof. Keep the generated
unlock file separate. `diagnostics usage PROFILE` returns UTC day/month
totals, held costs and zero-based indices of rules at threshold. Add
`--detail` **only locally** for monthly breakdowns and retained attempts
and sharing decisions. For durable execution receipts correlate the
`X-LLMGW-Run` response header, workflow run ID or work item ID with `run`.
Approval receipts use the approval ID and do not consume an attempt.
`status`, `/v1/status` and the dashboard show aggregate information, not
the private receipts. The gateway cannot re-send a completed request to
fix a failed settlement; check the unavailable indicator and outstanding
holds before retrying manually. [Estimated costs](#estimated-costs) are
separate from provider statements, which require their own read grants.

## Control deployment

Keep the primary API, WebChat and administrator console local. Only expose
the optional [control listener](configuration.md#paired-control-and-daily-clients).
Start with a separate loopback port. Validate the deployment with
`llmgw diagnostics onboarding PROFILE` (offline JSON), then open **Activity >
Setup and connector health** as an administrator. Refresh the checklist to
see provider account readiness, live connector grants and node presence.
**Verify Chat** and `llmgw models --probe NAME --capability chat` send real
requests that may cost money. Guided setup offers private clients, agent
templates and pairing guidance under advanced policies. Initialize new
vaults separately; never paste credentials into setup answers.

* **SSH:** forward a local loopback port to the remote loopback control
  listener, for example `ssh -N -L 127.0.0.1:18092:127.0.0.1:8092 host`.
  Pair to `ws://127.0.0.1:18092` and keep that forwarding active.
* **Direct TLS or tailnet:** bind a specific interface address, configure
  the server PEM chain and matching private key, and restrict inbound access
  with firewall or tailnet ACLs. Use `wss://` with a certificate matching the
  name or IP; the native client requires TLS 1.3. Trust private issuers via
  `--ca`. Do not disable verification.
* **Reverse proxy:** terminate TLS on a restricted host, forward only the
  designated control routes to a loopback backend on the same machine, and
  support the HTTP/1.1 WebSocket upgrade. Disable retries, buffering, caching
  and body logging. Preserve browser Origin headers for rejection. Set idle
  timeouts above the heartbeat interval. Never proxy the other listeners.
* **LAN:** opt in with `discovery: workstation` to send short-lived
  `_llmgw._tcp.local.` DNS-SD announcements to IPv4 multicast port 5353.
  Advertised addresses are untrusted hints, not enrollment authority.

Use a separate `admin` device with `control:admin` and optionally
`control:reload`. `control call --method ...` supports `health`, `snapshot`,
`usage.get`, `config.get`, `devices.list`, `devices.revoke` and, with reload
authority, `config.reload`. Add `--http` only when `admin_http` is enabled.
It uses a single-use `/challenge` and a signature bound to the entire `/rpc`
request. Review the pending local changes from `config.get` and send
`{"reviewed":true,"revision":"EXACT_REVISION"}` preserving the complete
revision string. Reload drains connections. Reconnect to verify the outcome.
There is no remote profile upload, key issuance, raw configuration or shell.

## Watch routing and performance

Start `serve` in one terminal. In another, use `status` for a snapshot,
`--watch` for live updates or `--json` for automation. These examples use
the default profile. For a custom profile add `-c PATH` before the command.

```powershell
.\llmgw.exe status
.\llmgw.exe status --watch 5s
.\llmgw.exe status --json
.\llmgw.exe status --watch 5s -c "$env:APPDATA\llmgw\openai.yaml" --api-key-env VSCODE_LLMGW_KEY
```

`status` queries the running listener, never a fallback instance. For a keyed
profile use the hidden prompt, `--api-key-file PATH` or `--api-key-env NAME`.
Pass the variable name, not `$env:VSCODE_LLMGW_KEY`, so PowerShell does not
put the key on the command line. The watcher reads the key once at startup.
`--watch` is shell-only;
combine it with `--json` for one snapshot per line. `GET /v1/status` uses
the same authentication as inference. All authorized callers see gateway-wide
counts and registration and pool names, not prompts, users, keys or provider
URLs. Polls and failed authentication attempts do not count as inference.

For individual requests, [agent progress](clients.md#agent-progress) shows
the calling key's live stages, queue positions and cooldowns. Reading it does
not reserve a worker or count as inference. Administrators can
[monitor all listener keys](#live-requests) without the clients' credentials.

### Read the counters

Statistics stay in memory, reset on restart and also work with `--quiet`.
One client request may produce several model calls. An idle worker can have
zero available slots while its schedule or cooldown blocks new work.

- Active, completed, failed and canceled count client requests. By default the last hour
  is grouped by finish minute, including the current minute. Mean and p95
  measure successful end-to-end requests; p95 uses the last 256 successes.
  First output averages observed streaming deltas.
- Model calls include classification, judgments, planned turns, components and
  direct generation, not token-count preflights. A single request can make many
  calls. The rate is reported output tokens divided by the summed generation
  time of calls reporting positive output. Missing usage is not estimated.
- Pools show strategy, reservations, available slots and waiters. The console
  and CLI show slots used as `active / (active + available)`. A disabled,
  cooling-down or off-schedule member has zero available slots. In-flight
  reservations stay visible. The status API keeps `capacity` separate from
  `available`, which accounts for shared model usage, remaining cooldown
  allowances and pool limits. Both fields are numbers when finite and the
  string `"unlimited"` when unbounded. Pool counts are not additive: overall
  slot load counts each model once. When availability is unlimited, the
  console shows `Unlimited` instead of a percentage. A free slot still needs
  to match the request's routing rules.
- The **Models** table shows the five most recently used pools per model,
  including in-flight reservations. Unused pools follow in alphabetical
  order. Expand `+N` for the remaining memberships. Search includes hidden
  pools. Select a column heading to sort, and select it again to reverse the
  order. Memberships sorts by pool count, Slots by active then available slots.
  Large counts use decimal SI prefixes (`k`, `M`, `G`); hover for exact counts.
  Sorting uses the original values, not rounded labels.
- Each entry in `pools[].members` counts only reservations and model calls
  through that pool. The same registration in `models` combines all pools.
  Its `mean_ms` weights each call equally, not each pool. These are cumulative
  timings, separate from the rolling samples used by `fastest` routing.
- Each granted slot increments exactly one counter, even while work is still
  running. `assignments` counts fresh selections. `continuations` counts work
  resumed on its previous worker, such as after a tool result. `retries` counts
  reservations for another attempt, including classifier fallback, context
  reselection, watchdog retries and planner retries. A pinned retry counts
  only as a retry. Waiting or denied requests do not increment these counters.
- `calls` counts generations when they finish, not scheduling decisions.
  One assignment followed by a continuation can produce two calls without
  a second turn in the rotation. A token preflight can also reject an
  assignment before a call is made.
- In a `fastest` pool, **Warm-up** shows each enabled member's current
  successful latency samples against `runtime.fastest_samples` (for example,
  `3 / 8`). The gateway rotates among eligible healthy workers until their
  windows are full. A failed measurement adds no sample and marks the worker
  as failed. After `runtime.fastest_refresh` without a measurement, the
  window expires and displays zero. The status API exposes `warmup.samples`,
  `warmup.target` and, when applicable, `warmup.failed` or `warmup.stale`.
- `queue_full`, `queue_timeout`, `queue_disabled` and `pool_inactive` count
  blocked reservations by reason, gateway-wide and per pool. Each reservation
  counts once, not once per backoff check. `queued` is the number waiting now.
- `gateway_busy` counts local capacity errors returned to clients, regardless
  of `runtime.busy_status`. An upstream 429 does not count. `capacity_recoveries`
  counts planner recovery attempts, not successful completions. Two blocked
  components in one batch can produce two reservation failures, one recovery
  and no busy response. All six counters also appear in each minute of `history`.
- File counters include `reads_cached` (hits), `reads_missed` (eligible reads
  sent to the client), `reads_native` (shell conversions) and `reads_merged`
  (redundant reads folded into another request), both overall and per minute.
  Hit ratio is hits divided by hits plus misses. Browsing does not count as a hit.
- `history` includes finished requests, failures, cancellations, model calls,
  reported input and output tokens, mean latency, first output, output rate
  and reasoning warnings and stops per minute. Model rows also include input
  and output totals and output rate. The current minute is incomplete.

### Estimated costs

After [configuring prices](configuration.md#cost-estimates), **Home** and
`status` show estimated spend since tracking began and the optional monthly
budget. Select **Estimated spend** or open **Costs** to compare the budget,
recent spend per minute, and model and line-item totals. **Models** and the
CLI model table list every configured registration, including idle ones with
zero calls and zero spend. **Line items** only lists reported token usage.
Search filters rows without changing the totals. The budget is informational,
not a spending cap.

```powershell
.\llmgw.exe status --costs
.\llmgw.exe status --costs --watch 5s
.\llmgw.exe status --costs --json
```

In chat use `/status --costs`. With `--json`, the costs view returns just the
`costs` object or `null` when disabled. Full JSON status includes `costs` and
nonzero minute estimates in `history[].cost` when enabled. Like other status
counters, the budget and estimates are gateway-wide and visible to callers
authorized for `GET /v1/status`. There is no per-key or per-user breakdown.

The estimate uses generation calls observed by this gateway, including
classifier, planner and specialist calls. **Partial** means some tokens had no
price or some calls lacked usable usage. Missing, empty or inconsistent usage
is not treated as a free call. Check **Models** for calls without usage and
**Line items** for unpriced tokens. Streaming providers may omit usage.

Tracking starts when enabled, resets at the start of each UTC month and is
held in memory. A gateway restart, disabling tracking or changing currency
clears the totals. A same-currency reload keeps previous estimates and applies
new prices only to future calls, even if the telemetry window changes. The
chart covers only the recent `runtime.status_minutes` window. No provider
history is imported automatically.

### Imported account statements

Pipe a reviewed JSON object (up to 16 KiB) to `llmgw providers statement
team` with local admin authorization and an initialized provider vault.
The `account` must match the named registration. This example uses USD
millionths, not floating-point dollars:

```json
{"account":"team","start":"2025-01-01T00:00:00Z","end":"2025-02-01T00:00:00Z",
 "as_of":"2025-01-31T00:00:00Z","currency":"USD","billed_micros":12340000,
 "unit":"tokens","limit":100000,"remaining":5000}
```

Include billing, quota (`requests`, `tokens` or `credits`) or both.
Only a newer `as_of` can replace the encrypted snapshot. Administrator
status exposes `provider_accounts.NAME.imported_statement`; the console
shows it under Administration. These figures are separate from local cost
estimates and `quota_until` cooldowns. They never authorize a request,
change routing or trigger a vendor account lookup.

## Local Ollama

For the default `http://127.0.0.1:11434/v1` backend, `serve` and the shell
command `setup --pull` reuse a running Ollama server. Otherwise they start
one on loopback with cloud access and automatic model pruning disabled.
llmgw stops only the process it started. An existing server keeps its own
environment. The [standalone CLI](clients.md#connection-and-history) needs
Ollama to be running already.

`--pull` downloads only enabled, non-remote models with an enabled pool
membership at the configured local Ollama URL. It does not provision LAN
servers or native NPU runtimes. For a custom local model created from a
Modelfile, run `setup` without `--pull`.

The Windows x64 installer verifies pinned archives, installs under
`%LOCALAPPDATA%\llmgw\ollama` and refuses to overwrite an installation.
It does not edit `PATH`. The executable search order is `runtime.ollama_binary`,
the portable Windows installation, then `PATH`. If you change
`runtime.ollama_port`, update the local model URLs as well.

## Dedicated browser profiles

Use [browser run](clients.md#interactive-browser) with a local desktop
and a controlling terminal separate from the JSON request stream. Defaults:
15s operation timeout (maximum 1m), 30m absolute lifetime (maximum 24h),
eight tabs and up to four pending downloads per tab. The session cannot
reach personal tabs. `browser preview` remains a separate offline command.

With `--profile NAME`, create or unlock an independent passphrase vault
under `llmgw/browser-profiles` in the OS user configuration directory.
Use at least 12 bytes. Only one process can open that profile at a time.
The same set of origins is required on subsequent runs. A clean close saves
Playwright cookies and local storage, not browser history or open tabs,
within an 8 MiB encrypted state limit. A crash or absolute timeout does
not checkpoint unsaved changes. Confirmed `revoke` replaces saved state
with an encrypted revocation record. Use a different name for new work.
Revoking a local profile does not log out other devices or undo site activity.

## Media processors

Native formats are PNG, JPEG, UTF-8 plain text, DOCX and PCM16 WAV
(one or two channels). PDF extraction requires Poppler `pdftotext`.
MP4, WebM, MP3 and Ogg require FFprobe and FFmpeg; use streamable media
with supported codecs. Convert between PNG/JPEG, extract a PNG video still,
or convert an audio track to mono 24 kHz WAV. A scan without extractable
text needs separate OCR. DOCX references follow explicit or last-rendered
page breaks, not a new print layout.

Install and maintain trusted tools separately, including their libraries.
Under `sessions.media.tools` add only the required `pdftotext`, `ffmpeg` and
`ffprobe` keys, each with `path` (absolute local executable) and `sha256`
(64 hex digits; on Windows use `Get-FileHash -Algorithm SHA256`). The
gateway verifies each executable before use, fixes arguments and demuxers,
pipes content, bounds output and removes its temporary working directory.
Run under a low-privilege OS account; the working directory is not a sandbox.

The admin overview reports pool configuration and aggregate admission,
failure, concurrency, units and estimated costs for the running process.
It has no private file or audio viewer. Admission is bounded, not a durable
media queue. Disconnect or shutdown interrupts pending work; cancellation of
known prediction IDs is best effort. Check provider billing before resubmitting,
including after timeouts, invalid output or a final vault quota failure.
Expired files are pruned on successful assistant-state access. Existing
encrypted backups may still contain deleted files until separately retired.

## Research jobs

[Reports](clients.md#web-search-and-reports) share the encrypted assistant
quota. Restart interrupts running jobs without resending queries or model
requests. Check partial results and provider billing before starting over.
Use `forget` to remove inactive jobs early. Expired records are removed on
assistant-state access. Deleting a report also ends its retry protection.
Search cost estimates are separate from ordinary inference; optional
model generation and review use existing routing and inference accounting.

## Coding runtime lifecycle

1. Prepare a dedicated home, register the real workspace, and verify the
   executable digest for each [coding runtime](configuration.md#coding-runtimes).
   Sign in using the intended CLI and that home's `CODEX_HOME` (`.codex`)
   or `CLAUDE_CONFIG_DIR` (`.claude`), not the operator's normal profile.
   For Claude Code use v2.1.268 or later: earlier `auth status` responses
   lack `configDirectory`. For ACP, verify the adapter's own account policy.
2. Grant only the needed [listener scopes](security.md). Restart, check
   `list`, and use a [coding session](clients.md#coding-sessions) or the
   ACP bridge. The gateway checks direct CLI sign-in before sending a
   prompt. A failed check never selects an API key or gateway provider.
   Consult the CLI or hosted account for actual charges; reported usage
   is not a gateway invoice.
3. After an interruption, inspect the workspace and external task before
   sending anything else. Stopping a child cannot undo changes. A remote
   peer may still be working if its cancellation was not confirmed.
   Non-resumable ACP sessions lose their process on idle expiry, drain or
   restart. Start a new session explicitly if continued work is needed.
4. Before changing a registration, use `forget` on any inactive native
   records you no longer need. Changed registrations **retain** prior
   records and thread names without rebinding or exposing them. Restore
   the original registration to access them. Inbound A2A contexts are
   also retained and cannot be forgotten via the coding API. Both count
   against the owner's `max_sessions` and the assistant vault quota.
   Size these limits for retention and reuse A2A `contextId` for follow-ups.

## Extension lifecycle

Configure [trusted slots](configuration.md#native-extension-host) first.
The `extensions scaffold NEW_DIRECTORY` command writes a small Go service
and editable v2 manifest. Build it separately using the [extension SDK](../extension/extension.go).
The manifest names `api_version`, `name`, positive integer `revision`,
`publisher`, `capability`, `description` and the exact lowercase artifact
`sha256`. `go test ./extension` exercises the wire and signing contracts.

```powershell
llmgw extensions pack manifest.json D:\reviewed-feed --module format.wasm --seed-file PRIVATE_SEED_FILE
llmgw extensions control format search --query format --web-port PORT --console-key-env ADMIN_SESSION
llmgw extensions control format preview --revision 1 --web-port PORT --console-key-env ADMIN_SESSION
llmgw extensions control format install --revision 1 --review REVIEW --web-port PORT --console-key-env ADMIN_SESSION
llmgw extensions control format enable --web-port PORT --console-key-env ADMIN_SESSION
```

Keep the private base64 Ed25519 seed outside the feed. `pack` creates a
new `.llmgw` package without overwriting an existing revision. Omit
`--module` for native services. Verify the publisher public key independently.
Preview verifies signatures, digests, policy and WASI compatibility without
running code. Install starts disabled. `status` reports the installed and
previous manifests; `health` runs an explicit probe. Use `preview` followed
by `upgrade` with the new revision and review. `reload`, `disable` and
`rollback` drain existing calls. A failing active candidate leaves the old
version in place. Restart requires `enable` again. Profile policy changes
require restart. No TypeScript plugin host is installed.

For a native binary upgrade, install both executables separately and
configure [revision-specific pins](configuration.md#native-extension-host)
before restarting. With `versions`, only mapped revisions are candidates.
Review the exact manifest, effective users, launch settings, limits,
publisher key, feed and current installation in `preview`. If those change,
preview again. An active upgrade probes the candidate's pinned executable
with its own fixed arguments before switching. `rollback` selects the
previous revision's executable and arguments. Retain both pins and binaries:
the host rechecks signed installation records on restart and verifies the
file before each launch. Disabled slots do not run a probe until enabled.

Native clients list enabled slots with `GET /v1/extensions` and POST
`{"input":"text"}` to `/v1/extensions/NAME`. Explicit hooks add `event`;
services take JSON. Context transforms return text for the client to
review and use, not automatic access to conversation history. Provider
and runtime slots receive only routed Chat generation, never raw listener
calls. Each native request starts a fresh pinned process with a temporary
working directory and minimal environment. It reads one JSON line
`{api_version,id,operation,input}` then EOF, writes one line
`{api_version,id,output}` and exits. Operations are `health` (return
`true`), `service` or `chat` (return one complete Chat stop response).
These trusted executables have the gateway OS user's authority.

### Compatible ClawHub artifacts

Public distribution is separate from native feeds. These commands contact
the public registry **only when explicitly invoked**:

```powershell
llmgw extensions hub search skill brief
llmgw extensions hub import skill brief --version 1.0.0 --sha256 DIGEST --file .\brief\SKILL.md
llmgw extensions hub publish template brief --version 1.0.0 --sha256 DIGEST --file brief.tgz --display-name Brief --changelog "First release" --token-env HUB_TOKEN --publish-publicly
```

Both `skill` and `template` support search, import and publish. Import
creates a new local file, never installs or activates it. Check skill text
and pins before approval. Only standalone `SKILL.md` files and exact
prebuilt prompt-only `.tgz` templates are compatible. The latter contain
only regular non-executable `package/package.json` (name, version,
`openclaw.template: CLAW.md`) and `package/CLAW.md` (schemaVersion 1,
agent id/name/description and prompt). No scripts or dependencies.
Publication requires a separate token and consent, a matching digest
and a multipart request no larger than 4 MB. No uploads of native plugins.

## Dedicated local model servers

These are independent of the default Ollama integration. Register one
enabled, credential-free, Chat-only model per dedicated IPv4 loopback port
outside the existing Ollama and listener ports. `llama-server` uses a plain
`http://127.0.0.1:PORT/v1` base URL and the configured model ID as its
alias. Ollama uses `protocol: ollama-chat`, `disable_chat_tools: true` for
text-only models (`false` for [native tools](configuration.md#native-ollama-chat)),
`http://127.0.0.1:PORT` and a model ID with an explicit tag. Reference
the registration names in the usual pools and in the top-level policy:

```yaml
local_runtimes:
  budget: 17179869184
  servers:
    local-gguf:
      kind: llama-server
      executable: 'D:\models\bin\llama-server.exe'
      sha256: REPLACE_WITH_EXECUTABLE_SHA256
      memory: 8589934592
      gguf: 'D:\models\reviewed.gguf'
      gguf_sha256: REPLACE_WITH_MODEL_SHA256
    local-ollama:
      kind: ollama
      executable: 'D:\models\bin\ollama.exe'
      sha256: REPLACE_WITH_EXECUTABLE_SHA256
      memory: 8589934592
      directory: 'D:\models\dedicated-store'
      manifest: REPLACE_WITH_MANIFEST_SHA256
      allow_pull: true
```

Use 64 lowercase hexadecimal digits without a `sha256:` prefix. Protect
the profile, installed binaries, dependencies and model files against
untrusted writes. Supply clean absolute paths without links. Use a new
empty directory dedicated to Ollama; `.llmgw-runtime.lock` marks a
dedicated store for reuse. Never point it at a personal installation.
These are trusted native processes, not sandboxes. Other local programs
can reach their numeric loopback ports; use a trusted host. The gateway
checks the server PID on each connection (Windows TCP owner table,
Linux `/proc`, macOS `/usr/sbin/lsof`) and fails closed if unavailable.

Restart the gateway to change this policy. No automatic start or adoption.
Choose **Administration > Dedicated local models** or use the active
console port and temporary admin key, for example:

```text
llmgw models runtime local-ollama status --web-port 8081 --console-key-env LLMGW_CONSOLE
```

`POST /api/runtimes/NAME/ACTION` on the authenticated local admin console
accepts an empty body. `status` checks the operator's memory estimate
against shared byte headroom and the actual GGUF size. `start` reserves
that estimate until exit, verifies file pins and waits for health.
This is a budget, not automatic RAM/VRAM detection or an OS memory limit.
For Ollama use `pull` only after enabling downloads (explicit network
access), then `load`. The gateway verifies the pinned manifest at load
and before inference. `unload` removes eligibility without stopping the
server. A failed pull may leave data on disk; it does not approve a new
digest. `stop` terminates the owned process tree, including any active
generation. Operations use `runtime.request_timeout`; after an uncertain
operation check status before retrying. Gateway shutdown stops owned
processes; no service installation or external daemon changes.

## Local web console

Choose one startup mode. Do not run a second server on the same address.

```powershell
.\llmgw.exe serve --web --request-usage
```

`--web` starts the inference listener and management console together. To start
only the console and wait for **Administration > Start**, use this instead:

```powershell
.\llmgw.exe serve --console-only --request-usage
```

With no profile, `serve --console-only` starts a first-run console instead.
Sign in with the printed temporary key, then enter `/setup` in
**Administration > Console command**. After [guided setup](configuration.md#guided-setup)
saves the profile, stop that console and start `serve` again. The first-run
key cannot manage the saved profile. For an existing profile, reload or
restart after setup. Changes to administration or the profile filename
require a fresh `serve`. Update `-c` if the file extension changed.

Open the address printed at startup and use the configured
[administration sign-in](security.md#administration-sign-in). Use `--web-port 0` for an
automatically assigned port. The console binds only to `127.0.0.1` and is off
by default. At the default port, either `http://localhost:8081/` or
`http://127.0.0.1:8081/` opens the console. The browser redirects to the
printed address on the same port: `localhost` for persistent administrator
sign-in, `127.0.0.1` for ephemeral sign-in.

In ephemeral mode, each `serve` process prints one temporary key granting
full administration.
Keep the terminal and redirected stderr private. The key is never written to
the API vault or profile. Ctrl+C exits the process and invalidates it.

The header's theme selector defaults to **System** (monitor), which follows
your browser's color preference. Choose **Light** (sun) or **Dark** (moon)
to keep that theme even when the system changes. Your choice applies across
tabs for this console address. Select **System** to resume automatic changes.

- **Home** groups request outcomes, capacity, latency, token throughput and
  model calls. Mean time by model covers all pools. Search the worker pools
  by name, model or strategy, or select a pool name to open its statistics.
  The header controls refresh, pause/resume and content width.
  Pausing updates does not pause inference or statistics collection.
- **Models** filters by pool or registration and compares reservations, slot
  use, timings, token usage, watchdog events and each model's share of calls
  and output. Filtering changes which models appear, not their all-pool totals
  or averages. Select
  a membership tag to open that pool in **Pools**.
- **Pools** shows the selected pool's strategy, queue, capacity and members,
  including idle and disabled entries. Compare **Assignments** for fresh work,
  **Continuations** and **Retries** for repeat work, and **Calls** for finished
  generations. All metrics here are specific to the selected pool.
- **Cache** shows storage, hit ratio, documents and file ranges across all API
  keys. Filter by username and select **View** on a namespace. **Documents**
  lists its retained planner history even when **File ranges** is empty.
  Select **View** on an entry to open **Details**, then **Contents** to read it.
  See [Browse cached files](#browse-cached-files).
- **Telemetry** graphs requests, token usage, response latency, throughput,
  calls, reasoning watchdog events, blocked reservations and capacity outcomes.
  Choose a window within the configured
  `runtime.status_minutes`, point at a minute for values or toggle series in
  the legend. Missing latency and throughput measurements leave gaps. The
  console refreshes every three seconds by default (`runtime.refresh_interval`).
- **Costs** shows [estimated spend](#estimated-costs), the monthly budget and
  usage coverage, with searchable **Line items** and **Models** views.
- **Administration** shows server state and aggregate planner cache usage,
  quota and persistence mode. **Start** loads the saved profile. **Stop** and
  **Restart** stop new inference, drain active requests within
  `runtime.request_timeout` and release the listener, managed workers and cache.
  Restart starts them again with the saved profile. Stop leaves the console
  running, with status and Configuration available. Cache, chat, API keys and live
  reload require a running gateway. A failed startup leaves the console open
  for corrections and another Start; check the terminal for the error.
- **Configuration** edits the full YAML or JSON file, including provider URLs,
  paths and startup settings. A save validates it, rejects stale edits, and
  verifies a sibling `.pre-web-*.bak` backup before replacing the profile.
  Live changes apply immediately. Review pending changes before reloading.
- **API keys** lists metadata and creates, rotates or deletes scoped keys in
  the running vault. Changes apply immediately. New tokens appear once.
  [Guided setup](configuration.md#guided-setup) can initialize a new listener
  vault. Legacy v1 remains read-only. Upgrade or rekey vaults via the CLI.
- **Workflows** combines [inference workflows](workflows.md#inference-workflow-administration)
  and chat. Select `chat` for a streaming conversation or `agent` for a planner
  run. Old `#chat` links open `chat` here. On keyed profiles both views require
  a listener key. Select an active user and key name or enter a token manually.
  By default the [selected name](configuration.md#console-listener-preferences)
  survives console restarts, even before the first run or when the port changes.
  The separate [Local commands](workflows.md#management-console) view requires
  a pinned project directory and preview approval.

### Live requests

Start the gateway with `serve --web` and the same profile your clients use.
Open the printed console URL in a browser, including VS Code's integrated
browser, sign in as an administrator and select **Home**. You do not need
the listener key used by Copilot or any other client.

While a keyed listener is running, **Home** summarizes live requests by
stage and shows the longest elapsed time. Parallel workers do not count as
separate requests. Select **View all** or the **Live requests** tab for the
full list, oldest first. Search by request ID, API, username, workflow, stage,
output label or pool. A worker match keeps its parent request and sibling
workers together.

**User** is the authenticated listener username, not the key name or the
request body's `user` field. **Workflow** shows **Pending** until selection,
then the actual route (for example, `chat`, `agent` or `direct`). Workers
belong to the user and workflow shown on their parent request.

Each request also shows its full gateway ID, API, stage, pool and elapsed time. Queued requests show
position, wait time and the reason for waiting. A cooldown countdown is not
a guaranteed start time. Planner phases, rounds, compaction passes and
parallel workers appear when applicable. Select a pool to inspect capacity.

**Received** counts upstream response body bytes for the current model call,
including event framing and metadata. Each worker has its own counter. It
resets on the next call and does not count gateway keepalives. This measures
traffic, not billable tokens or percent complete.

**Generating** changes to **Reasoning**, **Writing response** or **Tool call**
when the provider reports that activity. The label reflects the last observed
event. A provider may buffer its reply or stay silent during private reasoning,
so a stationary counter alone does not mean the request stalled.

Rows disappear on the first refresh after completion, failure or cancellation.
Updates use `runtime.refresh_interval` (default `3s`); short stages can fall
between refreshes. **Pause updates** freezes the display, not the requests.

The authenticated console's `GET /api/status` includes these snapshots in
`progress` (`[]` when idle or detached). They omit prompt and response text,
tool data, key identities and caller-supplied `client_id` values.
This does not change the listener's aggregate `GET /v1/status` or the
per-key scope of `GET /v1/progress`. Keep admin credentials on the console
port; never configure them as model credentials.

### Request failures

The console shows the latest failure on every dashboard page, including
**Models**, even if the request finished between refreshes. Dismissing the
notice hides it until another request fails. **Failures** lists the last 100
failed requests, newest first. Search for a terminal request number such as
`#26`, a live request ID, user, workflow, API, stage, pool, model or reason.
Select a failure count in **Models** or **Pools** to filter the list.

These counts cover retained terminal failures, not all generation attempts.
**Warnings** and **Stops** are reasoning watchdog events. Canceled requests
and successful retries do not add failures. A stream can fail after HTTP 200;
the list shows the subsequent error status when known.

* `missing_action`: the model returned HTTP 200 but the planner required a
  tool call. Check the model's tool support and the
  [private correction budget](planning.md#queuing-tool-calls).
* `queue_timeout`: no eligible reservation was available before the local
  deadline. This is not a provider rate limit. Check the recorded pool,
  blocking reason and any pinned continuation before changing queue settings.
  A different model may be idle but ineligible. A queue failure is not charged
  to the prior coordinator or to the model a continuation was waiting for.

The authenticated console's `GET /api/status` returns `recent_failures` even
without a keyed listener. History stays in memory across profile reloads and
clears on gateway restart. No prompt, tool payload, provider response text,
key identity or caller-supplied progress ID is stored. Listener status and
progress endpoints do not expose this history.

### Console automation

For automation, send an empty `POST /api/start`, `POST /api/restart` or
`POST /api/stop` to the loopback **console** address, not the inference port.
Use `Authorization: Bearer` with the temporary console key or a persistent
mode's session token, never a listener key. In vault mode, `POST /auth/login`
with JSON `{"proof":"<admin-key>"}` returns `token`. In RSA mode first
`POST /auth/challenge`, sign `challenge`, then `POST /auth/login` with
`{"id":"<id>","proof":"<signature>"}`. `POST /auth/logout` with the session
bearer revokes it. `202 Accepted` for a control action acknowledges the request, not completion. Read
`GET /api/status` with the same key for `server_state`: `starting`, `running`,
`restarting`, `stopping`, `stopped` or `failed`. Start is valid when stopped or
failed; Stop and Restart require running. Conflicts and failed profile
preflight checks return `409`.

Gateway restart reuses the foreground process, executable, environment and
flags. A passphrase-unlocked vault can be reused when its configuration is
unchanged. To change binaries, environment, console listener settings or
enter a new passphrase after the terminal reload reader starts, exit with
Ctrl+C and run `serve` again. Ctrl+C may interrupt active generation.

The console is embedded in the Go executable. No external asset server or
Node.js installation is needed to run it. See [rebuilding console dependencies](build.md#rebuild-console-dependencies)
for source changes.

## Browse cached files

Use the same keyed profile as the running server. Replace the example path
with your own and obtain a reference from one of the listing commands first.

```powershell
$pool = Join-Path $env:APPDATA 'llmgw\config.yaml'
.\llmgw.exe -c $pool cache
.\llmgw.exe -c $pool cache --documents
.\llmgw.exe -c $pool cache --json
.\llmgw.exe -c $pool cache --view REF
.\llmgw.exe -c $pool cache --contents REF
```

Use the listener key prompt, `--api-key-file` or `--api-key-env`. Replace `REF` with a `doc-`
label, a file range reference, or a unique prefix. `files` is an alias for `cache`.
`--contents` prints plain text; add `--json` for a JSON response with a `text`
field. As with other CLI snapshots, `runtime.event_bytes` limits the response size.
The shell, chat and `GET /v1/cache` see **only the authenticated key**, even
if another key has the same username. `GET /v1/cache/{ref}` returns a document
summary or one file range. `GET /v1/cache/{ref}?view=contents` returns the
document transcript or the captured file range.
Both routes require listener authentication. The regular status endpoint
never includes paths or file contents.

**The local administrator can see all users' cached paths, text and transcripts by default.**
The web console uses its own authenticated `GET /api/cache` and
`GET /api/cache/{ref}` endpoints with the same `?view=contents` option.
`read_loop.cache_view` controls both APIs: `preview` allows listings, summaries
and contents, `metadata` allows only listings, and `disabled` blocks browsing.
This is independent of planner reuse and aggregate statistics. Restrict this
setting for sensitive workspaces.

**Documents** shows active planner turns first, marked **in progress**. Open
**View** and select **Contents** to follow the request, assignments and
completed exchanges. The preview updates at planner and worker batch
boundaries on the console's usual refresh cycle, not token by token.

The preview lives in memory only. It is not a checkpoint or a searchable
snapshot. A new plan shows **Not saved**; a resumed plan shows the last
saved disk size on the same row. On success the saved handoff, checkpoint
or final document replaces the preview. Cancellation or failure discards
the preview without replacing any prior snapshot.

During [specialist compaction](planning.md#specialist-summaries), including
for direct requests, **Documents** and `cache --documents` show a temporary
entry marked **compacting**. With previews enabled, use **Contents** or
`cache --contents REF` to inspect the current transcript. Each accepted batch
updates the encrypted file. Its label expires when editing ends. No read or
edit request is forwarded to the client, and the file is never a checkpoint.

The table also lists each plan's current or final encrypted snapshot. With
[history enabled](planning.md#encrypted-working-documents), it also lists retained
consumed handoffs and checkpoints. The table shows encrypted size, last
access, idle expiry and the number of current file ranges. **Details** shows
the plan type, API, rounds, message counts, components and pending calls.
**Contents** loads the goal, planner and component messages, tool calls and
client results as plain text on demand. An assignment label such as
`planner/4/2` points to the second call in the fourth planner message in
that document. This is a transcript, not a dump of
provider replay data, internal lookup results or resume state. It can contain
sensitive prompts and tool output, including text from expired file ranges:
document retention uses `planner_cache.idle_ttl`, not `read_loop.cache_ttl`.
Labels are not resume handles. Inspection never reactivates a consumed handoff.

**File ranges** shows only [validated client reads](guardrails.md#delegated-file-reads).
Select **View** for the range details, then **Contents** to see the returned
text with original line numbers. Each row is a
captured range, not necessarily the whole file or its current contents. The
gateway never opens the path or asks the client for more lines. The range
response excludes the surrounding transcript. A handoff can reuse its own ranges; completed plans
and checkpoints show read-only snapshots. Claimed and consumed handoffs are
excluded. Ranges disappear at `cache_ttl` or document expiry or eviction,
whichever comes first. Browsing does not refresh either timer or LRU order.

Text size sums the UTF-8 bytes of listed ranges, including separate snapshots
of the same lines. Disk size includes all encrypted working documents for
that key, including history with no visible ranges. Paths are counted once
per key. Removed keys have no current username or key name.

## Offline policy checks

Check an explicit local JSON or YAML profile before starting the gateway:

```powershell
.\llmgw.exe diagnostics check D:\LLMGW\config.yaml
.\llmgw.exe diagnostics check D:\LLMGW\config.yaml --strict
```

The command validates the profile using the same rules as loading it. It
does not look for a default profile, open vaults, start workers, contact
providers or edit settings. Global configuration and authentication flags
are not accepted. The input limit defaults to 4 MiB (`--profile-bytes`).

The JSON report contains `checks` and the totals `passed`, `warnings`,
`skipped` and `errors`. It omits paths, names, limits, profile contents and
raw validation errors. A `missing`, `unavailable` or `invalid` profile is
the only finding when validation cannot complete. These results exit nonzero.

| Check | When it warns |
| --- | --- |
| `listener_authentication` | No listener key vault is configured. |
| `listener_scopes` | Listener keys are configured without [explicit permissions](security.md). |
| `inference_limits` | At least one username with `chat` or `embeddings` lacks a per-user request limit. |
| `persistent_admin` | Administration uses the default ephemeral mode rather than RSA or an administrator vault. |

Warnings flag valid policy choices for review. Only `--strict` makes them
fail the command. The report marks scope checks `not_applicable` without
listener keys, and limit checks `not_applicable` without scoped inference
users. Skipped checks never fail strict mode. A `pass` describes configured
policy, not operational readiness. Use the [recovery inventory](#recovery-inventory)
to check file presence or [local health probes](#local-health-probes) to check
whether the running gateway is admitting requests.

## Recover supervised work

When [supervised work](sessions.md#supervised-work-and-jobs) is enabled,
backups include the encrypted board, job grants by key ID, event digests,
budget reservations and results. They do not contain webhook environment
secrets or bridge credentials. Review `work_items` on assistant restore.
After restart, restore or a routing reload, inspect `GET /v1/work` as the
original owner. Check destinations, history and deadlines before resuming
each held task, job or delivery with the current ETag. Reconcile bridge
offsets with the restored event ledger: a snapshot cannot know about events
or deliveries after its creation. Never treat an interrupted execution or
uncertain send as proof that no side effect occurred.

## Recovery inventory

Run this offline against one explicit local JSON or YAML profile:

```powershell
.\llmgw.exe recovery inventory D:\LLMGW\config.yaml
```

The command reads the profile and checks file metadata. It does not search
for profiles, contact a gateway, unlock vaults, copy files or change data.
Global configuration and authentication flags are rejected. The default
profile limit is 4 MiB; set `--profile-bytes` to change it. Use a trusted
local filesystem, not a mapped share or network mount. Direct network paths,
symlinks, empty files and directories are not counted as present.

For example, a profile with just a passphrase-only listener vault and no
owner records can report:

```json
{"components":{"listener_passphrase":"external","listener_vault":"present","profile":"present"},"present":2,"external":1,"gaps":0}
```

- `present` means a nonempty regular file was found. Only the profile is
  parsed. Vault contents, unlock methods and ownership links are not verified.
- `external` means recovery needs separate material or access, such as a
  passphrase for a vault with no configured unlock file, an administrator's
  private key or access to an identity provider. Verify these separately.
- `missing`, `unavailable` and `invalid` count as gaps. The command still
  prints the report and exits nonzero. An invalid profile stops the inventory.

The report covers configured listener, provider, assistant and administrator
vaults and their configured unlock files, assistant state, and configured
administrator public key, passkeys and console settings. It includes existing
listener owner records and flags their absence when both listener and
assistant vaults are configured. A new installation may not have created
these records yet. Disabling sessions does not remove assistant storage.

**Zero gaps does not mean you have a working backup.** Keep unlock material
separate from the data and review [core backup and restore](#core-backup-and-restore),
[assistant backup and restore](sessions.md#backup-and-restore) and
[owner recovery](sessions.md#recover-an-owner). This inventory excludes
workspace files, workflows, caches, tools and live grants. It does not
prepare an archive, inspect recovery slots or test a restore.

## Core backup and restore

Use `recovery backup` to preserve one stopped instance's profile and core
storage together. Use `assistant backup` instead for a data-only snapshot
that can be taken while serving. Both require separate recovery material.

### Create a backup

Stop the gateway, console and other writers first. Use a trusted local
filesystem with an existing private parent directory and a **new** archive
name. The command checks the explicit profile, takes available store locks
and rereads the files for changes. A busy store or missing required file
stops backup. Locks do not detect every writer.

```powershell
.\llmgw.exe recovery inventory D:\LLMGW\config.yaml
.\llmgw.exe recovery backup D:\LLMGW\config.yaml D:\Backups\core.enc
```

For persistent administration, use local admin authorization as usual
(`--admin-key-file` and, when needed, `--admin-passphrase`). The command
does not open a browser. It prompts twice for a **separate archive
passphrase** of at least 12 bytes. For unattended use, add
`--passphrase-file D:\Secrets\archive.pass` to backup, preview and apply.
Use a restricted, single-line file (at most 4 KiB, optional LF or CRLF).
Do not use a vault unlock file or an admin key as the archive passphrase.

The archive contains the original JSON or YAML profile, configured listener,
provider, assistant, operations and administrator vaults, listener owner
records, assistant and operations state and configured admin public key,
passkeys and console settings.
The profile limit is 4 MiB; the combined core file limit is 64 MiB. Processing
is in memory and requires more RAM than the input size. Owner records are
required when both listener and assistant vaults are configured. An unused
instance may not have created them yet. Do not create dummy files to pass
inventory.

The versioned archive uses Argon2id and AES-GCM. Backup verifies the sealed
archive and checks the published bytes. The JSON report lists component
labels and separate recovery dependencies, not paths or secret values.
Keep the archive passphrase, **original unlock files**, vault passphrases,
admin key or private signing key, and external identity access separately.
Configured unlock files must exist at backup time but are not copied.
The command checks vault envelope formats; it does not establish that every
vault can be unlocked or that every stored record is usable.

### Preview and restore

Choose a **nonexistent** local directory. Preview authenticates the archive,
checks its component set and validates the relocated profile without creating
files. Inspect `components`, `external` and `revision`. Apply only after
review, using the same archive and destination:

```powershell
$archive = 'D:\Backups\core.enc'
$destination = 'D:\Recovery\isolated'
$preview = .\llmgw.exe recovery restore $archive $destination | ConvertFrom-Json
$preview
# After reviewing the preview:
.\llmgw.exe recovery restore $archive $destination --apply $preview.revision
```

Apply refuses stale revisions and existing destinations, including empty
directories. It writes the core files under fixed names, verifies them,
and writes `config.json` last. The original instance stays untouched.
No gateway, workflow, job, provider or tool is started. To roll back,
continue using the original profile, not the recovered copy.

Before using the copy:

1. Supply each separately retained unlock file at its new configured
   location (`listener.unlock`, `assistant.unlock`, `provider.unlock`, `operations.unlock` or
   `admin.unlock`) or point the corresponding `unlock_file` at a protected
   copy. For passphrase-only vaults, keep using the original passphrases.
2. Review the restored profile. Only core paths are remapped. Model and
   identity environment variables, workflow directories and history,
   workspaces, tools, caches and other external files are not collected.
   Existing references and routing policy remain in the profile. Check
   these and listener ports before starting anything.
3. Run `recovery inventory` on the restored `config.json`. Test actual
   vault access, owner identity and private data in isolation. A recovered
   listener vault may contain keys revoked **after** the backup. Review
   access before bringing the copy into service. Live grants are not restored.

If interrupted during apply, inspect the incomplete directory and choose a
fresh destination. The command never merges with an existing installation.

## Instance recovery

Use the [core backup precautions](#create-a-backup), then opt into a locked
instance archive. Select at most one absolute directory per class; omit
any class you do not want. Use a curated export, not your home directory.

```powershell
llmgw recovery backup D:\LLMGW\config.yaml D:\Backups\instance.enc --instance `
  --workspace D:\Export\workspace --history D:\LLMGW\config.yaml.runs `
  --artifact D:\Export\results
llmgw recovery copy D:\Backups\instance.enc E:\Managed
llmgw recovery prune E:\Managed --keep 7
```

Instance v2 adds up to 4,096 regular files and 64 MiB combined to the
64 MiB core (192 MiB sealed archive bound). Links, hidden components,
protected key extensions and configured secrets are rejected; run-history
lock files are skipped. Inspect other documents for embedded secrets.
Encrypted workflow `.run` files are distinct from executable definitions.
The assistant state includes work history and stored results.

`copy SOURCE DESTINATION` accepts a local archive or explicit HTTPS GET
object and an existing absolute directory or HTTPS PUT object. At most
one side can be remote. PUT requests use `If-None-Match: *` and verify
with GET. No redirects, URL credentials or query tokens. Use a protected
mount or a trusted endpoint with independently configured access controls.
Only authenticated instance ciphertext is transferred. Mounted names are
`SHA256.llmgw`. `prune` checks managed copies with the same passphrase;
review its proposed removals, then repeat with `--apply REVISION`. It keeps
at least one newest verified file by modification time. Do not run other
writers during pruning. Use remote storage policy for HTTPS retention.

Preview and apply `recovery restore` as above. A whole-instance restore
writes `profile.locked`, **not** a usable config. Resources land in
`recovered/workspace`, `recovered/history` and `recovered/artifact`, never
the old paths. Bring the original unlock files to the new directory
independently. Use `--passphrase` for a listener prompt and the corresponding
provider, assistant and administrator options if needed.

```powershell
$review = llmgw recovery release D:\Recovery\isolated | ConvertFrom-Json
$review
llmgw recovery release D:\Recovery\isolated --apply $review.revision
```

Release verifies local administration and unlocks, validates assistant
indexes, holds pending work, pauses recurrence, invalidates approval gates
and removes device and sender links. Uncertain sends are not replayed.
It publishes a minimal loopback `config.json` with relocated stores, existing
session read access and accounting. It does not start anything. The full
relocated settings stay in `profile.locked` for manual reference. Reconfigure
models, integrations, workspaces, cache, grants and telemetry deliberately;
do not copy the locked settings wholesale. Rebuild disposable caches locally.
Keep the original intact for rollback.

### Inert migration

Run `llmgw migrate FORMAT EXPORT NEW-STAGE --kind KIND [--against PROFILE]`
on an explicit UTF-8 export up to 16 MiB. Use `openclaw`, `claude`, `codex`
or `hermes` with `json` or `jsonl` for user/assistant messages (including
Claude chat messages and Codex response items). OpenClaw also maps agent IDs,
primary model and provider model IDs. Use `memory` or `skill` for one
reviewed text or Markdown document. Inspect mapped counts, unsupported
items, conflicts and reauthorization categories. Conflicting names are
omitted. Repeat with `--apply REVISION` and a separate passphrase to produce
an encrypted v1 record set. `--passphrase-file` is supported. Treat text
as untrusted; staging neither executes content nor imports authentication
fields, binds an owner, enables accounts or activates tools or jobs.

## Local health probes

To enable probes, configure `api_keys` and grant `health:read` to a
dedicated supervisor username in [listener access](security.md). Merge
this entry with existing users. Introducing `listener_access` makes the
listener deny other operations unless explicitly granted.

```yaml
listener_access:
  users:
    supervisor: [health:read]
```

Restart the listener after changing permissions. Neither route is registered
unless at least one user has this scope. Use `Authorization: Bearer KEY` on
the configured numeric loopback address with an empty GET request. Browser
origins, forwarding headers and query strings are not accepted. No separate
port, anonymous access or `status:read` permission is needed.

| Listener state | `GET /livez` | `GET /readyz` |
| --- | --- | --- |
| Accepting requests, including a pending profile edit | 200 | 200 |
| Draining for a reload | 200 | 503 |
| Admitting work again after a successful or failed reload | 200 | 200 |
| Handler closing, if still reachable | 503 | 503 |

Responses have an empty body and `Cache-Control: no-store`. Treat a 401 or
403 as an access problem. An unavailable listener key vault can cause both
probes to return 503. A stopped service may refuse the connection entirely.
Use readiness to pause new work during a drain, not to trigger a restart.
Probes do not contact a provider, check route availability, reserve capacity
or spend an inference allowance. A ready gateway can still reject a request
because of a busy queue, a user limit or a provider failure.

## Reloading profiles

`serve` checks the YAML or JSON file every second by default, including edits
made outside the console. Web saves trigger an immediate check. The gateway
compares validated settings after applying defaults and session classifier
overrides. Comments, formatting and equivalent duration strings do not cause
a reload. Invalid or missing files leave the working configuration active.

- **Live:** `rules.queue` (including `timeout`, waiter limits and backoff),
  profile polling, console refresh, scrolling and input limits. Changing
  `timeout: 15s` to `timeout: 2m` affects new reservations; existing waiters
  keep their original deadlines. CLI-only settings affect new CLI processes.
- **Drain and reload:** Changes to `costs`, models, pools, routing and planner policy,
  managed classifiers, planner storage and other internal limits require
  approval. Use **Drain and reload** in the web banner or type `reload` and
  press Enter in the interactive **serve terminal**. `status`, `/status` and
  their JSON views report pending changes. Listener keys cannot authorize a
  reload. Use `--web` for approval when `serve` has no interactive terminal.
- **Relaunch `serve`:** Changes to `admin` require a new foreground process.
  This also applies to `runtime.workflow_team` if console workflows use the
  profile team. An inference restart does not recreate the console.
- **Restart the gateway:** Changes to `listen`, `api_keys`, `listener_access`,
  `agents`, `agent_templates`, `agent_teams`, `runtime.ollama_binary`,
  `runtime.quiet`, `runtime.request_usage`, `runtime.workflow_team`
  and the HTTP server's `header_bytes`, `header_timeout`, `read_timeout` or
  `idle_timeout` require restarting the server. Changes to an active persistent
  store or its model bindings also require a restart. A mixed edit is applied as a unit,
  using the most restrictive action. Use **Administration > Restart** or
  relaunch `serve`. The console's own HTTP listener keeps the settings it had
  at process startup. Changing environment variables also requires a new process.

After a restart or restore, [registered links](security.md#access-profiles-and-pairing)
remain inactive until their owner confirms each one. Inspect restored
registrations before confirming: the backup may predate a revocation.
Transient pairing codes and [action approvals](clients.md#independent-action-review)
are not recoverable. A successful routing reload also clears them. Review
held webhook results again before resuming; never retry uncertain sends
automatically.

Hosted workflows and private worktrees share the encrypted assistant quota.
After restart, inspect [hosted run history](workflows.md#native-run-and-gate-protocol)
and obtain fresh approval for pending changes. An interrupted publication
requires manual file inspection, not replay. Discard unused private copies
and purge terminal runs separately. Managed background handles and their
output are memory-only and are canceled on shutdown. Managed tools and
hosted workflow definitions require restart to change.

During a drain, accepted inference requests, including streams and work
waiting in model pools, finish under their existing limits. The gateway
holds unstarted [detached session turns](sessions.md#queued-detached-turns)
and [follow-ups](sessions.md#steering-and-follow-ups) for owner review
before switching pools. Review each held message separately. A successful
routing replacement discards incognito chats. Live viewer connections end
on drain, not the underlying detached generation. Reconnect using the
committed turn URL. Neither incognito text nor provisional deltas are
recoverable from a backup. New inference receives HTTP 503
with `Retry-After`. Status, the console and the current login stay available.
The gateway rechecks the approved revision and prepares replacement workers
before switching. If the file changes or preparation fails, the previous
configuration resumes. Review the new revision or retry after correcting the
problem. Reloading does not renew the temporary console key.

Compatible reloads retain encrypted plans, cooldowns and statistics. Changing
the statistics window sizes starts a new measurement window. Changing planner
storage, disabling planning, removing a model or redirecting an existing model
can discard saved tool handoffs and checkpoints. The banner warns before a
cache reset. Waiting for a client to return tool results is not active inference.

## Troubleshooting

Match the request number in the `serve` terminal to the client error. Check
`error.code` as well as the HTTP status: two failures with the same status
can need different fixes.

| Symptom | What to check |
| --- | --- |
| `status` cannot connect | Start `serve`. Check the listener address and `-c` path in both terminals. A private `cli` session has no HTTP listener. |
| CLI reports a profile mismatch | Use the same profile and classifier overrides. Approve any [pending reload](#reloading-profiles) before reconnecting. |
| `401` on the inference port | Supply a current [listener key](security.md#listener-api-keys), not the web console key. |
| `413` with `context_length_exceeded` | No attempted worker could fit the input. Check [compaction settings](planning.md#context-compaction) and [model budgets](configuration.md#optional-worker-controls), then shorten the history or lower the client's input limit. |
| `413` with a byte limit | Reduce the serialized request, especially inline images. This is `runtime.request_bytes`, not a token limit. |
| `503` or `429` with `gateway_busy` | Check `error.pool` and `error.reason`. Look for [queue pressure](routing.md#routing-rules), closed schedules or an exhausted [cooldown](configuration.md#cooldowns-and-schedules). |
| `402` or `429` with `insufficient_quota` | Check the upstream provider's credit balance, billing limits and user or project budget. Stop automatic retries until the limit resets or is raised. [Streaming clients](clients.md#provider-credits) can receive this code after HTTP `200`. |
| Temporary upstream `429` | Respect the provider's `Retry-After` and check its rate limits. More gateway slots will not raise those limits. |
| `404` from `responses/input_tokens` | The worker may not implement provider counting. Choose a [local token counter](configuration.md#optional-worker-controls) for that model. |
| `400` with `completion_token_limit` | Inspect the generation's `limit`, `limited_by` and reasoning usage. Reduce the task or adjust the relevant output budget. |
| `502` during classification or planning | Check `stage` and `reason` in the logs. Verify that the classifier supports structured Chat output and that the selected worker supports the requested API and tools. |

## Routing logs

`serve` writes a numbered route and outcome to stderr for each inference request,
including requests from VS Code. Match the numbers when requests overlap. For
the [Qwen example](../examples/qwen4/README.md), use the same profile and
terminal environment that you configured during setup:

```powershell
$pool = Join-Path $env:APPDATA 'llmgw\qwen4.json'
.\llmgw.exe --config $pool serve --request-usage
```

Example output:

```text
14:32:01 #1 route complex -> "local" host="127.0.0.1:11434" model="llmgw-qwen4:262k" api=chat/completions effort=high vision=true classifier="classifier" classify_input=history classify=386ms pool="complex"
14:32:02 #2 failed workload=standard endpoint="-" status=503 total=410ms stage=route reason="queue_full pool=standard"
14:32:05 #1 done workload=complex endpoint="local" status=200 total=4s first_byte=812ms bytes=16243 first_output=965ms in=80 out=120 avg_out=30.0tok/s prefill=209.6tok/s decode=43.0tok/s
```

- `route` means the worker was reserved. Its budget check can still reject
  the request before generation. A stream can fail after HTTP `200` has
  already been sent.
- Check `workflow=` on the matching `done` line, not just the workload or
  category. For VS Code, check the **first user request** separately from
  subsequent tool results. `workflow=chat` means ordinary chat was selected;
  `workflow=agent` means a named agent run. When selection is bypassed, the
  `route` line can include `workflow_reason=`. For example, `not_user_turn`
  is normal for an ordinary tool reply. `workflow_permission` indicates a
  missing `workflows:run` grant, `tool_search` or `non_function_tool` an
  incompatible tool, and `text_format` or `text_options` unsupported output
  settings. These labels don't include prompt text or tool arguments.
- For automatic workflow classification, `agent_input=` on the outcome line
  reports whether the gateway isolated a wrapped user request (`wrapped`),
  used the latest user turn as-is (`latest`), or could not offer the agent
  (`unavailable`). This is separate from `classify_input=history` or `delta`,
  which describes conversation matching, not the workflow decision.
- `503` with `error.code: gateway_busy` identifies local scheduling pressure,
  not a provider rate limit. Check `error.pool` and `error.reason` or the
  logged `reason`. With `runtime.busy_status: 429`, clients may display
  "Rate limit exceeded". Direct upstream rate limits keep the provider's
  original status, body and `Retry-After`.
- Provider HTTP `402` or an explicit error code or type of `insufficient_quota`,
  `billing_hard_limit_reached`, `insufficient_credits`, `credits_exhausted`,
  `budget_exceeded` or `user_budget_exceeded` identifies a billing or budget
  limit. The registration is skipped for `runtime.quota_cooldown` (default
  `5m`). Look for `quota_retry` with the previous endpoint and the replacement
  pool and endpoint. If [failover](routing.md#provider-quota-failover) is
  exhausted, the gateway uses `runtime.quota_message` for its final error.
  A `429` alone does not identify exhausted credits.
- `planning_api_retry` means the model rejected Responses `input` with HTTP
  `400 invalid_union`. The gateway is retrying the planned turn via Chat
  Completions on that same model. This [compatibility retry](planning.md#upstream-api)
  does not put the model on quota cooldown.
- `context_compaction` with `trigger=input state=compacting` appears before
  each pass. `pass=1/3` means the first of up to three passes. With a local
  tokenizer, [omission fallback](planning.md#context-compaction) can raise
  the default `excerpts` maximum to six. The next
  compaction line for that request and worker reports `state=fit`,
  `state=over_limit`, `state=failed` (recount error), or `state=skipped`
  (too little saved to recount). Compare `original_input` with `input`
  for each successful `recount`.
  [Window strategies](planning.md#input-strategies) report `strategy` and
  `removed_turns` relative to the full conversation. `strategy=adaptive`
  also records the [stage](planning.md#adaptive-compaction): `compress`,
  `micro`, `checkpoint` or `ranked`. Only `ranked` removes whole turns.
  On hard overflow `assistant_excerpts` can follow these stages locally;
  `excerpt_runes` gives its current text limit. An exhausted adaptive `413`
  reports `last_stage` for the last actual recount (`none` if skipped).
  For inline message arrays `retained_bytes` breaks down the remaining
  serialized input by category, without message text. `tools` measures tool
  definitions, separately from calls and results. These are bytes, not token
  counts, and exclude framing between messages.
  `adaptive trigger_percent` in the reason indicates an optional early
  attempt. An unreachable early target leaves the original request in use;
  an actual overflow still requires a successful count. For `excerpts`,
  `excerpt_runes` is the text limit for that pass. A zero means long
  eligible text can be replaced with the omission marker alone. `saved_bytes` measures
  JSON bytes saved relative to the original, not tokens. `context_retry`
  means llmgw switched workers and started again with the full history.
  By default a final `413` reports the last count and either the original count and
  number of recounts, or why compaction was skipped. When protected content
  alone exceeds the limit, shorten the client history or attachments.
- With [specialist summaries](planning.md#specialist-summaries) enabled,
  `trigger=summary state=compacting` identifies the original endpoint and
  specialist. `pool` and live `compacting` progress identify the selected
  destination, which defaults to `exceptional`.
  `round` and `edits` report the current model call and cumulative replacements.
  `generation role=compactor` reports each call and usage when available.
  `state=summarized` means a smaller copy is ready; only `state=fit` means
  it passed the original worker's recount. `invalid_edit` rejects a malformed
  reply or unsafe range, `limit` means the session could not finish within its
  allowance, and `storage_failed` includes insufficient cache space. Check
  `cleanup_failed` for file removal errors. Logs omit excerpts and edit text.
- A `400` with `error.code: completion_token_limit` means a planner or
  component exhausted its output budget and no recovery remains. This is
  not a content-filter decision. A preceding `output_recovery` line
  identifies the interrupted generation. `context_compaction` records a
  final retry with the configured methods and `saved_bytes` (message JSON
  bytes, not tokens), without logging message contents. Check `endpoint`,
  `role`, `round`, `effort` and `limit` for the failed turn. `limited_by`
  identifies the client request, model ceiling, remaining context, or a tie
  such as `client+model`. `provider` means no explicit limit was sent.
  `in`, `out` and `reasoning` are reported when available for that turn,
  not the whole plan. Reasoning tokens count **toward** `out`.
- For a `502` at `stage=planner`, check `reason`. A rejection from
  `responses/input_tokens` means generation was skipped. A rejection from
  `chat/completions` or `responses` means generation reached the provider. The
  log includes the upstream HTTP status and, when available, bounded `type`,
  `code` and `param` identifiers, not the provider's free-form message. Local
  planner validation and component classification failures have separate reasons.
  `model exceeded parallel tool call limit` reports the returned and allowed
  call counts. The limit is `planner.max_calls` (8 by default, one when
  parallel calls are disabled) plus [max_queued_calls](planning.md#queuing-tool-calls)
  (default 0). A `tool_call_queue` line reports the current `batch` and how
  many calls remain `queued`. A `tool_call_retry` line means the whole batch
  was rejected and the next attempt allows just one call. `max_components`
  controls worker concurrency and does not change this limit.
- `classify` measures the local classifier. `first_byte`, `first_output` and
  `total` start at gateway entry. A first body byte may be metadata. The first
  observed output delta can be reasoning, text or a tool call. Neither measures
  the exact time the model generated its first token.
- `classify_input=resume classify=0s` means a tool result went back to the
  original component worker without reclassification. A request can return
  another tool call without contacting the planner. The `done` line still
  shows `workload=planner` for the orchestration path, with the resumed worker
  as `endpoint` (or `multiple` for distinct workers) when no planner ran.
- Each `generation` line identifies one planner or component call under that
  request ID. `elapsed` measures the upstream call and response handling,
  excluding classification, capacity waits and token preflight. `slot_wait`
  measures the separate wait for a resumed worker. Model calls can overlap.
  The gateway buffers planned results before replying, so `first_byte` can
  be close to `total`.
- For `upstream_status=0`, the HTTP client did not return a usable response.
  Check the matching `failed` line for a `cause` such as `missing_api_key`,
  `redirect_rejected`, `dns`, `dial`, `tls_certificate`, `timeout` or
  `connection_closed`. The log omits raw transport errors. An upstream
  `200` can still end in a client `502`: `cause=invalid_stream` means a
  watched reply was incomplete, invalid, oversized or contained an error.
  A recognized budget error in a stream uses the same `insufficient_quota`
  handling as an HTTP rejection.
- `in` and `out` are provider token counts. `avg_out` divides output tokens by
  `elapsed` on a generation line or total gateway time on a direct request's
  `done` line. `prefill` and `decode` appear only when the provider supplies
  those rates directly. Missing usage does not suppress elapsed time.

By default the gateway reads metrics already present in the response.
`runtime.request_usage` and `runtime.quiet` set the defaults for `serve`.
Both default to `false`. Enable at most one. Passing `--quiet` suppresses
the profile's usage request; `--request-usage` overrides profile quiet mode.

`--request-usage` adds `stream_options.include_usage=true` to streaming Chat
requests when unspecified. This can add a usage event to the client's stream.
Omit the flag for providers that reject this option. Responses requests are
unchanged. Metrics are best effort: replies or individual stream events over
`runtime.metric_bytes` (default 1 MiB) are forwarded without further metrics parsing.

With listener authentication, routes, classifier retries, outcomes, model
discovery and key listings include the verified names, for example
`username="alice" key_name="vscode"`. These come from the vault, not a
client-supplied user field. Unassigned keys omit `username`. Neither the
bearer token nor the internal key ID is logged. Profiles without authentication
omit both fields.

Use `serve --quiet` (`-q`) to disable request logs instead. Logs identify
configured hosts and models but omit prompts, replies, images, tool payloads,
headers and credentials. They only cover requests made through this gateway.
