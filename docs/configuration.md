# Configuration

[Home](../README.md) | [Profiles](#profile-files) | [Pools](#pools-and-overrides) | [Templates](#model-templates) | [Cooldowns](#cooldowns-and-schedules) | [Token budgets](#token-budgets) | [Costs](#cost-estimates) | [Runtime](#runtime-overrides)

A **model** describes one upstream registration. A **pool** groups models
that can handle a workload. A **member** connects a registration to a pool
and can override settings just for that pool. Register the same model once
and reuse its name in several pools to share capacity across them.

## Profile files

New profiles default to `llmgw/config.yaml` under your operating system's
user configuration directory (`%APPDATA%` on Windows). Without `-c`, llmgw
looks for `config.yaml`, `config.yml`, then `config.json` in that directory.
Existing JSON profiles still work without conversion. Pass `-c PATH` or
`--config PATH` to use another file. JSON, YAML and YML use the same fields
and validation rules. YAML accepts a single document. Command-line options
that take JSON objects still require JSON when the file is YAML.

After the [quickstart](../README.md#quickstart), create a separate annotated
YAML copy of the default profile:

```powershell
.\llmgw.exe setup --output .\local.yaml --explicit-defaults
```

`--output` requires a new destination. For a different source, add `-c PATH`
before `setup`. To convert back to JSON, choose a new `.json` destination.
`--explicit-defaults` writes commented defaults in YAML and expanded values
in JSON. To customize the classifier prompt and keep its examples, uncomment
the entire `classification` block. Explicit overrides such as `priority: 0`
remain active.

The top-level `router` selects [listener workflows](planning.md#listener-workflows).
`router.default: classify` is the default. See [workflows in chat](workflows.md#workflows-in-chat)
for personal creation, listing, sharing and the `router.personal` switch.
Top-level `workflows` defines those pipelines. `planner.workflows` is the
older workload-to-strategy mapping used on the legacy path. These are
separate from the [local administrative runner](workflows.md). See the
[tested profile fragment](../examples/routing/workflows.yaml) for a custom
agent and a tool-free summary pipeline. The [Chat tier selector](planning.md#workflow-pools-and-inputs)
is built in and uses the profile's pool memberships.

> **Before editing:** `setup` validates **and rewrites** the profile. It does
> not preserve handwritten comments. Guided replacement verifies a sibling
> `.pre-setup-*.bak` first. Back up custom profiles before scripted changes.
> `serve` and `cli` read the profile without rewriting it.

## Guided setup

Run `llmgw setup` (or `llmgw -c PATH setup`), or use `/setup` in
[terminal chat](clients.md#terminal). Use Up and Down or Tab to move between
choices, or type a name or number. Enter accepts the highlighted choice.
In a text field, press Enter to keep the displayed default, Tab to edit it,
or type a replacement. The final save question defaults to **No**.

Esc or `/cancel` cancels the terminal wizard. Canceling, closing the browser
wizard or ending input before choosing the format leaves the profile unchanged.
Redirected setup uses plain line prompts. Use `--non-interactive` or configuration
flags to skip the questions entirely.

Use `llmgw setup --web` to open the same questions in your default browser
without starting inference or the management console. The wizard follows
your system theme by default. Switch between **System**, **Light** and **Dark**
in the header from the first question onward. The step guide adapts to
Quick, Full or Repair. Each numbered stage can contain several questions;
checkmarks show completed stages. Select a button to choose an option, then
press **Continue**. Each button explains what it does. **Back** returns to
the previous question with your choice selected.
**Review** shows the offline checks, listener access, routing and pool
assignments. Each registered model has one row. Check any **Before serving**
instructions, then choose **Yes** and **Continue** to select a file format.
Offline checks do not contact providers.

- **Existing format** keeps the current filename and format. This is the
  default when a profile already exists.
- **YAML** is the default for a new profile. **JSON** is also available.
  The wizard shows the destination filename before saving.

Press **Finish** to write the profile. Switching formats creates a verified
backup, writes and checks the new file beside the original, then removes
the old filename. Setup refuses to overwrite a different file at the new
path. Use `--output` instead to keep both files. After a filename change,
restart any running console and use the new filename with `-c` if applicable.

If the browser does not open, copy the full private link printed in the terminal. Keep the terminal
open for any credential prompts. **Finish** or **Cancel** stops the temporary
loopback server. If you close the tab, reopen the link or press Ctrl+C in the
terminal. `--web` cannot be combined with scripted setup options.

Configuration flags such as `--pull`, `--listen`, `--admin` and `--output`
select the scripted workflow without questions. `--non-interactive` does
the same with defaults. These do not bypass administration or vault prompts.

For an existing profile the first step checks authorization. **Repair**
restores missing defaults, removes dangling/duplicate memberships and fills
missing routes without re-ranking populated pools. It cannot recover broken
syntax or invalid credentials. **Edit** starts from the saved profile;
**new** resets settings but retains administration and listener key policies.
Neither deletes vaults or history. A missing profile goes straight to depth
selection.

- **Quick** keeps, imports or configures models and suggests workflow pools.
  The local classifier remains separate, even for remote providers.
- **Full** also offers classifier settings, model capabilities, loopback
  listener, workspace, listener and admin credentials, web console, budgets
  and CLI API. Advanced JSON or YAML prompts cover workflow definitions, routing,
  runtime, planner/cache, tool policies and pool overrides. Initialize new
  administration vaults from the CLI.

Full setup suggests the current working directory as the workflow project.
For `config.yaml`, the suggested vaults are `config.yaml.vault` and
`config.yaml.admin.vault` beside the profile. The listener unlock file defaults
to `private/config.yaml.unlock` relative to the selected vault directory.
Keep the unlock file out of vault backups. Enter `-` for passphrase-only
access or, at the project prompt, to use the working directory at runtime.
Existing paths are offered first.

When listener keys are required, saving a guided setup opens the existing
vault or creates a new one and its missing directories. If no key is active,
setup issues a client key with the vault's default lifetime. It does not
rotate or redisplay existing keys. Store the new key securely when it appears:

- `llmgw setup` and `llmgw setup --web` print it **once in the terminal**.
  Passphrase-only vaults use a hidden prompt there after confirmation.
- Setup in the authenticated management console shows it **once in the save
  dialog**. For passphrase-only vaults, use one of the terminal commands.

Scripted setup does not initialize listener credentials. Use `keys init`
and `keys create` separately for a new vault in that case.

For multiline settings, paste JSON or YAML directly into the terminal editor
and press Enter to submit. Alt+Enter or Ctrl+J inserts a line. For line-by-line
input, including scripts, enter `---` on its own line, the settings, then `...`
on its own line. In the browser, paste directly into the text area.
The pool prompt accepts a bare list or a `pools:` section.
It replaces the whole list, so include the classifier and answering pools.
Leave it blank to keep the proposed mapping.

The review checks the configuration offline. It does not contact a provider,
download a model or test API keys. It checks which provider variables are set
in the setup process without displaying their values. Set any missing variables
in the server's environment before starting it. Use `setup --pull` separately
for local Ollama downloads.

### Importing models

Select **import** and enter a path, or choose a file in the browser. The CLI
suggests a `models.json`, `models.yaml` or `models.yml` next to the profile
when present. Use trusted files only; browser uploads go to the local admin
console. Supported formats:

- An llmgw JSON/YAML profile or `models` object (including `model_templates`),
  or a JSON array of registrations. Template values are expanded. Matching
  registration names replace existing models. Import does not copy a source
  profile's admin policy, vaults, routing or remote permission.
- An OpenClaw `models.json` with `providers`, `baseUrl` and model IDs.
  Compatible `openai-completions`, `openai-responses` and `ollama` registrations
  are named `provider/id`. Unsupported APIs are skipped. Use environment
  references such as `${OPENAI_API_KEY}`. Inline `apiKey` secrets are not
  copied; supply an environment variable name when prompted.

Before you allow remote routing, the browser groups enabled remote models by
endpoint so you can see which models share a destination. Importing a catalog
does not contact those endpoints.

### Suggested pool mappings

Setup examines enabled inference workflows, their input choices, fixed
pools, category and role routes, and workloads. It can enroll optional Chat
tiers and keyed Agent pools. It excludes disabled models, dedicated classifier
and exceptional registrations, and remote workers without permission.
Edit defaults to **keep**; choose another option to remap.

Automatic mapping enrolls up to **five eligible models per pool**, in
rank order. If necessary, the last slot preserves support for a client
API (Chat or Responses) that the higher-ranked models lack. Planner
members use their own upstream APIs and must support tools. Explicit
model pins and manual pool lists are not padded with backups.

1. **Lowest cost** picks the cheapest eligible model that meets each task's
   capability target. Simple work targets basic capability, standard work
   targets general, complex work targets advanced, and maximum quality and
   planning target expert. If no model meets a target, setup prefers the
   strongest available fit. Known or explicitly rated planners must be
   at least advanced at planning.
   Setup compares standard input plus output rates. Unpriced local models
   and private LAN IPs are treated as self-hosted; unknown public pricing
   ranks last for the same fit. Explicit rates take precedence. LAN models
   still require remote routing permission.
2. **Intelligence** favors the strongest task ratings without a price
   penalty. Estimated size and context limits break ties.
3. **Speed** starts with smaller models and uses the gateway's measured
   `fastest` strategy in ordinary answer pools. Planner uses priority.
4. **Custom** accepts preferences like `prefer local`, `lowest cost`,
   `best intelligence` or `fastest`, an exact model name, or assignments
   such as `simple=local, complex=provider/large`. Other pools use cost.
   Suggestions are interpreted locally, not sent to an LLM.

#### Task ratings

Setup uses llmgw's [task categories](routing.md#task-categories), not
OpenRouter spending as a measure of quality. With the built-in Agent,
**Lowest cost** and **Intelligence** compare each enabled category separately,
including those matched by `*`. When the selected members differ from the
tier, setup adds a workflow-only pool and saves explicit `category_pools`
on the Agent's `execute` step. The web review shows each model registration
once, with its highest-ranked assignments first. Expand **more pools** to
see lower ranks, or expand a pool to see its tasks. **Before serving** lists
each provider variable needed by active members, including backups, once.
Existing workflow definitions, including previously saved splits,
keep their routes on subsequent edits. Remapping re-ranks the members of
each pool against all its tasks. Manual pool replacement discards new splits.

The offline defaults are estimates informed by [Artificial Analysis' OpenAI
evaluations](https://artificialanalysis.ai/providers/openai), not live scores.
For example, at maximum effort Sol and Astra scored about 44% and 48% on
FrontierCode-AA 2.0 and 60% and 66% on Terminal-Bench 4.1. Setup puts both
in the expert coding band, so Sol wins at standard prices. AA-Briefcase and
AutomationBench are **proxies** for planning, not direct tests of llmgw's
planner. HLE-Diamond and Terminal-Bench-Science inform reasoning and research.

| Model | General rating | Coding | Planning | Research | Reasoning |
| --- | --- | --- | --- | --- | --- |
| GPT-6 Luna | 1 | 1 | 1 | 1 | 1 |
| GPT-6.1 Terra | 2 | 3 | 2 | 2 | 2 |
| GPT-6.2 Sol | 3 | 4 | 3 | 3 | 3 |
| GPT-6.3 Astra | 4 | 4 | 4 | 4 | 4 |

Coding, planning, research and reasoning categories target expert capability.
Other tasks use the pool's difficulty target. The planner uses
`planning-decision-support`. The review shows the lowest rating across a
pool's tasks. Ratings guide setup only; runtime uses the saved routes.

Use 1 (basic), 2 (general), 3 (advanced) or 4 (expert). An exact task
override takes precedence over an explicit general rating, then the bundled
estimates. Unfamiliar models use size, reasoning and model ID hints. For
example, these fields on a model registration describe a coding specialist:

```yaml
capability: 2
task_capabilities:
  implementation: 4
  testing-verification: 4
  planning-decision-support: 1
```

In **Full → advanced policies**, enter general ratings by registration
name (`{"my-worker": 2}`; `0` restores automatic estimates). The next
question replaces the task overrides for each named registration, e.g.
`{"my-worker": {"implementation": 4}}`. Use `{"my-worker": {}}` to clear
its task overrides. Both questions accept JSON or YAML.

### A complete local profile

This example uses the two models downloaded by the quickstart. The three
answer pools share **one** slot because they reference the same registration.
The classifier has its own slot and must support Chat with JSON Schema output.

```yaml
listen: 127.0.0.1:8080
allow_remote: false
models:
  - name: classifier
    base_url: http://127.0.0.1:11434/v1
    model: qwen2.5:0.5b
    capacity: 1
    apis: [chat/completions]
  - name: local
    base_url: http://127.0.0.1:11434/v1
    model: qwen2.5:3b
    capacity: 1
    apis: [chat/completions, responses]
pools:
  - {name: classification, members: [{model: classifier}]}
  - {name: simple, members: [{model: local}]}
  - {name: standard, members: [{model: local}]}
  - {name: complex, members: [{model: local}]}
```

`name` identifies a registration inside llmgw. `model` on the registration
is the ID sent to the upstream. `model` on a pool member refers to `name`.
An unassigned model receives no requests and is not downloaded by `--pull`.

To update your separate copy and run it on a free loopback port:

```powershell
.\llmgw.exe -c .\local.yaml setup --listen 127.0.0.1:8090 --allow-remote=false
.\llmgw.exe -c .\local.yaml serve
```

Use the same `-c` path with `cli` and `status`. When editing a running
gateway, check which changes [require approval or restart](operations.md#reloading-profiles).

## Cost estimates

Tracking is off by default. Enable it in the profile or replace the whole
section with `setup --costs JSON`. This is enough for known OpenAI models:

```yaml
costs:
  enabled: true
  monthly_budget: 100
```

### Provider pricing

With tracking enabled, llmgw matches the exact `base_url` hostname and
upstream `model` ID. The OpenAI catalog covers `api.openai.com` for GPT-6
Luna, GPT-6.1 Terra, GPT-6.2 Sol and GPT-6.3 Astra, including long-context
rates. Registrations sharing the same upstream ID can use the same card.
An OpenAI-compatible API alone does not imply OpenAI prices. For a proxy,
set `pricing_provider: openai` on the model or its `model_templates` entry
to select that catalog explicitly. This does not change the destination,
credentials or inference protocol.

For [Amazon Bedrock](https://aws.amazon.com/bedrock/pricing/), set
`pricing_provider: bedrock` explicitly. The catalog uses exact upstream
`model` values, not local registration names. For example, `gpt-6.3-astra`
uses the same prices as the `global.openai.gpt-6.3-astra` inference profile,
while `openai.gpt-6.3-astra` uses US in-region prices. Keep the ID your
endpoint accepts. The catalog does not add or remove region prefixes.
See the [Bedrock pricing guide](../internal/gateway/pricing/bedrock.md)
for model IDs, regional and long-context rates, and example costs.

The Bedrock catalog also includes gateway aliases that are not AWS model
IDs. These use public standard token prices from [Fireworks](https://fireworks.ai/pricing),
[Together](https://www.together.ai/pricing) (`-together`),
[Google Cloud](https://cloud.google.com/vertex-ai/generative-ai/pricing) (Gemini Global)
and [BytePlus](https://docs.byteplus.com/en/docs/ModelArk/1544106) (dated DeepSeek Pro and GLM 5.2).
These estimates exclude promotional credits and are not verified AWS or
gateway contract rates. For example, `glm-5.3`, `glm-5.3-together` and
`glm-5.3-bedrock` select distinct prices.

For `gemini-3.1-pro-preview`, add this override under `costs` to apply
Google's 200,000-token threshold independently of the catalog's 272,000-token
GPT threshold. Only include it when that ID is registered.

```yaml
long_context:
  above_input_tokens: 200000
  per_million:
    gemini-3.1-pro-preview: {input: 4.00, cached_input: 0.40, output: 18.00}
```

The source catalogs in `internal/gateway/pricing/` are embedded and also
shipped in `pricing/` beside the executable. Installed files replace the
corresponding embedded provider in full. A standalone executable uses its
embedded prices when the files are absent. Set `costs.catalog_dir` to use a
different directory for installed files, or `costs.use_catalog: false` to
use only inline rates. A relative directory is relative to the process's
working directory. Restart after editing catalog files; they are not watched.
Prices are never fetched over the network.

To add a provider, add a JSON file named after its lowercase `provider` ID,
for example `example.json` with these illustrative prices:

```json
{
  "provider": "example",
  "hosts": ["api.example.com"],
  "currency": "USD",
  "per_million": {"model-id": {"input": 1, "output": 3}},
  "long_context": {
    "above_input_tokens": 100000,
    "per_million": {"model-id": {"input": 2, "output": 6}}
  }
}
```

Each host can belong to only one provider. Use `hosts: []` for explicit
selection only. Provider thresholds are independent. Unknown hosts, unknown
model IDs and currency mismatches remain unpriced unless overridden. An
unknown explicit provider or invalid pricing file fails validation when
catalog pricing is enabled.

### Profile price overrides

Use prices **per million tokens** and only registration names or upstream
IDs present in your profile. Inline base prices replace the provider's
entire price schedule for that model, so include a `long_context` override
if applicable. A long-context override alone retains the provider base price.
Review the [OpenAI rates](https://developers.openai.com/api/docs/pricing#text-tokens)
for your service tier, discounts and premiums. For example:

```yaml
costs:
  enabled: true
  currency: USD
  monthly_budget: 100
  per_million:
    gpt-6.3-astra:
      input: 8.00
      cached_input: 0.40
      cache_write: 10.00
      cache_write_12h: 20.00
      output: 40.00
  long_context:
    above_input_tokens: 272000
    per_million:
      gpt-6.3-astra:
        input: 16.00
        cached_input: 0.80
        cache_write: 20.00
        cache_write_12h: 40.00
        output: 60.00
```

- `currency` defaults to `USD`. Use one three-letter uppercase code for all
  rates and the budget. There is no currency conversion. `monthly_budget`
  defaults to zero (no budget) and never blocks requests.
- An upstream ID can price several registrations. A registration's own rate
  card replaces the upstream card in full within each table. A zero rate means
  free. Tokens with an omitted rate appear as **unpriced** and do not contribute
  to the estimate.
- Optional `long_context` selects a different card when total reported input,
  including cache reads and writes, exceeds `above_input_tokens`. At exactly
  272,000 input tokens the example uses the base rates. At 272,001 it uses the
  long rates for **all** input and output in that call. Models without a long
  card keep their base rates. This setting does not change input limits.
- Chat and Responses use reported prompt/input and completion/output totals.
  In `prompt_tokens_details` or `input_tokens_details`, `cached_tokens` are
  reads. OpenAI's [cache write breakdown](https://developers.openai.com/api/docs/guides/prompt-caching#monitor-cache-performance)
  splits `cache_write_tokens` into `cache_write_tokens_details.ttl_30m_tokens`
  and `ttl_12h_tokens`. These use `cache_write` and `cache_write_12h`
  respectively. The split must sum to the write total, which is not charged
  again. Without the split, `cache_write_tokens` uses `cache_write` and the
  optional separate `cache_write_tokens_12h` uses `cache_write_12h`.
  Only remaining input uses `input`. Reported output includes reasoning once.
- Without these details all reported input uses `input`. A provider that
  reports cache writes differently, bills tools separately or applies discounts
  may produce a different invoice. For streaming Chat workers that support it,
  `runtime.request_usage: true` requests usage in the stream.

See [tracking period and coverage](operations.md#estimated-costs) before
comparing a partial month with a provider bill.

## Runtime overrides

The optional `runtime` and `planner` mappings accept partial overrides. Use
`setup --runtime JSON` and `setup --planner JSON` to update them. Generate a
separate profile with `setup --explicit-defaults --output PATH` for commented
defaults in YAML or expanded values in JSON. See [reloading profiles](operations.md#reloading-profiles).
An explicit command flag wins over its profile default, including explicit
`false` for boolean flags. A partial `--planner` update preserves omitted
compaction settings, including nested pool restrictions. A supplied list
replaces that list in full.

```yaml
runtime:
  request_timeout: 30m
  request_bytes: 32 MiB
  status_minutes: 120
  refresh_interval: 5s
planner:
  soft_rounds: 12
  max_components: 3
```

| Runtime settings | Defaults and use |
| --- | --- |
| `quiet`, `request_usage` | Both `false`. Suppress serve request logs or request usage from streaming Chat workers. Mutually exclusive. |
| `cli_responses`, `cli_show_route` | Both `false`. Use Responses instead of Chat or show routing details in `cli`. |
| `status_json`, `status_costs`, `status_watch` | Full text status and a single snapshot. Set `status_json: true` for JSON, `status_costs: true` for costs only, and a positive interval such as `status_watch: 5s` for shell polling. Omit the interval to disable polling. |
| `cache_json`, `cache_documents` | Both `false`. Default to JSON output or a document inventory instead of file ranges. Explicit `--view` and `--contents` select one entry. |
| `workflow_directory`, `workflow_team` | Optional absolute CLI project directory and default team. The team also applies to enabled console workflows. These settings do not enable console execution or grant project trust. |
| `workflow_output`, `workflow_debug` | `console` (also `json` or `quiet`) and `false` for [workflow commands](workflows.md). |
| `npu_tokens`, `npu_port` | `128` and `11435` for [standalone NPU commands](npu.md#standalone-prompts-and-http) with an explicit `--config`. |
| `request_timeout`, `probe_timeout`, `retry_after` | 15m inference and CLI deadline, 3s CLI probe/status deadline, 1s busy response hint (rounded up to HTTP seconds). Nested deadlines cannot extend their parent. |
| `progress_interval` | `5s` between [agent progress](clients.md#agent-progress) events, minimum `1s`. Applies to new subscriptions. Each connection lasts at most `request_timeout`. |
| `busy_status` | HTTP `503` for unavailable gateway capacity. Set to `429` only for clients that require it. |
| `quota_cooldown` | `5m`. After [provider quota exhaustion](clients.md#provider-credits), skip the failed model registration across all pools for this positive duration. Independent of normal request allowances. |
| `quota_status` | HTTP `402` for [exhausted provider credits](clients.md#provider-credits) when no permitted fallback succeeds. Set to `429` for OpenAI status compatibility. The error code remains `insufficient_quota`. |
| `quota_message` | Explanation of the upstream credit or billing limit in JSON replies and terminal planner stream errors. Omit for the default text. Set to `""` for [clients that display their own quota warning](clients.md#provider-credits). |
| `header_timeout`, `read_timeout`, `idle_timeout`, `header_bytes` | 5s, 1m, 2m, 1 MiB for local HTTP servers. |
| `request_bytes`, `reply_bytes`, `event_bytes` | 16 MiB each for incoming inference, buffered planner/worker generations and CLI input events/status. |
| `metric_bytes`, `count_bytes`, `error_bytes` | 1 MiB inspection window, 4096-byte token count response, 16 KiB diagnostic input. |
| `identifier_bytes`, `parameter_bytes` | 64 and 128 bytes for filtered diagnostic fields. Free-form provider messages are never logged. |
| `retry_context` | `true`: try another eligible worker if the input still exceeds the budget after [automatic compaction](planning.md#context-compaction). Set `false` to disable switching workers, independently of compaction. |
| `chat_reserve`, `item_reserve` | 1024 tokens plus 8 per converted input item/tool for Chat preflight. Explicit zero is honored. Native Responses has no conversion reserve. |
| `estimate_image_tokens`, `estimate_margin_percent` | For local counting only: 4096 tokens per image, then 10% extra on the estimated input. Image allowance must be positive; the margin accepts 0 through 100. |
| `history_users`, `history_prefixes`, `loop_retries` | 128 recent identities, 512 classification prefixes and separately 512 [direct read timestamps](guardrails.md#guard-repeated-reads-and-searches) per identity, 512 retry markers. |
| `status_minutes`, `latency_samples` | 60 one-minute bins and 256 successful requests for p95. |
| `fastest_samples`, `fastest_refresh` | `8` successful generations per member for warm-up and the rolling mean; refresh after `5m` without a result. Independent of the status window. |
| `console_bytes`, `console_key_bytes` | 16 MiB for chat/profile input, 4096 bytes for key changes. |
| `profile_interval` | 1s between file checks by `serve`. |
| `refresh_interval`, `refresh_timeout`, `scroll_margin` | 3s between dashboard polls, 5s for subsequent fetches, 75 pixels for chat auto-scroll. |
| `help_width`, `profile_indent` | 80 columns when terminal sizing is unavailable, 2 spaces when setup writes JSON/YAML. |
| `ollama_port`, `ollama_binary` | Loopback port 11434; optional absolute executable path instead of portable installation/PATH detection. Set the managed model URLs to the matching port. |
| `ollama_startup`, `ollama_interval`, `ollama_timeout` | 30s startup window, 200ms polling interval, 1s probe timeout. |

`api_keys.default_duration` sets the [new listener key lifetime](security.md#manage-keys-and-unlock-slots)
(`30d`). `admin.workflow_directory` pins an absolute project directory for the
[Local commands view](workflows.md#management-console) when the console is running.
It defaults to empty (disabled), independently of `runtime.workflow_directory`.
The [inference workflow library](workflows.md#inference-workflow-administration)
is available to administrators without either directory.
`admin.workflow_approval_timeout` sets the console's single-use workflow
approval lifetime (`5m`). Changes to `admin` require a fresh `serve` process.

On Windows, `api_keys.retry_window` (2s), `first_delay` (10ms) and `max_delay`
(160ms) control retries for sharing failures during atomic replacement. These
are profile options, not changes to the vault. Version 1 remains read-only.

## Console listener preferences

These `admin` settings apply to authenticated console inference requests,
including live CLI runs. Changes require a fresh `serve` process.

| Setting | Default | Effect |
| --- | --- | --- |
| `allow_listener_selection` | `true` | Administrators may select an active listener key by user and name. Set `false` to require manual tokens and ignore saved selections. |
| `remember_listener` | `true` | Save the user and key name when selected or when a manual token authenticates. Set `false` to keep the picker without reading or writing preferences. |
| `console_settings_file` | `<profile>.console.json` | Optional absolute `.json` path. Use a different file for each profile, separate from credentials. |

The default settings file is shared by administrators of that profile. Version
1 stores only `version` and `last_listener` (`username`, `name`). It contains
no token, digest, key ID, or conversation. Restrict access to the file and
its directory. An unreadable, malformed or unsupported version is ignored
and left untouched; a save warning does not cancel an inference request.
Disabling persistence does not delete an existing file.

## Migrating older profiles

`serve` and `cli` read the old `endpoints` and
`escalation` format without rewriting the file. Run `setup` with the desired
`--config` path to save the new format. Workload tags become memberships;
`exceptional: true` moves that worker into `exceptional`, not ordinary
`complex`. Existing timers, schedules, enablement and priorities are retained.
Do not mix the two formats in one file. Review pending changes in `serve` after editing.

## Custom workload example

This complete local example adds a `coding` label. Its `fast-code` pool is
preferred for coding; `standard` can take the same label if `fast-code` is full.
The second local server is illustrative, not installed by setup.

```json
{
  "listen": "127.0.0.1:8080",
  "allow_remote": false,
  "classification": {
    "retry_pool": "standard",
    "labels": {
      "coding": {
        "description": "Implement a feature or write tests in an existing project",
        "examples": ["Add pagination to the results table."]
      }
    }
  },
  "models": [
    {
      "name": "classifier",
      "base_url": "http://127.0.0.1:11434/v1",
      "model": "qwen2.5:0.5b",
      "capacity": 1,
      "apis": ["chat/completions"]
    },
    {
      "name": "local",
      "base_url": "http://127.0.0.1:11434/v1",
      "model": "qwen2.5:3b",
      "priority": 10,
      "capacity": 1,
      "apis": ["chat/completions", "responses"]
    },
    {
      "name": "local-large",
      "base_url": "http://127.0.0.1:8001/v1",
      "model": "your-local-model",
      "capacity": 2,
      "reasoning_efforts": ["low", "high"],
      "apis": ["chat/completions", "responses"]
    }
  ],
  "pools": [
    {"name": "classification", "members": [{"model": "classifier"}]},
    {"name": "simple", "members": [{"model": "local"}]},
    {
      "name": "standard",
      "classifications": ["standard", "coding"],
      "priority": 20,
      "defaults": {"priority": 30},
      "members": [{"model": "local"}, {"model": "local-large"}]
    },
    {
      "name": "fast-code",
      "classifications": ["coding"],
      "priority": 5,
      "capacity": 1,
      "members": [{"model": "local-large", "reasoning_effort": "low"}]
    },
    {
      "name": "complex",
      "members": [{"model": "local", "priority": 50}, {"model": "local-large", "reasoning_effort": "high"}]
    },
    {
      "name": "exceptional",
      "classifications": ["complex"],
      "defaults": {"cooldown": "15m"}
    }
  ]
}
```

## Sizes and times

Plain integer sizes still work. For strings, the space before a unit is
optional. Quote strings in JSON. `setup` saves sizes as integers and durations
in Go notation, so equivalent settings have the same gateway fingerprint.

| Setting | Accepted examples |
|---|---|
| `planner_cache.quota_bytes`, `max_response_bytes` | `64k` = `64KB` = `64KiB` = 65536, `256M` = `256MB` = `256 MiB` |
| `context_tokens`, `max_input_tokens`, `max_output_tokens`, `max_tokens`, `npu --tokens` | `272k` = 272000, `16Ki` = 16384 |
| `sample_runes`, `min_runes` | `2k` = 2000, `1Ki` = 1024 |
| `idle_ttl`, `timeout`, `retry_window`, `cooldown`, `keys create --duration` | `250ms`, `30 SEC`, `15 minutes`, `1h30m`, `1 hr 30 min`, `2d`, `1 week` |

Size prefixes are case-insensitive. **Byte fields always use powers of 1024.**
For example, `1M`, `1MB`, `1mb` and `1MiB` all mean 1,048,576 bytes.
For exactly 1,000,000 bytes, write `1000000`.

For token and rune counts, `k`, `M`, `G`, `T`, `P`, `E` scale by 1000 and
`Ki`, `Mi`, `Gi`, `Ti`, `Pi`, `Ei` scale by 1024.
Fractional sizes must resolve to a whole byte, token or rune.

Durations accept [Go notation](https://pkg.go.dev/time#ParseDuration) and
case-insensitive names from nanoseconds through weeks. `m` means minutes,
`ms` milliseconds. Days and weeks must be whole numbers and represent fixed
24-hour and 168-hour intervals. Existing per-field limits still apply. Schedule
windows remain clock times. Only key lifetimes accept `forever`.

## Pools and overrides

| Goal | Setting |
| --- | --- |
| Prefer local models before LAN or paid workers | Put each tier in a separate pool. Lower pool `priority` wins. |
| Prefer a worker within a pool | `strategy: priority` (default). [Key affinity](routing.md#classifier-input) can take precedence over member priority. |
| Rank workers by task category, difficulty or delegated role | [Task categories](routing.md#task-categories) and `rules.route` with `prefer`. |
| Distribute fresh requests evenly | `strategy: round-robin` rotates through eligible members. |
| Prefer lower observed latency | `strategy: fastest` learns separately in each ordinary pool. |
| Limit simultaneous work | Set `capacity` on the registration, pool or member. |
| Limit work over time | Set [cooldown and request count](#cooldowns-and-schedules). |

### Selection order

1. The local classifier samples [conversation history or new additions](routing.md#classifier-input).
   Its label is an estimate, not a security decision. Invalid decisions return
   502 without answer generation. Reasoning effort alone cannot promote a task.
2. Matching ordinary pools are tried by ascending pool `priority` (default 0),
   then declaration order. The first pool with a compatible available member
   wins. The gateway does not replay an upstream failure in another pool.
3. Within an ordinary pool, try the matching `rules.route` preference list
  first, skipping unavailable or incompatible members. Without a match,
  `strategy: priority` applies [key affinity](routing.md#classifier-input)
    first, then lower member priorities, locality, lower shared utilization and
    rotation. `round-robin` and `fastest` take precedence over cached prefixes.
    API, vision, reasoning, schedules and available capacity are checked first.
    Pinned tool continuations do not advance the fresh-assignment cursor.

### Fastest responder

Set `strategy: fastest` on an ordinary pool such as
`standard` or `complex`. Fresh assignments rotate in member order, just like
`round-robin`, until every eligible, available, healthy member has a full
window of `runtime.fastest_samples` successful generations. A member with
stale timings or a newly eligible member without enough samples brings back
rotation. The gateway sends each request once, with no races or probes.
After warm-up, the lowest mean elapsed time wins; equal times use the usual
priority, locality and utilization tie-breaks. A slower member can still take
work when the winner is busy. Keep public providers in a separate, lower-ranked
pool if they should only take overflow: a remote member of a `fastest` pool
can receive both warm-up and regular assignments.

Each member keeps its own rolling mean of the last `runtime.fastest_samples`
successful generations (default `8`). Direct answers, delegated components
and their continuations count. The measurement runs from upstream dispatch
through the complete reply, including stream delivery, not time to first token
or tokens per second. Classification, queueing and client tool execution do
not count. Short replies can be faster than long ones. `standard` and `complex`
learn independently even when they share a model. The status page's lifetime
model mean combines calls across pools, including failures, so it can differ.

Failed or incomplete generations don't contribute a duration. A failed member
ranks behind healthy alternatives until it succeeds or its observation expires.
Client cancellations are ignored. After `runtime.fastest_refresh` without a
result (default `5m`), the next eligible assignment refreshes that member with
a new window. Both runtime settings must be positive; omitted or zero values
use the defaults. Compatible in-process reloads keep the history; a different
upstream, changed sample window or process restart starts fresh.

### Settings precedence

From lowest to highest: `pool.defaults`, model templates
(parent first), the registered model, then that pool's member. A cooldown
and its request count form one limit. Other fields resolve separately. An explicit
priority of 0 wins over an inherited value. In the example `local` uses 10
instead of 30 in `standard`, but 50 in `complex`. The member's `model` field
is always a reference, never a replacement upstream ID.

- Overridable settings: `priority`, `reasoning_effort`, `context_tokens`,
  `max_input_tokens`, `max_output_tokens`, `cooldown`, `cooldown_requests`, `schedule`, and
  specialist `specialties`.
  Lists and schedules replace their inherited values. Model token ceilings
  cannot be raised by a member. URL, key environment variable, remote status,
  APIs, vision, Chat tool compatibility and supported or fixed effort levels
  belong to the model.
- Model `capacity` is the shared ceiling across **all** memberships and APIs.
  A pool's optional `capacity` caps its total reservations; a member's optional
  `capacity` caps only that model in the pool. Use a positive integer or
  `capacity: unlimited` (`"capacity": "unlimited"` in JSON). `unlimited`
  removes only that level's ceiling. For example, an unlimited model in a
  pool with `capacity: 4` can still take at most four slots in that pool.
  Schedules and cooldowns still apply. A slot stays occupied until the stream
  ends. Other clients of the upstream server are not measured.
- `disabled: true` on a pool, model or member excludes that association. With
  `allow_remote: false`, no remote model is used. For overflow-only routing,
  put remote workers in separate pools with higher numeric pool priorities.
  Member priority alone cannot override key affinity in the same pool.
  A remote worker can receive **the complete conversation
  and tools**, not just the classifier sample.

`setup --model JSON` and `setup --pool JSON` add or replace complete named
objects, not partial patches. `--remove NAME` removes a model and all of its
memberships. `--remove-pool NAME` removes a pool without deleting models
(built-ins reset to empty membership). These flags are repeatable.
`--classification JSON` replaces the classification policy. The legacy
`--endpoint` and `--escalation` flags remain available.

Use `setup --explicit-defaults` to keep model, pool and member defaults
visible on subsequent saves of this profile. Templated registrations retain
only their references and overrides so future template edits still apply.
With the default classifier it
also writes the prompt, label descriptions and examples. A `null` override
inherits its setting. A zero pool capacity means no additional cap; zero
member capacity or token limits and an empty effort string mean no override.
`setup --explicit-defaults=false` resumes compact saves without deleting the
classifier settings you have edited.

## Model templates

Define `model_templates` once in a YAML or JSON profile. Both models and
templates can include one template or an ordered list. The following
fragment registers the same provider model twice: an unrestricted planner
and a weekday specialist with its own cooldown. These remote registrations
still require `allow_remote: true`, explicit pool membership and the named
environment variable. A planner pool also requires listener API keys.

```yaml
model_templates:
  openai:
    base_url: https://api.openai.com/v1
    key_env: LLMGW_ASTRA_API_KEY
    remote: true
    capacity: 1
    apis: [chat/completions, responses]
    planning_api: responses
    reasoning_efforts: [low, high, xhigh]
    context_tokens: 272k
    max_output_tokens: 16000
  business-hours:
    cooldown: 15m
    schedule:
      days: [mon, tue, wed, thu, fri]
      hours: ["09:00-17:00"]
  openai-business:
    template: [openai, business-hours]
    token_counter: o200k_base
models:
  - name: astra
    template: openai
    model: gpt-6.3-astra
    reasoning_effort: xhigh
  - name: astra-exceptional
    template: openai-business
    model: gpt-6.3-astra
    reasoning_effort: xhigh
```

Use `astra` in `planner` and `astra-exceptional` in `exceptional`. Both
registrations inherit both APIs. The exceptional pool limits direct routing
to Chat; `planning_api` separately selects the upstream API for planned
turns. Each registration owns its own
capacity and timer even when the upstream model ID is identical. A template
itself is never a worker and cannot be a pool member.

- `template: openai` includes one template. `template: [openai, business-hours]`
  merges fully resolved templates from left to right. Later entries override
  earlier ones, then fields on the including template or model win.
- Template names follow the same syntax as pool names. Declaration order does
  not matter. Templates can share ancestors. Unknown references, empty lists,
  unknown fields and direct or indirect cycles fail validation, even in unused
  templates. Set `name` and `model` on registrations, not templates.
- Omit a field to inherit it. An explicit value replaces the whole field,
  including lists, schedules and `false` booleans. `null` clears a template
  value before ordinary pool defaults apply. The resulting model must pass
  the normal validation rules.
- `setup --model-templates JSON` replaces the complete map. Use it alongside
  `--model JSON` to create or replace registrations in the same update.
  For example, with the templates above, `--model` accepts
  `{"name":"luna","template":"openai-business","model":"gpt-6-luna","reasoning_efforts":["none","low"]}`.
  Replacing the map with `{}` requires removing or replacing its references.

## Cooldowns and schedules

Pool `defaults`, models and individual members accept `cooldown`,
`cooldown_requests` and `schedule`.
Ordinary workers and classifiers have no time restrictions by default.

For up to three upstream requests in **any rolling 15 minutes**, add these
fields to a model or model template:

```yaml
cooldown: 15m
cooldown_requests: 3
```

Requests can use the allowance back-to-back, subject to capacity. Sends at
09:00, 09:04 and 09:10 free one request each at 09:15, 09:19 and 09:25.
There is no reset on the quarter hour. Omitting `cooldown_requests` keeps
the existing limit of **one** per period. The count must be a positive
integer on the same model, pool defaults or member as the cooldown. The
exceptional pool's built-in `15m` period also qualifies.

| Where the limit is set | What spends the allowance | Shared across |
| --- | --- | --- |
| Pool `defaults` | New reservations | Members that inherit this pool limit |
| Model or resolved model template | Each upstream send, including retries and continuations. The first send uses the reserved allowance. | Pools using this registration's limit |
| Pool member | New reservations | Only this membership |

These limits do not stack. A member cooldown replaces a model cooldown;
a model cooldown replaces a pool default. **Omitting the count on a new
cooldown means one**, even when the lower-precedence limit allowed more.
Keep a model-level limit free of member overrides to enforce it on every send.

### Schedule examples

For example, this `defaults` value allows one reservation every 15 minutes
during two weekday windows:

```json
{
  "cooldown": "15m",
  "schedule": {
    "timezone": "America/New_York",
    "days": ["mon", "tue", "wed", "thu", "fri"],
    "hours": ["08:00-12:00", "13:00-18:00"]
  }
}
```

To give one specialist its own timer and a Friday night shift, add these
fields to its model or member object:

```json
{
  "cooldown": "1h30m",
  "schedule": {
    "timezone": "America/New_York",
    "days": ["fri"],
    "hours": ["22:00-02:00"]
  }
}
```

- `cooldown` defaults to `15m` in the exceptional pool and is optional elsewhere.
  Use a positive [duration](#sizes-and-times) such as `30s`, `1.5m`,
  `1h30m` or `2 days`.
- Pool and member limits count new reservations. A **model-level** limit
  reserves one request before token counting and starts its period at the
  first upstream send, without counting that send twice. Retries and pinned
  tool continuations each need another allowance. Each send rechecks the
  schedule. A continuation cannot switch models to bypass the limit.
- Once a slot is reserved, a failed preflight or failed send does not refund
  the allowance. Compatible profile reloads retain the rolling history. Restarting
  clears cooldowns and task fingerprints.
- When a model cooldown applies and `context_tokens` is set, configure a local
  `token_counter` such as `o200k_base` or `cl100k_base`. Provider counting
  would consume the request allowance before generation, so the gateway
  rejects that combination. Without `context_tokens` there is no count call.
- **An overriding schedule replaces the entire inherited schedule**, including its
  time zone. This does not change which timer applies. No effective schedule
  means 24/7. Times default to the gateway machine's local time; set `timezone`
  to `UTC` or an IANA name for a specific zone and its daylight saving rules.
- Specify `days`, `hours`, or both. Omitted days mean every day; omitted
  hours mean all day. Use full English weekday names or three-letter forms,
  case-insensitive. Each `HH:MM-HH:MM` window includes its start and excludes
  its end. `24:00` is valid only as an end. Overnight windows belong to the
  starting day: Friday `22:00-02:00` ends Saturday at 02:00.
- New reservations skip closed or cooling workers before ranking candidates.
  Existing streams continue. A closed schedule or spent request allowance
  alone does not trigger paid overflow. [Provider quota exhaustion](routing.md#provider-quota-failover)
  is a separate overflow condition. A separate promotion
  can still select an open specialist. A temporarily unavailable pool returns
  `gateway_busy`. Approve the reload after editing schedules; time boundaries need no reload.

## Pool reasoning levels

Use `reasoning_effort_map` on an answering pool to translate the client's
level before matching workers. For example, these pools send `low` only to
complex tasks when the client requests `low`:

```yaml
pools:
  - name: simple
    reasoning_effort_map: {none: none, low: none, medium: none, high: low, xhigh: medium}
    members: [{model: local}]
  - name: standard
    reasoning_effort_map: {none: none, low: none, medium: low, high: medium, xhigh: high}
    members: [{model: local}]
  - name: complex
    reasoning_effort_map: {none: none, low: low, medium: medium, high: high, xhigh: xhigh}
    members: [{model: local}]
```

Each pool looks up the original Chat `reasoning_effort` or Responses
`reasoning.effort` once. For compatibility, `/v1/responses` also accepts
top-level `reasoning_effort`. The gateway moves it into `reasoning.effort`
before routing and token counting, preserving options such as `reasoning.summary`.
If both fields have non-null values, they must agree or the gateway returns HTTP 400.

Unmapped inputs pass through. Use `default` as an input key for omitted or
null effort; otherwise existing worker defaults apply.
The accepted levels are `none`, `off`, `minimal`, `low`, `medium`, `high`,
`xhigh`, and `max`. Use the exact output names the provider accepts and
advertise them in the model's `reasoning_efforts`. For example, a provider
that accepts `none` but not `off` can use `"off": none`. A worker that cannot
honor the mapped level is skipped, not silently downgraded.

Route logs show the effective level. Routing rules still see the client's
original effort. An exceptional pool can set its own map. Classification,
including retries on an answering pool, uses its own controls.

## Optional worker controls

### Capabilities and tool compatibility

- `disabled: true` excludes a worker even when `allow_remote` is true.
- `vision: true` allows Chat `image_url` and Responses `input_image` parts.
  Image history counts even when the latest user message is text only.
  The classifier receives text only, not the image data.
- `reasoning_efforts: ["low", "high", "xhigh"]` lists selectable levels. The
  gateway forwards the effective level after pool mapping. An optional `reasoning_effort`
  supplies a default when the client omits it. Without the list, that setting
  pins the worker to a single level and sends it upstream.
- `disable_chat_tools: true` on a model or template skips that worker before
  reservation for Chat requests with tools, legacy functions or tool-call
  history. Plain Chat and Responses stay eligible. `planning_api: responses`
  lets planners and components use tools on that worker, but does not convert
  direct Chat requests. The default is `false`. Do not combine this restriction
  with `chat_tool_reasoning_effort`.
- `chat_tool_reasoning_effort: none` on a model or template handles providers
  that reject reasoning with Chat Completions function tools. After normal
  pool selection, this overrides the outgoing effort only for Chat requests
  offering a function tool or a nonempty legacy `functions` list. It does not
  change the tools, retry the request, or affect tool-free Chat or Responses
  (including `planning_api: responses`). If `reasoning_efforts` is set, include
  the override in that list. Omit the setting to keep normal effort mapping.
- `fixed_reasoning_effort: "high"` declares an intrinsic level for a worker
  that **does not accept** an effort parameter. It matches `high` or an
  unspecified effort, and llmgw removes the effort before forwarding. Do not
  combine it with the other reasoning settings. A worker with no reasoning
  settings only accepts requests without an explicit effort. Existing profiles
  must declare these capabilities before using the corresponding controls.

### Token budgets

Start with the context size actually loaded by the upstream, not the model's
advertised maximum. For a 131,072-token worker, this fragment reserves room
for 16,000 output tokens at the input ceiling:

```yaml
context_tokens: 131072
max_input_tokens: 115072
max_output_tokens: 16000
token_counter: cl100k_base
```

The effective output limit is the smallest of the client's limit, the
model's output ceiling and the remaining context. An input limit is a
separate check. Leave room for [client-side estimation differences](clients.md#vs-code).

- `max_output_tokens` sets a default and ceiling for each completion, including
  reasoning. Smaller client limits win. Chat uses `max_completion_tokens` and
  also accepts a legacy `max_tokens` limit instead.
- `max_input_tokens` optionally limits input independently of the total context.
  It requires `context_tokens` and cannot exceed it. The input count including
  any Chat formatting reserve may equal the cap. Larger requests follow the
  same compaction and routing rules as a full context. For example, `context_tokens: 1.05M`,
  `max_input_tokens: 272k` and `max_output_tokens: 128k` allow the full 128,000
  output tokens at the input ceiling. Omit the input cap for no separate limit.
  Local counters enforce the estimate including its safety margin, not the
  provider's billed count. They cannot guarantee a particular pricing tier.
- `context_tokens` requires a positive output cap below the context budget.
  After reserving a worker, llmgw limits output to the remaining space.
  If there is no room or the input cap is exceeded, llmgw first tries
  [automatic compaction](planning.md#context-compaction) on that worker.
  `planner.compaction.strategy` defaults to `excerpts`, which shortens
  eligible tool results and assistant text. The [whole-turn strategies](planning.md#input-strategies)
  `compact_middle` and `rolling_window` can remove older user messages.
  Both retain at least `keep_last_turns` recent turns; `compact_middle` also
  protects `keep_first_turns` opening turns. Both counts default to 1.
  [Adaptive compaction](planning.md#adaptive-compaction) adds configurable
  `compress`, `micro`, `checkpoint` and `ranked` stages. Only `ranked` can
  remove user messages in this strategy. Set `adaptive.trigger_percent`
  below 100 to try an earlier reduction toward `adaptive.target_percent`.
  Each smaller copy must pass a fresh count. By default a provider counter
  can see the original request plus up to three recounts per worker (five
  for `adaptive` when `input_recounts` is omitted). Set
  `planner.compaction.input_recounts: 1` to allow only one attempt.
  Set `planner.compaction.on_input_overflow`
  to `false` to keep full history on every attempt.

  With `excerpts` and a local tokenizer, `planner.compaction.local_omission_fallback` allows
  up to three more local recounts before escalation, ending with omission
  markers for long eligible text if necessary. It defaults to `true` unless
  `input_recounts` or `input_min_excerpt_runes` is explicitly configured.
  Set it to `false` to require the ordinary excerpt minimum. These passes
  never contact a provider or change the token ceiling or estimate margin.

  `planner.compaction.specialist_escalation.enabled: true` authorizes potentially
  billable [specialist edits](planning.md#specialist-summaries) to an encrypted
  temporary context file after local compaction fails. It is off by default.
  Within `specialist_escalation`, `pools` defaults to `[exceptional]` and
  sets the complete destination order. `allowed_source_pools` and
  `denied_source_pools` filter requesting pools. `allowed_destination_pools`
  and `denied_destination_pools` filter receiving pools. An empty allowlist
  blocks all; `null` leaves the filter unset. `local_only` excludes remote
  editors. `max_edits` (16) limits replacements across the session.
  `max_edits_per_round` limits replacements in one reply and defaults to
  `max_edits`. `max_edit_rounds` (4) limits calls, including read-only rounds.
  Override `summary_prompt`, `omission` and `overflow_message`
  directly under `compaction`; `edit_protocol`, `summary_label` and
  `summary_marker` belong under `specialist_escalation`.
  Older profiles with flat `escalate`,
  `max_edits` and `max_edit_rounds` still load, but cannot mix those keys
  with the nested block. Saving a profile writes the nested form.
  A finished copy adds a recount on the original worker before any switch,
  even with `retry_context: false`.

  If the request still cannot fit, `runtime.retry_context` lets llmgw release
  the slot and try the **original history** on another eligible worker for
  the same workload, using its own counter, reserves, effort mapping and limits.
  Logs identify the switch with `context_retry`. A rejected registration is
  skipped for the rest of that turn. There is no reclassification or watchdog retry.
  Without `context_tokens` a worker remains eligible, but its context cannot
  be verified in advance. Its output cap still applies.

  Ordinary work follows the configured pool order and selection strategies.
  A context rejection never promotes the original generation to the exceptional pool.
  Planner and exceptional turns stay in their respective pools. A resumed
  component can move if its updated history no longer fits; provider-specific
  replay stays with the original model. Watchdog retries stay restricted to
  monitored members of the same pool.

  If switching is disabled or no eligible alternative remains, including when
  other models are off schedule or cooling down, the last check returns HTTP 413
  with `context_length_exceeded`. Compact the conversation or send less input.
  Occupied alternatives use the normal queue and can return `gateway_busy`.
  This only retries a failed context preflight, not an oversized HTTP request,
  a failed token counter, or an error after generation has started.

### Choosing a token counter

- `token_counter: provider` (default) requires `POST /v1/responses/input_tokens`,
  even for a Chat-only model. It sends the full input to that worker for
  counting. A failed or invalid count returns 502 without generation. An
  HTTP 200 error envelope is **not** a count. The gateway never silently
  switches a provider-counted model to an estimate.
  Responses counts inline input, instructions, tools and formatting directly.
  Chat maps text, images, function definitions, calls and results to equivalent
  Responses input with extra headroom. This is **not an exact Chat billing
  count**. See the [budget details](../examples/qwen4/README.md#astra-budget).
  Unsupported request fields on budgeted workers return 400.
- For a server without the counting endpoint, set `token_counter: cl100k_base`
  or `token_counter: o200k_base` on that model registration. Both use embedded
  vocabularies and skip the counter request. Use one of these local counters
  when a model-level cooldown and `context_tokens` are both configured.

  This is an **estimate**, not the provider's native tokenizer or chat template.
  It counts the serialized input including tool definitions, calls and results,
  substitutes an allowance per image instead of counting base64 text, rounds
  the safety margin up, then adds the usual Chat reserves. Inline files, audio
  and stored item references aren't supported. A near-limit prompt can still
  be rejected early or exceed the provider's actual context. Tune the two
  `runtime.estimate_*` settings above if needed. These settings never change
  provider-counted models or increase a client or model output limit.
