# Development and releases

[Home](../README.md) | [Build](#build-from-source) | [Checks](#run-the-checks) | [Release](#release-builds)

For a prebuilt executable, use the [installation guide](../README.md#1-install).
The steps below require a **source checkout**. Run commands from the directory
containing `go.mod`, not from `docs` or an extracted binary archive.

## Build from source

Install the Go toolchain specified in `go.mod`. The console assets are
already embedded. A normal build does not need Node.js, Python, a C compiler
or an NPU runtime.

```powershell
go build -mod=readonly -o llmgw.exe .
.\llmgw.exe --version
```

On Linux or macOS:

```sh
go build -mod=readonly -o llmgw .
./llmgw --version
```

For the default backend, [install Ollama and start the gateway](../README.md#quickstart).
The [WinNPU build](npu.md) is separate and optional.

## Run the checks

The standard suite uses local test servers and requires no model download
or provider credentials. Physical NPU tests are [opt-in](npu.md#xdna1-recovery-and-testing).

```sh
gofmt -l .
go mod tidy -diff
go mod verify
go vet -mod=readonly ./...
go build -mod=readonly ./...
go test -mod=readonly ./...
```

CI also runs `go test -mod=readonly -race ./...` on Linux. When changing
operational limits, provide a validated profile setting or caller control,
preserve existing defaults and test a nondefault value. Protocol requirements,
security checks and file formats are not tuning options.

### Rebuild console dependencies

For changes to bundled JavaScript dependencies, fonts or icons, use Node.js
24 as in CI. Run these commands from `internal/console`:

```sh
npm ci
npm run build
git status --short --untracked-files=all -- assets
```

Review and include regenerated assets with the change. CI checks for added,
modified and deleted assets. Rebuild the Go executable after editing embedded assets.

## Release builds

[GoReleaser](https://goreleaser.com/install/) v2 builds `llmgw` for Windows,
Linux and macOS (`darwin`) on `amd64` and `arm64`. Each ZIP (Windows) or
`.tar.gz` (Linux and macOS) includes the embedded-console executable, guides,
Qwen example, [provider pricing](configuration.md#provider-pricing), default
routing rules, native build recipe and console dependency notices. Only the
Windows `amd64` ZIP includes the portable Ollama installer. Models and native
NPU runtimes are separate downloads.

From a Git checkout with an `origin` remote, use the same GoReleaser version
as CI (`v2.20.7`) to validate and build locally without publishing:

```powershell
goreleaser check
goreleaser release --snapshot --clean
```

`--clean` replaces `dist/`, which contains the archives and `checksums.txt`.
Inspect a ZIP and a tarball before tagging. Check that the executable,
`README.md`, `docs/`, `pricing/openai.json`, `examples/qwen4/`, `internal/gateway/rules.yaml`,
`build/CMakeLists.txt`, `go-notices.txt` and `internal/console/assets/notices.txt`
are present. The release hook runs `go run -mod=readonly ./build/notices` to
collect Go toolchain and dependency notices from a temporary vendor tree.
It writes `build/out/go-notices.txt`; do not commit that generated file.
Run `llmgw --version` to identify a release or snapshot. Plain `go build`
reports `dev`.

To publish, push a new semantic version tag such as `v0.1.0` to GitHub.
After the Windows and Linux Go jobs and console rebuild pass, CI publishes
the archives and checksums using the built-in `GITHUB_TOKEN`. Tags such as
`v0.1.0-rc.1` create prereleases. Branch pushes and pull requests only run
checks, including `goreleaser check`.
