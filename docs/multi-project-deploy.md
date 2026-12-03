# Multi-Project Deployment — Raspberry Controller + Mac Studio Inference (Issue #25)

The documented multi-project pilot topology: a **Raspberry Pi (Linux ARM64)
controller** runs the supervisor (git, gh, pi, Telegram); a **Mac Studio
(macOS Apple Silicon)** serves inference over a remote **oMLX**
(OpenAI-compatible) endpoint; an **optional second server** joins only via
explicit distributed coordination. Everything below is additive: single-project
deployments keep working unchanged.

## Topology

```
Raspberry Pi 4/5 (linux/arm64)          Mac Studio (macos/arm64)
┌──────────────────────────────┐        ┌──────────────────────────────┐
│ pi-autopilot (Supervisor)    │  HTTP  │ mlx_server (OpenAI-compat)   │
│  ├─ project alpha (repo A)   │ ─────► │  base_url: https://…/v1      │
│  ├─ project beta  (repo B)   │  LAN / │  api_key via ${OMLX_API_KEY} │
│  └─ workers.max_parallel: N  │ Tailscale        (port 8000/v1)       │
└──────────────┬───────────────┘        └──────────────────────────────┘
               │ (optional) shared POSIX mount (NFS)
┌──────────────▼───────────────┐
│ second server (optional)     │   distributed coordination opt-in:
│ pi-autopilot + own state dir │   coordination.mode: distributed
│ lease store on the share     │   (docs/multi-instance.md)
└──────────────────────────────┘
```

Rules of the topology:

- **One supervisor process per host** owns the whole registry (all enabled
  projects). `run` without `-project` starts the Supervisor; `workers.max_parallel`
  bounds concurrent project runners (default `1`).
- **One bot token per gateway** unless distributed coordination is configured.
  Two hosts sharing a token without coordination double-poll and double-process —
  this is split-brain by construction and must not be done (see
  `docs/multi-instance.md` for the opt-in path).
- **Inference is remote, not local, on the Pi**: point every model role at the
  Mac Studio endpoint (`provider: omlx` + `base_url`). A down Mac blocks the
  stage with the pre-flight error — there is never a silent fallback to a local
  model (the Pi has none).
- **No secrets in config**: API keys are environment references
  (`api_key: "${OMLX_API_KEY}"`); the bot token lives only in the service
  environment (`PI_AUTOPILOT_TELEGRAM_TOKEN`).

## Safe pilot configuration

Minimal two-project config on the Raspberry controller. `auto_merge: false`
is the **safe pilot default** — every PR lands open for human review; raise it
per project only after the pilot has proven the pipeline on that repository.

```yaml
version: 1
repo: ""                      # must be empty in multi mode
telegram_chat_id: 123456789
state_dir: ./autopilot-state

projects:
  - id: alpha
    repo: owner/alpha
    auto_merge: false         # safe pilot default
    check_commands: [make check]
    # models: per-role overrides (absent roles inherit the globals below)
  - id: beta
    repo: owner/beta
    auto_merge: false

models:                       # global defaults; every role points at the Mac
  investigate: { provider: omlx, base_url: https://mac-studio.tld:8000/v1, api_key: "${OMLX_API_KEY}", id: Qwen3.8-27B-4bit }
  plan:        { provider: omlx, base_url: https://mac-studio.tld:8000/v1, api_key: "${OMLX_API_KEY}", id: Qwen3.8-27B-4bit }
  implement:   { provider: omlx, base_url: https://mac-studio.tld:8000/v1, api_key: "${OMLX_API_KEY}", id: Qwen3.8-27B-4bit }
  review:      { provider: omlx, base_url: https://mac-studio.tld:8000/v1, api_key: "${OMLX_API_KEY}", id: Qwen3.8-27B-4bit }
  chat:        { provider: omlx, base_url: https://mac-studio.tld:8000/v1, api_key: "${OMLX_API_KEY}", id: Qwen3.8-27B-4bit }

allowed_models: [Qwen3.8-27B-4bit]

workers:
  max_parallel: 2             # run both projects concurrently (1 = sequential)
```

Named backends are equivalent and scale better once several roles/projects
share one endpoint:

