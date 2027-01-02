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

### Go package layout

Keep each exported struct in its own Go file, normally named after the
type in `snake_case`. Keep its methods and private helpers nearby. A file
may also declare private structs, interfaces, constants or type aliases.
`go test -count=1 -run '^TestExportedStructLayout$' .` checks hand-written
production sources on all platforms, including grouped and generic declarations.
The normal CI suite runs this test. Test files, fixtures under `testdata`,
generated source and vendored code are outside this rule.

Keep request handling, live pool selection and cross-feature checks in
`internal/gateway`. Put domain logic that does not need a running gateway in
focused packages under `internal`; these should not depend on the gateway.

### Doctor test requirements

Run `go test -mod=readonly -count=1 -run '^Test(Doctor|WorkflowDoctor)' ./internal/cmd`
to check the synthetic suite. The ordinary Go suite also runs the contract
gate. CI measures the doctor suite alone and rejects uncovered statements in
`internal/cmd/doctor*.go`.

For a new Cobra command, flag, JSON field under `gateway.Config` (including
nested settings), doctor function or literal finding name, add the exact key
reported by `TestDoctorContracts` to [doctorContracts](../internal/cmd/doctor_contract_test.go).
The initial inventory is frozen, not a golden file to regenerate. Follow the
`setting runtime.workflow_directory` example:

1. Prepare a valid, healthy synthetic profile and expect a specific `pass`.
2. Introduce the condition in a separate fixture and expect a specific `warn`,
   `fail` or optional `sugg` absent from the healthy run. Both cases execute
   the real CLI.
3. Use `--offline` unless the test supplies a loopback listener. Use temporary
   paths and synthetic credentials only. Add focused tests for side effects,
   cancellation, and behavior changes that introduce no new public names.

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
After the Go, operations and console checks pass, CI publishes the archives,
Linux DEB and RPM packages and checksums using the built-in `GITHUB_TOKEN`. Tags such as
`v0.1.0-rc.1` create prereleases. Branch pushes and pull requests only run
checks, including `goreleaser check`.

### Produce a signed update

The tag job does not hold an update signing key. Distributors sign the
**raw** verified executable, not its ZIP or tarball. Place one target's
`llmgw` (`llmgw.exe` on Windows) and optional separately publisher-signed
`.llmgw` packages in an isolated publication directory. Use an Ed25519
PKCS#8 PEM outside that directory. From a trusted source checkout, for example:

```sh
go run -mod=readonly ./build/release -platform linux-arm64 -channel stable \
  -sequence 42 -key /private/release.pem /publish/llmgw /publish/filter.llmgw \
  > /publish/release.json
```

