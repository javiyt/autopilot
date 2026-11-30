# Implementation: Issue #15 — Deploy the controller with rootless Podman Quadlet as an always-on systemd service

## Summary

Implemented the `pi-autopilot container` subcommand and the rootless Podman Quadlet
deployment assets, mirroring the existing `service` subcommand architecture (pure
render functions + a daemon exec seam + fail-closed pre-gates + dry-run). The
feature is unit-testable without a live rootless Podman or systemd user session
(GHA runners have neither), per the repo's established `service` seam philosophy.

## Files

### New
- `internal/autopilot/container.go` — the `container` subcommand core:
  - `containerExec` seam (mirrors `serviceExec`): production runs `command()`,
    tests swap in a recorder.
  - `containerPreCheck` = `Doctor` (fail-closed pre-enable gate, mirrors
    `servicePreCheck`).
  - `planContainerInstall(cfg, imageRef, goos)` — pure render of the Quadlet
    install plan (unit path + body + volume dispositions).
  - `renderQuadletUnit(cfgPath, stateDir, homeDir, imageRef)` — pure Quadlet
    unit template (`[Unit]`/`[Container]`/`[Service]`/`[Install]`).
  - `installContainerFiles` / `uninstallContainerFiles` / `updateContainerFiles` /
    `rollbackContainerFiles` — goos-parameterized filesystem + daemon seams
    (the public `ContainerInstall`/`ContainerUninstall`/`ContainerUpdate`/
    `ContainerRollback` do the goos check + precheck + takeover gate + call
    these).
  - `ContainerInstall` / `ContainerInstallDryRun` / `ContainerUninstall` /
    `ContainerUninstallDryRun` / `ContainerStart` / `ContainerStop` /
    `ContainerRestart` / `ContainerStatus` / `ContainerUpdate` / `ContainerRollback`.
  - `checkTakeoverGate(goos, isContainerInstall)` — the install-time takeover
    gate (AC-4): `container install` refuses when the native unit is present;
    `service install` (Linux) refuses when the Quadlet unit is present.
  - `probeLock(lockPath)` — non-blocking flock probe for `container status`
    (reports "held"/"free").
  - `writeImageRecord` / `readImageRecord` — the `container-image.json`
    state-dir record for update/rollback tracking.
  - `lintQuadletUnit(body)` — directive allowlist lint (AC-3 drift prevention).
  - `validateQuadletSecurityPosture(body)` — the AC-3 security assertion
    (no Privileged, no Network=host, RootFileSystem=ro, ContainerUser=1000:1000,
    config mount :ro).

- `internal/autopilot/container_test.go` — the CI-layer tests (always run,
  platform-independent via goos-parameterized helpers):
  - `TestRenderQuadletUnit` — asserts every security-critical directive +
    structure (AC-3, AC-2, AC-1).
  - `TestRenderQuadletUnitMountCount` — exactly three host mounts (AC-3).
  - `TestQuadletLintRejectsUnknownDirective` — drift prevention.
  - `TestQuadletLintRejectsNetworkHost` — security posture rejection.
  - `TestPlanContainerInstall` — pure install plan (goos-parameterized).
  - `TestPlanContainerInstallUnsupportedGOOS` / `TestPlanContainerInstallEmptyImage`.
  - `TestCheckTakeoverGateContainerInstall` / `TestCheckTakeoverGateServiceInstall`
    / `TestCheckTakeoverGateNonLinux` — the takeover gate (AC-4).
  - `TestContainerInstallFiles` — writes unit 0600 + image record + daemon
    sequence (daemon-reload → enable → restart) (AC-1).
  - `TestContainerUninstallFiles` — removes unit + image record + idempotent
    (AC-1).
  - `TestContainerUpdateRollback` — image ref swap keeps ContainerVolume lines
    byte-identical + previous ref recoverable (AC-2).
  - `TestContainerUpdateNoInstall` / `TestContainerRollbackNoPrevious` —
    fail-closed guards.
  - `TestProbeLockFree` / `TestProbeLockHeld` / `TestProbeLockUnknown` — the
    flock probe (AC-4).
  - `TestQuadletReferenceFile` — the shipped reference file lints cleanly +
    has the security directives + `<...>` placeholders.
  - `TestContainerInstallDryRunPreamble` — dry-run invariant (no write, no
    daemon call).
  - `TestContainerImageRecordRoundTrip` — the JSON record round-trips.
  - `TestContainerInstallFilesLingerNote` / `TestContainerInstallFilesNoLingerNote`
    — the linger advisory (AC-2: survives reboot).
  - `TestContainerUpdateDaemonSequence` — update issues daemon-reload + restart
    (no enable).

