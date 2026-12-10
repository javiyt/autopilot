# Multi-Project Configuration Registry (Issues #18 / #19)

Autopilot supports a backward-compatible multi-project configuration registry.
One `config.yaml` can define multiple independent projects, each with its own
repository, milestone, label, state directory, check commands, merge policy,
and model overrides.

## Key Constraint

**One supervisor process runs the whole registry (issue #19).** In multi mode
without a `-project` selection, `run` starts a `Supervisor` that materializes one
runner per enabled project and runs them concurrently, bounded by
`workers.max_parallel` (default `1` = single-runner behavior until the operator
raises the knob). Each project runner is fully isolated: its own state dir,
`state.json`, per-project `supervisor.lock`, worktree, artifacts, managed Pi
registry and session logs, triage queue, and retry counters. Two projects with
the same issue number never share files, state, logs or commands (AC-1).

A single project's failure or pause is recorded in its own state and never
blocks a sibling project's Git/GitHub work (AC-2). On restart, every project
runner reconstructs from its own state dir and reconciles its own completed
handoffs independently — no completed handoff is replayed (AC-3).

## Schema Overview

```yaml
version: 1            # optional; absent = 1; only 1 is supported

# Legacy single-project scalars (global defaults in multi mode)
repo: ""              # MUST be empty in multi mode
milestone: ""
label: ""
state_dir: ./autopilot-state

projects:             # absent/empty = legacy mode
  - id: alpha
    repo: owner/alpha
    # ... see per-project fields below

inference:
  backends:           # named endpoints referenced by project model profiles
    - name: mac-studio
      provider: omlx
      base_url: https://mac-studio:8000/v1
      api_key: "${OMLX_API_KEY}"

workers:
  max_parallel: 1     # enforced by the Supervisor: bounds concurrent project runners
```

## Mode Rules

| Condition | Mode | Behavior |
|-----------|------|----------|
| `projects` absent/empty | **Legacy** | Exact current behavior. Top-level scalars define the single project. |
| `projects` non-empty | **Multi** | Top-level `repo` must be empty. `manual_repo`/`manual_milestone` rejected. Top-level scalars act as global defaults. |

## Per-Project Fields

| Field | Type | Default | Notes |
|-------|------|---------|-------|
| `id` | string | **required** | Stable alias `[A-Za-z0-9_-]+`; unique, case-sensitive |
| `repo` | string | **required** | `owner/name` format |
| `milestone` | string | inherit global | `""` = inherit |
| `label` | string | inherit global | `""` = inherit |
| `priority` | int | 0 | `>= 0`; tie-breaks the shared backend pool's waiter queue (higher first, then config-order project id) |
| `enabled` | bool | `true` | `false` = paused; excluded from auto-selection |
| `state_dir` | string | `<global state_dir>/<id>` | Relative to config dir |
| `check_commands` | []string | inherit global | Empty list = inherit |
| `auto_merge` | bool | inherit global | `null`/absent = inherit |
| `models` | map | inherit global | Per-role override; absent roles inherit |
| `web_research` | object | inherit global | Per-project web research override (issue #65); zero sub-fields inherit, set sub-fields override. See below |

## Per-Project Web Research Policy (issue #65)

Each project may override the global `web_research` block field-by-field:

```yaml
web_research:
  enabled: true
  allowed_roles: [investigate, plan]
  search:
    backend: searxng
    backend_url: http://searxng:8080
  per_task_provider_budget: 5
  cache:
    ttl_seconds: 300

projects:
  - id: alpha
    repo: owner/alpha
    # no block: inherits the global web_research verbatim
  - id: beta
    repo: owner/beta
    web_research:
      allowed_roles: [investigate]        # subset of the global grant
      search:
        backend_url: http://searxng-beta:8080
        api_key: "${SEARXNG_BETA_API_KEY}" # ${VAR} reference or literal (child env only)
      per_task_provider_budget: 3          # beta's own budget
      cache:
        ttl_seconds: 120                   # beta's own cache TTL
      # enabled: false                     # opt beta out entirely
```

Isolation guarantees (concurrent projects never share research state):

- **Budgets**: `per_task_provider_budget` is per project and per research
  task; provider calls are consumed inside the project's own router, so one
  project can never draw down a sibling's budget.
- **Cache & evidence**: the result cache lives at
  `<project state_dir>/webresearch/cache/cache.json` and its keys mix in the
  project id — projects never serve or overwrite each other's entries.
- **Guard state**: the reliability guard ledger
  (`<project state_dir>/webresearch/providers.json`) is per project state
  tree.
- **Credentials**: a project `search.api_key` follows the same `${VAR}`
  raw-capture rule as the global key — an env reference passes through the
  inherited environment, a literal key is injected into the Pi child
  environment only (never argv, disk or logs). Runtime-added registry
  entries carry **no** overrides, so no credential can reach `registry.json`.
- **Session identity**: each stage session gets its own loopback sidecar
  with a fresh random bearer token, and the camofox backend mints one random
  browser-session id per router — sessions of different projects (or of the
  same project's different stages) never share tab/session state.

Security invariant — **overrides can narrow, never silently widen** the
global policy (enforced at config load, fail closed):

| Surface | Rule |
|---------|------|
| `allowed_roles` | Must be a subset of the global grant (a project cannot grant a role the global block withholds) |
| `http_exceptions` | Every entry must already appear in the global allowlist (no new plain-http hosts) |
| `fetch_max_bytes` | May only lower the global fetched-body bound |
| `enabled` | The feature gate is global: `web_research.enabled: false` forbids project overrides; a project may opt out with `enabled: false` |
| Reliability fields (issue #60) | Not overridable — guard/rate-limit policy stays global (an unknown key in a project override rejects the config via `KnownFields`) |

The merged per-project block passes the same `validateWebResearch` rules as
a global config (ranges, backend allowlist, fallback enum, read-only roles);
errors name the offending project.

## Resolution Order

Per project, field-by-field:

1. **Explicit project field** (non-zero / non-nil / non-empty)
2. **Global default** (top-level scalar in the same file)
3. **Built-in default** (existing `ReadConfig` defaults, e.g. `poll_seconds: 60`)

### Model Merge

Per-role: a project model entry wins **wholesale** for that role. Roles absent
in the project inherit the global profile. `triage`/`verify` inheritance rules
and the platform guard (`validateModelsForPlatform`) run **after** merge, on
the effective config.

### Backend References

A project model profile can reference a named backend from `inference.backends`:

```yaml
models:
  plan:
    backend: mac-studio
    id: Qwen3.8-27B-4bit
    thinking: high
```

This fills `provider`, `base_url`, and `api_key` from the backend entry.
A profile **cannot** mix `backend:` with an explicit `provider` or `base_url`
(ambiguity is a config bug → error).

### State Directory

Per-project `state_dir` defaults to `<global state_dir>/<id>`. Per-project
worktree (`<state_dir>/worktrees`) and `supervisor.lock`/`state.json` are
therefore isolated per project.

## Project Selection & Execution

```bash
# Run the whole registry (all enabled projects) under one Supervisor.
# Independent projects proceed concurrently, bounded by workers.max_parallel.
pi-autopilot run -config config.yaml

# Narrow to one project: a single runner, legacy-equivalent behavior.
pi-autopilot run -config config.yaml -project alpha

# Other commands (triage/status/doctor/setup) keep the #18 rule:
# -project is required unless exactly one project is enabled.
pi-autopilot status -config config.yaml -project alpha
```

`run` *widens* the #18 "cannot auto-select" rule for itself only: without
`-project`, a multi-project config runs **all** enabled projects under the
Supervisor. The single-project commands (`triage`/`status`/`doctor`/`setup`)
still fail closed when more than one project is enabled and no `-project` is
given.

## Telegram Routing (issue #22: project-scoped commands and notifications)

The Supervisor shares ONE Telegram bot with a single persisted polling cursor
(`<state_dir>/supervisor.json`). All Telegram traffic is serialized by that
single poll loop and routed by `Supervisor.route`, which:

1. Applies the registry-wide `authorized_user_id` allowlist gate first — an
   unauthorized user is answered once and never reaches any command, read-only
   or otherwise (AC-3).
2. Handles **registry-level commands** before any project-id stripping:

| Command | Scope | Behavior |
|---------|-------|----------|
| `/projects` | registry | Lists every project: alias, repo, issue (number + title), phase, paused/blocked reason, then the shared inference backend pool (held slots, waiters). Never prints credentials, recovery-prompt content or chat history. |
| `/status all` | registry | Full registry status: each project's self-describing `/status` (alias + repo header, issue, phase, models, backends) plus the pool section. |
| `/select <id>` | per user | Sets the caller's default project for unqualified commands. Session-scoped (in memory): a restart reverts to the no-selection guard, which is the safe direction. Bare `/select` reports the current selection. |
| `/pause all` | registry | Pauses **every** project. Multi-project registries require a second step: reply `confirm pause all` (10-minute TTL, same user, single in-flight). Single-project registries execute immediately. |
| `/resume all` | registry | Resumes every project directly (it only un-pauses) and voids any pending `/pause all` confirmation. |
| `/help` | registry | The registry command matrix plus the trailing-id syntax. |

3. Routes per-project commands by the **trailing project-id token**, e.g.
   `/status alpha`, `/pause beta`, `/use plan 2 alpha`, `/fix <prompt> alpha`
   — the id always goes **last** (a prompt ending in a known id is treated as
   the scope). With multiple projects and no selection, an unqualified
   state-changing command (`/pause`, `/resume`, `/retry`, `/skip`, `/fix`,
   `/reset`) is **rejected** with usage guidance naming the valid ids and
   pointing to `/select <id>`; it is never guessed. Unqualified read-only
   commands get the routing hint. With exactly one enabled project, every
   command routes to it with no id (legacy syntax).

`/begin` is not available in multi mode — each project's repository is fixed
by its registry entry (fail-close). A runner reached *directly* with a
registry-level command (`/projects`, `/select`, `/status all`, `/pause all`,
`/resume all`) refuses with a redirect instead of guessing a scope
(defense-in-depth: every entry point fails closed).

`/help` in multi mode keeps the legacy command list and appends the registry
commands; a legacy single-project app's `/help` text is byte-identical.

### Notification scope (issue #22, AC-6)

Every runner notification is prefixed with its project scope:

```
<alias> | <repo> | issue #<n> (<phase>) | <message>
```

(the `issue #<n>` part is omitted before the first issue; alias + repo alone
while idle). Registry-level notifications from the Supervisor are prefixed
`supervisor | `. Legacy single-project mode (no `projects:` in the config) is
byte-identical: no prefix, same `/help` text, same `Status()` output.

## Validation Rules

All validation is fail-close at `ReadConfig`. Each error names the offending
project id / key.

| Rule | Error |
|------|-------|
| `version` present and ≠ 1 | `unsupported schema version N: only 1 is supported` |
| Duplicate `projects[].id` (case-sensitive) | `duplicate project id %q` |
| Reserved project id (`all`, `projects` — Telegram command-scope keywords, issue #22) | `project id %q is reserved (it collides with a Telegram command-scope keyword)` |
| Duplicate repo across projects (case-insensitive) | `duplicate repository target owner/name (projects %q and %q)` |
| Duplicate per-project `state_dir` after `filepath.Abs(Clean)` | `duplicate work directory ...` |
| One project's `state_dir` is a parent/child of another's | `work directories must not nest` |
| `state_dir` containing `..` segments | `unsafe state_dir %q` |
| `backend:` referencing a missing `inference.backends` name | `project %q model %q references missing backend %q` |
| Duplicate `inference.backends` name | `duplicate backend %q` |
| Project model `id` not in `allowed_models` | existing message, prefixed with project id |
| `projects` non-empty + top-level `repo` non-empty | `cannot set both repo and projects` |
| `manual_repo`/`manual_milestone` set with `projects` | `manual mode is not supported in multi-project configs` |
| Project `repo` malformed | `project %q: repo must be owner/repo` |
| `workers.max_parallel` < 0 | `workers.max_parallel must be >= 0` |
| Project `web_research` override widens the global security policy (role grant, http exception, fetch cap) | `projects[i] (<id>): web_research...` — fail closed (issue #65) |
| Project `web_research` override while the global block is disabled | `projects[i] (<id>): web_research: per-project overrides require the global web_research.enabled: true` |
| Unknown top-level key | unchanged — `KnownFields(true)` still rejects typos |

## Migration Semantics

A legacy config (no `projects`) is adapted in memory to exactly one implicit
project. The YAML file is **never** rewritten. The implicit project keeps the
identical `state_dir`, so saved runs load without data loss (AC-9: byte-identical
legacy behavior).

When a **multi-project** config first starts over a pre-#18 state tree, the
Supervisor migrates the legacy layout under the registry lock (AC-4):

- `state.json` at the global root is backed up byte-for-byte to
  `state.json.bak-<timestamp>` at the root, then the durable tree
  (`state.json`, `artifacts/`, `worktrees/`, `sessions/`, `pi/`,
  `config-manual-reset.json`, `backup-*.json`) is moved into the single enabled
  project's `<state_dir>/<id>/`.
- Migration is **idempotent**: once `state.json` has left the root, the next
  start finds nothing to move (no-op).
- **Corrupt** root `state.json` → explicit diagnostic, the file is left in
  place, nothing is moved (recoverable).
- **Ambiguous** ownership (more than one enabled project) → explicit error,
  nothing is moved; move the legacy state into the owning project by hand.
- The registry `supervisor.lock` stays at the global root (distinct from each
  per-project lock), so migration never collides with a runner's lock.

## Inference Capacity & Concurrency (issue #20)

The Supervisor owns ONE shared `BackendPool` for every project runner. Each Pi
session acquires a cancellable lease on its backend endpoint (the
`PiProviderKey`: provider + normalized host:port) before the child process
starts; the lease is released on completion, failure, timeout, or
interruption. Capacities are `0 = unenforced` by construction, and a `nil`
pool is a complete no-op — a config that sets no capacities behaves exactly as
pre-#20.

| Knob | Scope | Default |
|------|-------|---------|
| `inference.backends[].max_concurrent_sessions` | per backend endpoint | `0` = unlimited |
| `projects[].max_inference_sessions` | per project (its own Pi-session cap) | `0` = unlimited |
| `workers.max_inference` | global cap across ALL backends | `0` = unlimited |
| `workers.max_local_jobs` | registry-wide concurrent local check processes | `0` = unlimited |
| `workers.max_parallel` | concurrent project runners | `1` |

Scheduling is FIFO per backend, tie-broken by project `priority` (higher
first), then config-order project id. Deterministic local check jobs are
bounded separately by `workers.max_local_jobs`. The pool is in-memory only;
crash cleanup relies on child command cancellation. `/projects` and
`/status all` render the pool section (`<backend>: held=<n>/<max>
[waiters=<k>]`) without credentials.

## Deployment & Regression Coverage (issue #25)

- **Documented deployment path** (Raspberry Pi controller + Mac Studio remote
  oMLX inference + optional coordinated second server), with the safe pilot
  config (`auto_merge: false`), capacity sizing, pre-flight and smoke steps:
  [multi-project-deploy.md](multi-project-deploy.md). Operator smoke
  checklist: [smoke-test-checklist.md](smoke-test-checklist.md) (multi-project
  section).
- **Deterministic end-to-end fixtures**: `test/endtoend` (run with
  `go test -race ./test/endtoend/ -count=1`, also covered by the `race` and
  `integration` CI jobs in `.github/workflows/test.yml`). In-process
  Supervisor runs against stub `pi`/`gh` binaries and loopback remote-endpoint
  stubs — no network, no inference servers, no tokens — proving: same issue
  number in two projects never shares state/artifacts; two backends are held
  concurrently while a capacity-1 backend serializes; one project's failure
  stays scoped; a restart recovers each project independently (no handoff
  replay); legacy roots migrate (or fail explicitly) per the rules above; two
  distributed instances serialize one issue with fencing before any work.

## Supervisor Contract (issue #19)

- One supervisor process = the whole registry (multi mode without `-project`).
- Each enabled project gets one runner with an immutable per-project context
  (AC-7): the runner reads its repo/state/models from that context and never
  mutates a shared Config to switch repositories.
- Runners execute concurrently, bounded by `workers.max_parallel` (default 1).
- Workflow stages stay sequential **within** a project; independent projects
  proceed concurrently (AC-6).
- Per-project state: `<state_dir>/<id>/worktrees/`, `<state_dir>/<id>/state.json`,
  `<state_dir>/<id>/supervisor.lock`, `<state_dir>/<id>/pi/agent/`,
  `<state_dir>/<id>/artifacts/`. The registry lock stays at `<state_dir>/supervisor.lock`.
- Existing protections carry over unchanged per project (AC-8): no duplicate PRs,
  no unsafe worktree deletion, no forced clean/reset, immutable merge policy.
- `State.RunID` + handoff `RunID` distinguish repeated attempts on the same
  issue number in durable artifacts.

## Priority-drain scheduling (issue #117)

An **opt-in** repository scheduling strategy for single-host supervisors
(e.g. one Raspberry Pi): `scheduler.strategy: priority_drain` drains ONE
repository at a time in a deterministic priority order, without removing
the default parallel execution — absent `scheduler:` the registry behaves
exactly as before (runners bounded by `workers.max_parallel`).

### Semantics

- **Priority**: `projects[].priority` is reused (issue #18). For drain
  ordering, **lower integer = higher priority**; an absent priority is `0`
  (the field's zero value — backward compatible and deterministic).
- **Ties**: broken by **stable registry order** — the order of the
  effective registry when the Supervisor starts (config order for config
  projects; runtime `/add` appends). Reordering registry entries changes
  tie results exactly as the persisted order says; the choice is documented
  here and stable across restarts.
- **Enforcement**: the Supervisor watcher holds at most ONE active project
  runner — the cap covers ALL automated issue work (Pi sessions, local
  checks, handoffs), not just inference. The scheduling decision is pure
  Go: no LLM ever chooses a repository.
- **Idle rotation**: when the holder idles past
  `poll.idle_interval_seconds` and another project exists, the slot
  ROTATES to the next project in drain order (a lone project keeps the
  slot — no churn). With the registry idle, every project gets the slot in
  turn (bounded idle polling).
- **Queue re-checks at safe checkpoints** (issue #120): while the holder
  idles, its queue is re-checked with the bounded probe (issue #118).
  - **Confirmed empty** ⇒ the slot is released AT ONCE (no idle-grace
    wait) — but only when the next project in drain order has confirmed
    runnable work. An all-empty fleet keeps the plain idle policy, so
    nothing churns.
  - **Runnable work re-confirmed** ⇒ the holder KEEPS the slot: the idle
    clock restarts, so a project that can advance is never rotated out
    after each issue (priority_drain does not rotate per success).
  - **Unreachable (unknown)** ⇒ proves nothing either way: the idle grace
    governs, so a GitHub outage can never look like exhaustion. Unreachable
    projects are skipped for the grant pass with visible backoff (#118) and
    re-evaluated on the next pass — they are never marked drained.
- **Blocked-project skipping** (default on): a paused/blocked project
  yields the slot for the pass (`skip_blocked: false` keeps it). A failed
  holder is skipped for the pass and the next start is paced by
  `poll.failure_backoff_seconds`; an exhausted pass resets, so nothing is
  permanently starved.
- **Preemption** (opt-in, default off): a strictly higher-priority project
  may take the slot from the current holder at the next watcher checkpoint.
  The preempted project keeps its durable state and resumes when the slot
  comes back around.
- **Emergency repair preemption** (issue #120, opt-in, default off):
  `scheduler.repair_preemption: true` lets an open main-health incident
  (#75) hand the drain slot to its OWNING project at the next safe
  boundary, even when that project ranks lower. The handoff uses the same
  deferred release as any other switch (never mid-commit/push/merge); an
  explicitly paused (or blocked) project is never granted, and the
  budget/provider gates stay enforced inside the runner. Repair work runs
  through the normal pipeline, so it always competes for the same exclusive
  execution lease — repairs never run in parallel with ordinary automated
  mutations.
- **Bounded polling**: `poll.interval_seconds` bounds how often the watcher
  re-evaluates the active project. All poll durations are validated to
  1..86400 seconds.

### Validation (fails loudly at load)

- `strategy` must be `""`, `parallel` or `priority_drain`.
- `priority_drain` requires a `projects` registry; `max_active_projects`
  must be `1` or absent — **any other value is rejected**.
- `workers.max_parallel > 1` contradicts `priority_drain` (rejected).
- `preemption` and `max_active_projects` are rejected outside
  `priority_drain`.

### Starvation note (issue #120)

Priority drain is intentionally NOT fair-share: a permanently busy
higher-priority repository keeps the slot while lower-priority repositories
wait. The mitigations are the ones above — idle/blocked/unreachable holders
yield, blocked projects are skipped for the pass, and an exhausted pass
resets — but a repository with a continuous stream of eligible work can
starve lower-priority ones. Use `preemption` (or balanced priorities) when
you want higher-priority work to interrupt long-running lower-priority
batches.

### Migration

Existing configurations need **no changes**: the section is absent by
default and behavior is byte-identical. To adopt drain scheduling on a
single host, add the `scheduler:` block (see `config.example.yaml`),
ensure `workers.max_parallel` is 1 or absent, and order
`projects[].priority` deliberately (remember: lower = more urgent). A
sequential round-robin policy is NOT implemented; the idle rotation above
provides fair turn-taking and is documented as separate optional work.

### Relation to other policies

The scheduler policy is project-level only: inference backend capacity
(#19/#20 worker caps and backend pool), cloud budgets (#109–#110) and
per-project issue filters are unchanged; no model configuration or merge
authorization changes. Note the backend pool's waiter tie-break (#20)
serves a HIGHER integer first — that queue ordering is existing behavior
and intentionally untouched; drain ordering follows the #117 convention.

## Queue probe and eligibility classification (issue #118)

Before the drain slot is granted, each enabled project's queue is probed
deterministically (`internal/autopilot/eligibility.go`). The probe answers
"can this repository actually advance right now?" — no LLM ever chooses a
repository.

### States

| State | Meaning |
| --- | --- |
| `runnable` | at least one open, eligible issue exists |
| `empty` | the fetch succeeded and no eligible open issue exists |
| `blocked` | open issues exist but none is eligible (unresolved dependencies or exhausted retries) |
| `paused` / `disabled` | operator pause / configuration — the queue is untouched |
| `waiting_ci` / `waiting_manual` / `waiting_run` | the persisted run owns the project; no second issue is ever surfaced for it |
| `waiting_inference` / `waiting_budget` | eligible work exists but a capacity gate is closed |
| `unknown` | GitHub unreachable/failed/rate-limited — **never treated as empty** |

### Contract

- **Supported dependency contract only**: `parseIssueDeps` (triage.go) —
  "Depends on #N", "Blocks #N", "Dependencies: #N" lists. Arbitrary
  issue-body references (e.g. `**Related:** #8`) are never dependencies.
  A dependency is UNRESOLVED while its target stays in the open set; it is
  COMPLETE when the number leaves the open set (closed or gone), the same
  rule the deterministic queue ordering uses — so dependency completion,
  new issues, restored capacity or cleared gates make a waiting project
  eligible again automatically.
- **Failed or partial GitHub responses are never proof of an empty
  queue**: any page failure classifies the project `unknown`. Scans are
  bounded (default 20 pages) and cancellable.
- **Rate-limit awareness**: results are cached per project with a freshness
  bound (default 60s TTL); failures set a per-project backoff (default 30s)
  during which the cached `unknown` is served without touching GitHub.
  Snapshots are in-memory; a restart simply re-probes.
- **Claim-time revalidation**: `RevalidateIssue` re-runs the bounded fetch
  and the same dependency/retry/capacity rules IMMEDIATELY before a claim,
  so a probe raced by closures or merges cannot start stale work. Any fetch
  failure refuses the claim (fail closed).
- **Drain integration**: in `priority_drain` mode the Supervisor consults
  the probe before granting the slot: a `blocked` or `unknown` project does
  NOT take the slot, so a blocked high-priority project cannot stall an
  independent runnable lower-priority one (the skip policy applies). An
  empty queue still gets the slot — the runner polls for new work. The
  candidate scan is bounded by a visited set and an exhausted pass resets,
  so nothing is permanently skipped; retry deadlines and state are
  preserved (blocked issues are never marked completed).

## Exclusive execution lease (issue #119)

Priority drain enforces one active project **in process memory**. The
exclusive execution lease (`internal/autopilot/execlease.go`) makes that
exclusivity **durable and fenced** across the whole delivery pipeline —
deterministic steps, issue stages and repair agents included — so a crash,
a slot handoff or an operator stop can never produce overlapping mutating
work between two repositories. Read-only monitoring (queue probes, CI
watchdogs, reports) is not covered and may run concurrently.

### The durable record

`<global state dir>/exec_lease.json` (published atomically under a sibling
flock; a corrupt record fails loudly, never silently frees the lease) holds:

| Field | Meaning |
| --- | --- |
| `project` / `owner` | holder project id / supervisor identity (host, metadata only) |
| `epoch` | fencing token — strictly increases on every acquisition, never resets |
| `active` | `false` = free (the record keeps the last holder for observability) |
| `issue` / `run_id` | the active issue number and its durable run id |
| `stage` | the current stage/phase of the holder |
| `checkpoint` | the documented checkpoint of the last release/handoff |
| `pending` | pending work (remaining queue issue numbers) |
| `reason` / `wait` | last switch/release reason and durable external wait |

### Lifecycle rules

- **Claim before start**: the Supervisor acquires the lease for a project
  BEFORE its runner starts, and a foreign hold is refused
  (`ExecLeaseBusyError`) — a new project is never claimed while the previous
  one still has a mutating worker or recovery agent running.
- **Fenced mutations**: every runner fence gate (git push, PR create/merge,
  workflow dispatch, ruleset/project writes) re-verifies `project@epoch`
  immediately before the GitHub call. A takeover, reconcile or stale epoch
  aborts BEFORE any mutation — the lease is verified, never assumed.
- **Safe release checkpoints only**: a release is accepted solely from a
  documented checkpoint — `issue_boundary` (handoff/operator stop at an
  issue boundary), `drained` (idle release), `blocked` (paused/blocked
  yield), `shutdown` (supervisor stop after all workers returned),
  `crash` (abnormal holder exit; the worker is already gone) or
  `restart_reconcile` — or with a documented durable external wait
  (`ci`, `manual`, `review`, `budget`). An arbitrary release is a
  programming error and is rejected. The release always runs AFTER the
  holder's mutating subprocesses stopped and its state was persisted —
  never mid-commit, push or merge.
- **Restart reconciliation**: a crashed process may leave the lease held.
  The next `Work()` reconciles the stale hold first (a fresh process has no
  mutating workers), logs/announces the abandoned project, issue, stage and
  pending work, and the runner reconciles external GitHub effects (handoff
  receipts, PR/merge state) through the existing resume machinery before
  continuing. Worktrees, untracked files, artifacts, session receipts and
  retry counters are never reset, cleaned or force-pushed by a switch.
- **Shutdown/pause/cancellation**: bounded cancellation drains every worker
  before the `shutdown` release; manual pause yields through the blocked
  checkpoint; the operator `/stop` releases from `issue_boundary`.

### Topology

The lease is single-host by construction (one supervisor per registry
root, guarded by `supervisor.lock`). `scheduler.strategy: priority_drain`
combined with `coordination.mode: distributed` is **refused at config
load**: a multi-host topology is rejected instead of being guarded by
local locks across machines. Multi-instance deployments use
`coordination.mode: distributed` (#24) without drain scheduling.

## Runtime priority & scheduler management (issue #121)

The operator can change repository priorities and the scheduler mode at
runtime — through Telegram or the CLI — without a restart. Both surfaces
write the SAME durable registry file (`registry.json`), so a setting
survives a restart and the two surfaces never diverge. Scheduling stays
deterministic Go: no LLM ever chooses a repository or a mode.

### Durable settings

- `RegistryEntry.priority_override` (per project, `-1000..1000`): the
  runtime override wins over `projects[].priority` (config/runtime
  definition) everywhere priority is resolved. `reset` clears it
  explicitly — the configured priority applies again.
- `RegistryFile.scheduler` (registry-wide): `""` (default) means
  `scheduler.strategy` from config.yaml applies; `parallel` and
  `priority_drain` override it. `default` (Telegram/CLI) clears it.
- Both are persisted atomically through the existing registry write path;
  invalid aliases, malformed/out-of-range priorities and unknown modes
  fail WITHOUT partial changes.

### Telegram commands

- `/priority` — the effective drain order with each project's priority
  and an `(override)` marker.
- `/priority <id> <int|reset>` — set or clear the override. Reordering
  affects FUTURE selection; the current holder is never preempted by a
  reordering — `/nextproject` requests the explicit safe yield.
- `/queue` — per-project queue classification: `runnable (n eligible)`,
  `blocked (reason)`, `empty`, `unknown (reason)` or `unknown (not probed
  yet)`, with probe freshness. Blocked and empty are ALWAYS distinct and
  counts are only reported when the bounded probe (#118) produced them —
  never guessed.
- `/scheduler` — mode, drain order, active project (with its queue
  state), next candidate and the last switch (reason, from → to, time).
- `/scheduler <parallel|priority_drain|default>` — switch the mode live:
  the durable override is persisted FIRST, then applied. Entering
  exclusive mode cancels the extra workers at their next checkpoints
  (bounded, durable state — the single-active invariant holds and the
  execution lease records the `operator` checkpoint); leaving it stops the
  watcher, releases the lease and restarts every registered runner.
  `coordination.mode: distributed` refuses the switch to `priority_drain`
  (same rule as config load).
- `/nextproject` — an explicit safe yield from the current holder: the
  worker stops at its next checkpoint (state kept, lease released at the
  `issue_boundary` checkpoint on return) and the slot rotates to the
  next drain candidate. In parallel mode there is no slot to rotate —
  the command says so instead of acting.

All commands run behind the same authorized-user gate as every other
registry command (#22/#23): unauthorized callers get the single
access-denied reply and nothing changes.

### CLI parity

- `projectRegistry priority [<id> <int|reset>]` — report or set/clear
  overrides (`-json` supported).
- `projectRegistry scheduler [<parallel|priority_drain|default>]` —
  report or set the mode.

The CLI takes the supervisor lock non-blockingly, so it runs while the
supervisor is STOPPED: CLI changes apply on the next start. Use the
Telegram commands for a live switch. Invalid input fails with a usage/
validation error and changes nothing.

### Switch notifications

When the slot actually MOVES to another project, the operator gets one
notification: the reason, the previous holder, the new holder's queue
state (probe-known counts only) and the next candidate. Idle and
unreachable states are polled silently — notifications fire only on real
slot movements, so a quiet fleet never spams the chat.

## 24/7 unattended operation (issue #122)

`priority_drain` is designed to run unattended on a Raspberry Pi (or any
single host) indefinitely. The continuous-operation guarantees validated by
the integration tests in `internal/autopilot/drain247_test.go`:

- **Single mutator, always.** At most one project's automated mutating work
  runs at any instant, across every scheduling transition: drain handoffs,
  fast yields at confirmed-empty queues, blocked/paused skips, runtime
  priority changes, operator safe yields (`/nextproject`), crashes and
  restarts. The concurrency tracker in the test asserts `max concurrent
  mutating runs == 1` over a five-phase scenario.
- **The active repository drains before the next selection.** An active
  holder keeps the slot even if its queue momentarily reads empty; the slot
  only moves at an idle or blocked checkpoint with a confirmed-empty /
  blocked successor scan.
- **Bounded idle polling.** With every queue empty the fleet does NOT
  rotate at watcher rate: `poll.idle_interval_seconds` bounds the idle
  polling period and confirmed-empty holders are not churned.
- **Unknown never means empty.** Rate limits, partial scans, auth errors and
  temporary outages classify the queue `QueueUnknown`; only the idle grace
  governs, and unreachable projects never consume the slot (#118).
- **Crash and backoff.** An abnormal holder exit is paced by
  `poll.failure_backoff_seconds` before re-election — no retry storm.
- **Shutdown/restart is recoverable.** The durable fenced exec lease is
  claimed before start and released at documented checkpoints
  (`issue_boundary`, `drained`, `blocked`, `shutdown`, `crash`,
  `restart_reconcile`, `operator`); a restart reconciles a stale hold
  instead of double-running (#119).
- **Explicit pause is never bypassed.** A paused project yields the slot at
  its next checkpoint and its runs never advance work while paused
  (`TestDrain24x7PausedNeverHolds`); mode switches and restarts preserve
  pause, review, verification, CI and merge gates.
- **Provider changes keep ownership.** Switching inference providers
  (oMLX → cloud → oMLX) does not move repository ownership; global cloud
  budget exhaustion pauses affected work without retry storms (hybrid
  inference gates, #106), and local recovery wakes eligible projects.
- **Legacy compatibility.** A config without `scheduler:` runs byte-identical
  parallel scheduling; the runtime mode overlay (`/scheduler`,
  `projectRegistry scheduler`) switches live without a restart (#121).

### Troubleshooting a 24/7 fleet

- **Which project holds the slot?** `/queue` (Telegram) or
  `pi-autopilot projectRegistry inspect -json` (CLI); the durable record is
  `<state_dir>/exec_lease.json` (owner, issue/run, stage, checkpoint,
  pending, switch reason).
- **A project never runs.** Check its queue state in `/queue`: `paused`
  (explicit pause — intended), `blocked` (dependencies/retries), `unknown`
  (probe unreachable — rate limit/auth/network; NOT treated as empty), or
  `disabled`. The scheduler skips unreachable/blocked projects so a stalled
  high-priority repo cannot stall the fleet.
- **Lower priorities seem stuck.** Strict priority drains higher-priority
  repos first BY DESIGN (#120). To let a repo advance sooner, raise it
  without a restart: `/priority <id> <n>` or `projectRegistry priority <id>
  <n>` (durable; wins over `config.yaml`). A reset restores the file value.
- **The fleet rotates too often / not at all.** `poll.idle_interval_seconds`
  is the idle grace before rotation; confirmed-empty fleets intentionally
  hold the slot to avoid churn. `poll.interval_seconds` bounds watcher
  checks; `poll.failure_backoff_seconds` paces crash re-elections.
- **Mode changes rejected at startup.** `priority_drain` with
  `coordination.mode: distributed`, `workers.max_parallel > 1`, or
  `max_active_projects != 1` is refused at load with a precise error.
