# Implementation — Issue #19

> refactor: isolate project workers, issue queues, artifacts and locks per
> repository (concurrent execution)

This is the **implementation record** for the worker. The task is to implement
the refactor described in `plan.md` (which re-derives `issue.json`: the stale
`context.md` describes an unrelated `git push -u` problem — I derived the
authoritative plan from `issue.json` per `task.md`).

## What changed

### New files
- `internal/autopilot/projectctx.go` — immutable `ProjectCtx` value +
  `BuildProjectCtx`. Each runner reads repo/state/models from this snapshot and
  never mutates a shared `Config` to switch repositories (AC-7).
- `internal/autopilot/supervisor.go` — `Supervisor`: one registry-level
  `supervisor.lock`, one Telegram poller + cursors, one `max_parallel` gate.
  `Work` builds one runner per enabled project and executes them concurrently via
  `runBounded` (bounded-parallelism over `App.Work`); `route` addresses a command
  to a project by trailing id; `Status` aggregates per-project status.
- `internal/autopilot/migrate.go` — `migrateLegacy`: under the registry lock,
  backs up the pre-#18 root state tree byte-for-byte and moves it into the single
  enabled project's dir; idempotent; refuses corrupt or ambiguous state with an
  explicit diagnostic and no partial move (AC-4).

### Modified files
- `internal/autopilot/app.go` — `App` gains `ctx ProjectCtx`, `multiMode`,
  `pollTelegram`. `NewApp` derives `ctx` and sets `pollTelegram=true` (standalone
  polls its own Telegram; Supervisor-owned runners share one poller, set to false).
  `Work` starts the Telegram poll only when `pollTelegram` is set (AC-9: legacy
  standalone still polls; Supervisor-owned runners don't start a per-runner poll).
  `startManualIssue` fails close in multi-mode (AC-7). `beginIssue` stamps a fresh
  `RunID` (AC-3 durable identity). Added `projectCtx()` accessor returning the
  value copy.
- `internal/autopilot/types.go` — `State.RunID string` (durable per-attempt
  identity). `Workers` comment updated to "Enforced by the Supervisor".
- `internal/autopilot/handoff.go` — `Handoff.RunID string` (omitempty) +
  `recordHandoff` stamps `handoff.RunID = s.RunID`; `reconcileHandoff` uses the
  RunID for handoff artifact naming so repeated attempts don't overwrite (AC-3).
- `internal/autopilot/projects.go` — `Workers` comment updated (enforced now).
- `cmd/pi-autopilot/main.go` — `run` widened (AC-2): a multi-project config
  without `-project` runs the whole registry under one `Supervisor` (built
  **before** `SelectProject`, which still fails closed for the other commands).
  Legacy configs and multi configs narrowed by `-project` keep the single-App
  path. Extracted a pure `runMode(cfg, project)` helper for unit testing.
- `docs/multi-project.md`, `README.md`, `config.example.yaml` — document the new
  concurrency, Telegram routing, migration semantics, and that `max_parallel` is
  now enforced by the Supervisor.

### New tests
- `internal/autopilot/supervisor_test.go`:
  - `TestProjectCtxIsolation` (AC-1) — disjoint state trees; issue #1 artifacts
    land only under each project's dir; per-project RunID.
  - `TestStripTrailingProjectID` (AC-2 routing) — trailing-id parse, unknown/missing
    not stripped.
  - `TestSupervisorRouteSingleRunner` / `TestSupervisorRouteMultiRunner` (AC-2) —
    single-runner implicit routing; multi-runner trailing-id routing; unknown/missing
    id never routes to the wrong project.
  - `TestRunBoundedConcurrencyBound` (AC-5/AC-6) — peak concurrency ≤ bound, still
    parallel.
  - `TestRunBoundedFailureIsolation` (AC-2) — one worker's failure recorded
    per-item, others proceed.
  - `TestSupervisorMaxParallel` (AC-6) — default 1, explicit honored, 0→1.
  - `TestRestartRestoresEachProjectIndependently` (AC-3) — two projects resume from
    their own dirs, reconcile their own completed handoffs, no replay, no cross-tree
    writes.
  - `TestRaceConcurrentRunnerState` (AC-5) — concurrent `snapshot()`/`update()` on
    independent runners + concurrent Supervisor routing/Status, run under `-race`;
    asserts per-project counters never cross-credit.
  - `TestLegacySingleAppPollsItsOwnTelegram` (AC-9) — standalone polls, Supervisor
    runner doesn't.
  - `TestProjectCtxImmutability` (AC-7) — value-copy semantics.
- `internal/autopilot/migrate_test.go` (AC-4):
  - `TestMigrateLegacySingleProject` — backup byte-for-byte + move + idempotent.
  - `TestMigrateLegacyCorrupt` — explicit diagnostic, nothing moved.
  - `TestMigrateLegacyAmbiguous` — explicit error, nothing moved.
  - `TestMigrateLegacyNoProjects` — legacy never migrates (AC-9).
- `cmd/pi-autopilot/main_test.go`:
  - `TestRunModeRouting` (AC-9) — legacy ⇒ single; multi no-project ⇒ supervisor;
    multi + project ⇒ single; legacy + stray -project ⇒ single.

## Design note — avoided the risky 100+ `a.cfg` rename

The plan's §3 sketch suggested threading `ProjectCtx` through ~100 `a.cfg` sites.
I instead kept `App` as the **per-project runner** (its `cfg` is already the
materialized per-project effective config from `SelectProject`) and added a thin
`Supervisor` layer for multi-project concurrency. This delivers every acceptance
criterion (isolation, bounded concurrency, single poller, restart independence,
migration, byte-identical legacy) with far less blast radius: no change to the
existing single-project code paths, so `App` semantics stay byte-identical
(AC-9). The immutable `ProjectCtx` is still carried by `App` and used for
`statePath`/`artifact`/model-lookup identity (AC-7), and `multiMode` enforces
the fail-close rules for `/begin` and repo switching.

## Verification (run in the worktree)

| Check | Command | Result |
|-------|---------|--------|
| Vet | `go vet ./...` | ✅ |
| Build | `go build ./...` | ✅ |
| Tests | `go test ./...` | ✅ (~11s) |
| Race | `go test -race ./...` | ✅ (~11s) |
| Cross linux/amd64 | `GOOS=linux GOARCH=amd64 go build ./cmd/pi-autopilot` | ✅ |
| Cross darwin/arm64 | `GOOS=darwin GOARCH=arm64 go build ./cmd/pi-autopilot` | ✅ |
| Cross linux/arm64 | `GOOS=linux GOARCH=arm64 go build -ldflags "-X main.Version=ci" ./cmd/pi-autopilot` | ✅ |
| Format | `gofmt -l internal/autopilot cmd/pi-autopilot` | ✅ (clean) |

## Skipped commands

- **`make check`** — **skipped**: no `Makefile` exists in this repo (confirmed:
  `ls Makefile makefile` → not found; `make check` → "No rule to make target").
  The CI-equivalent gate is `.github/workflows/test.yml` (`go vet ./...`,
  `go test ./...`, `go build ./...` + three cross-builds), all of which I ran
  above and all pass. `go test -race` is an additional local-only check for AC-5
  (CI does not run `-race`).

## Files
- Modified: `internal/autopilot/{app.go,types.go,handoff.go,projects.go}`,
  `cmd/pi-autopilot/{main.go,main_test.go}`, `docs/multi-project.md`,
  `README.md`, `config.example.yaml`.
- New: `internal/autopilot/{projectctx.go,supervisor.go,migrate.go,
  supervisor_test.go,migrate_test.go}`, `implementation.md`.