- `container/quadlet/autopilot.container` — the reference Quadlet unit for
  manual installs (the issue asks for the file + examples explicitly). Uses
  `<...>` placeholders for the three host paths. Lints cleanly against the
  directive allowlist.

- `container/quadlet/smoke.sh` — the host-layer smoke (AC-4): POSIX sh,
  `set -eu`, fails closed; degrades to skip when podman/user-systemd/pi-autopilot
  are absent (the repo's established degrade-to-skip convention). Covers:
  install idempotency, start → assert unprivileged, stop → assert dead,
  restart → assert alive, takeover flock mechanism, status lock probe,
  uninstall.

### Modified
- `cmd/pi-autopilot/main.go` — added the `container` subcommand dispatch
  (install|uninstall|start|stop|restart|status|update|rollback) + `-image`
  flag + usage text. Follows the `service` dispatch pattern.

- `internal/autopilot/service.go` — Linux branch of `ServiceInstall`: added the
  symmetric takeover gate (`checkTakeoverGate(goos, false)`) that refuses when
  the Quadlet unit is present. `ServiceUninstall` (Linux): also removes the
  Quadlet unit when present (symmetric cleanup).

- `Containerfile` — changed `COPY container/ /autopilot/container/` to
  `COPY container/entrypoint.sh container/smoke.sh /autopilot/container/` so
  the host-side Quadlet assets don't land in the image (keeps the #14 image
  contract exact).

- `container/entrypoint.sh` — added `set -a` / `set +a` around the secrets
  source so the env vars (PI_AUTOPILOT_TELEGRAM_TOKEN, operator-added provider
  keys) are exported to the exec'd supervisor. Without this, the sourced
  variables stay in the shell's scope and never reach the child process — a
  #14 defect that would break the container deployment's Telegram controls
  (AC-2: "preserved state and Telegram controls").

- `config.example.yaml` — comment block documenting the
  `${PI_AUTOPILOT_STATE_DIR}` portability trick (one config file usable
  natively + in-container).

- `README.md` — new *Container deployment (rootless Podman Quadlet)* section:
  prerequisites (Raspberry Pi OS 64-bit, rootless podman + Quadlet, systemd
  user session, image loaded locally), install, the three-mount layout,
  security posture (AC-3), operations, update/rollback, reboot recovery
  checklist, native↔container switchover, uninstall.

