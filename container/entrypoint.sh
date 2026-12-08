#!/bin/sh
# Pi Autopilot container entrypoint (issue #14).
#
# Runs as the image's unprivileged user (autopilot). Responsibilities:
#   1. Fail closed when the config mount or state dir is not usable, with an
#      actionable message (no silent defaults).
#   2. Scope `git safe.directory` to the supervisor worktrees root and its
#      direct children — NEVER the global `*` wildcard (AC-7).
#   3. Load the owner-only service-secrets.env from the state volume if
#      present (the same file `pi-autopilot service install` writes on a host;
#      in the container the operator mounts it under /autopilot/state).
#   4. `exec` the supervisor so it becomes PID 1 and receives SIGTERM directly
#      on `docker stop` (graceful shutdown, AC-6).
#
# POSIX sh: no bashisms. The script is intentionally small and deterministic.
set -eu

CONFIG_DIR=/autopilot/config
STATE_DIR=/autopilot/state
WORKTREES_DIR="${STATE_DIR}/worktrees"

log() { printf 'entrypoint: %s\n' "$*" >&2; }
fail() { printf 'entrypoint: ERROR: %s\n' "$*" >&2; exit 1; }

# --- 1. Config + state preconditions (fail closed) --------------------------
[ -f "${CONFIG_DIR}/config.yaml" ] || fail "config not found at ${CONFIG_DIR}/config.yaml. Mount your config.yaml read-only at ${CONFIG_DIR} (e.g. docker run -v ./config.yaml:${CONFIG_DIR}/config.yaml:ro ...)."
[ -d "${STATE_DIR}" ] || fail "state dir ${STATE_DIR} is missing; it must be a bind/volume mount (rw)."
touch "${STATE_DIR}/.write-test-$$" 2>/dev/null || fail "state dir ${STATE_DIR} is not writable; mount it read-write."
rm -f "${STATE_DIR}/.write-test-$$"

# --- issue #150: state_dir must not resolve under the read-only config mount ---
# The portable one-file config uses:
#   state_dir: "${PI_AUTOPILOT_STATE_DIR:-./autopilot-state}"
# When PI_AUTOPILOT_STATE_DIR is unset that expands to the RELATIVE default
# ./autopilot-state. The supervisor resolves that portable default to the
# persistent state mount (/autopilot/state), but any OTHER relative value
# resolves against the read-only config dir (/autopilot/config) and would
# otherwise fail mid-startup with a raw "read-only file system". Compute the
# effective value here exactly like the supervisor's env expansion (sh expands
# ${VAR} / ${VAR:-default} against the container environment) and fail early
# with an actionable message before the supervisor starts. The supervisor's
# own resolver (internal/autopilot/statedir.go) remains authoritative; this
# guard only adds an earlier, bounded, human-readable failure.
STATE_DIR_RAW="$(sed -n 's/^state_dir:[[:space:]]*//p' "${CONFIG_DIR}/config.yaml" 2>/dev/null | head -n 1 | tr -d '\r' | sed -e 's/[[:space:]]*$//' -e 's/^"\(.*\)"$/\1/' -e "s/^'\(.*\)'\$/\1/" || true)"
if [ -n "$STATE_DIR_RAW" ]; then
    # Best-effort env expansion; on any failure fall back to the raw value
    # (the supervisor re-checks authoritatively and reports the exact cause).
    # shellcheck disable=SC2046  # deliberate: expand ${VAR} / ${VAR:-default}
    STATE_DIR_EFF="$(sh -c "printf '%s' \"$STATE_DIR_RAW\"" 2>/dev/null || true)"
    [ -n "$STATE_DIR_EFF" ] || STATE_DIR_EFF="$STATE_DIR_RAW"
    case "$STATE_DIR_EFF" in
        ./autopilot-state|autopilot-state)
            # Portable default with the env var unset: the supervisor resolves
            # it to the persistent state mount.
            STATE_DIR_EFF="/autopilot/state"
            ;;
        /*)
            : # absolute: as-is
            ;;
        *)
            # Other relative values resolve against the config dir.
            STATE_DIR_EFF="/autopilot/config/$STATE_DIR_EFF"
            ;;
    esac
    case "$STATE_DIR_EFF" in
        /autopilot/config|/autopilot/config/*)
            fail "state_dir resolves to $STATE_DIR_EFF under the read-only config mount; set state_dir to an absolute path under /autopilot (e.g. /autopilot/state) or export PI_AUTOPILOT_STATE_DIR, and bind-mount a read-write state volume to /autopilot/state"
            ;;
    esac
fi

# Ensure the managed Pi directories exist inside the state volume (the
# supervisor would also create them, but pre-seeding makes first-run
# ownership explicit for the unprivileged user).
mkdir -p "${STATE_DIR}/pi/agent" "${STATE_DIR}/pi/sessions" "${WORKTREES_DIR}" 2>/dev/null || log "note: could not pre-create state subdirs (supervisor will retry)"

# --- 2. Scoped git safe.directory (never global *) --------------------------
# Pre-populated volumes often carry host-owned files, which makes git report
# "dubious ownership" for the unprivileged container user. We scope safe
# directories to the worktrees root and each direct child (issue-N) — not to
# `*` — so a compromised host file outside the worktree tree cannot be
# silently trusted by git (AC-7). If the user is expected to `chown` the
# volume to the container UID, this still helps mixed-ownership layouts.
if [ -d "${WORKTREES_DIR}" ]; then
    git config --global --add safe.directory "${WORKTREES_DIR}" 2>/dev/null || true
    for d in "${WORKTREES_DIR}"/*/; do
        [ -d "$d" ] || continue
        git config --global --add safe.directory "${d%/}" 2>/dev/null || true
    done
fi

# --- 3. Owner-only service secrets (runtime only, never baked) ---------------
# `pi-autopilot service install` on a host writes <state_dir>/service-secrets.env
# (mode 0600) with the bot token + any operator-added KEY=VALUE lines. In the
# container the operator mounts this file under the state volume; we source it
# so the supervisor sees the same credentials as a host service would. This
# is the ONLY path credentials enter the process — never an image layer.
SECRETS="${STATE_DIR}/service-secrets.env"
if [ -f "${SECRETS}" ]; then
    # Enforce owner-only if the container can check it; a non-0600 file is a
    # host operator error we surface rather than silently accepting.
    if [ "$(stat -c '%a' "${SECRETS}" 2>/dev/null)" != "600" ]; then
        log "warning: ${SECRETS} is not mode 0600; chmod 600 it to avoid leaking the token"
    fi
    # set -a exports every KEY=VALUE so the exec'd supervisor sees the same
    # credentials a host service would (PI_AUTOPILOT_TELEGRAM_TOKEN, operator-
    # added provider keys, ...). Without it the sourced variables stay in the
    # shell's scope and never reach the child process.
    set -a
    . "${SECRETS}"
    set +a
fi

# --- 4. exec the supervisor (PID 1, direct SIGTERM) --------------------------
# The first positional arg is the action (default handled by CMD is `run`).
# `exec` replaces the shell so pi-autopilot is PID 1: `docker stop` sends
# SIGTERM straight to the supervisor, which signals its Pi/git/gh children
# via CommandContext and persists state before exiting (AC-6).
ACTION="${1:-run}"
shift || true
exec pi-autopilot "${ACTION}" -config "${CONFIG_DIR}/config.yaml" "$@"
