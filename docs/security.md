# Access and credentials

[Home](../README.md) | [Administration](#administration-sign-in) | [Listener keys](#listener-api-keys) | [Vault upgrades](#vault-versions) | [Backups and protection](#vault-protection)

Choose the credential for the connection you are making. Enabling a console
login does **not** protect the inference API. The listener is keyless until
you configure `api_keys`.

| Connection | Credential | Where it belongs |
| --- | --- | --- |
| Editor, SDK or CLI to the inference listener | Listener API key | Client secret storage, prompt, `--api-key-file` or `--api-key-env` |
| Administrator to the console or local commands | Configured `admin` sign-in | Administrator's browser, prompt or private file |
| Gateway to a remote model | Provider API key or OAuth bearer token | Environment (`key_env`, API keys only) or the [provider vault](#provider-vault) |
| Gateway to an encrypted vault | Unlock file or recovery passphrase | Private storage separate from the vault and its backups |

### Operational trust boundaries

Service registration, checking for updates, uploading a backup and exporting
metrics are separate opt-ins. Protect the service executable and update
directory against writes by the service account. Obtain the release key and
each extension publisher key independently of the download. A release
signature does not enable a plugin. Keep signing material off deployment hosts.

Treat selected recovery roots as private input: filesystem checks cannot
recognize credentials embedded in ordinary documents. Review and sanitize
exports before packaging. Keep unlock material, backup passwords and original
admin proof out of those directories. A locked restore is not a secret store:
its profile and selected files are plaintext in a private directory. Protect
it with filesystem permissions and disk encryption. [Instance release](operations.md#instance-recovery)
retains ownership but removes device links, approvals and active destinations.
Review listener keys for revocations after the snapshot. Staged migrations
do not authorize any account or run imported instructions.

The separate encrypted ledger contains private user, model, reviewer and run
identifiers. `diagnostics usage --detail` requires local administrator access
under the profile's policy. Protect its output and the exact rollback copy
created by repair. Treat listener status as aggregate billing information:
restrict `status:read`. Telemetry sends only anonymous counters and sampled
timings, not the local run ID. Timing and volumes can still reveal activity.
Do not attach a raw profile, logs or ledger to a support report.

For a shared machine, start with [listener keys](#listener-api-keys), then
choose who can administer the [console](operations.md#local-web-console).
Administrators can change routing and may see cached content across users.

By default, an authenticated administrator can run an inference workflow
under any active listener key name in the configured vault without retrieving
its token. Set `admin.allow_listener_selection: false` to require the separate
listener token for these runs. The [remembered name](configuration.md#console-listener-preferences)
is a preference, not a credential. Public `/v1` requests on keyed listeners
still require the actual token. No listener key grants administration.

## Device credentials

[Control](clients.md#paired-control) is off by default. A one-use local
invitation binds the issuing user, durable owner, original listener key,
role, ordered scopes and command list. Guard it like a short-lived secret.
Only its digest is held in memory. Expiry, consumption, drain or shutdown
ends its validity. Use `control invite --output` for a new protected file.
On Unix restrict passphrase and invitation files to the current user;
on Windows grant access only to the current account, SYSTEM and local
administrators. Use an independent device passphrase, not a gateway key.

The client keeps its Ed25519 seed and endpoint in a local encrypted vault;
the registration is stored in the encrypted assistant state. Every connection
requires a fresh signed nonce and checks the original key and grant. Revocation
disconnects that device. Replacing its listener key requires pairing again.
Restoring an assistant snapshot discards paired devices rather than reviving
revoked credentials. A control policy change other than named node routes
requires new invitations; remove obsolete registrations locally.

`control:pair` is primary-listener-only. `control:read` is the minimum
client grant, not an implicit grant to read conversations. `control:admin`
and `control:reload` belong to admin devices only. `nodes:host` is for
outbound nodes. `nodes:notify`, `nodes:files` and `nodes:models` authorize
only the corresponding classes of command. No node permission exists for
shells, MCP publication, camera, screen, clipboard, location, desktop input
or activity journals. Do not place unrelated files in the exchange directory.

## Administration sign-in

The JSON or YAML profile's `admin` section controls the web console and local
`setup` and `keys` commands (including `/setup` and `/keys`). It does **not**
enable authentication on the inference listener. Configure [listener API
keys](#listener-api-keys) separately. Protect the profile, credential files,
their directories and backups with OS permissions. A user who can replace the
profile or executable can change the policy outside llmgw.

Choose **one** primary mode. Omitting `admin` selects `ephemeral`.

| `admin.mode` | Web console | Local administration |
| --- | --- | --- |
| `ephemeral` (default) | Temporary `web_` key printed by `serve` | Local OS permissions |
| `rsa` | Sign a one-use RSA-PSS challenge | `--admin-key-file` with the private PEM |
| `vault` | Generated `admin_` key | Hidden prompt or `--admin-key-file` with that key |

In `rsa` and `vault` modes, enrolled passkeys and authorized OpenID Connect
identities are optional **alternative** sign-ins, not mandatory second factors.
There is no fallback to a temporary key. The web console issues an in-memory
session per sign-in. Sign out to revoke it; reloading clears the tab's copy.
Stopping inference does not end console sessions. Exit `serve` to revoke all
sessions and restart it after changes to `admin` or the RSA public key file.
Policy changes affect the next CLI invocation. `setup --admin` replaces the
entire section and authenticates against the previous policy first.

### Generated admin key

Use a new, separate vault. Create private directories first. This PowerShell
example initializes a file unlock slot and prompts twice for a recovery
passphrase. Omit `--admin-passphrase` for file-only setup. Omit `unlock_file`
for passphrase-only operation, which prompts when the vault must be opened.

```powershell
$pool = Join-Path $env:APPDATA 'llmgw\config.yaml'
$private = Join-Path $env:LOCALAPPDATA 'llmgw\private'
New-Item -ItemType Directory -Force -Path (Split-Path $pool), $private | Out-Null
$admin = @{
  mode = 'vault'
  vault = @{
    vault = Join-Path (Split-Path $pool) 'admin.vault'
    unlock_file = Join-Path $private 'admin.unlock'
  }
  passkeys_file = Join-Path $private 'admin.passkeys.json'
} | ConvertTo-Json -Compress
if ($PSVersionTable.PSVersion.Major -le 5) { $admin = $admin.Replace('"', '\"') }
.\llmgw.exe -c $pool setup --admin $admin --admin-passphrase
.\llmgw.exe -c $pool serve --console-only
```

Store the **one-time output** in a password manager. The dedicated vault
retains a verifier, not the token. The admin key is **not** the vault unlock
file or its recovery passphrase. Keep those separate from the vault and its
backups. `--admin-passphrase` selects the recovery slot instead of the file
when opening the admin vault. `--passphrase` still refers to listener keys.
Use `setup --rotate-admin-key` after authenticating to replace the generated
key. Existing sessions last until sign-out, expiration or process exit.

### RSA sign-in

Configure an absolute path to an RSA **public** PEM (PKIX or PKCS#1, at least
3072 bits). Keep the private PEM (PKCS#8 or PKCS#1, unencrypted) in a protected
location outside the checkout. For example, use this section in a profile:

```yaml
admin:
  mode: rsa
  rsa_public_key: 'C:\LLMGW\public\admin.pem'
  web: true
  web_port: 8081
  passkeys_file: 'C:\LLMGW\private\admin.passkeys.json'
```

For web sign-in, copy the challenge from your own loopback console, sign it
locally, then enter the printed signature in that tab. Only the signature
goes to the console. The private key never goes into the profile or browser.

```powershell
$privateKey = 'C:\LLMGW\private\admin.key'
$challenge = Read-Host 'Console challenge'
.\llmgw.exe admin sign $challenge --admin-key-file $privateKey
```

For local administration, specify the RSA-protected profile and private
key directly. This example updates the profile using `setup`:

```powershell
$pool = Join-Path $env:APPDATA 'llmgw\config.yaml'
$privateKey = 'C:\LLMGW\private\admin.key'
.\llmgw.exe -c $pool setup --admin-key-file $privateKey
```

### Passkeys and federation

Set `passkeys_file` to a dedicated absolute `.json` path in a private
directory. After signing in, use **Administration > Add passkey** in a modern
WebAuthn browser. Enrollment and sign-in require a user-verified resident
credential. The file holds public credential records and counters. Use
**Remove all passkeys** to remove enrollment for that file. Each profile
should have its own file. Opening the console at `127.0.0.1` redirects to
`localhost` on the same port before sign-in. Passkeys and login callbacks
still use the printed `localhost` origin.

For federation add the following under `admin` in either persistent mode.
Register the exact redirect URLs `http://localhost:8081/auth/callback` and
`http://localhost:8082/auth/callback` for these example ports. Use an HTTPS
OpenID Connect issuer supporting authorization code with PKCE (S256). Only
the listed, exact `sub` values from that issuer are administrators. Omit
`client_secret_env` for a public client. For a confidential client provide
the secret in the named environment variable to both the CLI and `serve`.

```yaml
  web_port: 8081
  cli_port: 8082
  oidc:
    issuer: https://identity.example.invalid
    client_id: llmgw
    client_secret_env: LLMGW_OIDC_SECRET
    subjects: ['replace-with-provider-subject-id']
```

Use `setup --admin-browser` or `keys list --admin-browser` to get a private
loopback link for **one command**. Open it in the browser and approve with
a passkey or OpenID Connect. This does not require a running gateway. Set
`cli_browser: true` to prefer this flow, or override it with `--admin-key-file`
or `--admin-browser=false`. The default `cli_port: 0` picks a free port;
use a fixed, separate port for providers requiring exact redirect URLs.

`web: true` starts the console with `serve`; `console_only: true` starts it
without inference. Explicit `--web`, `--console-only` and `--web-port` flags
override profile defaults. The web port defaults to 8081. Persistent sign-ins
default to `session_ttl: 30m`, `challenge_ttl: 5m` and `max_pending: 128`.

## Provider vault

Provider keys are independent of listener and administrator credentials.
For an existing [named account](configuration.md), replace its `key_env`
with `vault: true` and configure separate absolute paths. Create the private
directory first, outside the checkout, with access restricted to the service
identity. Do not reuse listener or admin files.

```yaml
provider_vault:
  vault: 'C:\LLMGW\private\providers.vault'
  unlock_file: 'C:\LLMGW\private\providers.unlock'
provider_accounts:
  team:
    base_url: https://api.anthropic.com/v1
    protocol: anthropic-messages
    vault: true
default_provider_account: team
```

Configure the model's matching destination, protocol and `account: team` as
usual. These local commands require the profile's administrative authorization:

```sh
llmgw providers init --provider-passphrase
llmgw providers set team
```

`init` creates a new encrypted vault without overwriting an existing one.
With `unlock_file`, the service can unlock unattended. `--provider-passphrase`
adds a recovery passphrase during initialization or selects that slot when
opening the vault. Omit `unlock_file` for interactive-only operation. Back up
the vault separately from the unlock file and protect the recovery passphrase.
Changing `provider_vault` requires a fresh serve process. `keys` commands
manage the listener vault only, not provider credentials.

`set` reads the API key without echoing it. For unattended file unlock, use
`--key-stdin` with a secret manager's redirected output, never a literal key
in shell arguments. The input is limited by `runtime.console_key_bytes`.
Repeat `set` to rotate a key. A new request checks the stored credential and
its binding to the account name, URL, protocol, owner, organization and region.
Re-enter the credential after changing any of these fields. No credential
is written to the profile. `llmgw models` stays offline and does not unlock
the vault; `--discover` requires access to the selected account.

Run `llmgw providers remove team` before deleting the account from the
profile. This only removes the local copy. Revoke the key at the provider
separately. Existing in-flight calls and old backups are not invalidated.

### OAuth device sign-in

For a bearer service that documents the [OAuth device grant](https://www.rfc-editor.org/rfc/rfc8628),
configure an issuer-approved **public client** and explicit scopes. The
following replaces the example account above; keep the provider vault, match
the model's `base_url` and `account`, and enable `allow_remote` for remote
use. These are example addresses, not provider presets. Device sign-in
does not turn an API-key protocol (Azure, Foundry, native Anthropic or
Gemini Developer API) into a bearer protocol.

```yaml
provider_accounts:
  team:
    base_url: https://models.example/v1
    vault: true
    oauth:
      issuer: https://login.example
      device_endpoint: https://login.example/oauth/device
      token_endpoint: https://login.example/oauth/token
      revoke_endpoint: https://login.example/oauth/revoke
      client_id: registered-public-client
      scopes: [models:read, offline_access]
```

Use the provider's actual URLs and scope names. No discovery, client secret,
browser launch or sign-in happens automatically. The device, token, optional
revocation and returned verification URLs must share the issuer's origin.
URLs cannot contain credentials, query strings or fragments. Both the
issuer and inference endpoint require HTTPS except on loopback. Redirects
are rejected. These settings do not enable OAuth for Claude or Gemini.

After `providers init`, run `llmgw providers login team`. Check the displayed
URL, then enter the one-time user code **only at that issuer**. The code is
printed to standard error; keep it out of logs. Do not paste credentials into
the CLI. The issuer must return an expiring Bearer token. If it reports
granted scopes they must match the configured set. Changing OAuth settings
requires fresh sign-in. Failed sign-in does not replace the previous grant.

Startup and status stay offline. Once access expires, the next authorized
use attempts renewal if the issuer supplied a refresh token. Rotated tokens
are saved in the encrypted vault. The separate `.oauth.lock` file coordinates
renewal and revocation across processes. `runtime.request_timeout` limits
each sign-in, renewal or revocation; `runtime.reply_bytes` bounds replies.
An expired nonrenewable grant or an issuer's `invalid_grant` requires new
sign-in. Transient renewal failures do not switch to another paid account.
Administrative status includes `access_expires_at` and `renewable`; account
`expires_at` and `disabled` still take precedence.

With `revoke_endpoint` configured, `llmgw providers revoke team` requests
[revocation](https://www.rfc-editor.org/rfc/rfc7009) of the refresh token, or
the access token when no refresh token exists. HTTP 200 removes the matching
local grant. A failed request keeps it for retry. The issuer decides whether
revoking the refresh token also invalidates outstanding access tokens.
Without a revocation endpoint, revoke directly at the provider and use
`llmgw providers remove team` to forget the local grant.

## Listener API keys

### Initialize a listener vault

Add `api_keys` to an existing profile. The following YAML is a fragment,
not a replacement for your models and pools. Create private directories
first and use separate absolute paths:

```yaml
listen: 127.0.0.1:8080
api_keys:
  vault: 'C:\LLMGW\data\users.vault'
  unlock_file: 'C:\LLMGW\private\service.unlock'
```

Run these local commands as the service account, supplying the configured
[admin credentials](#administration-sign-in) if applicable. Replace `$pool`
with your profile path. Initialize only once, **before** starting the
listener. On Windows the new files get an account-only DACL; on Unix they use
mode 0600. Protect the directories and keep the unlock file out of vault backups.

```powershell
$pool = "$env:APPDATA\llmgw\config.yaml"
.\llmgw.exe -c $pool keys init                       # new vault and random unlock file
.\llmgw.exe -c $pool keys rekey passphrase           # add a recovery slot; hidden prompts
.\llmgw.exe -c $pool keys --passphrase list          # verify recovery independently
.\llmgw.exe -c $pool keys create vscode --user alice --duration 90d
.\llmgw.exe -c $pool keys list --user alice
.\llmgw.exe -c $pool keys list                       # all owners (local admin)
.\llmgw.exe -c $pool serve --request-usage
```

`create` prints the bearer token **once**. Use a private terminal and deliver it
through a secure channel. Key names are unique within each username. Both names
are case-sensitive. Each key keeps its own classification history, worker
affinity and retry state, even when the owner is the same. Use `--user` for
all operations on assigned keys. `api_keys.default_duration` defaults to `30d`
and applies to new listener keys created in the CLI and console. An explicit
duration wins. Changing the default does not change existing expirations,
including during rotation. Both the setting and `--duration` accept
[durations](configuration.md#sizes-and-times) of at least one second, or `forever` for a key that does
not expire. `list` shows names, creation times, lifetimes, expirations and
status, never tokens. Clients can list their own keys when permitted but
cannot change them.

### Listener permissions

Omit `listener_access` for the existing listener behavior. Adding it requires
`api_keys` and switches the listener to **deny by default**. An empty policy
grants no access. Only verified, case-sensitive usernames receive scopes.
Unassigned keys, unlisted users, request headers and the API `user` field
cannot confer access. Unknown or duplicate scopes fail profile validation.
Restart the listener to apply policy changes. No listener scope grants
administrative access or changes provider-account eligibility.

The `users` list for each username accepts individual scopes, `role:NAME`
assignments and `group:NAME` memberships. Their permissions are combined,
then the user's access profile filters the result. A group is a set of
scopes and roles, not a list of usernames; listing `group:staff` on a
user makes that user a member. Custom roles contain only concrete scopes.
Group nesting, role nesting, unknown references and overriding built-in
roles are rejected. Overlap between different grants is allowed.

| Built-in grant | Listener permissions |
| --- | --- |
| `role:monitor` | `status:read`, `health:read` |
| `role:chat` | `chat`, `models:read`, `progress:read` |
| `role:workflow-author` | Chat role permissions plus `workflows:run`, `workflows:write` |
| `role:reviewer` | `approvals:decide`, `actions:decide` |
| `role:superuser` or `*` | **Every current and future listener permission** |

Quote `"*"` in YAML. It is a live grant, not a snapshot or a wildcard
username. Removing the direct grant does not remove access inherited
through a group. Even Superuser remains subject to profile denials,
limits, ownership, resource allowlists, independent approvals and separate
administrator authentication. Use explicit scopes or a narrower role
if you want to review new permissions on upgrade.

```yaml
listener_access:
  roles:
    author: [workflows:run, workflows:write]
  groups:
    staff: [role:chat, role:author]
  users:
    alice: [group:staff]
    indexer: [models:read, embeddings]
    monitor: [role:monitor]
    operator: ["*"]
  limits:
    alice: {requests: 30, window: 1m}
    indexer: {requests: 10, window: 5s}
```

| Scope | Permitted operation |
| --- | --- |
| `chat` | Chat, Responses, optional Messages and Messages token counts. Without `workflows:run`, use direct inference only. |
| `models:decide` | With `chat` and an authorized purpose, generate a typed decision via direct Chat. |
| `files:route` | With `chat`, submit bounded text or PDFs to the configured file pool. Private references also require `attachments:read`, owner verification and per-request routing consent. |
| `embeddings` | Embed inputs in an accessible space. |
| `models:read` | Model list and detail. Embedding aliases also require `embeddings`. |
| `agent-cards:read` | Read explicitly [published agent descriptions](clients.md#native-agent-cards) on direct loopback, subject to each agent's allowlist. No A2A operations. |
| `coding:read` | List permitted [coding runtimes and sessions](clients.md#coding-sessions) and read owned task text, progress and review details. |
| `coding:run` | With coding read access, create, send, steer, cancel and forget sessions. This grants use of the configured CLI identity, actual workspace or hosted peer, not gateway inference. |
| `coding:import` | With coding read and run, enumerate native sessions, attach or copy reviewed text into encrypted storage. |
| `coding:approve` | With coding read and run, decide an exact, supported permission request once. No permanent approval. |
| `coding:delegate` | With coding read and run, send an explicit message to a registered peer or deliver a reviewed child reply. |
| `coding:a2a` | With `coding:run` and an inbound assignment, use the authenticated A2A text interface. No native session browsing or permission approval. |
| `research:read` | List permitted [research sources](clients.md#registered-research-pages) and explicitly fetch their fixed public HTTPS pages. Requires per-source membership. No arbitrary URLs or automated use. |
| `research:web` | With a [web grant](configuration.md#web-research), use its search providers and fetch destinations. This does not grant access to named sources. |
| `research:native` | With web access and explicit consent, submit the query to a registered native model search endpoint. |
| `research:report` | With web access, manage owned, encrypted reports. Named pages require `research:read`. Routed model passes additionally require `chat`, operator enablement and explicit consent. |
| `status:read` | Listener status, not administrative information. |
| `health:read` | Enable and query [local health probes](operations.md#local-health-probes). Status codes only, without `status:read`, provider access or administration. |
| `progress:read` | This key's progress stream and run snapshots. |
| `cache:read` | This key's cache inventory and permitted previews. |
| `keys:read` | This username's key metadata. |
| `workflows:run` | With `chat`, allow workflow selection, listing and planner continuations. Existing sharing checks still apply. |
| `workflows:write` | Edit owned personal workflows. Conversational creation also requires `chat` and `workflows:run`. |
| `approvals:decide` | Review and decide a [sharing proposal](workflows.md#independent-sharing-approval) from a different username when the gate is enabled. |
| `sessions:read` | List, search and read owned [private sessions](sessions.md) when enabled. |
| `sessions:write` | With `sessions:read`, manage private sessions. Sending a text turn also requires `chat`. |
| `sessions:share` | With read and write access, propose and apply independently approved [read-only snapshots](sessions.md#read-only-snapshots). |
| `sessions:detach` | With session read, write and chat, explicitly request a [bounded send after disconnect](sessions.md#detached-turns). |
| `sessions:queue` | With read, write, chat and detach, submit or confirm a [queued detached turn](sessions.md#queued-detached-turns). Owner read access permits private review; cancellation also needs write access. |
| `sessions:steer` | With read, inspect private [follow-ups](sessions.md#steering-and-follow-ups). With all queue permissions, steer, queue, interrupt and replace, fork or confirm. |
| `sessions:live` | With read and detach, attach to [provisional answer text](sessions.md#live-answer-attachment) with the exact submitting key. Does not extend `control:read`. |
| `sessions:incognito` | Create, read or forget [key-private memory-only chats](sessions.md#incognito-conversations). Sending requires `chat` and a pinned loopback model. |
| `sessions:link` | With read and `identity:pair`, resolve a [confirmed private thread](sessions.md#owner-only-thread-links); binding also requires write. Never authorizes a bridge. |
| `sessions:tools` | With read, review [complete client tool groups](sessions.md#client-executed-tool-history); routing needs normal send permissions and per-turn consent. Grants no tool execution. |
| `sessions:transfer` | With read, export an [encrypted conversation](sessions.md#encrypted-transfers); import also needs write and the original vault and owner link. |
| `sessions:delegate` | With read, write, chat and detach, explicitly start an [isolated child task](sessions.md#delegated-tasks) on an allowed agent. |
| `work:read` | Inspect the verified owner's [supervised work](sessions.md#supervised-work-and-jobs), results, history and inbox over native loopback. A session-specific inbox also requires `sessions:read`. |
| `work:write` | With `work:read`, control or purge owned tasks. Execution requires `chat`. Tree delegation additionally requires `sessions:delegate` and every ancestor's allowlist. |
| `work:schedule` | With read, write and chat, authorize bounded clock jobs or subscribe to a specific allowed event source. |
| `work:events` | Push restricted metadata to a pre-existing subscribed job using the configured bridge username and key name. No read, execution or scheduling grant. |
| `work:deliver` | With work execution permissions, select an allowlisted result webhook. Off-host HTTPS also requires explicit `allow_external` consent. Paired notifications instead require `notifications:send`. |
| `memory:read` | List, search and read the owner's [private notes](sessions.md#private-notes) when enabled. Does not grant conversation access. |
| `memory:write` | With `memory:read`, create, replace or delete the owner's ordinary notes. Enrolled notes also require `memory:evidence` and direct native loopback. |
| `memory:evidence` | With `memory:read`, review the owner's [citations and correction history](sessions.md#note-evidence-and-correction-history) over direct native loopback. Enrollment, correction, purge and whole-note deletion also need `memory:write`. No automatic fetching or model access. |
| `memory:recall` | With `memory:read`, retrieve [ranked, opted-in notes](sessions.md#ranked-note-recall), review reasons and check pause status over direct native loopback. Marking notes or changing pause also requires `memory:write`. Library search needs `knowledge:read`; vector modes additionally need `embeddings`. |
| `memory:attach` | With memory read and recall plus normal session send permissions, [attach reviewed revisions](sessions.md#attach-notes-to-one-turn) or request active selection. Group questions require group read access, chat and recall instead of a private session. Requires operator and per-request consent to configured routing, including remote providers. |
| `memory:capture` | With session and memory read/write access, compact owned sessions and optionally capture [daily drafts](sessions.md#daily-entries-preferences-and-drafts). Never grants unattended learning. |
| `knowledge:read` | Read [evidence libraries](sessions.md#evidence-libraries-and-group-questions) on direct native loopback. Shared access additionally requires group reader membership. Private derived notes require memory read and write to create. |
| `knowledge:write` | With `knowledge:read`, ingest, correct and forget facts. Group publication also requires editor membership. Copying a private text attachment needs `attachments:read` and its exact revision. |
| `reminders:read` | Read the owner's [private reminders](sessions.md#private-reminders) and due inbox over a direct local native connection. |
| `reminders:write` | With `reminders:read`, create, acknowledge or delete the owner's reminders and pause or resume allowed [recurring series](sessions.md#recurring-reminders). No inference or outbound delivery. |
| `attachments:read` | List metadata and explicitly retrieve the owner's [private text attachments](sessions.md#private-text-attachments) over direct loopback. |
| `attachments:write` | With `attachments:read`, upload immutable text or conditionally delete one attachment. No filesystem or session access. |
| `control:read` | With `sessions:read`, observe [one owned session](sessions.md#local-live-control) from a direct loopback WebSocket client. No administrator operations. |
| `notifications:pair` | Issue, list and revoke [local notification pairings](clients.md#notification-pairing) for this exact listener key. |
| `notifications:send` | Send explicit text only to a paired client of the same key. No automatic sends or other device capabilities. |
| `webchat:login` | With `sessions:read`, request a [one-time WebChat sign-in](clients.md#webchat). Creating sessions or changing drafts additionally requires `sessions:write`; sending also requires `chat`. |
| `tools:read` | List, search and describe only [registered managed tools](configuration.md#managed-wasi-tools) that explicitly allow this username. |
| `tools:invoke` | With `tools:read` and each tool's allowlist, invoke [managed commands and worktree operations](clients.md#worktrees-and-commands). Publication always needs independent approval. |
| `flows:run` | Start, inspect, answer owner questions and resume authorized [hosted workflows](workflows.md#hosted-workflows). Does not grant tools, chat, local CLI execution or decision rights. |
| `flows:answer` | Answer only specifically assigned hosted questions. No general run access. |
| `workspace:read` | With `sessions:read`, preview operator-registered [project text](sessions.md#workspace-and-preference-turns). A turn additionally needs normal send permission and consent. |
| `identity:pair` | Review, pair, confirm and revoke the owner's registered outside identities. |
| `identity:bridge` | Redeem a pairing or send a stateless question for the exact registered bridge key and sender only. |
| `identity:receipts` | Read the verified owner's bounded decision history. |
| `actions:decide` | Review and decide only [protected actions](clients.md#independent-action-review) or hosted steps assigned to this independent listener user. Separate from sharing approvals. |
| `mcp:read` | With `tools:read`, use the unchanged read-only `/mcp` catalog. Also required for separate [scoped MCP](clients.md#scoped-mcp) operations. |
| `mcp:connect` | Request time-limited key-bound grants for allowlisted external peers and capabilities. Tool leases can authorize repeated calls. |
| `mcp:serve` | Select owned sessions or active snapshots with session read permission, managed WASI tools with ordinary permissions and approvals, or a permitted relay. |
| `mcp:apps` | With WebChat, MCP read and connect permissions, open independently pinned sandboxed HTML. The host prompts for each call. The gateway requires a one-use review bound to the browser grant, App lease, tool and arguments. |
| `skills:read`, `skills:use` | Discover and preview visible skills; use reviewed revisions with explicit one-turn or persistent agent trigger consent. |
| `skills:write`, `skills:share` | Manage private reviewed versions; separately grant named read-only access. Generation also needs Chat, session read and routing consent. |
| `extensions:invoke` | Invoke enabled native slots as a listed user. Does not grant installation, upgrade, publishing or approval authority. |

Invalid credentials return HTTP 401. Valid credentials without permission
return 403. An optional rolling limit applies across all of a user's keys
on this listener. Each admitted generation, embedding or token-count request
counts once, even if its payload fails validation. Reads, progress and
workflow edits do not consume the allowance. Excess requests return 429
and `Retry-After` in seconds without extending the window. Limits are held
in memory and reset on a fresh server process. Omit a user's limit to leave
their request rate unrestricted.

### Access profiles and pairing

Configure profiles under `listener_access`. The example assumes an
unlocked assistant vault, sessions, an existing `review` agent with
project `release` and a registered `format` tool. Merge the permissions
with your existing `users`; do not grant a bridge ordinary chat or
session access just to enable pairing.

```yaml
listener_access:
  users:
    alice: [chat, identity:pair, identity:receipts, tools:read, tools:invoke]
    relay: [identity:bridge]
    robin: [actions:decide]
  profiles:
    owner:
      scopes: {deny: [workflows:run]}
      tools: {allow: [format]}
      limit: {requests: 60, window: 1m}
    paired:
      scopes: {allow: [chat]}
      limit: {requests: 5, window: 1m}
  user_profiles: {alice: owner}
  identity:
    ttl: 5m
    max_pending: 16
    max_receipts: 100
    tools: {format: robin}
    registrations:
      desk:
        user: alice
        bridge: relay
        key_name: inbox
        profile: paired
        sender: {account: support, channel: local, peer: a1, group: staff, device: desktop}
    bindings:
      - {account: support, agent: review}
      - {account: support, peer: a1, thread: release, agent: review, project: release}
```

Profile `scopes`, `tools` and `destinations` (registered work webhook
names) can each specify `allow` and `deny` lists. A nonempty allowlist
narrows existing grants; deny always wins. The profile does not replace a
tool's users, a webhook's audience or an agent's own allowlist. Use
`destinations: {allow: [report]}` to narrow work delivery and
`identity.webhooks: {report: robin}` to protect the exact result of each
run. Only named targets in `identity.tools` and `identity.webhooks` require
action approval. Profile limits count authenticated listener requests
across sibling keys, including reads, and apply in addition to inference
limits. Work generation and paired chat also charge the owner. Pairings
have a separate per-registration limit when configured.

`identity` requires sessions, a positive TTL of at most 15 minutes, a
shared pending-code/review limit and a positive per-owner receipt limit.
Use direct native loopback requests:

1. The owner lists `GET /v1/identity/links`, checks the registered sender
   and requests `POST /v1/identity/links/desk/code` with an empty body.
   Pass the one-time `code` privately to the designated bridge.
2. The bridge uses its registered named bearer key to post `code` and
   the exact `sender` object to `/v1/identity/links/desk/redeem`.
   Both the issuing and redeeming keys must still be active. Reissuing a
   code invalidates the prior code for that registration.
3. The bridge must verify the external sender itself. For each question
   `POST /v1/identity/links/desk/ask` with the same `sender`, optional
   `thread`, `text` and `"allow_routing":true`. No inference without
   consent. Exact account/peer/thread beats account/peer, then account.
   Duplicate bindings are invalid. An unavailable or unauthorized match
   does not fall back. Ordinary routing, including configured remote
   providers, returns `agent`, `project` and `answer` only. No transcript,
   file, preference, memory or tool access travels with a paired request.
4. After restart or restore the owner must `POST /v1/identity/links/desk/confirm`
   with an empty body. Changed registration or bridge key requires fresh
   pairing. `DELETE /v1/identity/links/desk` revokes the link and code.
   Owner rotation preserves continuity; losing all keys and recreating a
   username does not. Revocation cannot undo already submitted inference.

`GET /v1/identity/receipts` returns encrypted-at-rest decisions containing
actor, action, target, policy revision, outcome and time, not arguments,
codes or bearer keys. This is bounded policy history, not a transcript or
proof of remote delivery. Administrator credentials are separate. These
controls assume trusted host operators and registered bridges; they do not
isolate hostile tenants sharing a host.

### Notification grants

Treat one-use codes and receive grants as temporary secrets. The process
holds their digests and pending text in memory, not in assistant backups.
An inbox grant permits only polling and acknowledgment for one client.
It is not a listener key, WebChat login or device-wide credential. The
original key is rechecked before delivery and acknowledgment. Expired or
revoked entries are pruned on access; a drain or shutdown clears the hub.
No permissions for files, models, remote access or device control follow
from pairing.

### Interactive browser isolation

[Interactive browsing](clients.md#interactive-browser) is **local CLI only**.
Use a trusted Node installation, Playwright package and matching sandboxed
Chromium. The driver owns the launched browser and never attaches to an
existing profile, extension, remote debugging port or network browser.
It uses a temporary home, blocks service workers and WebSockets and gives
Chromium a deny-only proxy. The request relay permits only launch-time
origins, pins checked addresses and verifies HTTPS. Specify loopback apps
individually. Sites requiring unsupported protocols may fail.

Treat every allowed origin as trusted to receive form data. Navigating,
filling or selecting can run site scripts. A page can cause effects even
through GET requests. Clicks, dialog acceptance, uploads, file saves and
screenshots require human review through the controlling terminal, not a
JSON approval flag. No arbitrary JavaScript, raw cookie or browser storage
API is available. Use handoff for sign-in. The snapshot omits form values,
and screenshots mask form controls and frames. **Visible content can still
be sensitive.** Check the page before returning control.

Choose a separate non-sensitive transfer directory. Uploads use checked
relative regular files. Approved downloads and screenshots create new files
at its root, never overwrite, and are not encrypted after export. Files and
individual responses are limited to 8 MiB. Treat files as untrusted.

### Offline browser isolation

The [HTML preview](clients.md#offline-html-preview) is a local CLI operation.
Node, Playwright and its matching browser are trusted executable dependencies.
Only use a package directory that you control, never one selected by a page
or an untrusted project. A package name check is not a signature check.

The command passes HTML bytes on stdin rather than navigating to a file URL.
It launches sandboxed Chromium with a fresh temporary profile, no existing
tabs, no remote attachment and no inherited gateway credentials. Page scripts,
service workers and downloads are disabled. An offline context aborts requests;
only static presentation elements and selected attributes are copied from
a detached document to a blank page under a restrictive content policy.
The command closes the browser and removes the temporary working directory.

No listener permission enables previews. There is no WebChat, agent or tool
entry point. Rendered text remains untrusted and may include sensitive content.
This policy limits the page, not a malicious browser installation or the
total memory used by the browser process.

### Private media and microphone access

`media:read` grants the owner metadata and bytes. Add `media:write` for
uploads, deletion and saved outputs; `media:run` for extraction, conversion
and pool processing. `talk:use` with read permission enables volatile speech
without granting file writes. Pool user lists apply independently. Hosted
processing also requires `media:remote`, operator remote enablement and
explicit request consent. Public destinations use checked DNS answers,
HTTPS and no redirects. Media is not ordinary model routing or classifier
input. Authorization to describe images does not grant generation.

The gateway does not persist Talk microphone data. Hosted services receive
the explicitly submitted content and may apply their own retention policies.
Only enable trusted processors. Realtime history requires separate consent;
completed exchanges become ordinary session text. Detached handoff requires
the corresponding existing session and chat permissions. No ambient capture,
wake word, automatic reconnect or microphone access for MCP Apps.

### WebChat sign-in

Only a direct, non-browser listener client can request a code with an empty
`POST /v1/webchat/code` and its bearer key. The separate browser origin accepts
`Authorization: Code ...` on `POST /v1/login` and returns a temporary bearer
grant, not a listener key. Keep codes private: whoever redeems one first
gets that grant. The listener does not accept browser grants.

Both lifetimes are capped by the issuing key's expiry. Codes and grants are
process-local and cleared on profile drain or shutdown. Browser requests
recheck the original active key and owner link. Rotation or revocation
invalidates access even when the owner has other keys. Sign-out sends
`POST /v1/logout` and clears the tab. Closing a tab alone may leave a server
grant occupying capacity until expiry.

Use only the configured loopback URL. Forwarded requests are rejected;
mutations require the exact browser origin. There is no shared sign-in cookie.
The page keeps the grant, expiry and capability flags in `sessionStorage`. The non-secret
theme preference uses `localStorage` separately. The browser surface excludes
admin operations, legacy text attachments, notes, listener credentials, live
control, task management, ordinary detached sends, sharing and exports.
Optional [Media and Talk](clients.md#media-and-talk) adds owner file access
and explicit reviewed text handoff, not arbitrary session control.

### Manage keys and unlock slots

Interactive [doctor](operations.md#interactive-doctor-console) can generate
a temporary probe key through the local listener vault. It requires a
username granted only `health:read`, not Superuser, `role:monitor`, or a
broader role narrowed by a profile. Doctor offers a reviewed grant and
backup if this username is missing. The generated token is never shown,
sent to the browser or written to a credentials file. The encrypted vault
holds its verifier only until revocation after the probe. If doctor stops
abruptly, the key expires within one minute; an expired record may remain
in the vault until deleted.

Run the desired command from a separate terminal while serving. These are
independent examples. Rotating a key replaces the client's credential;
rekeying changes how the service unlocks the vault.

```powershell
.\llmgw.exe -c $pool keys create laptop --user alice --duration 30d
.\llmgw.exe -c $pool keys create vscode --user bob --duration 90d
.\llmgw.exe -c $pool keys rotate vscode --user alice  # fresh key identity, same owner and expiry
.\llmgw.exe -c $pool keys delete laptop --user alice  # revoke; recreating starts fresh
.\llmgw.exe -c $pool keys rekey file                  # replace the service unlock file
.\llmgw.exe -c $pool keys rekey passphrase            # replace the recovery passphrase
.\llmgw.exe -c $pool keys remove-slot passphrase      # requires a working file slot
```

Rotation keeps the username, key name, creation time and expiration, but
issues a fresh internal key ID. Username-owned workflows, permissions and
request allowances remain. The new key cannot inherit the old key's private
handoffs, checkpoints, progress, cache namespace, history or worker affinity.
This applies even without `listener_access`. Rotation does not erase stored
records or cancel in-flight inference. Progress streams recheck credentials.
Expired keys remain listed until deleted. Missing or corrupt vaults fail closed. The shell
commands `cli`, `status` and `cache` prompt privately or read one listener
token from `--api-key-file PATH` (a UTF-8 file, not the vault unlock file) or
`--api-key-env NAME`. The flags are mutually exclusive. Pass the variable's
name, never its value. An unset or empty variable fails without prompting.
Child processes can inherit environment variables, so scope them narrowly.
An attached CLI needs only the token. An in-memory gateway
also needs local access to unlock the vault, using the configured unlock file
or `cli --passphrase`. Keep client credentials in a secret manager or protected
file. The standalone `npu` adapter is separate from this listener.

### List your own keys

Send `GET /v1/keys` with an active bearer token over HTTPS (or loopback).
With a listener policy enabled, the username needs `keys:read`.
The server derives the username only from the authenticated key. All active
and expired keys for that owner are returned in `data`, with `username`,
`name`, `created`, `duration`, `status` and, for expiring keys, `expires`.
No tokens, verifiers or internal IDs are returned. Other users do not need
the vault, its unlock file or administrator access. In PowerShell, with the
client's `$headers` already containing `Authorization: Bearer ...`:

```powershell
(Invoke-RestMethod -Uri 'http://127.0.0.1:8080/v1/keys' -Headers $headers).data | Format-Table
```

Keys created without `--user`, including existing legacy keys, are unassigned
(`-` in the admin listing). Each can list only itself. Unqualified `rotate`
and `delete` target only unassigned keys. Back up the vault, then use the
updated admin CLI to assign an unowned key without changing its token, routing
identity or expiry. Omit `--name` to keep its original name:

```powershell
.\llmgw.exe -c $pool keys assign alice-vscode --user alice --name vscode
```

### Vault versions

New vaults use **v2**. Both the original key format and the first release with
usernames used **v1**. This gateway can authenticate, serve and list either
format, but only writes v2. It never upgrades a vault on startup or on a read.
Avoid older admin tools even before migration: they can drop usernames in v1.
Unknown versions and unrecognized vault or record fields are rejected rather
than silently discarded. The version is bound to the encrypted record data;
editing the JSON version number is not a migration.

`keys version` inspects the header without unlocking. Before upgrading, stop
**all** older gateways using this vault: they reject v2 on their next request.
Use the updated executable for the upgrade and subsequent administration:

```powershell
.\llmgw.exe -c $pool keys version
.\llmgw.exe -c $pool keys upgrade  # or: keys --passphrase upgrade
.\llmgw.exe -c $pool keys list
.\llmgw.exe -c $pool serve --request-usage
```

The upgrade takes the vault lock, verifies the authenticated data, and creates
a protected, byte-for-byte encrypted backup at `<vault>.v1.bak`. It checks the
backup before replacing the original. An existing backup is never overwritten;
move it to a protected location before retrying. Running `keys upgrade` on v2
leaves both files unchanged. Tokens, names, ownership, routing IDs, expiry and
unlock slots are preserved. Keep the matching unlock method available separately.
For rollback, stop the gateway and preserve the current vault first. Restoring a
backup loses later changes and can reinstate revoked tokens.

### Vault protection

The vault contains SHA-256 verifiers of random 256-bit tokens and their metadata,
encrypted with AES-256-GCM. It cannot recover issued tokens. A separate random
data key is wrapped independently by the file slot and/or an Argon2id-derived
passphrase slot. `keys init --passphrase` sets up both when `unlock_file` is
configured; omit `unlock_file` for interactive-only startup. To recover from a
missing unlock file, run `keys --passphrase rekey file`. Move an unrelated or
damaged file out of the way first. `keys --passphrase remove-slot file` removes
the wrapping, not the external file. Retire it separately and use
`serve --passphrase` or remove `unlock_file` from the profile. Never lose the
last unlock method. Slot changes don't revoke tokens or invalidate old backups;
protect those separately. Restoring an old vault can also restore revoked keys.

The service keeps its data key sealed in memory between operations. Authentication
does not cache bearer tokens. The CLI seals its token between uses. Generation,
HTTP processing and verification necessarily involve transient plaintext, and
Go and OS buffers cannot be guaranteed to be wiped. Treat the running host,
service account and TLS proxy as trusted; use disk encryption and secure backups.

For multiple people, terminate HTTPS at a reverse proxy on the gateway host.
Forward `/v1/` to `http://127.0.0.1:8080`, set `Host` to `127.0.0.1:8080`,
pass exactly one `Authorization: Bearer ...` header, and disable response
buffering and caching. Do not log credentials or request bodies. Keep the
loopback binding and browser Origin checks. Rate-limit at the proxy. Verify
that an unauthenticated `GET /v1/models` returns 401 **before** exposing it.
All valid users share the profile's provider permissions, including paid
escalation, limits and capacity. Keys are identities, not spending quotas.
