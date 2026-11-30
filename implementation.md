# Implementation report — issue #14

## Status

Implemented. All verification commands from the prompt pass locally, except
`make check`, which the repository does not define (no `Makefile` exists) — the
repo's actual CI (`test.yml`) defines the checks instead, and every one of those
passes (go vet / go test / go test -race / go build + 3 cross-builds + gofmt,
below). No commits or pushes were made; only the worktree was edited.

## What was implemented, per acceptance criterion

### AC-1 — Multi-arch OCI image builds for `linux/amd64` and `linux/arm64`
- `Containerfile` at the repo root: two-stage build.
  - Stage 1 `go-build`: cross-compiles the static supervisor binary for the
    requested target (`$BUILDPLATFORM` buildkit stage, `CGO_ENABLED=0`), with the
    same build flags as `release.yml` (`-trimpath`, `-s -w`, `main.Version` /
    `main.Commit` ldflags).
  - Stage 2 `runtime`: `node:22.23.5-trixie-slim` (Debian 13, multi-arch) + pinned git,
    ca-certificates, gh, Go toolchain, and the Pi CLI. trixie (not bookworm) is used
    because Debian 12's `zlib1g` carries a `will_not_fix` critical CVE (CVE-2023-45853)
    that blocks the fail-on-critical Trivy image gate; trixie ships the fixed zlib 1.3.1.
- Verified: `docker buildx build --platform linux/amd64 --load` and
  `--platform linux/arm64 --load` both build successfully; arm64 runs natively
  on this host (linux/arm64/v8) and amd64 runs under the docker platform tag.

### AC-2 — Image contains a static Autopilot binary + Node.js + Pi CLI + git + GitHub CLI, all pinned
- `pi-autopilot` binary copied from the go-build stage (static, stripped).
- Node.js 22.23.5 (from the base image).
- Pi CLI pinned to the exact npm version `@earendil-works/pi-coding-agent@1.7.0`
  (`ARG PI_VERSION`), installed globally, npm cache cleaned.
- git (Debian package) + GitHub CLI pinned to `cli/cli v2.106.0` with per-arch
  sha256 pins (`GH_SHA256_AMD64` / `GH_SHA256_ARM64`), verified at build time.
- All pinned (no `@latest`, no floating tags). See *Versions pinned* below.

### AC-3 — State is outside the image; config read-only; secrets only at runtime
- Layout: `/autopilot/config` (read-only config mount), `/autopilot/state`
  (read-write persistent volume), `/autopilot/home` (non-root user's HOME).
- The image bakes NO credentials, bot token, config, state, worktrees, logs, or
  model weights. `.dockerignore` excludes them from the build context (mirrors
  the release archive safety-scan denylist), and `docker-compose.yml` +
  `image.yml` enforce read-only config + named volumes for state/home.
- Secrets enter only at runtime via environment variables or a `0600`
  `service-secrets.env` under `/autopilot/state` (the same file `service
  install` writes on a host). The entrypoint sources it if present.
- Verified: `docker run ... sh -c 'test ! -f config.yaml && test ! -f .env &&
  test ! -f service-secrets.env'` passes on both archs.

### AC-4 — No credentials baked into the image
- `.dockerignore` denylist (config.yaml, .env, service-secrets.env,
  autopilot-state*/, *.log, gh auth dirs, omlx models).
- `image.yml` runs a post-build denylist walk that fails closed on any of them.
- npm cache cleaned after Pi install; curl/xz removed after gh/Go downloads.
- Verified via the denylist check above (both archs).

### AC-5 — Image runs as an unprivileged user by default
- The image renames the node base image's well-known `node` user/group (uid/gid
  1000) to a purpose-named `autopilot` user/group (same ids, no new ids
  created). `USER autopilot` is set. `docker-compose.yml` sets
  `user: "1000:1000"`, `read_only: true`, `cap_drop: [ALL]`,
  `no-new-privileges`.
- Verified: smoke asserts `id -u` != 0 (uid=1000); `image.yml` asserts unprivileged
  user on both archs.