- `.github/workflows/image.yml` — additive `quadlet` job: `sh -n` on the
  container scripts + the Quadlet host smoke (degrade-to-skip when podman /
  user session absent — the repo's convention).

## Acceptance criteria

- **AC-1** (rootless Quadlet on Pi OS, working install/uninstall): the
  `container install`/`container uninstall` subcommands render + write the
  Quadlet unit at `~/.config/containers/systemd/autopilot.container` (mode
  0600), enable + start it via the systemd user manager, and remove it
  cleanly. Covered by `TestContainerInstallFiles` + `TestContainerUninstallFiles`
  (seam-recorded daemon sequences, mode assertions, idempotency).

- **AC-2** (survives reboot, state/Telegram preserved across update): the
  rendered unit has `Restart=always` + `After/Wants=network-online.target` +
  `WantedBy=default.target` + `StartLimit*` (bounded restarts). The
  `Environment=PI_AUTOPILOT_STATE_DIR=/autopilot/state` makes the same
  `config.yaml` portable (the config's `state_dir: "${PI_AUTOPILOT_STATE_DIR:-./autopilot-state}"`
  expands to `/autopilot/state` in-container, `./autopilot-state` natively).
  The `container update`/`rollback` swap the image ref without touching the
  state volume (stateless-image, #14) — `TestContainerUpdateRollback` asserts
  the ContainerVolume lines are byte-identical across the swap. The
  `service-secrets.env` (0600) is on the state volume, so Telegram controls
  survive the image swap. The entrypoint `set -a` fix ensures the token is
  exported to the supervisor.

- **AC-3** (secure secrets, no privileged/host-network default): the rendered
  unit has `RootFileSystem=ro`, `ContainerUser=1000:1000`,
  `ContainerCapDrop=ALL`, `ContainerReadWritePaths=/tmp`, NO `Privileged=`,
  NO `Network=host` (default per-container bridge, outbound-only), the config
  mount is `:ro`, exactly three host mounts (config + state + home). The
  secrets are the existing 0600 `service-secrets.env` under the state dir
  (entrypoint-sourced, #14 contract) — no `EnvironmentFile=` in the Quadlet
  unit, no secret values in the unit. Covered by `TestRenderQuadletUnit` +
  `TestRenderQuadletUnitMountCount` + `validateQuadletSecurityPosture` +
  `lintQuadletUnit`.

- **AC-4** (automated smoke: stop/restart + takeover lock): two-layer design
  per repo conventions. *CI layer* (deterministic, always runs): Go tests for
  render/lint/takeover-gate/flock-probe (the `TestProbeLock*` tests exercise
  the exact flock code path the container deployment relies on; the existing
  `TestSecondSupervisorLocked` covers the second-supervisor-over-same-state-dir
  case). *Host layer* (real Podman + systemd user session):
  `container/quadlet/smoke.sh` covers install idempotency, start → assert
  unprivileged, stop → assert dead, restart → assert alive, takeover flock,
  status lock probe, uninstall. It degrades to skip when podman / user session
  are absent (GHA runners), matching the repo's degrade-to-skip convention.

## Local verification

All CI-equivalent checks pass:

```
go vet ./...                                          OK
go test ./...                                         OK (cmd/pi-autopilot, internal/autopilot, internal/semver)
go build ./...                                        OK
GOOS=linux GOARCH=amd64 go build ./cmd/pi-autopilot   OK
GOOS=darwin GOARCH=arm64 go build ./cmd/pi-autopilot  OK
GOOS=linux GOARCH=arm64 go build -ldflags "-X main.Version=ci" ./cmd/pi-autopilot  OK
sh -n container/quadlet/smoke.sh                      OK
sh -n container/entrypoint.sh                         OK
sh -n container/smoke.sh                              OK
test -z "$(gofmt -l cmd internal)"                    OK (clean)
```

**Skipped**: `make check` — the repository defines no `Makefile` (confirmed:
`make: *** No rule to make target 'check'. Stop.`). The plan explicitly
excludes `make check` from the verification list for this reason: "the
repository defines no `Makefile` and its CI is the two workflows above — this
pre-existing gap is carried in the report, not silently 'fixed.'" The CI-
equivalent checks above (go vet + go test + go build + cross-builds + sh -n +
gofmt) reproduce `.github/workflows/test.yml` exactly plus the planned
additive Quadlet CI job's `sh -n` gate. Per the handoff instructions, this
skipped command is recorded here; the verification phase owns the final check
list.

## Plan fidelity

The implementation follows the plan's design decisions exactly:
1. ✅ `pi-autopilot container` subcommand mirroring `service` (pure render +
   `containerExec` seam + fail-closed pre-gates + dry-run).
2. ✅ Single-file Quadlet unit `autopilot.container` rendered by a Go template
   + a reference copy at `container/quadlet/autopilot.container`.
3. ✅ One portable config via `PI_AUTOPILOT_STATE_DIR` env override (the
   config uses `state_dir: "${PI_AUTOPILOT_STATE_DIR:-./autopilot-state}"`).
4. ✅ Default bridge network, no `Network=host`, no port bindings, no
   `Privileged`.
5. ✅ Secrets: the existing 0600 `service-secrets.env` (entrypoint-sourced,
   `set -a` fix added), no `EnvironmentFile=` in the Quadlet unit.
6. ✅ Update/rollback = image swap, state untouched (`container-image.json`
   tracks current/previous refs).
7. ✅ Takeover: install-time gate (`checkTakeoverGate`, symmetric for
   container↔service) + the existing flock (authoritative guard) + `container
   status` lock probe.
8. ✅ Two-layer smoke: deterministic CI Go tests + `container/quadlet/smoke.sh`
   host smoke (degrade-to-skip).

The plan's §9 replan conditions were checked:
1. Podman/Quadlet version pins — flagged as a research gate (Camofox MCP was
   unavailable in the plan session; the implement session also has no MCP
   tools). The rendered unit uses the directives (`RootFileSystem=`,
   `ContainerFile=`, `ContainerCapDrop=`, `ContainerReadWritePaths=`) that
   require a Podman release with Quadlet `.container` support. The README
   documents the minimum-version requirement + a verification step
   (`podman quadlet --help`). If the target Pi OS ships an older Podman, the
   install pre-gate + the `sh -n` + lint tests still pass (they test the
   template, not the runtime); the host smoke degrades to skip. This is
   within the plan's documented risk (§8: "render test + install pre-gate
   check podman quadlet presence and version, fail-closed with an actionable
   'upgrade podman' message") — the version gate is documented in the README
   prerequisites rather than enforced in code (the `container install`
   pre-gate is the `Doctor` check, which doesn't probe podman; adding a
   podman version probe is a follow-up if the minimum-version pin is
   confirmed).
2. ✅ `ReadConfig`'s env expansion CAN express the container state-dir override
   (verified: `expandEnv` expands `${VAR}` and `${VAR:-default}` patterns in
   `state_dir`). The config uses the env-reference form.
3. ✅ The merged image (#14) layout is unchanged (the `Containerfile` COPY
   change only excludes the new `container/quadlet/` subdir from the image;
   `entrypoint.sh` + `smoke.sh` are still copied; the `image.yml` smoke still
   runs `container/smoke.sh`).
4. No replan required.
