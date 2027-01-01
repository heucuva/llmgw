# llmgw

**One OpenAI-compatible endpoint for a pool of language models.** Point your
editor, application or terminal at `llmgw`. A local classifier estimates the
workload, then the gateway picks an available worker that supports the request.
You can change models and routing rules without reconfiguring every client.

[Download a release](https://github.com/heucuva/llmgw/releases) | [Quickstart](#quickstart) | [Connect a client](#connect-a-client) | [Guides](#guides)

The default profile uses **local Ollama models only**. You can add LAN or
paid providers, set per-model limits, or enable a planner that delegates work
to smaller models. Your client stays in charge of tool execution and approvals.

## Quickstart

### 1. Install

Download the [release archive](https://github.com/heucuva/llmgw/releases)
for your system and `checksums.txt`. Choose `amd64` for Intel or AMD x64,
or `arm64` for Apple silicon and other 64-bit Arm systems. To [build from
source](docs/build.md), use the source checkout instead.

| System | Archive | Verify the download |
| --- | --- | --- |
| Windows | `windows` ZIP | `Get-FileHash .\archive.zip -Algorithm SHA256` |
| Linux | `linux` tar.gz | `sha256sum archive.tar.gz` |
| macOS | `darwin` tar.gz | `shasum -a 256 archive.tar.gz` |

Substitute the actual archive filename. Compare the SHA-256 digest with the
matching line in `checksums.txt` before extracting. Run the remaining
commands from the extracted directory.

Install [Ollama](https://ollama.com/download) on your `PATH` for the default
profile. Use Ollama 0.13.3 or newer for the Responses API. On Windows x64,
you can use the included portable installer instead:

```powershell
.\install-ollama.ps1  # Add -ROCm for a supported AMD GPU
```

### 2. Start the gateway

Run `llmgw setup` for [guided setup](docs/configuration.md#guided-setup).
Choose quick or full setup, import a model catalog if you have one, then
review the proposed workflow pools. After **Yes**, choose the save format.
New profiles default to YAML. Existing profiles keep their format by default
and also offer repair, edit and start anew. For a standalone browser wizard, run `llmgw setup --web`.
It opens your default browser and prints a private link as a fallback.

For a scripted local installation, `setup --pull` creates a profile and downloads
`qwen2.5:0.5b` for classification and `qwen2.5:3b` for answers (about 2.3 GB
total). Use `setup --non-interactive` for defaults without downloading.
Use `-c PATH` on **every**
command to work with a [separate profile](docs/configuration.md#profile-files).

**Windows (PowerShell)**

```powershell
.\llmgw.exe setup --pull
.\llmgw.exe serve --web
```

**Linux and macOS**

```sh
./llmgw setup --pull
./llmgw serve --web
```

Leave `serve` running. It [reuses or starts local Ollama](docs/operations.md#local-ollama). Open
the console URL printed in the terminal and sign in with the temporary admin
key. Keep that key private. Omit `--web` to run only the inference API.

### 3. Verify a request

In a second terminal, run these commands. On Windows, use `.\llmgw.exe`
in place of `./llmgw`.

```sh
./llmgw cli --show-route 'Explain a TCP handshake in three sentences.'
./llmgw status
```

Look for the route to `local`, the answer, and a completed request in
`status`. Run `./llmgw cli` for an interactive conversation. Stop the server
with Ctrl+C. See [troubleshooting](docs/operations.md#troubleshooting) if a
command fails.

## Connect a client

| Setting | Default |
| --- | --- |
| OpenAI base URL | `http://127.0.0.1:8080/v1` |
| Model ID | `llmgw` |
| Streaming APIs | `POST /v1/chat/completions` and stateless `POST /v1/responses` |
| API key | None on a fresh profile. Use a listener key when `api_keys` is configured. |

The listener binds to loopback. Other local processes can use a keyless
listener. [Set up listener keys](docs/security.md#listener-api-keys) before
sharing the machine or enabling paid routes. **Never give a client the
console key or an upstream provider key.** Remote workers can receive the
entire conversation, including images and tool results.

## Guides

| I want to... | Start here |
| --- | --- |
| Use the CLI, HTTP API, VS Code or Copilot CLI | [Clients and API](docs/clients.md) |
| Choose workers, set token budgets or limit requests per period | [Configuration](docs/configuration.md) |
| Understand classification, queues, overflow and escalation | [Routing](docs/routing.md) |
| Protect the listener, sign in or manage credentials | [Security](docs/security.md) |
| Monitor requests, use the console or reload a profile | [Operations](docs/operations.md) |
| Route clients into a replaceable agent or a custom pipeline | [Listener workflows](docs/planning.md#listener-workflows) |
| Delegate tasks and resume work after tool calls | [Planning](docs/planning.md) |
| Chat or customize the built-in chat and agent workflows | [Inference workflows](docs/workflows.md#inference-workflow-administration) |
| Run multi-model reviews, verify edits or resume encrypted runs | [Local workflows](docs/workflows.md#local-workflows) |
| Detect repeated reads, stalled reasoning and looping answers | [Guardrails](docs/guardrails.md) |
| Set up a local Qwen4 pool with optional LAN and paid overflow | [Qwen4 walkthrough](examples/qwen4/README.md) |
| Run a classifier on supported NPU hardware | [WinNPU](docs/npu.md) |
| Build, test or package a release | [Development and releases](docs/build.md) |
