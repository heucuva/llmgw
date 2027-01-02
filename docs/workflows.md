# Workflows

`llmgw workflows` lists both local and inference names. The command you choose
determines which kind runs, even when the names match. `llmgw workflows run`
uses the live gateway for inference. `llmgw run` executes a local administrative
workflow, which can run host commands. Neither falls back to the other.
The [hosted workflow API](#hosted-workflows) is a separate, opt-in native
service. A personal inference workflow cannot install a hosted definition.

## Setup workflow

`llmgw setup` runs a protected [setup workflow](configuration.md#guided-setup)
once. It selects repair, quick edit, quick new, full edit or full new. It
does not start the inference listener and cannot be activated through a
project workflow, an inference request or `workflows enable`.

Setup is disabled outside its run and hidden by default. In interactive
`llmgw cli` or the signed-in browser's **Administration > Console command**,
enter `/workflows unhide setup` to show it in that session. Use
`/workflows hide setup` to hide it again. Showing the workflow does not
enable it. Run `/setup` directly even when hidden, or use **Run setup**
under **Workflows** after unhiding it. Browser commands can also be entered
in an available Chat composer. These commands are handled locally.

## Workflows in chat

In VS Code, the CLI, or the console's Automatic chat, use the same conversation
for questions and work. With [classifier routing](planning.md#workflow-selection),
the gateway considers the latest user turn, not just the tools the client
advertises. A question can stay in `chat` and a follow-up can start `agent`
or a matching active workflow. Tool replies resume their original run.

Ask which workflows you can run. The `list-workflows` workflow answers from
the current catalog without asking an answering model to invent a list.
It shows active, compatible global definitions in `router.selectable`, the
available catalog operations, your own workflows and those shared with you.
Automatic agent dispatch does not by itself grant explicit selection of `agent`.
Local administrative workflows are never included.

With a **named listener key**, describe a reusable workflow, then ask to save
it. For example, describe how to turn meeting notes into decisions and action
items, then ask the gateway to save that process as `minutes`. The
`create-workflow` workflow uses user messages from this chat, not system
instructions, assistant history or tool results. It asks a model for a name,
description and sequential text steps. The gateway validates the result
against `planner.max_components`, never overwrites an existing name, and
returns the saved ID, for example `alice/minutes`. It is active and private.

Ask for the workflow by its returned ID or send `X-LLMGW-Workflow: alice/minutes`
on a fresh request. Each step gets the current user input and, after the first
step, the previous result. Only the last result is returned. No client tools,
shell access, model selection or permission changes are granted to the steps.
Personal workflows use ordinary model pools and do not need a planner pool.
Creation and execution can incur provider charges under your routing policy.

### Sharing and activation

Only the owner can change sharing or activation. Send a listener-authenticated
`PATCH /v1/workflows/NAME` using the **unqualified** name. For example, in
PowerShell with `$headers` containing the owner's listener authorization:

```powershell
$uri = 'http://127.0.0.1:8080/v1/workflows/minutes'
Invoke-RestMethod -Method Patch -Uri $uri -Headers $headers -ContentType 'application/json' -Body '{"shared_with":["bob"]}'
```

`shared_with` replaces the recipient list. Use named users with an active key;
`[]` revokes all shares. Recipients can run `alice/minutes` but cannot edit it
or share it onward. Send `{"disabled":true}` to hide and stop new runs for
everyone, including the owner, or `{"disabled":false}` to reactivate it.
Omitted fields are unchanged. Sharing is never decided by a model.

Definitions are encrypted in `<listener-vault>.workflows`, separate from the
profile. Back up the file with its vault. Ownership and grants follow the exact
listener **username** across keys, not the client-supplied `user` field. Avoid
reassigning a username to someone else. Unassigned and unkeyed callers cannot
create, run or share personal definitions. `router.personal: false` disables
personal workflows, including creation, without deleting stored definitions.

### Independent sharing approval

To require a second person before **adding recipients**, enable the following
gate under [listener permissions](security.md#listener-permissions). The named
users need active listener keys. `ttl` and `max_pending` are required and
positive. Without `share_approval` the existing owner-only update is immediate.

```yaml
listener_access:
  users:
   alice: [chat, workflows:run, workflows:write]
   bob: [chat, workflows:run]
   reviewer: [approvals:decide]
  share_approval:
   ttl: 5m
   max_pending: 32
```

1. The owner sends the normal `PATCH /v1/workflows/minutes` with
  `{"shared_with":["bob"]}`. HTTP 202 returns a receipt with `id`,
  `action`, `requester`, `target`, `change`, `state` and `expires_at`.
  No change has been applied. Send the ID to the reviewer, never the key.
2. A different verified username with `approvals:decide` reviews
  `GET /v1/approvals/ID`. Verify the owner, workflow and **full replacement**
  recipient list, plus any `disabled` change. The review omits workflow
  prompts. A different key for the owner's username is not independent.
3. The reviewer sends `POST /v1/approvals/ID` with `{"decision":"approve"}`
  or `{"decision":"deny"}`. A decision receipt names the approver. Approval
  never applies the change itself. Denial discards the proposal.
4. The owner repeats the exact PATCH with the **original key** and header
  `X-LLMGW-Approval: ID`. HTTP 204 confirms the update. The approval is
  single-use, including when a final storage write fails.

The approval expires relative to the original request, not the decision.
Changing the target, recipient order or activation argument cannot reuse it.
The listener rechecks active owner, reviewer and recipient credentials at
commit. Rotating either participating key, changing the workflow, applying a
profile reload or restarting invalidates the grant. Pending requests are in
memory only. An identical pending proposal returns the same receipt; a full
queue returns 429. A removal-only change, including `{"shared_with":[]}`,
does not need approval. Send it without an approval header.

## Inference workflow administration

Sign in to the web console and open **Workflows > Inference**. No project
directory is required. The built-in `chat` opens first when enabled. It streams
each reply and sends prior turns with your next message. **New chat** clears
the conversation. Switching workflows preserves the thread and draft in the
browser tab. Browser chats are not saved as manual runs.

Built-in Chat shows an **Intelligence** selector with Automatic and the
[tiers enrolled in the profile](planning.md#workflow-pools-and-inputs).
Automatic classifies each message for workflow intent and workload. A fixed tier
selects its pool directly, without a classifier call.
Changing the tier affects the next message without dropping earlier turns.
**New chat** resets it to Automatic. Custom workflows can also define select
inputs for **Chat** or **Run**. Manual run results record submitted values.

On keyed profiles, **Chat** and **Run** share a required **Listener API key**
field. Select an active `user / name` or choose **Enter manually** and enter
the listener token. By default the console remembers a named selection as soon
as you pick it, even before sending a message or starting a run. For manual
entry it remembers the name only after the vault accepts the token. It never
saves the token. After a reload or restart, the picker restores the name only
if it is still active. The console checks the vault again on each request
and never silently switches to another key. See the
[selection and persistence settings](configuration.md#console-listener-preferences).

Select `agent` or a custom workflow to run a single prompt. **Definition**
shows the pipeline and inherited settings. Use **Edit** to replace the definition or
**Create workflow** to add a named one. The editor accepts a single JSON
definition, not the surrounding `workflows` map. See the [supported steps,
contracts and limits](planning.md#listener-workflows).

- **Enabled** preserves the definition when switched off. An automatic match
  then routes directly; an explicit request fails. Existing routing references
  become usable again when re-enabled.
- **Delete** removes a custom definition. Remove references to it first. For a
  built-in, deletion discards overrides and suppresses the original even after
  restart. **Deleted built-ins > Restore** brings the shipped version back.
  **Restore** on an edited built-in also discards its override.
- **Run** sends one prompt through the selected workflow and the gateway's
  normal model pools. It can incur provider charges. It grants no client tools,
  shell access or project permissions. The default `agent` requires a running
  keyed planner pool. A workflow requiring a client todo tool needs a compatible
  listener client instead. **Cancel** stops the request.
- **History** shows manual results and separate summaries of retained routed
  requests. With an unlocked listener vault, manual prompts, answers and task
  progress are encrypted under `<profile>.inference.runs`. Without that vault
  the result is returned but not archived. Routed history comes from the
  planner cache, expires with it and omits prompts, outputs, task text and
  owner credentials. Deleting a definition does not purge history.

The same operations are available as `/workflows ...` in interactive `cli`
and from the shell. Use `-c PATH` to select a profile in the shell.

```sh
llmgw workflows list
llmgw workflows show chat --definition
llmgw workflows run chat "Summarize this paragraph"
llmgw workflows show agent
llmgw workflows show agent --definition
llmgw workflows create summary summary.yaml
llmgw workflows edit agent agent.json
llmgw workflows disable agent --live
llmgw workflows enable agent --live
llmgw workflows delete summary --yes
llmgw workflows restore agent --yes
llmgw workflows run agent "Compare the two approaches" --api-key-name USER/NAME
llmgw workflows history
llmgw workflows history RUN_ID
```

`workflows run chat` is a one-shot manual run with the same history policy as
other manual runs. It does not read or update the browser conversation.
Use `--input NAME=VALUE` once per selection. For example, with an enabled
`complex` pool, run built-in Chat with
`llmgw workflows run chat "Compare these designs" --input tier=high`.
Use the option value (`high`), not its display label (`High`) or its mapped
pool (`complex`). Omit the flag to use the configured default.

`show --definition` returns just the editable JSON. `create` and `edit`
accept JSON or YAML. For example, a standalone `summary.yaml` can contain:

```yaml
steps:
  - name: summarize
    type: query
    workload: simple
    prompt: Summarize the supplied material.
```

By default, definition commands use the profile's CLI administration policy
and work offline. Reload a running gateway after an offline change before
making further live changes. `--live` targets the authenticated console;
`run` and `history` always use it. Enter the temporary web key or active
admin session token at the hidden prompt. For automation use
`--console-key-env NAME` or `--console-key-file PATH` with a private file.
Use `--web-port PORT` when the console's actual port differs from the profile
or was dynamically assigned. These options imply live mode. A listener API
key is not an administrative credential.

On keyed profiles, `workflows run` also requires `--api-key-name USER/NAME`,
`--api-key-env NAME`, `--api-key-file PATH` or a listener token at the hidden
prompt. Use `/NAME` for a legacy unassigned key. The CLI never implicitly
uses a stored choice. Its authenticated runs update the same preference as
the browser. Listing or editing definitions does not require a listener key.

The GUI and live CLI check the saved revision before changing or running a
workflow. Save validates the entire profile and verifies a sibling
`.pre-workflows-*.bak` backup before replacement. A workflow-only change
requests a drain and reload; wait for completion before starting a run.
Resolve unrelated pending changes separately. While the listener is stopped
you can still edit definitions for the next start. Manual administration
does not change the public `router.selectable` allowlist. Definitions here
are shared profile settings, not personal workflows.

## Hosted workflows

Use `sessions.flows` with an unlocked assistant vault, the
[identity policy](security.md#access-profiles-and-pairing) and authorized
listener users. Definitions are operator configuration, not scripts, chat
workflows or imported third-party files. Version 1 accepts a dependency
graph of `question`, `model` and `tool` steps only. For example, merge this
into the existing `sessions` block using the
[managed release tools](configuration.md#managed-commands-and-private-worktrees):

```yaml
flows:
  max_runs: 8
  max_steps: 12
  max_bytes: 262144
  definitions:
    release:
      version: 1
      users: [alice]
      inputs: {change: string}
      steps:
        - name: confirm
          type: question
          prompt: Proceed with preparing release notes?
          outputs: {proceed: boolean}
        - name: copy
          type: tool
          tool: snapshot
          depends_on: [confirm]
          when: {ref: "$confirm.proceed", equals: "true"}
        - name: edit
          type: tool
          tool: write
          depends_on: [confirm, copy]
          when: {ref: "$confirm.proceed", equals: "true"}
          args: {tree: "$copy.result", file: notes, text: "$input.change"}
        - name: release
          type: tool
          tool: publish
          depends_on: [confirm, edit]
          when: {ref: "$confirm.proceed", equals: "true"}
          args: {tree: "$edit.result", file: notes}
```

`max_runs` counts all retained runs per owner. `max_bytes` bounds each
serialized run within the encrypted quota. The sum of worst-case step
iterations must fit `max_steps` (1-128). All declared fields are required,
with no extras. Types are `string`, `integer` (signed 64-bit), `boolean`
and `strings` (array of strings). A tool returns `result` as text; a
truncated result fails the step. A model step has `prompt`, `outputs` and
optional `args` like a question. It uses ordinary direct text routing with
no session, personal memory, tools or script authority. Invalid JSON or
wrong output types fail the step. Only the resolved prompt and selected
arguments are sent, potentially to a configured remote provider.

Arguments are literal strings, `$input.FIELD`, `$DEPENDENCY.FIELD` or
`$item`. Use `$$` for a literal leading dollar. Reference earlier outputs
only through declared `depends_on` edges. Conditions compare text, including
`"true"` for a boolean. A skipped step does not produce a value; guard its
consumers too. `for_each: "$input.items"` with `max_items: 4` runs at most
four iterations over a `strings` field, exposing each value as `$item`.
Each output field becomes a list of text results for executed iterations.
There is no dynamic tool selection, shell, background command or program
step. A fixed `reviewer` can gate any tool or model step. Protected tools
inherit their configured reviewer; the definition cannot override that user.
Gate `ttl` defaults to the identity TTL and cannot exceed it.

### Native run and gate protocol

Use direct native loopback with `flows:run`. Tool and model steps additionally
need their normal tool and `chat` permissions. Each mutation of an existing
run or gate requires its **current** `If-Match` ETag.

1. `GET /v1/flows` lists authorized definitions and input schemas.
   `POST /v1/flows/runs` with `{"name":"release","inputs":{"change":"Final notes"}}`
   creates a `ready` run (201 with `Location`). Add `"dry_run":true` to
   preview ordered steps and inputs without saving or executing. Any run
   with a model step requires `"allow_routing":true` before execution.
2. `GET /v1/flows/runs` lists your history. `GET /v1/flows/runs/ID` returns
   private inputs, outputs, current state, gate and ETag. Send an empty
   `POST /v1/flows/runs/ID/resume` to advance until the next gate or terminal
   state. No unattended execution.
3. At `question`, the owner posts the exact typed object, e.g.
   `{"proceed":true}`, to `/v1/flows/runs/ID/answer`. Alternatively set
   `responder: NAME` on that step and grant that user `flows:answer`.
   The named responder reads and posts the answer to
   `/v1/flows/questions/ID` using that gate's ETag.
4. At `review`, the named independent `actions:decide` user reads
   `GET /v1/flows/reviews/ID`. Check the actor, target, exact resolved input,
   expiry and, for publication, original and proposed contents. Post
   `{"approve":true}` or `{"approve":false}` to the same path and ETag.
   Reviewers and designated respondents see the assigned gate, not private
   run history. Denial and expiry are terminal.
5. Fetch the updated owner ETag and resume with the submitting key. The
   gateway rechecks both authorities, definition, policy and exact action.
   Each approval applies once. A question or decision never executes the
   next step itself. `POST /v1/flows/runs/ID/cancel` stops a waiting run.
   `DELETE /v1/flows/runs/ID` purges a terminal run, not the worktree.

Every executing step is checkpointed before dispatch. After restart,
restore or routing reload an unexpired approval returns to `review`, and
an uncertain `executing` step becomes `interrupted` and cannot be replayed.
Already completed steps are not run again. If a definition, key or target
changes, inspect the run and create a new one rather than bypassing the
gate. Inspect host files after a failure or crash. Prior effects are not
automatically undone; guarded rollback is scoped to one verified publication.

## Local workflows

These local administrative workflows run on the machine hosting llmgw.
They share dependency validation and execution primitives with [listener workflows](planning.md#listener-workflows),
but their definitions and host actions are never exposed to inference clients.
Use the CLI or an explicitly enabled,
authenticated [management console](operations.md). The CLI applies the profile's
[administration policy](security.md). A listener API key does not authorize local administrative runs.

## First run

Use an existing llmgw profile and a running model server. A standalone CLI run uses
the profile directly; it does not start Ollama or connect through the inference listener.
Add `-c path/to/config.yaml` to select a different profile.

```sh
llmgw init --global
llmgw workflows
llmgw validate ask
llmgw run ask "question=What is a Go context?" --dry-run
llmgw run ask "question=What is a Go context?"
```

`init --global` creates `workflows/ask.yaml` next to the profile. `init --project`
creates `.llmgw/workflows/ask.yaml` in the selected project instead. Neither overwrites
an existing file. The project defaults to the current directory; use `--dir PATH`
to change it. `validate` permits unresolved arguments. `run --dry-run` requires real
arguments but does not execute commands, call models or write history. Future step
outputs and loop items remain placeholders.

The [gateway-wide doctor](operations.md#diagnostics-and-usage) checks discovered
definitions and reports local backend availability without contacting providers
unless you specify `--deep`. If the project directory is missing, it warns,
skips project discovery and continues checking global workflows and backends.
Use `llmgw doctor --dir .` to check the current project, correct
`runtime.workflow_directory`, or use `llmgw doctor --fix` to review creation
of the configured directory. Workflow execution still requires an existing
project directory.

`backends`, `roles`, `teams` and `ecosystems` inspect the resolved
configuration. Use `--output json` for complete machine-readable receipts, `--output quiet`
for exit status only, or `--output console` (default). `--debug` prints project and
selection information to stderr. Treat console and JSON output as sensitive.

## Repository review

Run from a Git working tree with tracked changes:

```sh
llmgw run repository-review base=HEAD scope=internal --dry-run
llmgw run repository-review base=HEAD scope=internal
llmgw run repository-review base=HEAD scope=internal apply=true
```

The built-in workflow collects a bounded Git diff, asks the enabled backends of
the `default` role for independent reviews in parallel, then asks the first
available backend to reconcile them into JSON edits. With one backend there is
only one independent review. `base` defaults to `HEAD`; omit `scope` to review
the whole current project. Untracked files are not in the diff. An empty diff or
an oversized result stops the run. Review the model destinations before using
remote backends: prompts include the diff and may contain private project data.

Only `apply=true` adds the edit and `git diff --check` verification step. This
starts a **new** review; it does not apply a previously displayed proposal. Approval
authorizes the planned steps, including generation of a future patch, not a fixed
set of patch bytes. Keep application off unless the selected models, project and
verification commands are trusted.

## Discovery and trust

Use strict JSON or YAML. For a profile at `/home/me/llmgw/config.yaml`:

| Path | Contents | Enabled by |
| --- | --- | --- |
| `/home/me/llmgw/config.yaml.workflows.yaml` | Optional settings | Profile selection |
| `/home/me/llmgw/workflows/NAME.yaml` | Global definition | Profile selection |
| `.llmgw/config.yaml` | Project backends and roles only | `--allow-project-backends` |
| `.llmgw/workflows/NAME.yaml` | Project definition | `--allow-project-workflows` |

The final `.yaml` may be `.yml` or `.json`. Duplicate names, multiple settings
formats at one location and overrides of `repository-review` are rejected. Project
backend and role entries replace matching global entries by name. Trust flags are
independent and must be supplied again when resuming. Keep profiles and global
workflow directories outside untrusted projects.

Shell steps, verification commands and CLI backends run as the llmgw OS user, with
the process environment, in the project directory. This is **not a sandbox**. Review
project files before enabling either flag. A malicious command can read files or
change state outside the project. Prefer a dedicated, minimally privileged account.

## Settings

Example `config.yaml.workflows.yaml` for a gateway with the default `local` model:

```yaml
max_items: 32
diff_bytes: 128KiB
environment: [BUILD_LABEL]
backends:
  local:
    timeout: 2m
    max_retries: 1
    input_cost_per_million: 0
    output_cost_per_million: 0
  assistant:
    command: gemini
    args: ["-p", "Summarize the supplied input"]
    enabled: false
roles:
  default:
    backends: [standard/local, assistant]
    execution: fallback
teams:
  go:
    detect: [go.mod, go.work]
    verify: go test ./...
    roles:
      reviewer: {backends: [local], execution: first}
ecosystems:
  services:
    knowledge: ["Keep public APIs backwards compatible"]
    projects:
      billing: {path: "~/projects/billing", type: service, depends_on: [shared]}
      shared: {path: "~/projects/shared", type: library}
```

Model backends come from eligible ordinary [gateway pools](routing.md). Use
`pool/model` for an explicit membership or the model name alone to prefer `standard`.
Pool names are implicit roles; `default` initially uses `standard`. HTTP endpoints,
API key environment variables, remote permissions, token budgets and scheduling come
from the gateway profile. Console runs share live capacity; standalone CLI processes
have independent counters. CLI backends require a distinct name, an installed executable
and optional fixed arguments. They read the prompt from stdin and return text on stdout.
Do not put credentials in arguments or templates.

`first` skips unavailable backends and stops after the first available backend's
attempts. `fallback` continues after failures. `parallel` runs enabled backends
together in declaration order for reporting; any failure fails the step and retains
successful replies. A step's `execution` overrides its role. The step timeout covers
all items and attempts; the backend timeout applies to each attempt. Both default to
`runtime.request_timeout`. Retries default to zero. Usage is unknown unless the provider
reports both counts. Cost is unknown unless both per-million prices and usage are known.

The first matching team in sorted name order supplies role overrides and the default
verification command. `--team NAME` selects one explicitly. Ecosystem project paths
must be absolute or start with `~/` and match the project directory. `review_prompt`
and `patch_prompt` override the built-in templates; include `{{ steps.diff.output }}`
in both and `{{ steps.reviews.output }}` in the second. Inspect the resolved defaults
with `llmgw run repository-review --dry-run`.

## Definitions

Example `workflows/summary.json`:

```json
{
  "name": "summary",
  "steps": [
    {"name": "changes", "type": "shell", "run": "git diff --stat HEAD"},
    {"name": "report", "type": "query", "depends_on": ["changes"],
     "prompt": "Summarize for {{ args.audience | default(\"maintainers\") }}: {{ steps.changes.output }}"}
  ]
}
```

Example `workflows/notes.yaml` (requires an unlocked listener vault):

```yaml
name: notes
steps:
  - name: files
    type: shell
    run: git diff --name-only HEAD
  - name: explain
    type: query
    depends_on: [files]
    for_each: steps.files.output | lines
    prompt: 'Suggest tests for changes to {{ item }} in a {{ team }} project.'
  - name: findings
    type: store
    depends_on: [explain]
    prompt: '{{ steps.explain.output }}'
```

Names must match the filename stem. Dependencies are ordered before their consumers;
references to `steps.NAME.output` must be declared in `depends_on`. `for_each` takes a
list expression without braces and joins iteration outputs with newlines. The default
`max_items` is 256. Rendered inputs are limited by `runtime.request_bytes`, command and
step output by `runtime.reply_bytes`, and command diagnostics by `runtime.error_bytes`.
`diff_bytes` defaults to `runtime.request_bytes`; leave room for prompts and findings.

Templates support `args.NAME`, allowlisted `env.NAME`, `team`, `item`, `ecosystem.name`,
`ecosystem.knowledge`, `ecosystem.current_project`, `.type` and `.depends_on` on that
project. Filters include `trim`, `lines`, `join(", ")`, `json`, `truncate_chars(500)`,
`default("value")` and `shell_escape`. Use shell substitutions as standalone arguments,
for example `git log -1 -- {{ args.path }}`. Values are passed through environment
variables, not evaluated as script text. Do not use them as executable names or feed
them to an interpreter. Shell scripts use Windows PowerShell on Windows and `/bin/sh`
elsewhere. A nonzero exit fails the step. Only allowlist nonsecret environment values:
rendered values can appear in previews, prompts, receipts and command output.

An `apply` step names a `source` in `depends_on` and accepts a unified text diff or
`{"edits":[{"path":"src/file.go","old":"unique original","new":"replacement"}]}`.
Use project-relative paths with forward slashes to existing regular UTF-8 files.
Renames, deletions, new files and symbolic links are unsupported. The combined original
file size must fit `runtime.reply_bytes`. All edits are checked before replacement.
`verify` defaults to the team command, otherwise `git diff --check`. Verification
failure restores the pre-step contents, including uncommitted work, unless
`rollback_on_failure: false`. Concurrent changes can prevent rollback and are reported.
Rollback does not undo unrelated verifier side effects or recover from a process crash.

### Local apply approval

Set `approval_ttl` on an individual local `apply` step to require a decision
before replacing files. Use a positive duration. Omitting it keeps the original
behavior, including for the built-in repository review. The whole workflow
requires encrypted history before its first step starts. For example, after
a `proposal` step that returns a patch:

```yaml
  - name: update
    type: apply
    source: proposal
    depends_on: [proposal]
    approval_ttl: 30m
    verify: git diff --check
```

The runner checks the proposed edits and pauses without writing or verifying.
An empty edits list has nothing to approve. A pause returns a nonzero CLI
status and saves `state: awaiting_approval` under the current run ID. Inspect
the proposal, project directory, verifier, rollback setting, expiry, paths,
permission modes and SHA-256 hashes of the original and proposed contents:

```sh
llmgw runs show RUN_ID
llmgw runs resume RUN_ID --dry-run --output json
```

Use `approval.digest`, **not** the plan's top-level `digest`. Choose one:

```sh
llmgw runs resume RUN_ID --approve REVIEW_DIGEST
llmgw runs resume RUN_ID --deny REVIEW_DIGEST
```

Only the local operator CLI can decide. The digest identifies a review, not
an identity or credential; normal administrative authorization and listener
vault unlock still apply. The management console's preview token cannot
approve a patch. There is no new listener, WebChat, shell or WASI authority.
Earlier steps and the verifier still require trusted local workflow definitions.

Approving reopens the same encrypted run, rechecks the definition, verifier
and all target versions, then records `applying` **before** the first write.
Without a matching, unexpired digest no write starts. Each subsequent gated
step needs its own decision. Denial is final; expired reviews require a new
run. If a verifier fails, existing rollback rules apply and retry needs a fresh
review. After an interruption in `applying`, inspect the project manually:
the runner refuses to replay a write whose outcome is uncertain. Protect the
history directory against deletion or replacement with older copies.

## History and resume

With [listener keys](security.md#listener-api-keys) configured, the unlocked listener
vault supplies a dedicated encryption key. Use `--passphrase` for interactive unlock.
Records under `<profile>.runs/` contain the original directory, arguments, rendered
inputs, findings, results, attempts, usage and errors. Run IDs appear in record
filenames and persistent `.lock` files. The latter coordinate concurrent commands;
their presence does not mean a run is active. Protect and back up the vault and
records together. No automatic pruning is performed. Without a listener vault,
execution stays in memory and `store` or gated `apply` is rejected before starting.
A failed vault unlock never falls back to plaintext.

```sh
llmgw runs list
llmgw runs show RUN_ID --output json
llmgw runs resume RUN_ID --dry-run
llmgw runs resume RUN_ID
```

Each completed step is checkpointed. Except for [pending local approvals](#local-apply-approval),
resume creates a new ID, reuses successful
steps, and repeats the unfinished step and its successors. It requires the original
directory, matching definition, profile, settings and allowlisted environment. It does
not snapshot project files. Review changes before resuming: a failed or interrupted
step may have produced side effects before the last checkpoint.

## Management console

For workflow commands, `runtime.workflow_directory` (absolute path),
`runtime.workflow_team`, `runtime.workflow_output` (`console`, `json` or
`quiet`) and `runtime.workflow_debug` supply defaults for `--dir`, `--team`,
`--output` and `--debug`. Resume uses the saved directory and team. These
defaults never grant permission to run project-supplied workflows or backends.

The **Local commands** view is off by default. Set `admin.workflow_directory`
to an existing absolute project directory. This is the working directory for
commands, not the [directory of workflow definitions](#discovery-and-trust).
For an existing `admin` section, keep its authentication settings and add the
directory there. A profile using temporary console keys can use:

```yaml
admin:
  mode: ephemeral
  web: true
  workflow_directory: 'D:\projects\billing'
```

Start a fresh `llmgw serve` after changing `admin`. The directory alone does
not start the web console or trust project definitions or backends. The view
appears when inference is running. `serve --workflow-dir PATH` overrides the
saved directory; `serve --workflow-dir=` disables only local commands for that launch.
`runtime.workflow_team` supplies the console team unless `--team` is given.
`admin.workflow_approval_timeout` defaults to `5m`; `--workflow-approval-timeout`
overrides it. Project trust flags are server options, not browser choices.

Sign in and open **Workflows > Local commands**. Choose a workflow and team, enter arguments,
then select **Preview**.
Review the commands, destinations and verification settings before **Approve and run**.
The latest server preview is single-use, tied to the admin session and rechecked
against the live plan before it expires. The browser cannot supply
a working directory, inline script or backend definition. The console runs one workflow
at a time. Cancel the run before leaving the page if necessary. History and resume are
restricted to the pinned directory and require the listener vault.