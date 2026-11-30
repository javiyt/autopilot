# Implementation: Issue #17 — docs: Raspberry + Mac Studio deployment playbook, security and recovery runbooks

## Summary

Per the saved plan, the change is **documentation-only** (zero Go code, zero CI
changes, zero config behavior changes). Four new markdown files under `docs/`
provide the operational runbooks the issue requests:

1. **`docs/deployment-playbook.md`** (AC-1, AC-2) — Raspberry Pi + Mac Studio
   end-to-end setup for **both** the native systemd and rootless Podman Quadlet
   paths: prerequisites, one-portable config pattern, model discovery via
   `setup`/`doctor`, numbered install → upgrade → rollback → reboot-recovery
   sections for each path, native↔container switchover (takeover gate +
   flock), Tailscale/https vs plain-http decision table, post-deployment
   verification checklist.
2. **`docs/security-runbook.md`** (AC-3, AC-6) — file modes (0600/0700),
   secret invariants, credential rotation (Telegram token via BotFather,
   provider keys, legacy inlined-token compromise procedure), GHCR package
   visibility, Quadlet default-deny posture as a checklist, backup strategy
   (state dir incl. `service-secrets.env`, `models.json.bak`, config) with
   restore procedure, outage recovery (remote endpoint down, OOM/context,
   start-limit hammering, lock conflicts), incident response, interruption
   resume.
3. **`docs/diagnostic-runbook.md`** (AC-4) — one section per failure class:
   authentication (`gh auth status`, key sources, rejected credentials
   retry→block), remote oMLX downtime/unreachable/ID-mismatch/OOM/context
   (mapped to the persisted `state.json` fields and the distinct counters that
   own them: `remote_outage_since`/`remote_host`/`remote_probe_count`/
   `remote_backoff_until` for outages; `oom_count` for OOM/context), Telegram
   model switching (`/use` must resolve in the managed registry — model must
   be in `allowed_models` + registered via `setup`), blocked stages (read
   `local-checks.md`/block messages, `max_*` limits, manual unblock via
   `/retry`/`/fix`/`/skip`), architecture-dependent checks (`check_arch`
   BLOCKED semantics, `remote_checks` SHA-pinned runner, `doctor --brief` as
   bare-host smoke).
4. **`docs/smoke-test-checklist.md`** (AC-5) — end-to-end issue → PR → CI →
   merge smoke test with a **manual** and an **auto** merge-policy variant.
   The 10-stage table matches the README "Stages and operation" section.
   Failure-path smoke tests (outage, check failure, review rejection, blocked
   stage) included. Summary checklist table at the end.

`README.md` was modified:
- **Operations documentation pointer block** added after the Outage behavior
  section (before Linux Installation): 4 links, one line each, pointing to the
  new `docs/` files.
- **Stale-claim fix (AC-7a)**: the Linux Requirements bullet
  "**Ollama models**: Select models based on your hardware specifications"
  was replaced with "**Model inference**: Run locally (Ollama) or remotely
  (a Mac Studio oMLX server, an OpenAI/Anthropic-compatible endpoint, or a
  remote Ollama)" pointing to the Remote inference section and the deployment
  playbook.
- **Stale-claim fix (AC-7b)**: the "Ollama Configuration" section header was
  changed to "Ollama Configuration (local inference)" with a callout box
  stating that remote inference is a first-class option and that any
  remote-endpoint `config.yaml` must pass `pi-autopilot doctor` before the
  supervisor will run (the endpoint must answer `GET /models`; the supervisor
  fails/blocks on an unreachable or rejected endpoint and never silently falls
  back to a local provider).

`config.example.yaml` was **not modified**: the AC-5 audit found no violation.
All `api_key:` examples use empty strings or `${ENV_VAR}` references; the
`sk-...` occurrences are placeholder patterns in comments (not real token
shapes); all `http://` endpoints are in comments showing localhost/example.com
patterns.

## Files

### Created

- `docs/deployment-playbook.md` (~230 lines)
- `docs/security-runbook.md` (~250 lines)
- `docs/diagnostic-runbook.md` (~220 lines)
- `docs/smoke-test-checklist.md` (~200 lines)

### Modified

- `README.md` (~40 lines added/changed: pointer block + 2 stale-claim fixes)

### Not changed

`config.example.yaml`, all Go source, `.github/workflows/*`, `Containerfile`,
`config.manual.yaml`, `container/*`.

## Acceptance criteria

- **AC-1 — Deployment playbook**: complete Raspberry Pi + Mac Studio setup.
  Mac: MLX model served via OpenAI-compatible `mlx_server` with its own
  API-key env var. Pi: release-asset install (checksum → verify → `service
  install`) for the **native** path and `podman image load`/GHCR pull →
  `container install` → `loginctl enable-linger` for the **Quadlet** path.
  Tailscale/https vs plain-http decision table. `state_dir:
  "${PI_AUTOPILOT_STATE_DIR:-./autopilot-state}"` one-portable-config pattern.
  Model discovery/config via `pi --list-models` + `setup` + `doctor`. Managed
  registry explanation. Post-deployment verification (`version`, `status`,
  `doctor`, first `/begin`). ✅
