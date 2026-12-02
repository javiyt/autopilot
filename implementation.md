# Implementation — Issue #24: coordinate multiple Autopilot instances (avoid Telegram/GitHub double ownership)

STATUS: COMPLETE

## Summary

Two explicit deployment modes, split-brain-free by default:

1. **Standalone (default, `coordination:` absent)** — byte-identical to pre-#24.
   Fail-closed: a second process on the same host is refused at startup with
   `unsafe concurrent control: ... no coordination backend is configured —
   standalone mode permits exactly one instance per bot token`.
2. **Distributed (explicit opt-in, `coordination.mode: distributed`)** —
   lease coordination over a shared POSIX filesystem store (fs backend):
   advisory per-key `flock` for cross-host mutual exclusion, atomic JSON
   lease records (`owner`, monotonic `gen`, `expires`), durable instance
   identity (`instance.json`, 0600, metadata only — never a token).
   Startup is fail-closed (unusable store ⇒ startup error, never a silent
   standalone fallback).

## Acceptance criteria → implementation

| AC | Implementation |
|---|---|
| Two instances, one bot token ⇒ no independent `getUpdates` polling | `Telegram.Poll` (App) and `Supervisor.poll` gate every iteration on a **token-keyed poll lease** (`telegram/<sha256(token)[:16]>` — the token itself is never stored): only the lease holder calls `getUpdates`; a non-holder or unreachable store waits locally (bounded cadence, throttled log) and never polls. `Leaser.PollLease` = renew-if-held else acquire. |
| Same repo/issue not processed by two instances (coordination enabled) | **Issue lease** `issue/<owner>/<repo>/<number>` (unit of serialization; different issues of the same repo may run concurrently) taken in the `Work` loop gate (`App.ensureLease`); a live foreign lease blocks the runner with reason `fenced: issue #N lease held by <owner>`; store errors wait without touching state. Repo-level key `repo/<owner>/<repo>` available for non-issue ops. Leases have TTL (default 30s) + renewal (default 10s, validated `ttl >= 3x renew`). |
| Stale owner cannot publish/merge after losing lease (fencing) | `App.fenceGate` re-verifies the lease **immediately before** every GitHub mutation: `publish` (commit/push/PR create), `merge`, workflow dispatch (`satisfyRemoteBlocked`), CI rerun, project item edit, required-check remediation. Any fence loss (lost / foreign-held / store unreachable — fail closed) aborts before the `gh`/git-push call. Each step run gets its own cancellable stage context (registered via `newStageCtx`, so a fenced cancellation never poisons the next run); a lease monitor on the WORK context renews the held issue lease on the renew interval while a stage is in flight, survives a fence (post-`/retry` re-acquisitions are renewed again), and on confirmed loss **cancels the in-flight stage before** the blocked state lands (`fenced: lease lost (fenced): ...`). The runner performs no repository/GitHub work until `/retry` re-acquires; the fence's own stage cancellation is ignored by `handleStepFailure` (stale step — the phase is already `blocked`), so no retry counter is burned by the fence itself. Handoff receipts record `fence_gen` (`omitempty` → legacy byte-identity). |
| Explicit safe behavior with no coordination backend | Standalone is the default and documented: `docs/multi-instance.md` (one-gateway-per-token rule, recovery runbook, rollback) + `config.example.yaml` comment block (shared-mount warning, never put secrets there, never nest in a project state dir). Startup refusal names the unsafe-concurrent-control reason (state dir lock, registry lock). Distributed mode never degrades to standalone. |
| Multi-instance crash & split-brain tested | All in-process, no real hosts/network: `TestCrashRecoveryFencesResurrectedStaleOwner` (crash = no Release; survivor retakes at gen 2 after TTL; dead owner's late `Refresh` ⇒ `ErrLeaseLost`, re-acquire refused by the survivor), `TestPollLeaseHandoverAfterCrash`, `TestMergeFencedOnLostLease` (stale owner's merge performs **zero** `gh pr merge` calls; the holder merges — exactly one merge total), `TestLeaseMonitorFencesOnLoss` (stale local hold detected on the renew tick ⇒ stage cancelled + runner fenced, foreign lease untouched). |

Supporting coverage: fs-store round-trip (owner/gen/expiry, same-owner re-acquire keeps gen, expired retake bumps gen, release best-effort), per-key flock held ⇒ mutation fails (bounded) / released ⇒ succeeds, secret-free lease keys (`TestTelegramResourceKeyIsSecretFree`), durable instance identity (0600, stable across restarts, read-only load for doctor), config validation (mode enum, fs-only store, required path, `ttl >= 3x renew`, no-nesting in project state dirs, relative-path resolution, standalone zero value valid), doctor coordination section (probe-only — never creates the store; secret-free), `/status` (standalone byte-identical, distributed secret-free with instance + poll/issue lease state), `/projects` suffix (`instance: <id>`, `lease: held (gen N) | none | held-by <owner> | expired (stale)`, absent in standalone — `TestProjectOverviewCoordinationSuffix`), handoff `fence_gen` (distributed records the held gen; standalone receipts omit the field), AC-1 poll exclusion (`TestTelegramPollExcludesSecondInstance` — two `Telegram.Poll` loops over one token + one store: holder polls repeatedly, non-holder never acquires and never polls), and the monitor lifecycle across a full fence→`/retry` cycle (`TestLeaseMonitorFencesOnLoss`: stale local hold detected on the renew tick ⇒ in-flight stage context cancelled + runner fenced, foreign lease untouched, monitor SURVIVES the fence and renews the re-acquired lease without cancelling the new stage; exits on work-context cancellation).

