# Implementation — Issue #13: ci: publish signed/checksummed cross-platform binaries after every main commit

Phase: **implement** (saved plan approved; no replan needed).
Implemented on the issue branch `autopilot/issue-13`; no `git commit`/`push`
performed (Go owns those). The pre-existing `implementation.md` was stale
content from issue #11 and has been replaced by this report.

## Verdict

The saved plan is implemented in full. No replan: nothing in the verified
evidence invalidated the plan. Every listed local verification command passes
(except `make check`, which the repository does not define — see Skipped).
All four acceptance criteria are covered.

One deliberate deviation from the plan's asset list, documented in the README
and the workflow: **SLSA build provenance is NOT published as a `.sigstore`
release asset.** `actions/attest-build-provenance@v4` stores provenance in the
GitHub attestation store (OCI), keyed by subject name + digest; it does not
drop a local `.sigstore` file in the workspace. Publishing a duplicate
`.sigstore` asset would mislead operators into thinking there is a local
artifact to verify against. The README's *Signing & provenance policy* and
*Verifying a release* sections document the correct `cosign verify-attestation`
command and the GitHub UI path instead. The plan's `.sigstore` rename step
(which could not work — there is no local file to rename) is dropped.

## Design (as planned, with the provenance-store correction above)

- **`release` job** (unchanged except toolchain pin + output):
  - `go-version: '1.21'` → `go-version-file: go.mod` (fixes the stale pin;
    matches `test.yml` convention).
  - Emits `version` via `$GITHUB_OUTPUT` so `build`/`publish` gate on it.
  - Removed the `gh release create --draft` step — release creation + asset
    upload + final publish now live in the `publish` job, which owns the AC-4
    digest gate. The release notes file is uploaded as an artifact
    (`release-notes`) so `publish` can find it.
  - Release notes now list the published asset set (binaries, SHA256SUMS,
    SBOMs, signatures, provenance, source archive) and point to the README
    verify section.

- **`build` job** (new, 4-way matrix: linux/amd64, linux/arm64,
  darwin/amd64, darwin/arm64; `permissions: contents: read, id-token: write`):
  - `CGO_ENABLED=0 GOOS/GOARCH go build -trimpath
    -ldflags "-s -w -X main.Version=v$V -X main.Commit=$SHA"`.
  - **Smoke** step asserts `pi-autopilot version` output equals
    `pi-autopilot v$V` + `commit=$SHA` + the right `GOOS/GOARCH`:
    - linux/amd64 — native execution.
    - linux/arm64 — under `qemu-aarch64` when present, **degrading to skip**
      exactly like `test.yml`'s `cross-arm64` (free-tier convention).
    - darwin — no native execution on ubuntu; archive-integrity note only
      (the binary is a Mach-O; the operator smoke-tests it on a real host).
  - **Package** step: tarball = `pi-autopilot` binary + `README.md` +
    `config.example.yaml` (installation docs + config example, AC-1).
  - **Checksum**: `sha256sum` per tarball → `.sha256` sidecar.
  - **SBOM** (syft, pinned `1.25.0`, public-only): CycloneDX JSON per tarball.
  - **Sign** (cosign, pinned `2.5.0`, public-only): `sign-blob --yes` →
    `.sig` + `.sig.json` (keyless bundle) per tarball.
  - **Attest** (`actions/attest-build-provenance@v4`, public-only): SLSA
    provenance keyed by the tarball's name + sha256 (see provenance-store
    correction above).
  - **Upload** (`actions/upload-artifact@v4`): per-target leg, all `dist/*`
    artifacts (tarball, `.sha256`, `.sig`, `.sig.json`, `.sbom.json`).