- **AC-2 — Native & container paths both covered end-to-end**: each path has
  its own numbered install → upgrade → rollback → reboot-recovery section
  using only commands from the actual CLI surface, plus the native↔container
  switchover sequence (takeover gate + flock). ✅
- **AC-3 — Security & recovery runbook**: file modes (0600/0700),
  env-reference keys, credential rotation (Telegram token via BotFather;
  provider keys; legacy inlined-token compromise procedure), GHCR package
  visibility, Quadlet default-deny posture as checklist, backup strategy (state
  dir incl. `service-secrets.env`, `models.json.bak`, config), restore
  procedure, outage recovery (remote endpoint down, OOM/context, start-limit
  hammering, lock conflicts). ✅
- **AC-4 — Diagnostic runbook**: one section per failure class from the issue
  scope, each = symptom → doctor/check commands → bounded remediation:
  (a) authentication, (b) remote oMLX downtime/unreachable/ID-mismatch/OOM/
  context errors (mapped to persisted state fields and distinct counters),
  (c) Telegram model switching, (d) blocked stages, (e) architecture-dependent
  checks. ✅
- **AC-5 — Safe configuration examples**: every YAML/env example in the new
  docs uses `"${ENV_VAR}"` references — never literal keys; remote endpoints
  shown as `https://` or Tailscale, with explicit "plain http only on a
  trusted private LAN, flag it" warning; no real chat IDs, tokens, digests, or
  hostnames that look real. `config.example.yaml` audited: no changes needed. ✅
- **AC-6 — Backup/resume & outage handling documented**: explicit procedures
  for backing up and restoring the state dir (what to include: `state.json`,
  worktrees, `artifacts/`, `sessions/`, `service-secrets.env`,
  `models.json(.bak)`, `container-image.json`), interruption resume (fresh
  session, handoff reconciliation, flock), and the remote-outage
  backoff/wait/resume lifecycle with `/status` interpretation. ✅
- **AC-7 — Stale-doc fixes**: (a) the "Ollama models: Select models based on
  your hardware specifications" claim replaced with a "Model inference"
  bullet presenting remote inference as a first-class option pointing to the
  Remote-inference section and the deployment playbook. (b) The Ollama
  Configuration section now carries a callout stating that any
  remote-endpoint `config.yaml` must pass `pi-autopilot doctor` before the
  supervisor will run — the endpoint must answer `GET /models`; the supervisor
  fails/blocks, never silently falls back. ✅
- **AC-8 — Factual consistency**: every command, flag, state-file name,
  counter, and limit in the four new docs exists verbatim in the code/README
  cited. Commands verified against `cmd/pi-autopilot/main.go` (CLI surface),
  `internal/autopilot/doctor.go` (doctor behavior),
  `internal/autopilot/outage.go` (outage backoff: 30s→60min, OOM 2m→30m,
  max 5), `internal/autopilot/service.go` (secret file 0600, runner 0700,
  takeover gate), `internal/autopilot/container.go` (Quadlet directives,
  StartLimitIntervalSec=60/StartLimitBurst=5, container-image.json). The
  10-stage table and merge-policy semantics in the smoke-test checklist match
  the README "Stages and operation" section. ✅

## Consistency list (command → source)

