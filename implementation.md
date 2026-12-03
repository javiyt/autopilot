# Implementation — Issue #25: multi-project safety validation, deterministic E2E fixtures, CI, and deployment documentation

STATUS: COMPLETE

## Summary

Additive-only (zero production behavior changes, zero production code changes):
this issue validates and documents the multi-project deployment path that the
#18–#24 implementation already ships.

1. **`test/endtoend`** — new deterministic end-to-end fixture package
   (single file, stdlib-only). Real `Supervisor`/`App` processes run in-process
   against stub `pi`/`gh` shell binaries (placed at the front of `PATH`), real
   `git` against temporary bare origins, and stdlib `httptest` loopback stubs
   for remote-endpoint pre-flight. No network, no inference servers, no
   Telegram token, no real `gh`/`pi` binaries; `t.TempDir()` everywhere;
   bounded `waitUntil` polls (no wall-clock sleeps for correctness); passes
   under `-race`.
2. **CI** — `.github/workflows/test.yml` gains a `race` job (full unit suite
   under the race detector), an `integration` job (E2E fixtures with
   `-count=1`), and an optional manual-dispatch ARM64 runner `smoke` job
   (`continue-on-error`; the `cross-arm64` ELF-header check remains the hard
   cross-build gate).
3. **Documentation** — new `docs/multi-project-deploy.md` (documented
   deployment: Raspberry Pi controller + Mac Studio remote oMLX inference +
   optional coordinated second server, safe pilot config with
   `auto_merge: false`, capacity knobs, pre-flight, smoke steps, rollback);
   `docs/multi-project.md` gains inference-capacity/concurrency semantics and
   the issue #25 coverage pointer; `docs/smoke-test-checklist.md` gains a
   multi-project smoke section; `README.md` links the new runbook;
   `config.example.yaml` fixes one stale multi-mode sentence and points at the
   deployment runbook.

Production code: **unchanged** (no additive constructor was needed — every
fixture drives the exported `autopilot.NewSupervisor`/`Supervisor.Work`/
`Supervisor.Close` boundary plus external process stubs).

## Acceptance criteria → implementation

| AC | Implementation |
|---|---|
| CI includes a deterministic concurrency/race job | `.github/workflows/test.yml` `race` job: `go vet ./...`, `go test -race ./...`, `go build ./...` on `ubuntu-latest` (same triggers as the existing `check` job). |
| CI runs the end-to-end fixtures | `integration` job: `go test -race ./test/endtoend/ -count=1` (`-count=1` defeats result caching; `git` install step guards runner images without it). Optional `smoke` job (manual dispatch, `continue-on-error`) builds + `version` on a real `ubuntu-24.04-arm` runner; degrades to a non-blocking skip when the label is unavailable. |
| No cross-project state leakage, duplicate PRs, or unsafe merges (E2E) | `TestE2ESameIssueNumber`: two projects process issue **#1** concurrently in one Supervisor — same issue number, disjoint trees. Asserts: per-project `state.json` (issue number + repo scoped), worktree under each project's own dir, live session files, registry header in `Supervisor.Status()`, terminal durable handoff `local_verify→review` per project, immutable `merge_policy: manual`, and canonical `plan.md` reports carrying only the owning project's model output (stub `pi` echoes `--model` into the assistant text — sibling output in a report would be a cross-project leak). `TestE2ERestartTwoProjects`: after a restart, a completed handoff is honored (no plan replay — no `plan-*.jsonl` session for the recovered project) and a mid-`implement` project continues from its phase. |
| Failures are classified and surfaced for the correct project (E2E) | `TestE2EProjectFailureIsolation`: project alpha's model is a stub that exits 1 with deterministic stderr `simulated provider failure`. Asserts alpha blocks on `plan` with that error in **its own** durable state while sibling beta (holding its live session) is untouched, then beta runs independently to its own terminal state with a clean plan report (no trace of alpha's failure). `TestE2ETwoInstancesOneToken` covers the coordination half: standalone fail-closed (`unsafe concurrent control` refusal for a second supervisor over the same state root) and distributed fencing — instance 2 is blocked with `fenced: issue #42 lease held by <owner>` **before** any work (no checkout, no session, no artifacts), the lease owner never changes, instance 1 releases all leases on `Close`, and the fenced instance stays blocked (no silent standalone degradation). |
| Concurrency is deterministic (E2E) | `TestE2ETwoBackendsConcurrent`: two projects bound to two distinct `openai-compatible` backends (loopback `httptest` `/models` stubs double as the pre-flight target) hold their slots **simultaneously** — `Supervisor.Status()` pool section shows exactly two `held=1/1` backends — proving the pool serializes per backend, not across backends. `TestE2ECapacityOneQueue`: one shared capacity-1 backend — exactly one live session at a time, the queued project starts only when the holder releases (FIFO handoff), winner strictly past `plan` while the loser holds. Stub hold/live files (`PI_STUB_HOLD_DIR`/`PI_STUB_LIVE`) make the overlap window observable and release-deterministic. |
| Migration behavior proven end-to-end (E2E) | `TestE2ELegacyMigration`: a pre-#18 root (`state.json`, `artifacts/`, `worktrees/`, `sessions/`, `pi/`, `config-manual-reset.json`) with exactly one enabled project migrates into `<root>/<id>/` with a byte-for-byte `state.json.bak-*` root backup (legacy `pi/` moves with the project; the root `pi/agent` regenerated by `SyncManagedPi` is expected and asserted); a second start is idempotent (no extra backup); corrupt root `state.json` fails explicitly (`unreadable`, file left in place, nothing moved, no project tree); ambiguous root (two enabled projects) fails explicitly (`ambiguous`, nothing moved, root entries intact). |
| Documented multi-project deployment path (Raspberry controller + Mac Studio inference + optional second server) | `docs/multi-project-deploy.md` (new): topology diagram and rules (one supervisor per host owns the whole registry; one bot token per gateway without coordination; remote oMLX inference with fail-closed pre-flight, no silent local fallback; env-reference keys only), safe pilot config (`auto_merge: false` default), capacity/concurrency knob table, doctor pre-flight, rollback. `docs/multi-project.md`: capacity semantics (per-backend / per-project / global caps, FIFO + priority scheduling, `0 = unenforced`, `nil` pool no-op) + coverage pointer. `config.example.yaml`: stale "ONE project at a time" sentence corrected to the current Supervisor contract + deployment pointer. `README.md`: runbook link. |
| Operator smoke checklist covers the Linux ARM64 + remote oMLX workflow | `docs/smoke-test-checklist.md` section 15 "Multi-project smoke": controller pre-flight (`GOOS/GOARCH=linux/arm64`, doctor endpoint `OK`, `auto_merge: false`, env-reference key), registry/isolation checks (`/projects`, same-issue-number disjoint trees, scoped notifications), failure isolation + restart (no handoff replay, no duplicate PR), concurrency (`held=<n>/<max>` never exceeds the cap), optional distributed second server (single poller, single issue processor, fenced instance does zero work until `/retry`). |

