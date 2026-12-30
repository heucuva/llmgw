# Local workflows

Workflows run on the machine hosting llmgw. They are separate from [planning](planning.md)
and are not tools exposed to inference clients. Use the CLI or an explicitly enabled,
authenticated [management console](operations.md). The CLI applies the profile's
[administration policy](security.md). A listener API key does not authorize workflow runs.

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

`doctor` checks discovered definitions and reports local backend availability without
contacting providers. `backends`, `roles`, `teams` and `ecosystems` inspect the resolved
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

## History and resume

With [listener keys](security.md#listener-api-keys) configured, the unlocked listener
vault supplies a dedicated encryption key. Use `--passphrase` for interactive unlock.
Records under `<profile>.runs/` contain the original directory, arguments, rendered
inputs, findings, results, attempts, usage and errors. The run ID is visible in the
filename. Protect and back up the vault and records together. No automatic pruning
is performed. Without a listener vault, execution stays in memory and `store` is
rejected before starting. A failed vault unlock never falls back to plaintext.

```sh
llmgw runs list
llmgw runs show RUN_ID --output json
llmgw runs resume RUN_ID --dry-run
llmgw runs resume RUN_ID
```

Each completed step is checkpointed. Resume creates a new ID, reuses successful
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

```powershell
llmgw serve --web --workflow-dir 'D:\projects\billing' --workflow-approval-timeout 5m
```

Workflows are off in the console by default. `runtime.workflow_team` supplies
the console team unless `--team` is given. `admin.workflow_approval_timeout`
defaults to `5m`; `--workflow-approval-timeout` overrides it. The console
requires explicit `--workflow-dir` even with a CLI default. Pin an absolute path when starting
`serve`; project trust flags are server options, not browser choices. Sign in and
open **Workflows**. Choose a workflow and team, enter arguments, then select **Preview**.
Review the commands, destinations and verification settings before **Approve and run**.
The latest server preview is single-use, tied to the admin session, expires after five
minutes by default and is rechecked against the live plan. The browser cannot supply
a working directory, inline script or backend definition. The console runs one workflow
at a time. Cancel the run before leaving the page if necessary. History and resume are
restricted to the pinned directory and require the listener vault.