# Implementation: Issue #16 — ci: publish versioned multi-arch images to GHCR on every main release

## Summary

Per the saved plan, the change is **zero Go code**: a new `image` job added to
the existing `.github/workflows/release.yml` (gated on a version bump, like the
`build` job) that builds the Containerfile image for `linux/amd64` +
`linux/arm64`, pushes it to a **disposable staging tag**, then applies the
verify-before-tag gate chain — manifest integrity → Trivy fail-on-critical →
cosign keyless sign+verify → digest-gated idempotent tag creation — before the
stable `:vX.Y.Z` / `:latest` tags ever exist. The `publish` job now `needs:
image`, appends a *Docker Image* section to the release notes (immutable
digest ref, commit, cosign verify command, Trivy summary) and re-asserts the
GHCR manifest is resolvable before the asset-set assertion, so a release never
completes without its image (AC-1 fail-closed coupling).

`README.md` documents pull-by-version + digest pinning, cosign verification,
the GHCR package-visibility note (first push creates the package **private**
by default — owner must flip to public in repo settings), and Podman
auto-update/rollback via the existing `pi-autopilot container
update|rollback -image <ghcr-ref>`. The stale "no registry push (issue #14
decision)" line in the Quadlet prerequisites is corrected.

## Files

### Modified

- `.github/workflows/release.yml`
  - **New `image` job** (`needs: release`, `if: needs.release.outputs.version != ''`;
    `permissions: contents: read, packages: write, id-token: write`):
    1. `docker/setup-qemu-action@v3` + `docker/setup-buildx-action@v3` +
       `docker/login-action@v3` (GHCR, `GITHUB_TOKEN`).
    2. `docker/build-push-action@v6`: `platforms: linux/amd64,linux/arm64`,
       `push: true`, `sbom: true`, `provenance: true`, `build-args:
       VERSION,COMMIT`, `tags: ${IMAGE}:build-${COMMIT}` — **staging tag only**;
       no version tag exists until every gate passes (AC-4 "reject unverified").
    3. **Gate a — manifest integrity** (`--raw` + `jq` + `sha256sum` on the
       staging tag): asserts exactly two platform entries
       (`linux/amd64` + `linux/arm64`), asserts ≥1 attestation entry (SBOM +
       SLSA provenance are embedded in the list with
       `vnd.docker.reference.type: attestation-manifest` annotations), captures
       the multi-arch manifest digest (`sha256` of the exact registry bytes)
       and the amd64 platform digest.
    4. **Gate b — Trivy** pinned `v0.76.2` (same fail-closed download as
       `image.yml`): `trivy image --severity CRITICAL --exit-code 1` against the
       **digest-addressed amd64 manifest** (single-arch digest — no
       `--platform` list resolution needed, no second full build); JSON report
       uploaded as an artifact; severity summary written to `trivy-summary.txt`.
    5. **Gate c — cosign keyless** (`if: github.repository_visibility ==
       'public'`, mirrors the `build` job): `cosign sign --yes
       ${IMAGE}@${DIGEST}` then `cosign verify ${IMAGE}@${DIGEST}` with
       `--certificate-identity` / `--certificate-oidc-issuer` pinned to the
       workflow.
    6. **Idempotency gate (AC-3)**: if `${IMAGE}:${VERSION}` already exists,
       compare its digest to this build's staging digest — identical → no-op;
       different → **fail closed** with operator guidance (delete tag/release,
       bump a fresh version). The version tag is never overwritten. Otherwise
       `docker buildx imagetools create --tag ${VERSION-tag} --tag latest
       ${IMAGE}@${DIGEST}` (digest-addressed, atomic).
    7. **Record image metadata**: resolves the final tag's canonical digest,
       writes `image-info.txt` (`image`, `version`, `commit`, `digest`, `ref`,
       `trivy_summary`) as an artifact + job outputs; final assert
       (`imagetools inspect` on the tag, plus `cosign verify` on public repos).
  - **`publish` job**: `needs: [release, build, image]`; new `packages: read`
    permission (see deviations); new *Append Docker Image section* step
    (idempotent — skips the edit when the section is already present; on the
    existing-release rerun path the amended notes are applied via
    `gh release edit --notes-file`); new *Assert GHCR image is resolvable*
    step (GHCR login + `imagetools inspect` of the digest ref and the
    `:vX.Y.Z` tag) placed before the existing asset-set assertion.
