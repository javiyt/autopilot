#!/bin/sh
# Pi Autopilot image smoke test (issue #14, AC-2/AC-8).
#
# Runs as the image's unprivileged user under `docker run --read-only --tmpfs /tmp`.
# It asserts the controller image is usable: the binary is non-root, every
# bundled tool (git, gh, pi, go, node, npm) is present and executable, and the
# supervisor self-diagnoses (PATH-only brief doctor). Any failure exits
# non-zero so the CI gate is fail-closed.
#
# This script performs NO network calls and never requires credentials: it is a
# launch smoke, not a full `doctor` (the full doctor needs gh auth + a reachable
# remote inference endpoint, which are operator/runtime concerns).
set -eu

fail() { printf 'smoke: FAIL: %s\n' "$*" >&2; exit 1; }
ok()   { printf 'smoke: ok:   %s\n' "$*"; }

# --- AC-2: unprivileged ------------------------------------------------------
UID_NOW="$(id -u)"
[ "$UID_NOW" != "0" ] || fail "smoke is running as root (uid=0); the image must run unprivileged"
ok "running as unprivileged user uid=${UID_NOW}"

# --- AC-2: controller binary --------------------------------------------------
command -v pi-autopilot >/dev/null 2>&1 || fail "pi-autopilot not on PATH"
pi-autopilot version >/dev/null 2>&1 || fail "pi-autopilot version exited non-zero"
ok "pi-autopilot version:\n$(pi-autopilot version)"

# --- AC-2: git ----------------------------------------------------------------
command -v git >/dev/null 2>&1 || fail "git not on PATH"
git --version >/dev/null 2>&1 || fail "git --version exited non-zero"
ok "$(git --version)"

# --- AC-2: gh ------------------------------------------------------------------
command -v gh >/dev/null 2>&1 || fail "gh not on PATH"
gh --version >/dev/null 2>&1 || fail "gh --version exited non-zero"
ok "$(gh --version | head -n1)"

# --- AC-2: pi (exact npm pin) --------------------------------------------------
command -v pi >/dev/null 2>&1 || fail "pi not on PATH"
pi --version >/dev/null 2>&1 || fail "pi --version exited non-zero"
ok "pi $(pi --version)"
# pi --list-models needs a writable managed agent dir (it mkdirs the trust
# store + registry). In this read-only smoke the only writable path is /tmp, so
# point PI_CODING_AGENT_DIR at a /tmp sandbox for this assertion only — the
# image default (/autopilot/state/pi/agent) is exercised by a normal run where
# the state volume is read-write. With no models.json the listing must exit
# cleanly (empty/registry listing), not crash.
PI_SANDBOX="$(mktemp -d /tmp/smoke-pi.XXXXXX)"
PI_CODING_AGENT_DIR="$PI_SANDBOX" PI_CODING_AGENT_SESSION_DIR="$PI_SANDBOX/sessions" \
    pi --list-models >/dev/null 2>&1 || fail "pi --list-models exited non-zero with no configured models"
rm -rf "$PI_SANDBOX"
ok "pi --list-models exited cleanly (no configured models)"

# --- AC-8: worker toolchain (go + node + npm) ----------------------------------
command -v go >/dev/null 2>&1 || fail "go not on PATH (worker variant toolchain)"
go version >/dev/null 2>&1 || fail "go version exited non-zero"
ok "$(go version)"
command -v node >/dev/null 2>&1 || fail "node not on PATH"
node --version >/dev/null 2>&1 || fail "node --version exited non-zero"
ok "node $(node --version)"
command -v npm >/dev/null 2>&1 || fail "npm not on PATH"
npm --version >/dev/null 2>&1 || fail "npm --version exited non-zero"
ok "npm $(npm --version)"

# --- AC-2: PATH-only brief doctor (no creds, no network) -----------------------
# doctor --brief reports platform + git/gh/pi presence only; it never probes
# gh auth, endpoints or a model, so it must pass in an empty image. A missing
# tool would be reported, not crash — but here every tool is present.
out="$(pi-autopilot doctor --brief)" || fail "pi-autopilot doctor --brief exited non-zero"
printf '%s\n' "$out"
case "$out" in
    *"git: not-found"*)    fail "brief doctor reports git not-found" ;;
    *"gh: not-found"*)     fail "brief doctor reports gh not-found" ;;
    *"pi: not-found"*)     fail "brief doctor reports pi not-found" ;;
esac
ok "brief doctor: all tools resolved (no not-found)"

# --- AC-7: scoped safe.directory (no global *) ---------------------------------
# The entrypoint scopes safe.directory to the worktrees root + direct children.
# Here we just assert git works on a fresh repo under the writable /tmp so the
# "dubious ownership" path is exercised without needing a mounted state volume.
SAMPLE="$(mktemp -d /tmp/smoke-git.XXXXXX)"
git init -q "$SAMPLE" 2>/dev/null || fail "git init failed in /tmp"
( cd "$SAMPLE" && git config user.email s@localhost && git config user.name s \
    && git commit -q --allow-empty -m init && git status >/dev/null ) || fail "git status failed in fresh /tmp repo"
rm -rf "$SAMPLE"
ok "git init/commit/status on a fresh repo works (safe.directory not blocking)"

printf 'smoke: PASS: all controller-image smoke assertions succeeded\n'