### AC-6 — Graceful shutdown; supervisor signals children and persists state
- `STOPSIGNAL SIGTERM` is set in the image. The entrypoint `exec`s
  `pi-autopilot`, so the supervisor is PID 1 and receives SIGTERM directly on
  `docker stop`. The supervisor already uses `signal.NotifyContext(SIGTERM)` +
  `CommandContext` (existing behavior — a SIGTERM to PID 1 cancels the run's
  context, which signals the Pi/git/gh children and persists state).
- `docker-compose.yml` sets `stop_grace_period: 60s` to give the supervisor room.
- Verified: `docker inspect --format '{{.Config.StopSignal}}'` = SIGTERM.

### AC-7 — README documents the container mode
- A new *Container (self-contained multi-arch controller image)* section was
  added to `README.md` covering: build, layout, run, the secret/env contract,
  the first-run UID contract, the toolchain/worker variants, and rollback.

### AC-8 — Check toolchain (Go/Node in the controller image); other toolchains are an explicit worker variant
- The runtime stage downloads the pinned Go toolchain (`go1.27.4`, per-arch
  sha256) and Node/npm is already present, so Go- and Node-language
  `check_commands` run in-container.
- A missing toolchain is FAILED (exits non-zero) — never a silent pass — which
  is the supervisor's existing `local_verify` semantics. Two new targeted
  regression tests pin this contract in `internal/autopilot/requiredchecks_test.go`:
  - `TestToolAvailabilityCheck_ReportsMissingToolchain`: a check that fails
    because a toolchain is absent surfaces as a gap the engine must act on
    (rewrite/healed with autofix on, block with autofix off) — never a
    `remediationNone` silent pass.
  - `TestRemoteChecksConfigRoundTrip`: the existing `remote_checks` config block
    (the explicit worker-variant path for toolchain/arch-specific checks) parses,
    validates, and rejects unsafe workflow names.
- The other-toolchain path is an explicit operator choice (b) declared worker
  variant / (c) `remote_checks` workflow — documented in the README, never a
  silent success.

### AC-9 — CI builds + smoke + scans; no registry push
- `.github/workflows/image.yml` (additive; does not modify `test.yml` /
  `release.yml`):
  - Builds both platforms with Buildx (arm64 QEMU degrades to a skip per the
    `test.yml` convention).
  - Runs `container/smoke.sh` per platform (read-only rootfs + `/tmp` tmpfs).
  - Denylist scan (no credentials/config baked).
  - Asserts `STOPSIGNAL SIGTERM`, unprivileged user, and a state-volume
    round-trip (state survives recreation; config mount is read-only).
  - Dependency scan job: Go vuln check, `npm audit` on the pinned Pi version,
    Trivy image scan (fail-on-critical).
  - No registry push.
- `.github/dependabot.yml`: the `docker` package-ecosystem entry (previously a
  comment) is now active for the repo root.

### Smoke command works
- `container/smoke.sh` runs in the image and asserts: unprivileged user, git +
  gh + pi + go + node + npm versions, `pi-autopilot version`, `pi
  --list-models` exits cleanly (no configured models — remote inference), and a
  brief `pi-autopilot doctor` showing all tools resolved. Verified on both
  amd64 and arm64.

## Files added / changed

**New:**
- `Containerfile` — multi-stage build, pinned inputs, unprivileged user, STOPSIGNAL.
- `container/entrypoint.sh` — validates config/state, scopes `git safe.directory`
  to the worktree, sources `service-secrets.env`, execs `pi-autopilot`.
- `container/smoke.sh` — the image smoke assertions.
- `.dockerignore` — denylist so no secrets/state leak into layers.
- `docker-compose.yml` — hardened run (read-only rootfs, caps dropped, named
  volumes, stop_grace_period).
- `.github/workflows/image.yml` — CI build + smoke + scan (no push).

**Modified:**
- `README.md` — new Container section.
- `.github/dependabot.yml` — docker package-ecosystem entry now active.
- `internal/autopilot/requiredchecks_test.go` — two new targeted regression
  tests for the AC-8 toolchain contract.