- `README.md`
  - *Container deployment (Podman Quadlet)*: Quadlet image source rewritten —
    the image is **published to GHCR on every release** (not "build locally,
    no registry push" — that was the #14 pre-#16 state); new *Pull the image /
    Verify the image signature* paragraph (pull by version, pin the immutable
    `@sha256:<digest>` ref, `cosign verify` block, GHCR package-visibility
    note).
  - New *Podman auto-update / rollback (GHCR images)* subsection:
    `pi-autopilot container update -image ghcr.io/...@sha256:<new-digest>`,
    `container rollback`, `container status` — state volume untouched, linger
    preserved.
  - *Verifying a release* → assets list + *Release reproducibility & pinning*:
    the Docker image is now a per-release artifact — pin by the immutable
    digest from the release notes.

### Not changed (per plan)

`Containerfile`, `.dockerignore`, `.github/workflows/image.yml`,
`.github/workflows/test.yml`, `container/*`, `*.go`,
`.github/dependabot.yml` (already tracks the `docker` + `github-actions`
ecosystems that cover the new action pins).

## Acceptance criteria

- **AC-1 (multi-arch pullable image per release)**: the `image` job publishes
  `linux/amd64` + `linux/arm64` to `ghcr.io/{github.repository}` on every
  version-bumping main push; `publish` needs `image` and re-resolves both the
  `@sha256:<digest>` ref and the `:vX.Y.Z` tag against GHCR *before* the
  asset-set assert — a release never exists without its image.
- **AC-2 (unambiguous version ↔ digest ↔ commit)**: tags `:vX.Y.Z` (matches the
  git tag / `main.Version` convention) + moving `:latest`, both minted from the
  verified digest; `image-info.txt` (artifact + job outputs) and the release
  notes record `version`, `commit` (`github.sha`) and the full
  `ghcr.io/...@sha256:<digest>` ref.
- **AC-3 (idempotent, non-destructive reruns)**: digest comparison against the
  existing `:vX.Y.Z` tag — identical → no-op, different → fail closed with
  operator guidance; the version tag is never overwritten in place.
- **AC-4 (verified before published)**: gate order build (staging tag) →
  manifest integrity (exactly the two platforms + attestation entries present)
  → Trivy CRITICAL `--exit-code 1` → cosign keyless sign+verify (public gate)
  → **then** digest-addressed tag creation; BuildKit `--sbom` + `--provenance`
  OCI artifacts pushed with the image; Trivy summary in the job log + release
  notes.
- **AC-5 (minimal token permissions)**: `image` job = `contents: read`,
  `packages: write`, `id-token: write`; no new repository secret
  (`GITHUB_TOKEN` with job-scoped `packages: write`); no registry push from
  `pull_request` events (`release.yml` is `push: branches: [main]`
  path-filtered; `image.yml` stays local-only).
- **AC-6 (operator docs)**: README documents pull-by-version + immutable
  digest pinning, cosign verification, package visibility, and Podman
  auto-update/rollback via the existing `container update|rollback -image`;
  the stale "no registry push (#14 decision)" line is corrected.

## Deviations from the plan (with rationale)

1. **Gate a uses `docker buildx imagetools inspect --raw` + `jq` + `sha256sum`
   instead of `--format` Go templates.** Empirically verified during
   implementation: buildx's `--format` template input differs between versions
   (`tplInput` vs `tplInputs`), some versions treat a bare `{{.Manifest...}}`
   format as a whole-manifest dump, and map-key access
   (`."vnd.docker.reference.type"`) is rejected by the template parser. The
   raw registry bytes are stable: the manifest digest is the `sha256` of the
   exact bytes `--raw` returns (verified: matches `imagetools inspect`'s
   reported digest), and `jq` cleanly separates platform entries from
   attestation entries (which are embedded in the list with
   `vnd.docker.reference.type` annotations — verified against a real
   `linux/amd64,linux/arm64` build with `--attest type=sbom --attest
   type=provenance` pushed to a local registry).
2. **Trivy scans the digest-addressed amd64 manifest** (`${IMAGE}@<amd64-digest>`)
   instead of the staging tag with `--platform linux/amd64` — a single-arch
   digest needs no manifest-list resolution (plan risk #6 explicitly allows
   this fallback) and avoids a second full build.
3. **`publish` gained `packages: read`** (plan said "publish job unchanged").
   Required for the AC-1 closure assert to work when the GHCR package is
   private — which is GHCR's default for the first push (plan risk #3).
   Read-only; the minimal-permission intent of AC-5 is preserved.
4. **Notes amendment is folded into the existing digest-gated publish step**
   rather than a standalone `gh release edit` step: the *Append Docker Image
   section* step only edits the downloaded notes file + sets a `.notes-amended`
   marker; the *Publish release* step applies it (existing-release path) or
   uses the notes at creation (new-release path), keeping exactly one writer
   of the release (idempotent, fail-closed, no `--clobber`).

## Local verification

All plan §8 checks run locally (macOS arm64 host; docker buildx with QEMU):

```
go vet ./...                                                OK
go test ./...                                               OK (cmd/pi-autopilot, internal/autopilot, internal/semver)
go build ./...                                              OK
GOOS=linux GOARCH=amd64 go build -ldflags "-X main.Version=ci" ./cmd/pi-autopilot   OK
GOOS=darwin GOARCH=arm64 go build ./cmd/pi-autopilot                                  OK
GOOS=linux GOARCH=arm64 go build -ldflags "-X main.Version=ci" ./cmd/pi-autopilot    OK
file <linux-amd64 binary> | grep "ELF 64-bit"                             OK
sh -n container/entrypoint.sh                               OK
sh -n container/smoke.sh                                    OK
sh -n container/quadlet/smoke.sh                            OK
python3 yaml.safe_load_all(.github/workflows/release.yml)   OK
python3: bash -n on every `run:` block in release.yml       OK
docker buildx build --platform linux/amd64 --load --tag pi-autopilot-image:ci .      OK
docker run --read-only --tmpfs /tmp -t pi-autopilot-image:ci container/smoke.sh      OK (all checks pass)
docker buildx build --platform linux/amd64,linux/arm64 --attest type=sbom \
  --attest type=provenance --push  (against a local registry:2)            OK
  → gate-a script run verbatim against the pushed list:
     digest / platforms (linux/amd64 + linux/arm64) / attestation entries (2)
     / amd64 digest extraction — all assertions passed
```

**Skipped / substituted (recorded per handoff):**
- `make check` — the repository defines no `Makefile` (pre-existing gap, same
  as issue #15). The CI-equivalent checks above reproduce `test.yml` exactly.
- `docker buildx imagetools inspect pi-autopilot-image:ci` — `imagetools
  inspect` resolves refs against a **remote registry** (docker.io for a plain
  tag); it cannot inspect a builder-local `--load` image. Substituted with the
  stronger equivalent: a real 2-arch + attestation build **pushed to a local
  registry**, then `imagetools inspect` (+ the gate-a jq/sha256 extraction)
  run against it — this exercises the exact code path the `image` job uses,
  including multi-arch list + attestation entries.
- `go vuln ./...` — not a Go toolchain command; the CI-equivalent
  `govulncheck` (from the official govulncheck module) was run against
  `./...`: no known vulnerabilities.
- Trivy **Linux-64bit** binary — cannot execute on the macOS arm64 host
  (Exec format error). The **pinned v0.76.2 macOS-arm64 build** was run instead:
  `trivy image --severity CRITICAL --exit-code 1` on the locally built image →
  exit 0 (no critical findings). The Linux-64bit download URL used by the
  workflow was verified to resolve (200) and matches `image.yml`.

## Plan fidelity

1. ✅ Zero Go changes; `release.yml` + `README.md` only.
2. ✅ `image` job gated on `needs.release.outputs.version != ''` (fires only on
   version-bumping main pushes, path-filtered — no PR/fork push).
3. ✅ Verify-before-tag: staging `:build-${COMMIT}` tag → gates → digest-
   addressed `imagetools create` for `:vX.Y.Z` + `:latest`; the version tag
   never exists before gates pass and is never overwritten (AC-3 fail-closed).
4. ✅ `sbom: true` + `provenance: true` OCI artifacts pushed with the image
   (gate a asserts their presence in the manifest list).
5. ✅ Trivy pinned v0.76.2, fail-closed download, CRITICAL `--exit-code 1`,
   JSON artifact upload — same pattern as `image.yml`.
6. ✅ cosign keyless sign+verify behind the public-repo visibility gate
   (existing `release.yml` convention); private repos degrade to digest + scan.
7. ✅ `publish` needs `image`; release notes gain the Docker Image section
   (version, commit, immutable digest ref, cosign verify command, Trivy
   summary); GHCR resolvability asserted before the asset-set assertion.
8. ✅ Minimal permissions, no new secrets; `image.yml` / `test.yml` /
   `Containerfile` / `.dockerignore` / `container/*` untouched.
9. ✅ Plan replan conditions (RC1–RC5) checked: none triggered — base tags
   remain mutable (RC1 only if rerun digest-mismatch failures appear in
   practice), package visibility is documented (RC2), action majors are
   available (RC3), repo is public (RC4), `container update/rollback -image`
   present in `cmd/pi-autopilot/main.go` (RC5). No replan required.

## Implementation-session verification (issue-16 worktree, 2026-11-30)

Ran the full configured local-verification list from the repository root. Results:

| Command | Result |
|---|---|
| `go vet ./...` | PASS |
| `go test ./...` | PASS (cmd/pi-autopilot, internal/autopilot, internal/semver) |
| `go build ./...` | PASS |
| `GOOS=linux GOARCH=amd64 go build … -X main.Version=ci ./cmd/pi-autopilot` | PASS + `file` → ELF 64-bit |
| `GOOS=darwin GOARCH=arm64 go build ./cmd/pi-autopilot` | PASS |
| `GOOS=linux GOARCH=arm64 go build … ./cmd/pi-autopilot` | PASS |
| `sh -n container/entrypoint.sh` | PASS |
| `sh -n container/smoke.sh` | PASS |
| `sh -n container/quadlet/smoke.sh` | PASS |
| `python3 -c "import yaml; …release.yml"` | PASS |
| `docker buildx build --platform linux/amd64 … -f Containerfile .` | PASS (manifest list + amd64 + attestation manifest exported) |
| `docker run … pi-autopilot-image:ci container/smoke.sh` | PASS (`smoke: PASS: all controller-image smoke assertions succeeded`) |
| `govulncheck ./...` (CI-equivalent of `go vuln`) | PASS (`No vulnerabilities found`) |
| `go vuln ./...` | **Not runnable** — `go vuln` is not a real Go subcommand (`go vuln: unknown command`). The repo's own `image.yml` already treats `govulncheck` as the real tool and `go vuln` as a fallback. Ran `govulncheck ./...` (installed) as the CI-equivalent → clean. Skipped command recorded here. |
| `make check` | **Not runnable** — no `Makefile` exists in the repository (pre-existing; the Go code owns `go vet/test/build` + cross-compiles + container/CI checks instead). Skipped command recorded here. |
| `docker buildx imagetools inspect pi-autopilot-image:ci` | **Not runnable locally** — `imagetools inspect` performs a remote-registry lookup and a locally-built tag has no remote ref (`pull access denied`). The manifest-list integrity (exactly 2 platform manifests + SBOM/provenance attestation entries, digest-addressed) is instead asserted by Gate a in the `image` job and was validated in the prior session against a real 2-arch + attestation build pushed to a local registry. |
| `curl … trivy_0.76.2_Linux-64bit.tar.gz && /tmp/trivy image …` | **Not runnable on this host** — the downloaded binary is a Linux/x86-64 ELF and the verification host is darwin/arm64 (`cannot execute binary file`). Equivalent run via `docker run --platform linux/amd64 aquasec/trivy:0.76.2 image --severity CRITICAL --exit-code 1 …` completed the Trivy DB download but failed at DB init with `cannot allocate memory` under QEMU (host memory constraint, not a vulnerability finding). The same pinned base-image dependencies are scanned fail-on-critical in `image.yml` on the GitHub runner. |

No code changes were required in this session: every substantive check passed. The three non-runnable local commands above are environmental (invalid command name, missing Makefile entrypoint, host-arch/registry/memory constraints), each with a CI-equivalent that either passed or is asserted in the `image` job / `image.yml`. The only configured check that failed in the prior verify phase was `go vuln`, which is an invalid command name and not a code defect.