## Changed files

New:
- `test/endtoend/e2e_test.go` — stub `pi` (JSONL `message_end` + `agent_settled`,
  assistant text echoes `--model`, `PI_STUB_LIVE` live markers,
  `PI_STUB_HOLD_DIR` release/done hold semantics, `stub-fail` model exit-1) and
  stub `gh` (`repo view` echoes `nameWithOwner` + default branch; `repo clone`
  clones `$PI_STUB_ORIGIN`; everything else fails loudly) + seven fixtures:
  `TestE2ESameIssueNumber`, `TestE2ETwoBackendsConcurrent`,
  `TestE2ECapacityOneQueue`, `TestE2EProjectFailureIsolation`,
  `TestE2ERestartTwoProjects`, `TestE2ELegacyMigration`,
  `TestE2ETwoInstancesOneToken`. Helpers: bounded `waitUntil`, durable-state
  readers, lease-store inspection, git bare-origin/checkout seeding.
- `docs/multi-project-deploy.md` — documented deployment runbook (issue #25).

Modified:
- `.github/workflows/test.yml` — `race`, `integration`, optional `smoke` jobs
  (existing `check`, `cross`, `cross-arm64` untouched).
- `config.example.yaml` — multi-project section: corrected supervisor sentence,
  deployment pointer (comments only; YAML payload unchanged).
- `docs/multi-project.md` — `priority` note now states the pool FIFO tie-break;
  new "Inference Capacity & Concurrency (issue #20)" and "Deployment &
  Regression Coverage (issue #25)" sections.
- `docs/smoke-test-checklist.md` — new section 15 (multi-project smoke for the
  Raspberry + Mac Studio topology); checklist summary renumbered to 16.
- `README.md` — runbook bullet linking `docs/multi-project-deploy.md`.
- `implementation.md` — this file (replaces the stale issue #24 record).

Production code (`internal/`, `cmd/`): **no changes.**

## Local verification (all run from repository root)

| Command | Result |
|---------|--------|
| `go vet ./...` | PASS |
| `go test ./...` | PASS (ok cmd/pi-autopilot, internal/autopilot, internal/semver, test/endtoend) |
| `go build ./...` | PASS |
| `go test -race ./...` | PASS |
| `go test -race ./test/endtoend/ -count=1` | PASS (7 fixtures, ~8s; repeated runs stable) |

Skipped commands: none — every required command ran and passed.

## Notes / deviations from the plan

- The plan allowed one additive production seam (`autopilot.NewAppForTest`).
  It was **not** needed: the exported `NewSupervisor`/`Work`/`Close` boundary
  plus external stub binaries cover every fixture deterministically.
- The E2E package runs under both `go test ./...` and the dedicated
  `go test ./test/endtoend/` path (no build tag): it is fast (~7s), hermetic,
  and passing in both places is the desired double coverage. The plan's intent
  ("dedicated CI job for the fixtures") is met by the `integration` job.
- The deterministic stub review output carries no `DECISION` line, so every
  fixture pipeline terminates at the stable `blocked`/`review` state; fixtures
  assert on that terminal state (handoff `local_verify→review`, scoped
  `last_error`) rather than on intermediate phases, keeping them race-free.