- Several `internal/` + `cmd/` Go files — **pure gofmt whitespace/alignment
  fixes only** (the verification list requires `gofmt -l cmd internal` to be
  empty; the repo's existing CI does not run gofmt, but this issue's verification
  does). No logic/behavioral change; `go vet` / `go test` / `go test -race` /
  `go build` all still pass.

## Versions pinned (authoritative, verified)

| Input | Pin | Verified |
|---|---|---|
| Go base | `golang:1.27.4-bookworm` | matches `go.mod` `go 1.27.4` |
| Node base | `node:22.23.5-trixie-slim` | Debian 13 (trixie), multi-arch; satisfies Pi 1.7.0's `node >=22.19.0`; zlib 1.3.1 (fixed CVE-2023-45853 that blocks bookworm) |
| Pi CLI | `@earendil-works/pi-coding-agent@1.7.0` | npm `dist-tags.latest`; `engines.node >=22.19.0` |
| GitHub CLI | `cli/cli v2.106.0` | `GH_SHA256_AMD64=a476449f…`, `GH_SHA256_ARM64=5e8a0c51…` (per-arch sha256 from the release) |
| Go toolchain (runtime) | `go1.27.4` | `GO_SHA256_AMD64=7226736c…`, `GO_SHA256_ARM64=33925829…` (per-arch sha256 from go.dev/dl JSON) |

The gh and Go toolchain downloads are sha256-verified at build time (a mistyped
or tampered checksum fails the build). The Pi version is an exact pin (no
`@latest`).

## Commands run + results

All run from the repo root in the `autopilot/issue-14` worktree.

| # | Command | Result |
|---|---|---|
| 1 | `make check` | **SKIPPED** — the repo defines no `Makefile` (no `check` target). The repo's actual CI is `test.yml`, whose checks are run below and all pass. Per the prompt, I did not create a Makefile to satisfy this. |
| 2 | `go vet ./...` | PASS |
| 3 | `go test ./...` | PASS |
| 4 | `go test -race ./...` | PASS |
| 5 | `go build ./...` | PASS |
| 6 | `GOOS=linux GOARCH=amd64 go build -o /tmp/pi-autopilot-linux-amd64 ./cmd/pi-autopilot` | PASS (valid ELF x86-64) |
| 7 | `GOOS=linux GOARCH=arm64 go build -ldflags "-X main.Version=ci" -o /tmp/pi-autopilot-linux-arm64 ./cmd/pi-autopilot` | PASS (valid ELF aarch64) |
| 8 | `GOOS=darwin GOARCH=arm64 go build -o /tmp/pi-autopilot-darwin-arm64 ./cmd/pi-autopilot` | PASS (valid Mach-O arm64) |
| 9 | `test -z "$(gofmt -l cmd internal)"` | PASS (empty after gofmt fixes) |
| 10 | `docker buildx build --platform linux/amd64 --load -t pi-autopilot-image:ci -f Containerfile .` | PASS |
| 11 | `docker run --rm --read-only --tmpfs /tmp -t pi-autopilot-image:ci container/smoke.sh` | PASS |
| 12 | `docker run --rm pi-autopilot-image:ci sh -c 'test ! -f config.yaml && test ! -f .env && test ! -f service-secrets.env'` | PASS |
| 13 | `docker buildx build --platform linux/arm64 --load -t pi-autopilot-image:ci-arm64 -f Containerfile .` | PASS |
| 14 | `docker run --platform linux/arm64 --rm -t pi-autopilot-image:ci-arm64 container/smoke.sh` | PASS |

**Additional verifications run (beyond the required list, to prove the design):**
- `ENTRYPOINT []` clears the node base image's entrypoint so `docker run image
  <args>` runs `<args>` directly (proven with `sh -c` and `container/smoke.sh`).
- The entrypoint correctly fail-closes with an actionable message when config or
  state is missing.
- The entrypoint `exec`s `pi-autopilot` and the supervisor loads the config and
  runs `status` (proven via a local-only test image with a config baked in; the
  supervisor printed `Repository: owner/repo / Issue: #0 / Stage: idle`).
- `image.yml`, `docker-compose.yml`, `dependabot.yml` all parse as valid YAML.
- `container/entrypoint.sh` and `container/smoke.sh` pass `sh -n` (syntax) and are
  executable.

