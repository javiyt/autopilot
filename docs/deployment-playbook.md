# Deployment Playbook — Raspberry Pi (controller) + Mac Studio (inference)

End-to-end setup for the canonical remote-inference topology:

- **Controller**: Raspberry Pi 4/5 running Raspberry Pi OS 64-bit (`linux/arm64`)
- **Inference**: Mac Studio (Apple Silicon) serving an MLX model via an OpenAI-compatible server (`mlx_server`)

The supervisor never runs model inference locally on the Pi. All model calls go to the Mac over the LAN (or Tailscale). See the README *Remote inference: Raspberry Pi (Linux ARM64) → Mac Studio* section for the behavioral contract; this playbook is the procedural guide.

## 1. Prerequisites

### Mac Studio (inference host)

- macOS with MLX-compatible model downloaded (e.g. `Qwen3.8-27B-4bit`)
- `mlx_server` (or any OpenAI-compatible MLX server) installed
- The model must answer `GET /models` (the model catalog endpoint)
- A dedicated API-key environment variable set for the server process

### Raspberry Pi (controller host)

- Raspberry Pi OS 64-bit (linux/arm64)
- `git` and `gh` (GitHub CLI, authenticated: `gh auth status`)
- `pi` (the coding agent, <https://pi.dev>) installed
- For the **container path**: rootless `podman` with Quadlet support (`podman quadlet --help` must work)
- For the **native path**: nothing beyond the above (the Go binary is self-contained)

### Shared

- A Telegram bot (via @BotFather) with a token
- Network reachability: the Pi must reach the Mac's inference port (LAN or Tailscale)

## 2. Mac Studio: serve the MLX model

```bash
# Serve the model on port 8000 with an API key
export OMLX_API_KEY='your-mac-inference-api-key'
mlx_server --model /path/to/model --port 8000
```

> **Transport**: `http://` on a trusted private LAN is acceptable but flagged by `doctor`.
> Prefer a Tailscale private network (`https://` or `http://100.64.x.x` range) or an
> `https` reverse proxy. The doctor appends a visible transport warning for plain
> `http://` off-LAN endpoints.

The Mac process should be its own long-running service (launchd, systemd, or a
terminal session). It must answer `GET http://<mac-host>:8000/v1/models` with the
model catalog.

## 3. Raspberry Pi: one-portable config

Create a single `config.yaml` that works both natively and in the container:

```yaml
repo: OWNER/REPO
state_dir: "${PI_AUTOPILOT_STATE_DIR:-./autopilot-state}"

# Models: point every role at the remote Mac
models:
  investigate:
    provider: omlx
    base_url: https://<mac-host>:8000/v1
    api_key: "${OMLX_API_KEY}"
    id: Qwen3.8-27B-4bit
    thinking: low
  plan:
    provider: omlx
    base_url: https://<mac-host>:8000/v1
    api_key: "${OMLX_API_KEY}"
    id: Qwen3.8-27B-4bit
    thinking: medium
  implement:
    provider: omlx
    base_url: https://<mac-host>:8000/v1
    api_key: "${OMLX_API_KEY}"
    id: Qwen3.8-27B-4bit
    thinking: "off"
  review:
    provider: omlx
    base_url: https://<mac-host>:8000/v1
    api_key: "${OMLX_API_KEY}"
    id: Qwen3.8-27B-4bit
    thinking: low
  chat:
    provider: omlx
    base_url: https://<mac-host>:8000/v1
    api_key: "${OMLX_API_KEY}"
    id: Qwen3.8-27B-4bit
    thinking: low

# Models allowed via Telegram /use
allowed_models:
  - Qwen3.8-27B-4bit

# Telegram
telegram_chat_id: 0  # replace via pi-autopilot discover-chat

# Checks
check_commands:
  - go vet ./...
  - go test ./...

auto_merge: false
```

Key points:

- `state_dir: "${PI_AUTOPILOT_STATE_DIR:-./autopilot-state}"` — the Quadlet unit
  sets `PI_AUTOPILOT_STATE_DIR=/autopilot/state`; natively the env var is unset
  and the relative default `./autopilot-state` resolves against the config dir.
  One file, both deployments.
  Since issue #150 the supervisor also resolves this deterministically in the
  container: an omitted `state_dir` or the portable default resolves to
  `PI_AUTOPILOT_STATE_DIR` when set, else `/autopilot/state` — never a path
  under the read-only config mount `/autopilot/config`. Any other relative value
  resolves against the config dir and is rejected at startup with an actionable
  error (see section 10).
- `api_key: "${OMLX_API_KEY}"` — environment reference, never a literal. The
  value is resolved from the Pi's environment at request time.
- `base_url` — the Mac's LAN/Tailscale address. `https://` preferred; plain
  `http://` on a trusted private LAN is flagged by doctor.

Set the environment on the Pi:

```bash
export PI_AUTOPILOT_TELEGRAM_TOKEN='your-bot-token'
export OMLX_API_KEY='your-mac-inference-api-key'
```

## 4. Model discovery and managed Pi registry

The supervisor uses an isolated Pi installation under `state_dir`. Before first
run, sync and validate:

```bash
# Sync the managed (isolated) Pi installation from config.yaml (idempotent)
./pi-autopilot setup -config config.yaml

# Validate: probes every remote endpoint (GET /models), checks model IDs,
# reports key sources (never key values)
./pi-autopilot doctor -config config.yaml
```

`doctor` exits **non-zero** when a remote endpoint is unreachable or rejects the
credential. It prints a **WARNING** (not a failure) when a model ID is missing
from an otherwise-reachable catalog. Run it before each production run and
before `service install` / `container install` (both run it as a fail-closed
pre-enable gate).

Discover the Telegram chat ID:

```bash
# Send /start to your bot first, then:
./pi-autopilot discover-chat
```

## 5. Native systemd path (Raspberry Pi)

### 5.1 Install

```bash
# Verify the binary matches this host (expected: GOOS=linux GOARCH=arm64)
./pi-autopilot version

# Full pre-flight (git/gh/pi presence, gh auth, managed Pi + models, key
# sources, remote endpoints). Fails closed before writing anything.
./pi-autopilot doctor -config config.yaml

# Sync managed Pi registry
./pi-autopilot setup -config config.yaml

# Install the user-level systemd service (writes unit + owner-only secret file,
# enables + starts). The token is stored in state_dir/service-secrets.env
# (mode 0600), never inlined in the unit.
export PI_AUTOPILOT_TELEGRAM_TOKEN='your-bot-token'
./pi-autopilot service install -config config.yaml

# Verify
./pi-autopilot service status -config config.yaml
```

Preview without applying: `./pi-autopilot service install -config config.yaml -dry-run`

### 5.2 Upgrade

```bash
# Replace the binary (e.g. extract a new release tarball)
tar -xzf pi-autopilot-v<V>-linux-arm64.tar.gz -C pi-autopilot/

# Re-run install: re-points the unit at the new executable, rewrites the
# secret file (token line only, other KEY=VALUE lines preserved), restarts.
./pi-autopilot/pi-autopilot service install -config config.yaml
```

### 5.3 Rollback

```bash
# Restore the previous binary and re-install (same as upgrade)
./pi-autopilot/pi-autopilot service install -config config.yaml
```

The state dir (`state.json`, worktrees, `service-secrets.env`) is untouched by
upgrade/rollback.

### 5.4 Reboot recovery

1. One-time: `loginctl enable-linger` — the user's systemd session starts at
   boot without a login session.
2. `systemctl --user is-enabled pi-autopilot.service` → `enabled` (set by
   `service install`).
3. After reboot: `systemctl --user status pi-autopilot.service` → `active (running)`.
4. `./pi-autopilot status -config config.yaml` → the supervisor resumed
   `state.json` (phase/issue survive reboot; the flock is re-acquired at start).
5. If the unit is `failed`: `journalctl --user -u pi-autopilot.service` for the
   cause.

## 6. Container path (rootless Podman Quadlet, Raspberry Pi)

### 6.1 Install

```bash
# 1. Load the image locally. Either:
#    a. Pull the published release image (pin the immutable digest from release notes):
podman pull ghcr.io/<owner>/pi-autopilot@sha256:<digest>
#    b. Load a locally built image:
podman image load -i pi-autopilot-release.tar

# 2. Use the one-portable config (section 3).

# 3. Install the Quadlet unit (renders the unit 0600, enables + starts the
#    container under the systemd user manager).
./pi-autopilot container install -config config.yaml -image <image-ref>

# 4. Enable linger so the container starts at boot without a login session.
loginctl enable-linger
```

The image ref is the `podman` reference: for a GHCR pull it is
`ghcr.io/<owner>/pi-autopilot@sha256:<digest>`; for a locally loaded image it is
the tag (e.g. `pi-autopilot:ci`).

`container install` is fail-closed: it runs the full `doctor` pre-enable gate
and the takeover gate (refuses when the native `pi-autopilot.service` unit is
present).

Preview without applying: `./pi-autopilot container install -config config.yaml -image <image-ref> -dry-run`

### 6.2 Upgrade

```bash
# Update: re-point the unit at a new image ref, reload + restart.
# The state volume (state.json, worktrees, service-secrets.env) is untouched.
./pi-autopilot container update -config config.yaml \
  -image ghcr.io/<owner>/pi-autopilot@sha256:<new-digest>
```

### 6.3 Rollback

```bash
# Restore the previous image ref (tracked in state_dir/container-image.json).
./pi-autopilot container rollback -config config.yaml
```

### 6.4 Reboot recovery

1. `loginctl enable-linger` (one-time).
2. `systemctl --user is-enabled autopilot.service` → `enabled`.
3. After reboot: `systemctl --user status autopilot.service` → `active (running)`.
4. `./pi-autopilot status -config config.yaml` → resumed.
5. If `failed`: `journalctl --user -u autopilot.service` for the cause. The
   unit has `StartLimitIntervalSec=60` / `StartLimitBurst=5` so a lock-losing
   container restarts at a bounded rate.

## 7. Native ↔ container switchover

The two deployments share the same state dir + flock (`<state_dir>/supervisor.lock`).
To switch:

1. **Stop** the current deployment:
   - Container: `./pi-autopilot container stop`
   - Native: `./pi-autopilot service stop`
2. **Uninstall** it:
   - Container: `./pi-autopilot container uninstall -config config.yaml`
   - Native: `./pi-autopilot service uninstall -config config.yaml`
3. **Install** the other:
   - `./pi-autopilot service install -config config.yaml` (native)
   - `./pi-autopilot container install -config config.yaml -image <ref>` (container)

The takeover gate enforces step 2: it refuses if the other deployment's unit is
still present. The runtime flock guarantees that even a mis-configuration that
skips step 2 cannot run two supervisors over the same state dir — the second
one fails at start.

## 8. Post-deployment verification

```bash
# 1. Confirm the binary matches the host
./pi-autopilot version
# Expected: pi-autopilot v<V>\ncommit=<sha>\nGOOS=linux GOARCH=arm64

# 2. Confirm the service/container is running
./pi-autopilot service status -config config.yaml    # native
./pi-autopilot container status -config config.yaml  # container (reports unit state + lock held/free)

# 3. Full doctor (probes the Mac endpoint, validates models, reports key sources)
./pi-autopilot doctor -config config.yaml

# 4. Check state
./pi-autopilot status -config config.yaml
# Expected: Repository, Issue, Stage, Paused, Error, Updated

# 5. First run: send /begin in Telegram
#    /begin OWNER/REPO
```

## 9. Tailscale / https vs plain-http decision

| Scenario | Recommendation |
|---|---|
| Mac on the same LAN, no external exposure | `http://<mac-lan-ip>:8000/v1` (flagged by doctor; acceptable on a trusted private LAN) |
| Mac reachable via Tailscale | `https://<tailscale-host>:8000/v1` or `http://100.64.x.x:8000/v1` (private range, no warning) |
| Mac behind a reverse proxy | `https://<public-host>/v1` (TLS at the proxy) |
| Mac on a different network | Tailscale or a VPN; plain `http://` across networks is **not** recommended |

The doctor appends a transport warning for plain `http://` off-LAN endpoints.
The key travels only to the declared endpoint and never to logs, `models.json`,
argv, or Telegram output.

## 10. Troubleshooting

### 10.1 `state_dir` resolves under the read-only config mount (issue #150)

Symptom — the container fails at startup (supervisor or entrypoint) with a
message like:

```
entrypoint: ERROR: state_dir resolves to /autopilot/config/autopilot-state under the read-only config mount; set state_dir to an absolute path under /autopilot (e.g. /autopilot/state) or export PI_AUTOPILOT_STATE_DIR, and bind-mount a read-write state volume to /autopilot/state
```

or the Go resolver's equivalent:

```
container state_dir /autopilot/config/autopilot-state is not writable: mkdir /autopilot/config/autopilot-state: read-only file system
```

Cause: the portable config's relative `state_dir` default (after the
`PI_AUTOPILOT_STATE_DIR` env reference is unset) resolved against the read-only
config mount `/autopilot/config` instead of the persistent state volume.

