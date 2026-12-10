# Containerfile pins: ownership, updates and verification (issue #151)

The controller image (Raspberry Pi, linux/arm64 + linux/amd64) pins every
external input. Issue #151 makes those pins **automatically updatable,
verifiable and owned by exactly one updater each**.

## Canonical manifest

`container/pins.yaml` is the single source of truth:

- gh release (`gh_version`) + per-arch sha256 from the official
  `gh_<ver>_checksums.txt` asset (cli/cli),
- Go toolchain (`go_version`) + per-arch sha256 from go.dev official
  release metadata,
- builder/runtime base images, Dockerfile frontend syntax,
- exact Pi npm version + npm overrides (shared with the tracked manifest
  `container/pi-package.json`, which the Containerfile COPYs and the CI
  npm audit gate audits — one locked tree, no recreated manifests),
- Trivy scanner release.

The Containerfile keeps ARG pins that must match the manifest; CI enforces
this on every PR:

```sh
go run ./cmd/update-container-pins --check   # offline, no network
```

Drift fails the `Container pins consistency` job in `image.yml` before any
build spends runner time on stale pins.

## Updating pins

```sh
go run ./cmd/update-container-pins --update gh   # cli/cli
go run ./cmd/update-container-pins --update go   # Go toolchain
```

The updater:

1. resolves the **official** upstream checksum manifest — cli/cli
   `gh_<ver>_checksums.txt` and go.dev `?mode=json` per-file `sha256`;
   it **never** accepts a hash computed from a downloaded archive as the
   expected checksum;
2. validates strictly (X.Y.Z versions, 64-char lowercase sha256, exact
   `gh_<ver>_linux_<arch>.tar.gz` filenames);
3. hard-fails on missing/ambiguous checksum entries, unsupported
   architectures, malformed metadata, network errors or major-version
   jumps — a failed lookup can never produce a partial/broken update;
4. Go updates additionally verify the `golang:<ver>-bookworm` Docker Hub
   tag exists before rewriting (builder/runtime/manifest stay consistent);
5. rewrites the manifest + Containerfile ARG pins + builder FROM line
   atomically, then re-verifies sync (fail-closed).

Version policy: cli/cli upgrades may advance minor/patch within the same
major; Go upgrades are **patch-only within the same major.minor** (minor
Go jumps move the toolchain contract and need explicit review, including
the `go.mod` minimum-version decision, documented in the PR).

## Ownership map (one updater per dependency)

| Dependency | Updater |
|---|---|
| Go modules (`go.mod`) | Dependabot (gomod) |
| GitHub Actions | Dependabot (github-actions) |
| Base-image FROM tags | Dependabot (docker) |
| gh version + checksums, Go version + checksums, builder tag | `update-container-pins` |
| Pi version + npm overrides | tracked `container/pi-package.json` (edited with the manifest) |

The dependabot.yml Docker comment was corrected accordingly — Dependabot
cannot update checksums or keep multi-arch hashes atomic, so it no longer
claims that coverage.

## npm audit on the locked tree

The image npm audit gate (`image.yml`) now copies the SAME tracked
`container/pi-package.json` the image installs and audits that tree
(`npm audit --omit=dev --audit-level=critical`). Obsolete overrides are
removed only when the locked-tree audit and compatibility checks prove it
safe.

## Scheduled discovery

Run the updater on your workstation/CI with a token when it reports a
candidate; every proposed update is a **reviewable PR** — no direct writes
to main, no automatic major upgrades. Security fixes: rerun
`--update` immediately; the Trivy fail-on-critical gate blocks any image
that regresses. The Raspberry Pi deployment is never restarted
automatically by an update PR.

## Adding a new dependency

1. Add the pin to `container/pins.yaml` (strict format),
2. reference it from the Containerfile (ARG),
3. extend `SyncCheck` expectations in `internal/containerpins`,
4. document it in the ownership map above.

## Investigating a failed update

- `--check` drift → manifest and Containerfile disagree; rerun
  `--update` after reviewing `git diff container/pins.yaml`.
- Updater hard failure → the message names the exact condition (missing
  checksum, ambiguous entry, unsupported arch, HTTP status); the repo is
  left untouched (atomic rewrites + post-verification).
- CI `Container pins consistency` red → do not merge; sync first.
- Trivy/npm audit red after a bump → revert the bump PR; the gates are
  never weakened to pass.

## Not claimed

- No byte-for-byte reproducibility for unpinned APT packages — the image
  rebuilds refresh the package index on every build (no stale cached APT
  layer); package versions are reported by the build log.
- Base-image **digest** refresh (manifest-list digests) is a documented
  manual/Dependabot-tag step: changing the tag triggers the multi-arch
  rebuild automatically via release.yml; digest pinning is a deliberate
  follow-up, not automated here.