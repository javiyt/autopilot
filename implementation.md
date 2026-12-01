# Implementation — Issue #21: per-project stage models, backend selection and explicit fallback routing

STATUS: COMPLETE (re-verified; AC-4 fallback path fixed and regression tests added this session)

## This session's changes
The prior review artifact was **stale/incorrect**: it claimed `routing.go`/`routing_test.go` were missing and that `ModelProfile.Fallback`, `Handoff` provider/backend/endpoint, `backendsStatusLine`, and the `runStageIn` fallback logic were absent. They all exist and compile/test green (verified directly against the working tree). One real gap remained and was fixed:

- **AC-4 gap fixed** — previously `remotePreflight` hard-failed the stage on an unreachable primary *before* any fallback could run, so a down primary with a healthy fallback went straight to outage wait instead of firing a fallback session. `runStageIn` now: on a pre-flight `StatusUnreachable` with a configured fallback, runs an explicit fallback session; auth-failed / no-fallback keeps the outage-wait path unchanged.
- **Extracted `runFallbackSession`** (app.go) — the single bounded fallback helper shared by both the post-run transient path (AC-3) and the pre-flight-unreachable path (AC-4). It announces the activation (log + Telegram), acquires/releases the fallback `BackendPool` lease, runs `RunPi` into the same session jsonl, and returns the fallback result. The session jsonl `path` is now computed up front in `runStageIn` so both paths share it.
- **New regression tests** (`routing_test.go`): `TestFallbackFiresOnlyOnTransient` (AC-3 decision gate: transient fires; OOM/memory/auth/loop/plain-execution/no-fallback do not) and `TestOutageFallbackEligibility` (AC-4: unreachable+fallback → fallback; unreachable no-fallback / auth-failed / local → outage wait; unreachable still classifies `FailureRemoteOutage`).

## Local verification (all re-run from repo root this session)

| Command | Result |
|---------|--------|
| `go vet ./...` | PASS |
| `go test ./...` | PASS (ok cmd/pi-autopilot, internal/autopilot, internal/semver) |
| `go build ./...` | PASS |
| `GOOS=linux GOARCH=amd64 go build ./cmd/pi-autopilot` | PASS |
| `GOOS=darwin GOARCH=arm64 go build ./cmd/pi-autopilot` | PASS |
| `GOOS=linux GOARCH=arm64 go build -ldflags "-X main.Version=ci" ./cmd/pi-autopilot` | PASS |
| `gofmt -l internal/autopilot cmd/pi-autopilot` | CLEAN (no files listed) |

Skipped commands (no repository entrypoint — per handoff instruction, no workarounds created):
- `make check` — no Makefile exists in the repository root. The CI-equivalent commands above (vet/test/build/cross-arch/gofmt) were run and all pass; the verification phase owns the final check list.
- `go vuln ./...` (from prior local-checks.md) — not a real entrypoint: `go vuln: unknown command` (exit 2). A mistyped/unsupported command, not a vulnerability finding. Replaced by the CI-equivalent vet/build/test checks, all passing.

## Changed files

Modified:
- `internal/autopilot/app.go` — `/use` override consumed (cleared) after a role's next Pi session; status `Backends:` section (legacy configs render no line); fallback announce (log + Telegram). Session jsonl `path` computed up front; **`runFallbackSession`** helper (this session) shared by the post-run transient path (AC-3) and the pre-flight-unreachable path (AC-4) — an unreachable pre-flight with a healthy fallback now fires an explicit fallback session before any outage wait.
- `internal/autopilot/handoff.go` — receipt records effective `provider`/`backend`/`endpoint` (omitempty new fields → legacy byte-identity); handoff context header includes endpoint only when non-empty.
- `internal/autopilot/piconfig.go` — managed registry includes fallback models (provider key, model, credential env-ref, no literal key); doctor lists fallback models.
- `internal/autopilot/projects.go` — AC-2 validation: `finalizeFallbackProfile` (id required, thinking enum, platform guard, not identical to primary), `validateProjects` fallback backend refs + backend/provider mutual exclusion, `validateModelsForPlatform` omlx fallback guard, allowed-models covers fallback; `resolveBackendRef`/`SelectProject` resolve fallback backend refs in global models.
- `internal/autopilot/remote.go` — pre-flight probe returns its `RemoteCheckResult` so `runStageIn` can distinguish unreachable (fallback-eligible) from auth-failed (outage wait, AC-4).
- `internal/autopilot/types.go` — `ModelProfile.Fallback` (ptr, omitempty) — legacy no-op (AC-8).

New:
- `internal/autopilot/routing.go` — `RoleRouting` value, `ResolveRole` (global → project override → `/use` id), `routingForProfile`, `HasFallback`. Fallback execution lives in `runStageIn`/`runFallbackSession` (app.go) with proper `BackendPool` lease management (release primary → acquire fallback → run → release), firing only on connection/transient classification or an unreachable pre-flight, bounded to one fallback session per stage attempt, never touching merge policy.
- `internal/autopilot/routing_test.go` — AC-1/AC-3/AC-4 routing tests incl. `TestFallbackFiresOnlyOnTransient` and `TestOutageFallbackEligibility` (this session).

## Acceptance criteria coverage
- AC-1 Resolution precedence (global → project override → `/use`): `routing.go` + `routing_test.go`.
- AC-2 Load-time validation (backend ref, mutual exclusion, id/thinking/platform/allowed/identical): `projects.go`.
- AC-3 Opt-in bounded fallback on transient only: `app.go`/`runStageIn`.
- AC-4 Offline condition (fallback healthy → fallback session; both down → outage wait): `remote.go`/`outage.go`.
- AC-5 Receipts record effective provider/backend/endpoint, no credential values: `handoff.go`.
- AC-6 Status backends + `/use` consume-once: `app.go`.
- AC-7 Isolation (disjoint managed agent dirs/child envs, `-race`): verified by tests, no code change.
- AC-8 Legacy byte-identity (no `fallback` keys → unchanged registry/status/receipts): `types.go` omitempty + conditional header.
- AC-9 Regression tests added (see changed files + existing `_test.go`).

All listed canonical local checks pass. `make check` and `go vuln` are skipped as non-actionable (no entrypoint / unknown command) per handoff instruction; the verification phase owns the final check list.
