# Scoped per-runtime sandbox

## What it does

Lets a Linux daemon operator opt individual `claude` or `codex` runtime profiles into enforced `bwrap` isolation (`audit` or `on` via `RuntimeProfileSandboxModes`) while keeping unrelated native runtimes (`off`) unchanged on the same machine. On Linux, `on` isolates each child in unshared PID, mount, network, IPC, UTS, and cgroup namespaces with a private restricted `HOME`, host credential hiding, egress proxy (`HTTPS_PROXY`), `custom_env` clamping, and a push/read broker gated by per-runtime `daemon_sandbox` attestation and `scoped_sandbox_ack`.

Sub-features:
- Operator CLI overrides: `multica runtime profile set-sandbox <profile-id> --mode audit|on`, `show-sandbox [profile-id]`, `clear-sandbox <profile-id>` (`server/cmd/multica/cmd_runtime_profile_sandbox.go`).
- Scoped registration and claim gating: per-runtime `metadata.daemon_sandbox` snapshots, `scoped_sandbox_ack`, fail-closed unclaimability on unacked/downgraded/failed profiles (`server/internal/daemon/run_policy.go`, `server/internal/handler/daemon_scoped_sandbox_test.go`).
- Linux isolation and broker enforcement: `bwrap` execution for foreground and script runs on selected `on` profiles (`server/internal/daemon/scoped_sandbox_linux_test.go`, `run_sandbox_broker_linux_test.go`, `run_sandbox_e5_contract_linux_test.go`).
- Platform boundary: Linux runtime enforcement only; macOS/Darwin verification is compile/`go vet` cross-check only (`GOOS=darwin GOARCH=arm64 go vet ./...`), not runtime execution evidence.

## How to reach it

- **Web**: Runtimes page (machine card pause/drain counts, runtime status, custom runtime profile management under Runtimes). Only the machine/runtime owner or workspace owner can pause/resume a machine; workspace admins who are neither cannot.
- **Desktop**: Same Runtimes views as Web (`packages/views/runtimes/`). Local operator sandbox overrides are managed through the CLI on the host running the daemon.
- **CLI**: `multica runtime profile set-sandbox <profile-id> --mode audit|on`, `multica runtime profile show-sandbox [profile-id]`, `multica runtime profile clear-sandbox <profile-id>`, and `multica daemon maintenance acquire|release|status`. Human-local only (refuses inside agent tasks).
- **Mobile**: View runtime status only; machine pause/drain and operator CLI overrides are not performed from Mobile.

## Settings

`~/.multica/profiles/<name>/config.json` field `runtime_profile_sandbox_modes` (map of `<profile-id>` to `"audit"` or `"on"`). Combined with `MULTICA_SANDBOX_MODE` (`off`, `audit`, `on`). Setting `"on"` inside a profile while daemon `containment` is enabled is rejected fail-closed. Requires daemon restart after pause/bounded drain to take effect.

## States

- Selected runtime snapshot: `mode`, `isolated`, `broker`, `unsandboxed_paths`. Broker token mints and claims require `mode=on`, `isolated=true`, `broker=ready`, empty `unsandboxed_paths`, live heartbeat (`<=90s`), and exact match between stored DB metadata and request attestation.
- Audit mode (`audit`): runs without `bwrap`, restricted `HOME`, env allowlist, or broker readiness; logs/probes only and never proves `on` isolation.
- Rollback: run `multica runtime profile clear-sandbox <profile-id>` or restore the saved config/binary under pause/drain/maintenance, restart, confirm readbacks, then resume.

## Edge cases

- Custom runtime profiles cannot run output-only `background` jobs (`runBackgroundTask` refuses selected profiles); built-in `ModeOn` background jobs run inside `bwrap` without `MULTICA_TOKEN`.
- Selected `audit`/`on` runs disable warm session pools (`AllowWarmPool=false`). Session resume stays allowed (`AllowSessionResume=true`) but only behind `ScopedResume`: the prior env's provenance must carry a binding whose runtime, profile, mode and provider all match the claiming run, and under `on` the per-run HOME must be a real directory. Any missing, unreadable or mismatched state drops the session and the prior workdir, so the run starts fresh (fail closed). Cover with `TestVerifyScopedResumeBinding`.
- `audit` zero denials != `on` safety; OAuth file copies (`prepareRestrictedHome`) differ from API-key HTTP gateway mediation (`credentialexec`).
- Never claim Darwin execution from Linux test runs.

## Ledger row

`docs/fork/FORK-FEATURES.md`: S01 (Sandbox launcher, capability grants, scoped per-runtime sandbox policy, and operator CLI).