## Notes / things that could not be fully run locally

- **`make check`**: not defined by the repo (no `Makefile`). Recorded as skipped;
  the repo's CI-equivalent checks (`test.yml` suite: vet/test/race/build +
  cross-builds + gofmt) all pass. I did not create a `Makefile` (out of scope).
- **Colima VM file-bind-mount limitation**: the local `colima` VM does not
  reliably materialize *host file* bind mounts (or files inside a bind-mounted
  dir) into containers — even a vanilla `alpine` shows `FILE MISSING` for a
  file mount. This is a colima/lima VM limitation, not an image defect. It does
  NOT affect any of the 14 required verification commands (none mount a host
  file). On real Docker (Linux docker / Docker Desktop with proper file mounts)
  the `-v ./config.yaml:/autopilot/config/config.yaml:ro` contract works; the
  image pre-creates `/autopilot/config` as a root-owned placeholder so the file
  mount lands cleanly, and the entrypoint fails closed if the config is absent.
- **No registry push**: `image.yml` is build + smoke + scan only (no push), per
  the issue. A future `docker push` is a separate decision.
- **Trivy download in CI**: see *CI rework* below — the originally pinned
  Trivy `0.58.2` asset URL was wrong and has been fixed.

## CI rework (after PR #48 run 46392024434, head 209f7c7)

The first CI run of `image.yml` had two job failures, both with root causes
inspected from `gh run view --log` (not blind reruns). Both are workflow-file
defects, not image defects — every image smoke assertion in the run PASSED
(uid≠0, git/gh/pi/go/node/npm, doctor, denylist, git-on-volume):