Publish only after a successful exit. The public key goes to stderr; distribute
the pin independently. A version 1 envelope signs the exact JSON manifest
bytes, binding platform, channel, increasing sequence and artifact names,
sizes, digests and extension API. Limit 32 files and 256 MiB total. Test
the directory with [signed updates](operations.md#signed-updates) on the
target platform before making it available over HTTPS. Never use a build
context or an archive containing private signing material.

## Deployment recipes

Use a dedicated unprivileged identity per instance and one writer per
profile. Keep unlock material separately mounted and protect writable state.
The primary API is loopback-only. Containers should share a network namespace
with trusted clients, not publish the listener on all interfaces.

- **Windows, systemd and launchd:** follow [profile services](operations.md#profile-services).
  Installing an archive or Linux package alone never registers a service.
- **WSL2:** run the Linux binary inside the distribution, with data on its
  Linux filesystem. Use the user unit only if systemd and a user bus are
  active. Otherwise supervise `llmgw service run /absolute/profile.yaml`
  in the foreground. Do not run the Windows and Linux instances on the
  same state. The distribution must remain running.
- **Small ARM64 hosts:** use the Linux arm64 binary and a remote or
  separately provisioned model worker. Start with low concurrency and
  bounded queues. `GOMEMLIMIT=128MiB` in the smoke job is a soft runtime
  target, not a bound on the memory needed for archives or model servers.
- **Managed hosts:** pin an immutable executable and run `service check`
  under the service identity before rollout. Run `service run PROFILE` on
  Unix, wait for scoped readiness, then accept work. Stop admission, send
  SIGTERM, wait for exit and retain the old image and state before switching.
  On failure switch back, never run two instances against a live store.
  `bash deploy/smoke.sh /absolute/llmgw` exercises two starts, API status,
  termination and unchanged profile bytes on a disposable Linux host with
  loopback port 18280 free. The host and container checks share a
  [smoke profile](../deploy/smoke-profile.sh) that does not start Ollama
  or require installed models. They verify the gateway, not inference.
- **Docker, Compose and Podman:** copy only the static Linux binary, a trusted
  PEM CA bundle as `ca-certificates.crt` and [Containerfile](../deploy/Containerfile)
  into a fresh build context. Build with `docker build -f Containerfile -t
  llmgw:local .` or `podman build -f Containerfile -t llmgw:local .`.
  Prepare `/data/config.yaml` and state for UID/GID 65532. Set `LLMGW_IMAGE`
  to the reviewed image digest and `LLMGW_DATA` to the absolute host directory;
  use `docker compose -f deploy/compose.yaml up -d`. For Podman use
  `podman run --rm --read-only --cap-drop=all --security-opt=no-new-privileges
  --tmpfs /tmp --stop-timeout 300 -v "$LLMGW_DATA:/data" "$LLMGW_IMAGE"`.
  Map rootless UID ownership explicitly. The scratch image has no shell or
  extra tools. Mount secrets read-only at the paths used in the profile.
- **Kubernetes:** prepare a single-writer `llmgw-profile` PVC, including UID
  permissions. In an overlay of [deploy/](../deploy/), pin the image digest,
  mount unlock files from your secrets manager and add the trusted client
  sidecar. Review `kubectl kustomize deploy` before applying the overlay.
  The base uses `Recreate`, no service token and no externally routed Service.
  Use a scoped local health client, not an unauthenticated node IP probe.
- **Nix:** verify the standalone binary first, then run
  `nix-build deploy/default.nix --argstr binary /absolute/llmgw --argstr
  sha256 VERIFIED_HEX`. Keep configuration and vaults outside the Nix store.
  Switch the pinned package generation with the service stopped.

### Operations release scorecard

Run the [CI workflow](../.github/workflows/ci.yml) for each candidate.
Record actual results per target. A cross-build is not a deployment test.

| Feature | Evidence required | Windows development verification |
| --- | --- | --- |
| Profile services | `TestServiceIsolation`, `TestServiceRecipe`, `TestEmbeddedService`, platform supervisor simulations | Passed, including SCM stop simulation; no native registration |
| Updates and packages | `TestReleaseProducer`, `TestReleaseLifecycle`, `TestExtensionLifecycle`, `TestReleaseRecipes` | Signed staging, publisher rejection, rollback, interrupted promotion and YAML passed; GoReleaser packaging in CI |
| Recovery | `TestRecoveryCoreRoundTrip`, `TestRecoveryCoreRejections`, `TestQuarantineInstance`, `TestOffsiteAndRetention` | Passed with isolated owners, pending charges, held trigger and test TLS origin; symlink fixture needs host privileges |
| Migration | `TestInertExports`, `TestInertMigrationCLI` | All four formats, stale source, conflicts and encrypted output passed |
| Activity and limits | `TestOperationalBilling`, `TestEncryptedLimits`, `TestShareApproval`, `TestProviderStatement` | Named-user retry, cached prices, holds, hard limits, approval and statement fixtures passed |
| Channels and privacy | `TestIdentityWebhookReview`, `TestWorkEventAndDelivery`, `TestDoctorPrivacy`, `TestCollectors`, `TestCollectorBackpressure` | Mock channel, redaction, loopback export and blocked collector passed |
| Other hosts | Linux race, Intel/ARM builds, user supervisor stubs, ARM and managed foreground, Compose, Podman and kind | All six executable targets built; non-Windows runtime and container checks pending CI |

For WSL2 and Nix use **Run workflow** on the default branch and select
`wsl2` or `nix`. These jobs require a dedicated disposable Linux runner
with the matching label, Go and build dependencies, plus WSL2 or Nix with
`<nixpkgs>` respectively. Neither environment was run locally. Run the
optional client/browser and media fixtures separately where provisioned.
