# llmgw

**One OpenAI-compatible endpoint for a pool of language models.** Point your
editor, application or terminal at `llmgw`. A local classifier estimates the
workload, then the gateway picks an available worker that supports the request.
You can change models and routing rules without reconfiguring every client.

[Download a release](https://github.com/heucuva/llmgw/releases) | [Quickstart](#quickstart) | [Connect a client](#connect-a-client) | [Guides](#guides)

The default profile uses **local Ollama models only**. You can add LAN or
paid providers, set per-model limits, or enable a planner that delegates work
to smaller models. Your client stays in charge of tool execution and approvals.
Guided setup includes [local Chat presets](docs/configuration.md#local-chat-presets)
for LM Studio, llama.cpp, vLLM and SGLang, and
[hosted Chat presets](docs/configuration.md#hosted-chat-presets) for Groq,
Together AI, Fireworks AI, DeepSeek, Mistral AI and legacy xAI Chat.
[OpenRouter](docs/configuration.md#pinned-openrouter-chat)
can be restricted to a single provider per registration.
For [Azure OpenAI v1](docs/configuration.md#azure-openai-v1), pin one deployment
and choose Chat, stateless Responses or both.
[Amazon Bedrock Converse](docs/configuration.md#amazon-bedrock-converse)
supports the same text APIs for Claude and Nova with an explicit source region.
[Google Vertex AI](docs/configuration.md#google-vertex-ai) uses an explicit
project, location and Gemini model with an operator-supplied access token.
Use [native Claude](docs/configuration.md#native-claude-workers) or
[Gemini Developer API](docs/configuration.md#native-gemini-workers) workers from
OpenAI clients, or enable the [Anthropic Messages listener](docs/clients.md#anthropic-messages-clients)
for compatible clients to reach local or remote models.
For vector search, configure [named embedding spaces](docs/configuration.md#embedding-spaces)
with explicit replicas and fixed dimensions at `POST /v1/embeddings`.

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
| OpenAI APIs | `POST /v1/chat/completions` and `POST /v1/responses`: stateless streaming or [explicit session text turns](docs/sessions.md#openai-session-turns) |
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
| Enable private durable conversations and encrypted backups | [Sessions and recovery](docs/sessions.md) |
| Resume a private conversation from the terminal | [Durable terminal sessions](docs/clients.md#durable-terminal-sessions) |
| Continue a private conversation in a browser | [Local WebChat](docs/clients.md#webchat) |
| Choose workers, set token budgets or limit requests per period | [Configuration](docs/configuration.md) |
| Understand classification, queues, overflow and escalation | [Routing](docs/routing.md) |
| Protect the listener, sign in or manage credentials | [Security](docs/security.md) |
| Check profile policy or inventory recovery files offline | [Policy checks](docs/operations.md#offline-policy-checks) and [recovery inventory](docs/operations.md#recovery-inventory) |
| Monitor requests, use the console or reload a profile | [Operations](docs/operations.md) |
| Route clients into a replaceable agent or a custom pipeline | [Listener workflows](docs/planning.md#listener-workflows) |
| Delegate tasks and resume work after tool calls | [Planning](docs/planning.md) |
| Chat or customize the built-in chat and agent workflows | [Inference workflows](docs/workflows.md#inference-workflow-administration) |
| Run multi-model reviews, verify edits or resume encrypted runs | [Local workflows](docs/workflows.md#local-workflows) |
| Detect repeated reads, stalled reasoning and looping answers | [Guardrails](docs/guardrails.md) |
| Set up a local Qwen4 pool with optional LAN and paid overflow | [Qwen4 walkthrough](examples/qwen4/README.md) |
| Run a classifier on supported NPU hardware | [WinNPU](docs/npu.md) |
| Build, test or package a release | [Development and releases](docs/build.md) |