```yaml
inference:
  backends:
    - name: mac-studio
      provider: omlx
      base_url: https://mac-studio.tld:8000/v1
      api_key: "${OMLX_API_KEY}"   # env reference, never a literal key
      max_concurrent_sessions: 2   # per-backend Pi-session cap (0 = unlimited)
```

## Capacity and concurrency knobs

The shared inference pool (issue #20) serializes Pi sessions deterministically:

| Knob | Scope | Default |
|------|-------|---------|
| `inference.backends[].max_concurrent_sessions` | per backend endpoint | `0` = unlimited |
| `projects[].max_inference_sessions` | per project | `0` = unlimited |
| `workers.max_inference` | global, all backends | `0` = unlimited |
| `workers.max_local_jobs` | registry-wide local check processes | `0` = unlimited |
| `workers.max_parallel` | concurrent project runners | `1` |

Scheduling is FIFO per backend, tie-broken by project `priority` (higher
first), then config-order project id. A Mac Studio serving a 27B model
comfortably runs ~2 concurrent sessions; set
`max_concurrent_sessions: 2` on the backend and let the pool queue the rest.
All capacities are `0 = unenforced` by construction, so a legacy config that
sets none of them behaves exactly as before.

## Pre-flight (run on the Pi before the pilot)

1. `./pi-autopilot doctor -config config.yaml`
   - `git`, `gh`, `pi` present; `GitHub: authenticated`
   - every role model `(registered)`
   - **every remote endpoint `OK`** — doctor probes `GET {base}/models` on the
     Mac Studio endpoint and rejects an unreachable endpoint or a rejected
     credential with an actionable message (down Mac ⇒ blocked stage with that
     error, never a silent local fallback).
   - plain `http` off-LAN gets a visible transport warning: prefer Tailscale or
     an HTTPS reverse proxy for the oMLX endpoint.
2. `./pi-autopilot status -config config.yaml -project alpha` (per project).
3. Send `/projects` in Telegram: both projects listed, pool section present.

## Operator smoke checklist (multi-project)

Full stage-by-stage pipeline: `docs/smoke-test-checklist.md`
(section "Multi-project smoke" covers this topology). The multi-project-specific
checks:

- [ ] `/projects` lists every enabled project with its issue, phase, and pool.
- [ ] Two projects with the **same issue number** process independently:
      `state.json`, artifacts, sessions and worktrees stay under each
      project's own tree (`<state_dir>/<id>/`); no cross-project file appears.
- [ ] One project's failure (e.g. provider outage for its model) blocks **only
      that project** with a scoped error in its own state; the sibling keeps
      working.
- [ ] Restart: stop the service, restart it; every project resumes from its own
      durable state; completed handoffs are not replayed.
- [ ] `auto_merge` stayed `false` for the pilot: every PR is open for manual
      review after green CI.
- [ ] With a second server (distributed opt-in): exactly one instance polls the
      bot; one issue is processed by at most one instance; the fenced instance
      performs no repository work until `/retry` — see `docs/multi-instance.md`
      for the runbook.

## Optional second server (coordinated)

A second host joins **only** with explicit distributed coordination
(`coordination.mode: distributed`, shared POSIX `fs` store on a mount both
hosts can `flock`, e.g. NFS). Startup is fail-closed: an unusable store aborts
startup — there is never a silent standalone fallback. Lease semantics:
exactly one instance polls `getUpdates` per bot token, one instance processes a
given repository/issue, and a stale owner is fenced before any GitHub mutation.
Full semantics, recovery and rollback: `docs/multi-instance.md`.

Without coordination, the second server must use a **distinct bot token** and
its own repositories/projects — never the same token.

## Rollback

- Multi → single: delete `projects:` (and `inference:`/`workers:`); the legacy
  top-level scalars define the single project again. Per-project state trees
  (`<state_dir>/<id>/`) remain on disk untouched.
- Distributed → standalone: remove the `coordination:` section and restart;
  the lease store becomes inert (standalone does not read it).
- Nothing in this path rewrites `config.yaml`, moves state without a backup, or
  changes the immutable per-issue merge policy.