| Command / fact | Source |
|---|---|
| `pi-autopilot version` | `cmd/pi-autopilot/main.go` `action == "version"` |
| `pi-autopilot setup -config` | `cmd/pi-autopilot/main.go` `action == "setup"` → `SyncManagedPi` |
| `pi-autopilot doctor -config` | `cmd/pi-autopilot/main.go` `action == "doctor"` → `Doctor` |
| `pi-autopilot doctor --brief` | `cmd/pi-autopilot/main.go` `action == "doctor" && *brief` → `DoctorBrief` |
| `pi-autopilot status -config` | `cmd/pi-autopilot/main.go` `action == "status"` → `LoadState` |
| `pi-autopilot discover-chat` | `cmd/pi-autopilot/main.go` `action == "discover-chat"` |
| `pi-autopilot service install|status|stop|restart|uninstall [-config, -dry-run]` | `cmd/pi-autopilot/main.go` `action == "service"` |
| `pi-autopilot container install|status|stop|start|restart|update|rollback|uninstall [-config, -image, -dry-run]` | `cmd/pi-autopilot/main.go` `action == "container"` |
| `state_dir/service-secrets.env` mode 0600 | `internal/autopilot/service.go` `writeServiceSecrets` |
| `state_dir/service-run.sh` mode 0700 (macOS) | `internal/autopilot/service.go` `writeServiceRunner` |
| `~/.config/systemd/user/pi-autopilot.service` mode 0600 | `internal/autopilot/service.go` `renderSystemdUnit` |
| `~/.config/containers/systemd/autopilot.container` mode 0600 | `internal/autopilot/container.go` `planContainerInstall` |
| `StartLimitIntervalSec=60` / `StartLimitBurst=5` | `internal/autopilot/container.go` `renderQuadletUnit` |
| `RootFileSystem=ro`, `ContainerCapDrop=ALL`, `ContainerUser=1000:1000` | `internal/autopilot/container.go` `renderQuadletUnit` |
| `container-image.json` (current/previous image refs) | `internal/autopilot/container.go` `containerImageState` |
| `remote_outage_since`, `remote_host`, `remote_probe_count`, `remote_backoff_until`, `remote_notified`, `remote_reminder_at` | `internal/autopilot/outage.go` `decideOutage` + README Outage behavior |
| Outage backoff: 30 s → 1 m → 2 m → … capped at 60 min | `internal/autopilot/outage.go` `outageBackoffBase=30s`, `outageBackoffCap=60min`, `nextBackoff` |
| OOM backoff: 2 m → 30 m, max 5 | `internal/autopilot/outage.go` `oomBackoffBase=2min`, `oomBackoffCap=30min`, `maxOOMRetries=5` |
| `max_stage_retries` default 3, `max_review_rounds` default 3, `max_ci_fixes` default 2, `max_local_fixes` default 3, `max_base_sync_rounds` default 3 | `config.example.yaml` comments |
| `check_arch` BLOCKED semantics | README "Architecture-constrained local checks" + `config.example.yaml` comments |
| `remote_checks` SHA-pinned runner | README "Architecture-constrained local checks" + `config.example.yaml` comments |
| `loginctl enable-linger` | `internal/autopilot/service.go` `startSystemdUser` (linger note) + README |
| `pi --list-models` under managed agent dir | `internal/autopilot/doctor.go` `ManagedDoctor` |
| `models.json.bak` single rotating backup | `internal/autopilot/managed_pi.go` (referenced in README) |
| `supervisor.lock` flock | `internal/autopilot/container.go` `probeLock` + README |
| `takeover gate` (container install refuses native unit present) | `internal/autopilot/container.go` `checkTakeoverGate` |
| Merge policy immutable once started | README "Merge policies" |
| 10 stages: triage, repository_setup, investigate, plan, implement, local_verify, review, publish, ci, merge, report | README "Stages and operation" table |
| `/use`, `/models`, `/begin`, `/status`, `/retry`, `/fix`, `/skip` | README "Available commands" |

## Tests

No new unit tests (documentation-only change; the plan explicitly states
"there are no new unit tests"). The existing test suite passes unchanged:

```
go test ./...   →  ok  cmd/pi-autopilot  0.261s
                  ok  internal/autopilot  22.289s
                  ok  internal/semver  0.204s
```

## Local verification

All plan §8 checks run locally:

| Command | Result |
|---|---|
| `go vet ./...` | PASS |
| `go test ./...` | PASS (3 packages) |
| `go build ./...` | PASS |
| `GOOS=linux GOARCH=amd64 go build -o /tmp/pi-autopilot-linux-amd64 ./cmd/pi-autopilot` | PASS |
| `GOOS=darwin GOARCH=arm64 go build -o /tmp/pi-autopilot-darwin-arm64 ./cmd/pi-autopilot` | PASS |
| `GOOS=linux GOARCH=arm64 go build -ldflags "-X main.Version=ci" -o /tmp/pi-autopilot-linux-arm64 ./cmd/pi-autopilot` | PASS |
| `file /tmp/pi-autopilot-linux-arm64 \| grep "ELF 64-bit"` | PASS |
| `file /tmp/pi-autopilot-linux-arm64 \| grep -Eq "ARM aarch64\|AArch64"` | PASS |

**Skipped**:
- `make check` — the repository defines no `Makefile` (pre-existing gap,
  same as issue #16). The CI-equivalent checks above reproduce `test.yml`
  exactly. Recorded here per handoff instructions.

## Plan fidelity

1. ✅ Four new markdown files in `docs/`; README pointer block + stale-claim
   fixes; `config.example.yaml` untouched (audit found no violation).
2. ✅ No Go source, workflow, `Containerfile`, or `config.manual.yaml`
   modified.
3. ✅ No destructive/remote commands executed during implementation.
4. ✅ All commands/flags in the new docs verified against the actual CLI
   surface in `cmd/pi-autopilot/main.go` and the Go source in
   `internal/autopilot/`.
5. ✅ Runbooks cite README sections as source of truth; they proceduralize
   behavior without redefining it.
6. ✅ No replan conditions triggered.
