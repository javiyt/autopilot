# syntax=docker/dockerfile:1
#
# Pi Autopilot controller image (issue #14).
#
# Self-contained multi-arch image bundling the Autopilot supervisor binary,
# Node.js + Pi (the @earendil-works/pi-coding-agent CLI), Git, GitHub CLI and
# CA certificates. Model inference is ALWAYS remote: the image ships no
# oMLX/Ollama client and no model weights; the supervisor probes the operator
# declared OpenAI/Anthropic-compatible endpoint (see README → *Container*).
#
# Every external input is pinned (base image tags, Go toolchain, Node minor,
# gh release + sha256, exact Pi npm version). For a given commit + pins the
# build is reproducible: same inputs, same layer set.
#
# Build:
#   docker buildx build --platform linux/amd64,linux/arm64 -t pi-autopilot:ci .
#
# The image runs a non-root user (autopilot, UID/GID 1000), expects a read-only
# root filesystem (see docker-compose.yml), and sets STOPSIGNAL SIGTERM for
# graceful supervisor shutdown.

# ============================ Stage 1: go-build ============================
# Cross-compiles the supervisor binary for the requested target. BuildKit
# provides TARGETOS/TARGETARCH; we build from the host platform ($BUILDPLATFORM)
# so the Go toolchain runs natively while producing a target-arch static
# binary. CGO is disabled so the binary runs on any matching linux arch,
# including under QEMU for the arm64 CI smoke.
FROM --platform=$BUILDPLATFORM golang:1.27.4-bookworm AS go-build
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
ARG COMMIT=unknown
WORKDIR /src
# Copy module files first for a stable module-cache layer.
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ ./cmd/
COPY internal/ ./internal/
# Identical build flags to release.yml so the image binary matches the
# published release artifacts: static, stripped, trimmed paths.
RUN set -eu && \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath \
    -ldflags "-s -w -X main.Version=${VERSION} -X main.Commit=${COMMIT}" \
    -o /out/pi-autopilot ./cmd/pi-autopilot && \
    ls -l /out/pi-autopilot

# ============================ Stage 2: runtime ============================
# Node.js LTS base (22.x) on Debian 13 (trixie) — multi-arch (amd64/arm64).
# Pi 1.7.0 requires node >=22.19.0; 22.23.5 satisfies that. The slim variant
# keeps the image small. No build toolchain is needed: Pi 1.7.0's dependencies
# are pure JS/WASM (no native compilation), so no python/gcc/node-gyp chain ships.
#
# trixie (not bookworm) is chosen deliberately: Debian 12's zlib 1:1.2.13.dfsg-1
# carries CVE-2023-45853 marked will_not_fix with no fixed version in the
# bookworm repos, which blocks the fail-on-critical Trivy image gate (AC-9).
# Trixie ships zlib 1.3.1 (fixed), and the node base image provides the same
# node user/group (uid/gid 1000) that the user-renaming step below repurposes.
FROM node:26.13.1-trixie-slim AS runtime
ARG TARGETARCH
ARG UID=1000
ARG GID=1000
# External tool pins (all verified by sha256 at build — supply chain, AC-1/AC-4).
# gh release: tag + per-arch tarball checksum (published by cli/cli).
ARG GH_VERSION=v2.106.0
ARG GH_SHA256_AMD64=a476449fa9625413c54a3734eded62e9e480e49f421ff08e7f3b3879c059a033
ARG GH_SHA256_ARM64=5e8a0c51e1a8345f36bd0b8bb88604b6a5388df16f3ab3e3b9b6d794fa223a67
# Go toolchain pin (matches go.mod 1.27.4): per-arch tarball checksum (published
# by go.dev). Copied into PATH so Go check_commands run in-container (AC-8).
ARG GO_VERSION=1.27.4
ARG GO_SHA256_AMD64=7226736c2339719cda28fbf3a54d71aa63bcefe376e98cef00034268dab24840
ARG GO_SHA256_ARM64=3392582988a273a87ab5043ee1b2c9c17a2c3c00580bf9326c47a2e0aaaeac92
# Exact Pi npm version (issue #14, AC-1): pinned, never @latest.
ARG PI_VERSION=1.7.0