Fix (pick one, in order of preference):

1. Use the portable env reference and let the unit set the variable:
   `state_dir: "${PI_AUTOPILOT_STATE_DIR:-./autopilot-state}"` — the Quadlet
   unit sets `PI_AUTOPILOT_STATE_DIR=/autopilot/state`, so the effective value
   is the persistent mount on both native and container deployments.
2. Explicit absolute path: `state_dir: /autopilot/state` (must stay under
   `/autopilot` and be writable).
3. Export `PI_AUTOPILOT_STATE_DIR` in the unit's `Environment=` and reference it.

Then bind-mount a read-write volume to `/autopilot/state` (the Quadlet unit
already declares `Volume=autopilot-state.volume:/autopilot/state`). The
supervisor validates the effective state dir before any state mutation, so a
mis-configured path fails immediately with the message above — never a raw
`read-only file system` mid-run, and never a credential value in the message.

### 10.2 Persistent state across container restart/recreate

The state volume (`autopilot-state.volume` for Quadlet) is reattached on every
restart and recreate; `state.json`, worktrees, `service-secrets.env` and the
managed Pi install must survive. Verify after a restart:

```bash
podman exec pi-autopilot test -f /autopilot/state/supervisor.lock
```

The CI volume round-trip (`.github/workflows/image.yml`) and the Quadlet host
smoke (`container/quadlet/smoke.sh`, step 4b) assert this on every PR.