## Changed files

New:
- `internal/autopilot/coordination.go` — `LeaseStore` interface, `fsStore` (flock + atomic JSON records), `Leaser` (per-instance holds, `Acquire`/`Refresh`/`Release`/`ReleaseAll`/`PollLease`), `Fence`, lease keys (`TelegramResourceKey` = sha256 hash prefix; `RepoResourceKey`; `IssueResourceKey`), `InstanceIdentity` + `loadOrCreateIdentity`/`LoadIdentityReadOnly`, `CoordinationConfig` + `validateCoordination`, startup gate (`openCoordinationStore`), doctor probe (`probeCoordinationStore`).
- `internal/autopilot/coordination_test.go` — all regression tests above.
- `docs/multi-instance.md` — safe default, both modes, fencing/crash/split-brain semantics, security, recovery runbook, rollback.

Modified:
- `internal/autopilot/types.go` — `Config.Coordination`; `ReadConfig` runs `validateCoordination`; env-var expansion for coordination paths.
- `internal/autopilot/app.go` — `leaser`/`pollLeaseKey`/`coordRenew`/`stageCancel` fields; `NewApp` fail-closed startup (store probe, identity 0600, token-hash poll key); `Close` releases all leases; `Work` loop: per-step stage context (`newStageCtx`) + surviving `leaseMonitor` (work context; `cancelCurrentStage` on confirmed loss) + issue-lease gate (`ensureLease`/`blockFenced`); `fenceGate`; `pollLeaseOK`; `coordinationStatusLine` (/status); lease release on issue completion.
- `internal/autopilot/supervisor.go` — supervisor leaser + shared poll-lease gate in `poll()` (`PollLease` with throttled `logPollLease`); `Close` releases leases; runner identity defaults to the GLOBAL state dir (a `/remove` purge must not fork identities); `coordinationStatus` (/status all); `projectOverview` coordination suffix (`instance:` + `lease:`); startup lock refusal now names the unsafe-concurrent-control reason.
- `internal/autopilot/github.go` — `publish` and `merge` run `fenceGate` immediately before the mutations.
- `internal/autopilot/steps.go` — `satisfyRemoteBlocked` fence-gates before workflow dispatch; `complete` releases the issue lease before the state reset.
- `internal/autopilot/workflow.go` — CI rerun and project item edit fence-gated.
- `internal/autopilot/requiredchecks.go` — required-check remediation (workflow dispatch / ruleset rewrite) fence-gated.
- `internal/autopilot/telegram.go` — `Telegram.Poll` poll-lease gate (non-holder waits, never polls); `telegramAPIBase` seam for tests; `/skip` releases the skipped issue's lease.
- `internal/autopilot/doctor.go` — `coordinationDoctor` section (probe-only store reachability, lease timing, issued identity; standalone line; never prints a token).
- `internal/autopilot/handoff.go` — `Handoff.FenceGen` (`omitempty`; recorded from the held issue-lease generation in distributed mode).
- `internal/autopilot/registry.go` — `AcquireRegistryLock` refusal now names the unsafe-concurrent-control reason.
- `cmd/pi-autopilot/main.go` — `status` subcommand prints the secret-free Coordination line (distributed only).
- `config.example.yaml` — `coordination:` documented section (safe-default rule, shared-mount warning, no-secrets/no-nesting constraints) pointing at `docs/multi-instance.md`.
- `implementation.md` — this file (replaces the stale issue #21 text).

## Local verification (all re-run from repository root this session)

| Command | Result |
|---------|--------|
| `go vet ./...` | PASS |
| `go test ./...` | PASS (ok cmd/pi-autopilot, internal/autopilot, internal/semver) |
| `go build ./...` | PASS |
| `GOOS=linux GOARCH=amd64 go build ./cmd/pi-autopilot` | PASS |
| `GOOS=darwin GOARCH=arm64 go build ./cmd/pi-autopilot` | PASS |
| `GOOS=linux GOARCH=arm64 go build -ldflags "-X main.Version=ci" ./cmd/pi-autopilot` | PASS (verified `ELF 64-bit LSB executable, ARM aarch64`) |
| `gofmt -l internal/autopilot cmd/pi-autopilot` | CLEAN (no files listed) |
| `make build` | PASS |
| `go test -race ./internal/autopilot/` | PASS |

Skipped commands: none from the parsed local verification list
(`go vet ./...`, `go test ./...`, `go build ./...` all ran and pass; the
cross-build and gofmt entries of the plan's check list also ran and pass).