ENV DEBIAN_FRONTEND=noninteractive
# Controller toolchain: git (supervisor shells out), ca-certificates (TLS),
# curl + xz-utils (gh/Go release download + sha256 verify in build only).
RUN apt-get update -y && \
    apt-get install -y --no-install-recommends \
        git \
        ca-certificates \
        curl \
        xz-utils \
    && rm -rf /var/lib/apt/lists/*

# --- Pinned external tools (gh + Go), sha256-verified per arch ---------------
# Both are downloaded for the target arch, verified against the pinned
# checksum, installed, then the build-time tooling (curl/xz) is removed to
# keep the runtime lean. The Go toolchain is per-arch (not copied from the
# $BUILDPLATFORM go-build stage) so it matches the runtime arch exactly.
RUN set -eu && \
    case "${TARGETARCH}" in \
      amd64) GH_SUM="${GH_SHA256_AMD64}"; GO_SUM="${GO_SHA256_AMD64}" ;; \
      arm64) GH_SUM="${GH_SHA256_ARM64}"; GO_SUM="${GO_SHA256_ARM64}" ;; \
      *) echo "unsupported arch ${TARGETARCH}" >&2; exit 1 ;; \
    esac && \
    # GitHub CLI
    curl -fsSL "https://github.com/cli/cli/releases/download/${GH_VERSION}/gh_${GH_VERSION#v}_linux_${TARGETARCH}.tar.gz" -o /tmp/gh.tar.gz && \
    echo "${GH_SUM}  /tmp/gh.tar.gz" | sha256sum -c - && \
    tar -xzf /tmp/gh.tar.gz -C /tmp && \
    install -m 0755 "/tmp/gh_${GH_VERSION#v}_linux_${TARGETARCH}/bin/gh" /usr/local/bin/gh && \
    rm -rf "/tmp/gh_${GH_VERSION#v}_linux_${TARGETARCH}" /tmp/gh.tar.gz && \
    # Go toolchain (worker variant, AC-8)
    curl -fsSL "https://go.dev/dl/go${GO_VERSION}.linux-${TARGETARCH}.tar.gz" -o /tmp/go.tar.gz && \
    echo "${GO_SUM}  /tmp/go.tar.gz" | sha256sum -c - && \
    tar -C /usr/local -xzf /tmp/go.tar.gz && \
    rm -f /tmp/go.tar.gz && \
    # Drop the build-time tooling now that both downloads are done.
    apt-get remove -y curl xz-utils && \
    apt-get autoremove -y --purge && \
    rm -rf /var/lib/apt/lists/* && \
    gh --version && \
    /usr/local/go/bin/go version

# --- Pi CLI (exact npm pin) --------------------------------------------------
# Install the exact pinned Pi version into a local project (NOT `npm install
# -g`): the project carries npm `overrides` entries pinning cross-spawn to
# ^7.0.7 and minimatch to ^11.0.8. pi-coding-agent@1.7.0 depends (via pi-mcp)
# on cross-spawn <7.0.7, which carries GHSA-ghv9-86vm-4v8m (command injection
# on Windows), and pins minimatch 11.0.3, inside the vulnerable range
# (7.4.0 - 11.0.7) of GHSA-cf2h-pxjq-68xw / GHSA-c859-jr93-m5j4 /
# GHSA-hqmv-qgp3-jx75 (fixed in 11.0.8). No fixed pi-coding-agent exists
# (1.7.0 is the latest pin), so the overrides are the only way to ship a
# fail-on-critical-Trivy-clean, npm-audit-clean image (AC-9, issue #82
# convention; issue #23 rework — the image.yml npm audit gate blocked PR #95
# on these findings). The `pi` bin is symlinked onto /usr/local/bin so PATH
# and container/smoke.sh keep working. --no-audit --no-fund keeps the build
# quiet and network-light; the npm cache is cleaned afterwards so no registry
# metadata (or credentials) is baked into a layer (AC-4).
RUN set -eu && \
    mkdir -p /opt/pi && cd /opt/pi && \
    printf '{"name":"pi-pinned","version":"1.0.0","private":true,"dependencies":{"@earendil-works/pi-coding-agent":"%s"},"overrides":{"cross-spawn":"^7.0.7","minimatch":"^11.0.8"}}\n' "${PI_VERSION}" > package.json && \
    npm install --omit=dev --no-audit --no-fund && \
    ln -sf /opt/pi/node_modules/.bin/pi /usr/local/bin/pi && \
    npm cache clean --force && \
    cd / && \
    pi --version

# --- Autopilot binary (from go-build) + entrypoint/smoke scripts -------------
# Only entrypoint.sh + smoke.sh are copied (host-side Quadlet assets in
# container/quadlet/ do not land in the image — keeps the #14 image contract
# exact). The Quadlet reference file + host smoke live in the repo only.
COPY --from=go-build /out/pi-autopilot /usr/local/bin/pi-autopilot
COPY container/entrypoint.sh container/smoke.sh /autopilot/container/

# --- Container layout and unprivileged user ----------------------------------
# /autopilot is the working root:
#   /autopilot/config   read-only config mount (config.yaml lives here)
#   /autopilot/state    read-write persistent state (state.json, worktrees,
#                       pi/agent, pi/sessions, service-secrets.env)
#   /autopilot/home     the non-root user's HOME (git config and gh
#                       credentials are written here at runtime, never baked)
ENV HOME=/autopilot/home \
    PI_CODING_AGENT_DIR=/autopilot/state/pi/agent \
    PI_CODING_AGENT_SESSION_DIR=/autopilot/state/pi/sessions \
    GOROOT=/usr/local/go \
    GOPATH=/autopilot/home/go \
    PATH=/usr/local/bin:/usr/local/go/bin:/usr/bin:/bin:/usr/local/lib/node_modules/.bin
# The node base image already defines group `node` (gid ${GID}) and user `node`
# (uid ${UID}). We repurpose those well-known ids for a purpose-named
# `autopilot` user: rename group node->autopilot, rename user node->autopilot,
# point its home at /autopilot/home, then pre-create the writable state/home
# dirs owned by that user so the entrypoint never needs root to mkdir.
RUN set -eu && \
    /usr/sbin/groupmod -n autopilot node && \
    /usr/sbin/usermod -l autopilot node && \
    /usr/sbin/usermod -d /autopilot/home autopilot && \
    mkdir -p /autopilot/state /autopilot/home /autopilot/config && \
    chown autopilot:autopilot /autopilot/state /autopilot/home && \
    # /autopilot/config is a bare root-owned placeholder: the operator bind-mounts
    # their config.yaml into it read-only. Keeping it a real (empty) directory
    # means the file mount lands cleanly at /autopilot/config/config.yaml, and
    # leaving it root-owned (not writable by the container user) makes any
    # accidental write before the mount fail closed.
    chown root:root /autopilot/config && \
    chmod 0755 /autopilot/config && \
    chmod 0700 /autopilot/home && \
    chmod 0755 /autopilot/container/entrypoint.sh /autopilot/container/smoke.sh && \
    chown -R autopilot:autopilot /autopilot/container && \
    :
USER autopilot
WORKDIR /autopilot
# Graceful shutdown: the supervisor installs signal.NotifyContext(SIGTERM)
# and CommandContext semantics; the entrypoint `exec`s pi-autopilot so the
# supervisor is PID 1 and receives SIGTERM directly on `docker stop` (AC-6).
STOPSIGNAL SIGTERM
# Clear the node base image's ENTRYPOINT (docker-entrypoint.sh) so that
# `docker run image <args>` runs <args> DIRECTLY instead of wrapping them in
# `node <args>` (which would treat a subcommand like `status` as a node module).
# With an empty exec-form ENTRYPOINT:
#   docker run ... <image> container/smoke.sh   -> runs smoke.sh directly (CI smoke)
#   docker run ... <image> sh -c '...'          -> runs sh directly (ad-hoc shell)
#   docker run ... <image>                      -> runs the default CMD (entrypoint run)
#   docker run ... <image> /autopilot/container/entrypoint.sh status
#                                                   -> a supervisor subcommand via the entrypoint
ENTRYPOINT []
CMD ["/autopilot/container/entrypoint.sh", "run"]
