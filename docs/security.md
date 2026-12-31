# Access and credentials

[Home](../README.md) | [Administration](#administration-sign-in) | [Listener keys](#listener-api-keys) | [Vault upgrades](#vault-versions) | [Backups and protection](#vault-protection)

Choose the credential for the connection you are making. Enabling a console
login does **not** protect the inference API. The listener is keyless until
you configure `api_keys`.

| Connection | Credential | Where it belongs |
| --- | --- | --- |
| Editor, SDK or CLI to the inference listener | Listener API key | Client secret storage, prompt, `--api-key-file` or `--api-key-env` |
| Administrator to the console or local commands | Configured `admin` sign-in | Administrator's browser, prompt or private file |
| Gateway to a remote model | Provider token | Gateway process environment; put only its variable name in `key_env` |
| Gateway to an encrypted vault | Unlock file or recovery passphrase | Private storage separate from the vault and its backups |

For a shared machine, start with [listener keys](#listener-api-keys), then
choose who can administer the [console](operations.md#local-web-console).
Administrators can change routing and may see cached content across users.

By default, an authenticated administrator can run an inference workflow
under any active listener key name in the configured vault without retrieving
its token. Set `admin.allow_listener_selection: false` to require the separate
listener token for these runs. The [remembered name](configuration.md#console-listener-preferences)
is a preference, not a credential. Public `/v1` requests on keyed listeners
still require the actual token. No listener key grants administration.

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
should have its own file. Use the printed `localhost` URL, not an IP alias.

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
status, never tokens. Clients can list their own keys but cannot change them.

### Manage keys and unlock slots

Run the desired command from a separate terminal while serving. These are
independent examples. Rotating a key replaces the client's credential;
rekeying changes how the service unlocks the vault.

```powershell
.\llmgw.exe -c $pool keys create laptop --user alice --duration 30d
.\llmgw.exe -c $pool keys create vscode --user bob --duration 90d
.\llmgw.exe -c $pool keys rotate vscode --user alice  # new token, same identity and expiry
.\llmgw.exe -c $pool keys delete laptop --user alice  # revoke; recreating starts fresh
.\llmgw.exe -c $pool keys rekey file                  # replace the service unlock file
.\llmgw.exe -c $pool keys rekey passphrase            # replace the recovery passphrase
.\llmgw.exe -c $pool keys remove-slot passphrase      # requires a working file slot
```

Changes apply to the next request, not an already running stream. Expired keys
remain listed until deleted. Missing or corrupt vaults fail closed. The shell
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

Send `GET /v1/keys` with any active bearer token over HTTPS (or loopback).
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
