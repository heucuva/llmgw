# WinNPU on Windows

[Home](../README.md) | [Build](#build-the-xdna1-runtime) | [Managed classifier](#managed-classifier) | [Standalone adapter](#standalone-prompts-and-http) | [Settings](#native-runtime-settings)

The [default setup](../README.md#quickstart) does not require an NPU. Use a
managed classifier to move classification off your answering model's device,
or run the standalone adapter to test a native backend independently. Native
runtimes, drivers and model weights are **not** part of the gateway archive.

llmgw launches and supervises the native inference executable directly. The
Go application builds with `CGO_ENABLED=0` and needs no Python interpreter.
Keep the WinNPU executable, its matching DLLs and runtime files together, and
install the driver for the selected device. A server DLL alone is not enough.

## Build the XDNA1 runtime

For AMD XDNA1, the [native build recipe](../build/CMakeLists.txt) needs
CMake 3.24 or later and Visual Studio 2022's Desktop development with C++
workload. From the source or extracted release root, build both launchers
and the Phoenix plugin:

```powershell
cmake -S .\build -B .\build\out -G 'Visual Studio 17 2022' -A x64
cmake --build .\build\out --config Release --target llama-cli llama-server --parallel
$env:LLMGW_NPU_BIN = (Resolve-Path '.\build\out\bin\Release').Path
```

The first configure downloads pinned llama.cpp, Phoenix and XRT SDK archives
and verifies their SHA-256 hashes. No separate WinNPU checkout is required.
Git ignores `build/out` at the repository root. After cloning, rerun the build
commands; in a new terminal, only the environment variable needs to be set.

| Backend | Required native runtime |
| --- | --- |
| `xdna1` | Phoenix llama.cpp, `ggml-phoenix.dll` and `programs`. Requires completed NPU dispatches. |
| `xdna2` | ArtLite `artlite-cli.exe` or `artlite-server.exe`. |
| `intel` | OpenVINO llama.cpp. Startup requires the NPU to be selected. |
| `snapdragon` | Qualcomm llama.cpp with `HTP0` support. |

The llama.cpp backends use `llama-cli.exe` for one-shot prompts and
`llama-server.exe` for managed classification or HTTP serving. Use a local
GGUF file or an existing Ollama `name:tag` in `OLLAMA_MODELS` (by default
`%USERPROFILE%\.ollama\models`). NPU models are never downloaded by LLMGW.
An explicit absolute binary directory takes precedence over `LLMGW_NPU_BIN`,
then `PATH`.

## Managed classifier

For a profile with one classifier, select the backend for just this run.
These commands do not write the profile. Set `$pool` and `$bin` in each
terminal, then run `serve` in one and `cli` in the other. Replace the example
profile path with your own; the default Windows profile is shown here:

```powershell
$pool = Join-Path $env:APPDATA 'llmgw\config.yaml'
$bin = (Resolve-Path '.\build\out\bin\Release').Path
.\llmgw.exe --config $pool serve --request-usage --classifier-npu xdna1 --npu-bin $bin
.\llmgw.exe --config $pool cli --classifier-npu xdna1 --npu-bin $bin
```

`serve` and the in-memory gateway both start configured NPU workers. Each
enabled managed classifier uses a private, authenticated loopback port. It
does not need a separate adapter on port 11435. An attached CLI reuses the
gateway's workers and leaves them running on exit. Closing an in-memory
session stops its workers, leaving independent servers alone. On Windows, each
native server starts in a private kill-on-close job, so even a forced exit
of the owner stops the server. This also applies to `npu --serve`.

To opt in persistently, replace `base_url` and `key_env` on a classifier
model with `npu`. Keep its existing classification pool membership. For
multiple classifiers, choose this setting separately on each managed model:

```yaml
models:
  - name: classifier
    model: qwen2.5:0.5b
    npu:
      backend: xdna1
    capacity: 3
    apis: [chat/completions]
```

Omit `npu.bin_dir` to use `LLMGW_NPU_BIN` or `PATH` across machines, or set
it to an absolute runtime directory in a local profile. Managed models must
be local and dedicated to classification. The pool uses text-only Chat
requests even when the model inherits other capabilities from a template.
With `npu` set, start `serve` or `cli`
normally; neither `--classifier-npu` nor `--npu-bin` is required.
Gateway capacity controls admission, not the number of native inference slots.
Profiles that only specify URLs continue to use those URLs by default.

## Standalone prompts and HTTP

```powershell
.\llmgw.exe npu xdna1 qwen2.5:0.5b 'What is 4 + 5?' -n 16
.\llmgw.exe npu xdna1 qwen2.5:0.5b --serve=11436 --bin-dir $env:LLMGW_NPU_BIN
```

Standalone `npu` does not require a gateway profile. Pass `-c PATH` or
`--config PATH` to use its `runtime.npu_tokens`, `runtime.npu_port` and
HTTP settings. `--runtime JSON` overrides individual runtime fields. Explicit
`--tokens` and `--serve=PORT` take precedence over both.

By default `--serve` alone binds `127.0.0.1:11435`. Use another port when an existing
WinNPU adapter is running. `-n` / `--tokens` defaults to 128 for prompts and
Ollama generation. The adapter serves `/v1/models`, `/v1/chat/completions`
and `/chat/completions`, plus Ollama `/api/version`, `/api/tags`, `/api/ps`,
`/api/show`, `/api/chat` and `/api/generate`. Ollama supports text, streaming,
raw generation, JSON and JSON Schema. The default request and buffered Ollama
reply sizes are 8 MiB and 16 MiB. A GGUF file uses `<filename-stem>:latest`.

### XDNA1 recovery and testing

In both server modes, an XDNA1 structured-output HTTP 500 with the specific
empty-grammar-stack error triggers an uncached score check. Only five explicit
null top log probabilities permit replacement. A fresh worker must complete
NPU dispatches and return five finite scores before the old worker stops.
This briefly requires room for two workers. Replacement attempts are limited
to one per minute by default; the request is replayed at most once, before output starts.
Inconclusive probes and failed replacements preserve the original error.
For a watched gateway classifier, the same grammar-stack signature inside
an HTTP 200 stream triggers the same guarded score check before the next
NPU attempt. The watchdog owns that retry; the check adds no extra replay.
Other generation errors do not trigger a native worker replacement.

To run the opt-in physical XDNA1 tests, set `LLMGW_TEST_XDNA1_BIN` to the
native directory and run `go test -p 1 ./... -run 'Hardware' -count=1` with
`qwen2.5:0.5b` cached. Other backend process tests use executable stand-ins.

## Native runtime settings

Set these fields on each classifier's `npu` object, or pass the same object
to standalone `npu --settings JSON`. The positional backend and an explicit
`--bin-dir` take precedence. `npu --runtime JSON` sets standalone HTTP
`header_timeout`, `header_bytes`, `read_timeout` and `idle_timeout`.

```yaml
npu:
  backend: xdna1
  context_tokens: 4Ki
  parallel: 1
  startup_timeout: 5m
  probe_interval: 250ms
```

- `context_tokens` defaults to 2048 (Intel: 512), `parallel` to 1 and
  `warmup` to false. These llama options do not apply to XDNA2/artlite.
  Native slots do not increase pool or registration capacity.
- `startup_timeout` (10m), `probe_interval` (200ms) and `idle_timeout` (1m)
  control startup polling and idle private connections. XDNA1 verification
  uses `dispatch_prompt` and `dispatch_tokens` (3). Recovery uses `score_prompt`,
  `score_count` (5), `probe_timeout` (10s), `replacement_timeout` (20s) and
  `recovery_interval` (1m). Set `disable_recovery: true` to prevent replacement.
- `request_bytes` (8 MiB), `reply_bytes` (16 MiB), `probe_bytes` and
  `event_bytes` (1 MiB each) size the adapter, probes and stream reader.