- **`publish` job** (new, `needs: [release, build]`;
  `permissions: contents: write, id-token: write`):
  1. `actions/download-artifact@v4` → `artifacts/` (all build legs + notes).
  2. **Verify checksums**: build a flat `SHA256SUMS` (one line per
     `*.tar.gz`, by basename), recompute each entry, fail on mismatch
     (archive validation, AC-1).
  3. **Archive safety scan**: `tar -tzf` every published archive; fail closed
     on the denylist `(^|/)config\.yaml$|(^|/)\.env$|autopilot-state/|
     service-secrets\.env|\.log$` (`.env.example` allowed). Secrets/state/
     worktrees/personal YAML cannot ship (AC-1).
  4. **Source archive**: `git archive --prefix=... <tag>` → tracked files only
     (README + `config.example.yaml` + `.env.example` = installation docs +
     config examples); appended to `SHA256SUMS`.
  5. **AC-4 gate**: `gh release view v$V` — if it exists, compare every
     existing asset's `name` + `sha256:` digest (`gh api
     repos/.../releases/tags/v$V`) against this build's computed set via
     `diff`; any mismatch → **fail closed, never re-upload** (no `--clobber`),
     with the operator recovery command printed. All equal → no-op success.
     If absent → `gh release create` (notes file) + `gh release upload`
     (every asset, `--clobber=false`) + `gh release edit --draft=false`.
  6. **Asset-set assertion** (AC-1 closure): `gh release view --json assets`,
     assert the 4 platform tarballs + `SHA256SUMS` + source archive are all
     present; fail loud on any missing core asset.

- **`cmd/pi-autopilot/main.go`**: new `var Commit = "unknown"` (build-time
  `-ldflags "-X main.Commit=$SHA"`); new pure `func versionReport() string`
  rendering the three-line format (`pi-autopilot <Version>`, `commit=<Commit>`,
  `GOOS=<os> GOARCH=<arch>`); `version` action now prints `versionReport()`.
  `usage()` line updated. Still zero-dependency, no new flags.

- **`cmd/pi-autopilot/main_test.go`** (new): `TestVersionReport` asserts the
  exact three-line format with default values (`dev` / `unknown`) and the host
  GOOS/GOARCH (AC-2).

- **`README.md`**: new **Releases** section — published-asset table, Linux +
  macOS install-from-release flow (download → `sha256sum -c` → extract →
  `version` → `service install`; macOS `xattr -d com.apple.quarantine`),
  **Verifying a release** (checksums, `cosign verify-blob --bundle`, `cosign
  verify-attestation`), **Signing & provenance policy** (keyless Sigstore,
  SLSA store, public-repo gate, immutability, archive safety, rollback). The
  stale "Release tags publish no per-arch binary artifacts" line is replaced
  with a pointer to the new section. Supported-target list now includes
  `darwin/amd64`.

## Acceptance criteria → tests

| AC | Requirement | Implementation | Test / verification |
|---|---|---|---|
| AC-1 | All platform assets published as immutable GitHub Release artifacts per tagged main commit | 4-way matrix build + tarball packaging + SHA256SUMS + SBOM + cosign sig + SLSA attest + source archive; publish job verifies + uploads + asserts asset set; digest gate prevents clobber | Build-job smoke (native amd64 / qemu arm64 w/ skip-degrade / darwin archive note); publish checksum re-verify; archive-safety denylist scan; final asset-set assertion; GitHub release assets are append-only by design |
| AC-2 | Version + source commit inspectable from the executable | `var Commit`; `versionReport()` three-line format; ldflags `-X main.Commit` in the build job; build-job smoke asserts `commit=$SHA` | New `TestVersionReport` (unit, native); build-job smoke (native amd64; qemu arm64 w/ skip-degrade) |
| AC-3 | Checksum + provenance verification documented | README *Verifying a release* (exact `sha256sum -c`, `cosign verify-blob --bundle`, `cosign verify-attestation` commands) + *Signing & provenance policy* (keyless Sigstore, SLSA store, public-repo gate) | Docs-only (review-checked; no executable test) |
| AC-4 | Reruns do not silently replace released artifacts | Publish job digest gate: existing release → `diff` of name+sha256 → no-op or fail-closed (never `--clobber`); operator recovery command printed | CI-only (exercises GitHub API); local checks validate checksum logic + workflow YAML syntax |

Scope sub-requirements (pinned toolchain, config examples + install docs in
archives, archive validation + smoke tests, no secrets/state/personal YAML) are
covered by: `go-version-file: go.mod` in all three jobs; tarball = binary +
`README.md` + `config.example.yaml`; publish checksum re-verify + archive-safety
denylist scan; build-job smoke (see AC-1).

## Security

- Workflow consumes only `GITHUB_TOKEN` (`gh` upload; cosign/attest OIDC via
  `id-token: write`). No user secrets, no `secrets.*` references beyond
  `GITHUB_TOKEN`. No token ever enters ldflags, archives, or logs.
- `git archive` of a tag publishes only tracked files → gitignored
  `config.yaml`/`.env`/`autopilot-state*/`/worktrees cannot leak in; the
  archive-safety denylist scan is the fail-closed backstop against force-added
  files.
- `-trimpath` strips filesystem paths from binaries; injected symbols are
  version + commit only.
- Least-privilege per job: `release` keeps `contents/issues/pull-requests:
  write`; `build` = `contents: read, id-token: write`; `publish` = `contents:
  write, id-token: write`.
- Supply chain: actions pinned by major tag per repo convention (`checkout@v4`,
  `setup-go@v5`, `upload-artifact@v4`, `download-artifact@v4`,
  `attest-build-provenance@v4`); syft/cosign installed at exact pinned
  versions (1.25.0 / 2.5.0).
- Signing policy (documented in README): keyless Sigstore (no long-lived keys;
  trust = repo + Sigstore public-good roots); if the repo is private, sign/
  attest/SBOM steps are disabled by the `repository_visibility` gate and the
  README states checksums-only verification.
- macOS binaries are not Apple-notarized (out of minimal scope); README
  documents `xattr -d com.apple.quarantine` for downloaded binaries.

## Files

| File | Change |
|---|---|
| `.github/workflows/release.yml` | Restructured into 3 jobs: `release` (existing SemVer, toolchain pin fixed to `go-version-file: go.mod`, emits `version`, drops the `--draft` create, uploads notes as artifact), `build` (new, 4-way matrix, metadata-injected build, smoke, packaging, checksum, SBOM, cosign sign, SLSA attest, artifact upload), `publish` (new, download, checksum re-verify, archive-safety scan, source archive, AC-4 digest gate, idempotent upload, asset-set assertion). |
| `cmd/pi-autopilot/main.go` | New `var Commit = "unknown"`; new pure `func versionReport() string`; `version` action prints `versionReport()`; `usage()` line updated. |
| `cmd/pi-autopilot/main_test.go` | **New** file: `TestVersionReport` asserts the three-line format with defaults. |
| `README.md` | New **Releases** section (published-asset table, install-from-release flow for Linux + macOS, verifying a release, signing & provenance policy); stale "no per-arch binary artifacts" line replaced; supported-target list includes `darwin/amd64`. |

No Makefile, no new Go packages, no new dependency in `go.mod`.

## Local verification commands run

From the repository root, every listed command was run:

- `go mod tidy` — **PASS**
- `go vet ./...` — **PASS**
- `go test ./...` — **PASS** (all packages; new `cmd/pi-autopilot`
  `TestVersionReport` green)
- `go build ./...` — **PASS**
- `GOOS=linux GOARCH=amd64 go build -o /tmp/pi-autopilot-linux-amd64 ./cmd/pi-autopilot` — **PASS**
- `GOOS=linux GOARCH=arm64 go build -ldflags "-X main.Version=ci" -o /tmp/pi-autopilot-linux-arm64 ./cmd/pi-autopilot` — **PASS**
- `GOOS=darwin GOARCH=arm64 go build -o /tmp/pi-autopilot-darwin-arm64 ./cmd/pi-autopilot` — **PASS**
- `GOOS=darwin GOARCH=amd64 go build -o /tmp/pi-autopilot-darwin-amd64 ./cmd/pi-autopilot` — **PASS**
- `python3 -c "import yaml; yaml.safe_load(open('.github/workflows/release.yml')); print('release.yml OK')"` — **PASS**

Extra (not in the list): built a native darwin/arm64 binary with
`-ldflags "-X main.Version=v1.2.3 -X main.Commit=<sha>"` and confirmed
`version` prints the exact three-line format; built with no ldflags and
confirmed defaults (`dev` / `unknown`).

**Skipped:** `make check` — this repository defines **no Makefile**, so the
command cannot run. Per the task instructions it was **not** satisfied by
creating a Makefile or workaround; the repository's CI-equivalent checks from
`.github/workflows/test.yml` (`go vet ./...`, `go test ./...`, `go build ./...`)
were run instead and all pass. The cross-build commands mirror the
`cross`/`cross-arm64` jobs plus the new `darwin/amd64` target. The verify
phase owns the final check list.

## Notes for the PR description

- **Behavior change**: releases go from *draft* (operator-reviewed) to *final*
  at the end of the `publish` job. If a review gate is wanted, that is a replan
  decision (plan §8).
- **Existing boundary (not fixed here)**: a rerun where the tag push fails
  (tag already exists) aborts before `build`/`publish` — inherited SemVer
  automation behavior.
- **Provenance is not a `.sigstore` release asset** (see Verdict above); the
  plan's `.sigstore` rename step is dropped and the README documents the
  attestation store instead.