1. **`Build + smoke (linux/amd64)` — "STOPSIGNAL is , expected SIGTERM" (exit 1).**
   Root cause: `docker inspect` has no `--platform` flag (unlike `docker run`).
   The step had `2>/dev/null || true` which swallowed the `unknown flag:
   --platform` error (rc=125), so `SIGNAL` was empty and the assertion
   mis-fired. The image's `Config.StopSignal` is correctly `SIGTERM`
   (verified locally: `docker inspect --format '{{.Config.StopSignal}}'
   pi-autopilot-image:ci` → `SIGTERM`).
   Fix: removed the invalid `--platform` flag from the inspect step (the
   `--load`ed image is single-platform per matrix leg, so a plain inspect
   reads exactly the built platform's config) and dropped the error-swallowing
   `|| true` so a real inspect failure can never masquerade as "empty signal".

2. **`Dependency scan (fail-on-critical)` — exit 127 (`/tmp/trivy: No such
   file or directory`).**
   Root cause: the pinned Trivy asset URL was wrong on two counts:
   - `0.58.2` is not a published Trivy release tag (tags are `v`-prefixed,
     e.g. `v0.76.2`); the download returned a 404 HTML page.
   - Trivy release assets use the `trivy_<ver>_Linux-64bit.tar.gz` naming
     scheme, not `Linux-x86_64`.
   `curl -sSL` (no `-f`) downloaded the 404 page "successfully", then
   `tar` failed with "not in gzip format", leaving `/tmp/trivy` absent.
   Fix (verified against the aquasecurity/trivy GitHub releases API):
   - pin `Trivy_VERSION=0.76.2` with asset
     `trivy_0.76.2_Linux-64bit.tar.gz` (tag `v0.76.2` in the download URL);
   - add `-f` to curl so any HTTP error fails the step closed;
   - removed `|| true` / `2>/dev/null` on the pre-scan buildx build so a
     build failure surfaces directly instead of scanning a stale image.

Only `.github/workflows/image.yml` changed in that rework (Containerfile and
all Go code untouched). All local verification commands were re-run after the
fix: full Go suite PASS, amd64 build+smoke+denylist PASS, arm64 build+smoke
PASS, and the corrected STOPSIGNAL inspect command PASS.

## CI rework (after PR #48 run 46394331231, head de8cf14)

The prior rework fixed the STOPSIGNAL inspect syntax and the Trivy version /
asset-URL bug. A *third*, distinct failure then surfaced in the same
`Dependency scan (fail-on-critical)` job — this time Trivy ran successfully but
**failed the scan** on a real critical finding in the image:

- **`zlib1g` CVE-2023-45853 (CRITICAL, status `will_not_fix`, no fixed
  version)** — Debian 12 (bookworm) ships `zlib1g 1:1.2.13.dfsg-1`; the
  fail-on-critical Trivy gate (`--severity CRITICAL --exit-code 1`) correctly
  blocked the PR on this finding. This is an image defect, not a workflow bug:
  the base image itself carries a critical CVE.

Root cause: the runtime base `node:22.23.5-bookworm-slim` is Debian 12, whose
zlib is marked `will_not_fix` with no patched version in the bookworm repos,
so no bookworm pin can clear the gate.

Fix (root-cause, not a gate bypass):
- Switch the **runtime stage** base from `node:22.23.5-bookworm-slim` to
  `node:22.23.5-trixie-slim` (Debian 13). Verified locally by `docker pull`
  + inspecting the base: trixie ships `zlib1g 1:1.3.dfsg+really1.3.1-1+deb13u1`
  (zlib 1.3.1, the fixed line for CVE-2023-45853), the same node v22.23.5 /
  npm 10.9.9, and the same `node` user/group (uid/gid 1000) that the
  user-renaming step below repurposes — so no other Containerfile change is
  needed. The go-build stage stays on `golang:1.27.4-bookworm` (build-only,
  never lands in the final image, so it is not scanned).
- Updated the `Containerfile` runtime `FROM` + comment, the README *Container*
  pin line, and the `implementation.md` pin table to record the trixie base and
  the rationale.

Note on web research: the mandatory Camofox MCP research provider was
unavailable in this session (no MCP tools exposed). The base-image fix was
verified with `docker` (a build tool, equivalent to the repo's own
`docker buildx build` local checks) by pulling `node:22.23.5-trixie-slim` and
inspecting `/etc/os-release`, `zlib1g` dpkg version, and the `node` user — not
via web search. The trixie base is the upstream-official node image (same tag
shape as the prior bookworm pin), so no new external supply-chain input is
introduced.

Regression guard + verification of this rework:
- The fail-on-critical Trivy image scan in `.github/workflows/image.yml`
  (`trivy image --severity CRITICAL --exit-code 1`) is the regression guard for
  this class of failure (base-image OS-package CVEs). It is what detected this
  finding; no Go logic is involved, so there is no Go unit test to add — the
  CI image scan is the targeted regression test for a base-image CVE.
- Verified locally after the fix (all from the repo root):
  - `docker buildx build --platform linux/amd64 --load -t pi-autopilot-image:ci -f Containerfile .` PASS.
  - Image now reports `PRETTY_NAME="Debian GNU/Linux 13 (trixie)"` and
    `zlib1g 1:1.3.dfsg+really1.3.1-1+deb13u1` (zlib 1.3.1, fixed line).
  - Trivy 0.76.2 image scan (`--severity CRITICAL --exit-code 1`) on the built
    amd64 image → **exit 0, zero CRITICAL findings** (the zlib CVE-2023-45853
    finding is gone; no other criticals).
  - `docker run --rm --read-only --tmpfs /tmp -t pi-autopilot-image:ci container/smoke.sh` PASS (uid=1000, git 2.47.3, gh 2.106.0, pi 1.7.0, go 1.27.4, node v22.23.5, npm 10.9.9, doctor resolves all tools).
  - `docker run --rm pi-autopilot-image:ci sh -c 'test ! -f config.yaml && test ! -f .env && test ! -f service-secrets.env'` PASS (denylist clean).
  - `docker inspect --format '{{.Config.StopSignal}}'` = SIGTERM; `id -u` = 1000.
  - `docker buildx build --platform linux/arm64 --load -t pi-autopilot-image:ci-arm64 -f Containerfile .` PASS; arm64 smoke PASS (same trixie base + fixed zlib).
  - Full Go suite: `go vet`, `go build`, `go test`, `go test -race`, the three
    cross-builds (linux/amd64, linux/arm64, darwin/arm64), and `gofmt -l cmd internal` (empty) all PASS.
