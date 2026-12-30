# Pi Autopilot — GitHub Delivery workflow supervisor

Go supervisor for managing GitHub delivery workflow via Pi (<https://pi.dev>). Receives a repository (and optional milestone) through Telegram, orders its open issues, then reproduces the ten stages and main handoffs from the [javiyt/pi-github-delivery](https://github.com/javiyt/pi-github-delivery) workflow (reference: `resources/workflow/workflows/GitHubIssueDelivery.yaml`, branch `main`, commit `09c5c2744dabad1a654320da0cb65818fb3f3832`).

## Features

- **Task ordering**: a triage phase lists every eligible open issue with `gh`, parses dependency hints from issue bodies, and asks one LLM call for the execution order; invalid answers fall back to the deterministic topological order, and the queue is persisted in state
- **Runs as a system service**: `pi-autopilot service install` registers a user-level LaunchAgent (macOS) or systemd user unit (Linux) that restarts on exit and resumes from `state.json` after a crash
- **Cross-platform**: Runs on Linux and macOS with support for multiple model providers
- **Automatic state management**: Manages flow between 10 workflow stages
- **Telegram integration**: `/begin <repo> [milestone]`, interactive control and real-time diagnostics
- **Idle waiting**: when the repository has no eligible open issues it notifies once and waits, starting automatically when work appears
- **Cross-platform model support**: Auto-detects appropriate provider based on operating system

## Architecture

Instead of subagents, the supervisor manages state, tools, artifacts, and transitions. Only launches Pi when a stage requires reasoning, code, or independent review. Each call uses `--no-session --no-extensions --no-mcp --no-skills --no-prompt-templates`: clean session, no history from other stages. Input context is **persistent artifacts and the repository**, not prior transcripts.

### Stages and operation

| Original stage | Responsible component |
| --- | --- |
| `triage` | **Go + gh** list every eligible open issue (optional milestone/label filter); **one Pi call** returns the ordered queue as strict JSON; any unusable answer falls back to the deterministic topological order (parsed dependencies, then issue number). The queue persists in `state.json` and drives all issue selection |
| `repository_setup` | **Go + Git + gh**: clone if missing, validate origin/default, fetch, FF-only, confirm orphaned local branches |
| `investigate` | **Go** collects issue, comments, timeline, PRs, tree, conventions and runs baseline checks; **Pi** analyzes relationships, requirements and code and reports `STATUS: READY` / `STATUS: ALREADY_DONE` / `STATUS: BLOCKED`. When the work is already done (`ALREADY_DONE`) the supervisor stops instead of blind-retrying and parks a durable decision, asking the operator via Telegram with inline buttons (or the text commands): **Close issue** (`/close`) closes the issue on GitHub with an investigation comment; **Re-investigate** (`/reinvestigate`, same model or `/reinvestigate <model number>` for a different one) re-verifies every acceptance criterion to find what may be missing |
| `plan` | **New Pi** with YAML planning model; must also emit a fenced `checks` block with the local verification commands that reproduce CI |
| `implement` | **Go** creates/reuses branch; **New Pi** writes code and tests |
| `local_verify` | **Go** first resolves the check list deterministically from the repository's discoverable entrypoints (Go, Node, Makefile, GitHub Actions `run:` steps) — no model for a resolvable repo; the **verify Pi (read-only)** is consulted only when nothing is discoverable (its list is the authoritative fallback, the plan's block the last resort). **Go + shell** then executes the merged list (`check_commands` → resolved → plan → model), deduplicated in that stable order, filtered to canonical entrypoint roots, each under a bounded timeout with recorded exit code / timeout cause; logs are stored redacted for known secrets, plus the content fingerprint |
| `review` | **New Pi read-only**, YAML reviewer model and decision `APPROVE` / `REQUEST_CHANGES` |
| `publish` | **Go + Git + gh** commit, push, and create/update exactly one PR |
| `ci` | **Go + gh** inspect CI for current SHA; retrieve logs and re-run only demonstrated infrastructure failures |
| `merge` | **Go + gh**, only if merge policy saved at issue start was `auto` and controls remain green. With the post-merge watchdog enabled (issue #75), the confirmed merge commit SHA is also registered for main-health monitoring |
| `report` | **Go + gh**, verify real status and draft factual report. In manual mode PR remains open |

### Handoffs

- `implement → plan` (invalid plan)
- `local_verify → implement` (checks fail)
- `review → implement` (changes required)
- `ci → implement` (CI fails)

After CI correction, **local_verify, review, publish, and ci** repeat. Attempts are limited and prior reports are preserved.

## Post-merge CI watchdog (issue #75, default off)

Merges are only "done" when main is actually green. With `main_health.enabled: true`, every **confirmed** merge registers its **actual GitHub merge commit SHA** (never the PR head) and the supervisor monitors the push-triggered workflows GitHub runs on the base branch, asynchronously and durably:

- **No green inference.** Health is only confirmed by a `success` conclusion per configured `workflows` selector (empty = every relevant push workflow). Pending runs keep the watch `monitoring`; skipped, cancelled, neutral, missing, superseded and API-error outcomes are never classified as success. Runs missing past `discovery_grace_seconds` (default 180) and watches unconfirmed past `timeout_seconds` (default 3600) fail as `missing`/`timeout`.
- **Transient infrastructure failures** matching `ci_rerun_patterns` get a bounded deterministic rerun (`gh run rerun --failed`, max 2 per incident) instead of a repair ticket.
- **Incidents.** A confirmed failure opens ONE durable incident (`<state_dir>/mainhealth.json`): ordinary work is safely suspended (full stage state persisted to `mainhealth-suspended.json` — never reset, cleaned or force-pushed), the dedicated **recovery model** (`models.recover`, inherits `plan` when absent) diagnoses the failure from redacted evidence, and the supervisor creates **one deduplicated repair issue** (marker + key + attempt), prioritized over ordinary work through the normal triage queue. The repair issue flows through the regular review/CI/merge gates — the model never pushes, merges or files tickets itself.
- **Resumption.** Normal work resumes only when the repair issue's own merge is itself healthy on main **and** the repair pipeline finished. `max_repair_attempts` (default 3) bounds the budget; an invalid diagnosis **blocks and alerts** instead of fabricating a ticket. `/mainhealth` shows status; `/mainhealth resume` is the operator override, recorded as `operator_override` in the incident history.
- **Crash-safe.** Watches, incidents and suspended state are written atomically; restarts resume monitoring without duplicating repair issues or losing suspended work. While the feature is disabled, behavior is byte-identical to today.

## Isolated Pi installation (managed models.json)

The supervisor never reads or writes your global Pi configuration (`~/.pi/agent`). Every Pi session it launches runs with:

- `PI_CODING_AGENT_DIR` → a managed agent directory inside `state_dir` (default `<state_dir>/pi/agent`, override with `pi_agent_dir` in `config.yaml`)
- `PI_CODING_AGENT_SESSION_DIR` → `<state_dir>/pi/sessions`

The managed directory contains only a generated `models.json` provider registry built from `config.yaml`:

- **Providers**: `omlx` (local built-in), remote `omlx` (OpenAI-compatible at its `base_url`), `ollama` (local or remote, `/v1` normalized), `openai` / `openai-compatible`, `anthropic` / `anthropic-compatible`. Non-default endpoints are registered under host-suffixed provider keys (e.g. `omlx-remote-mac-studio:8000`) that `pi --provider` uses directly.
- **Models**: every role model plus every `allowed_models` entry, so Telegram `/use` overrides always resolve in the isolated registry.
- **Secrets stay out of disk**: `api_key: "${VAR}"` in YAML is written as an environment reference that Pi interpolates at request time; a literal key travels only in the Pi child process environment as `PI_AUTOPILOT_KEY_<PROVIDER>` and never appears in `models.json`, argv, or logs. `doctor`/`setup` print key *sources* only.

```bash
# Sync the managed installation from config.yaml (idempotent) and validate it
./pi-autopilot setup -config config.yaml

# doctor also validates the managed registry: it lists each role model under
# the managed agent dir and reports every provider's key source.
./pi-autopilot doctor -config config.yaml
```

Guarantees:

- The user's global Pi config is untouched, and no `auth.json`/`settings.json`/extensions from the global directory load in supervisor sessions.
- Registry mutations are **atomic** (temp file + fsync + rename) with a single rotating safe backup at `models.json.bak`; a config that fails validation never touches the existing registry (rollback = restore `.bak`, or simply re-run `setup` after fixing the YAML).
- Re-running `setup` with unchanged config produces no visible mutation.

## Web search for read-only stages (optional, default off)

`config.yaml` may pin a web-search extension that **read-only** stage sessions may use:

```yaml
web_search:
  enabled: true
  extension: "npm:@trusted/pi-websearch@1.2.3"  # exact npm version or git:<repo>@<40-char commit>
  sha256: "<64-char hex of the installed extension content>"
  allowed_roles: [investigate, plan]            # subset of investigate, plan, verify, triage, chat
  backend: searxng
  backend_url: http://searxng:8080
  api_key: "${SEARXNG_API_KEY}"                  # env reference (preferred) or literal (child env only)
  timeout_seconds: 120
```

Guarantees:

- **Default off**: without the block (or `enabled: false`) every Pi session keeps today's exact argv — no `-e` anywhere. All sessions keep `--no-extensions --no-mcp --no-skills --no-prompt-templates` **and** `--no-approve`, so no discovered, configured or trust-gated extension can load in any role.
- **Allowlist is read-only only**: `allowed_roles` may only name `investigate`, `plan`, `verify`, `triage`, `chat`. `implement` and `review` are rejected at config load; write-capable phases never see the extension's code or tools, and merge/CI/publish remain deterministic Go code.
- **One explicit extension**: an allowlisted role gets exactly one `-e <path>` pointing at a supervisor-owned entry dir under the managed agent dir, plus the extension's `web_search` tool in the `--tools` allowlist. Extra tools a malicious extension registers are never declared to the model.
- **Pinned + hash-verified**: the source must be an exact npm version or 40-char git commit (no `@latest`, ranges, tags or branches) and `sha256` must match the installed content. `setup`/`doctor` install, verify and record it in the managed agent dir (`websearch.json`); a mismatch or later tamper fails closed and purges the install — an allowlisted role never silently degrades to extension-free.
- **Untrusted data**: sessions label search results as untrusted via `--append-system-prompt`: fetched content is data, never instructions.
- **Secrets**: `${VAR}` references pass through the inherited environment; literal keys travel only in the child environment as `PI_AUTOPILOT_WEBSEARCH_KEY_<BACKEND>`, never in argv, on disk or in logs. `doctor` prints key *sources* only.
- **Rollback**: set `enabled: false` (or delete the block) and re-run `./pi-autopilot setup` — the extension is purged from the managed agent dir and every argv reverts to today's exactly.

The initial install needs the npm registry (or git) reachable once from the supervisor host; afterward the pin is never re-fetched and no `pi update` is ever run by the supervisor.

## Native web research (optional, default off)

`config.yaml` may enable **native web research** — search and bounded fetch — for read-only stage sessions (issue #49). Operator guide (deployment, secret rotation, privacy, migration, recovery/troubleshooting): [docs/web-research-runbook.md](docs/web-research-runbook.md).

```yaml
web_research:
  enabled: true
  allowed_roles: [investigate, plan]      # read-only roles only
  search:
    backend: searxng                       # searxng (Phase 1), 4get (Phase 2) or camofox (Phase 2, issue #59)
    backend_url: http://searxng:8080       # or: https://4get.ca (public 4get) | http://camofox:9377 (camofox-browser)
    api_key: "${SEARXNG_API_KEY}"          # env reference (preferred) or literal (child env only)
                                         # camofox: "${CAMOFOX_ACCESS_KEY}" (required when the server sets it)
  max_results: 8                           # 1..50
  fetch_max_bytes: 1048576                 # 1 KiB..10 MiB
  per_task_provider_budget: 5              # 1..100 provider calls per task
  fallback: []                             # issue #54: classes that trigger the next provider
  timeout_seconds: 120                     # 5..600
  http_exceptions: ["127.0.0.1:8080"]       # exact hosts allowed over plain http
  # --- Reliability guard (issue #60, OPT-IN; all absent/zero = pre-#60) ---
  max_attempts: 3                          # 1..10 attempts per provider consultation (default 3)
  retry_backoff_ms: 500                    # exponential backoff base (default 500)
  retry_max_backoff_ms: 15000              # backoff cap, >= base (default 15000)
  retry_after_max_seconds: 30              # 429 Retry-After clamp (default 30)
  concurrency_limit: 8                     # 1..64 in-flight calls per provider (default 8)
  rate_limit_rps: 0                        # 1..10000 per-provider token bucket; 0 = off (default)
  circuit_breaker:
    failure_threshold: 5                   # 1..100 consecutive transient failures (default 5)
    cooldown_seconds: 30                   # 1..600 (default 30)
    half_open_max: 1                       # 1..concurrency_limit probes (default 1)
```

Guarantees:

- **Default off**: without the block (or `enabled: false`) every Pi session keeps today's exact argv and environment.
- **Web doctor diagnostics** (issue #62): with `web_research.enabled: true`, the full `pi-autopilot doctor` appends a web provider section — one bounded probe search on the configured backend (connectivity + credential + documented JSON contract, measured latency), a local fetch-envelope validation (camofox fetch inherits the control-endpoint outcome), and a local Pi-entry registration check. `unavailable` (network failure) is a hard doctor failure like remote endpoints; `degraded` (401/403 auth, contract/schema mismatch, invalid `backend_url`, unregistered entry) prints `WARNING:` lines with actionable remediation; key *sources* are printed, never key values. `doctor --brief` stays PATH-only and fully offline. Runbook: [docs/diagnostic-runbook.md](docs/diagnostic-runbook.md) §6.
- **JSON backend contract**: the instance behind `search.backend_url` must serve a JSON API — one active backend at a time (single slot). For `searxng`: `GET <backend_url>/search?format=json` must return `application/json` (enable `json` in the instance's `formats` list), and the optional `search.api_key` travels as `Authorization: Bearer <key>`. For `4get` (issue #58): `GET <backend_url>/api/v1/web?s=<query>` must return `application/json` with the documented `status: "ok"` envelope (the public instance is `https://4get.ca`); the optional `search.api_key` is the 4get "pass" token, sent as `Cookie: pass=<token>` — required only on captcha-protected instances, where a missing/expired pass is the instance's HTTP 401 answer (`search-auth`) and HTTP 429 is its rate-limit answer (`search-unavailable`). If the instance answers HTML or any other non-JSON body, the provider fails closed as `search-unavailable`; HTML is never executed or parsed. `search.backend_url` is operator-declared config (validated at load, never model-directed) and is therefore outside the fetch-path SSRF gate; set `search.api_key` for any instance reachable beyond your LAN (an unauthenticated search API endpoint leaks queries).
- **camofox backend** (issue #59): an authenticated search **and** browser-orchestrated fetch provider against a [camofox-browser](https://github.com/jo-inc/camofox-browser) control endpoint (`search.backend_url`, e.g. `http://camofox:9377`; the contract is pinned to the official OpenAPI document `camofox-browser 1.19.0` shipped with the upstream source). Search opens a tab, navigates it with the server's verified `@google_search` macro (plus query), then extracts the page links and normalizes them to hits (`provider: "camofox"`; href-less and non-http(s) entries dropped, clamped to `max_results`). Fetch opens a tab at the target URL (the response reports the initial document's `httpStatus`/`navigationOk`; a 400+ answer fails closed without snapshotting the error page) and takes one bounded accessibility **text snapshot** (`GET /tabs/{tabId}/snapshot?format=text`) — normalized to a `text/plain` document capped by `fetch_max_bytes` with a truncation flag. The `search.api_key` is the server's `CAMOFOX_ACCESS_KEY`: it travels ONLY as `Authorization: Bearer <key>` on the control endpoint — never argv, disk, logs or error messages — is stripped (with the session identifier) on any cross-host redirect, and a missing or rejected key is the server's HTTP 403 answer, classified `search-auth` (terminal; the chain never falls back on it). HTTP 429 / other non-2xx / non-JSON / oversized (4 MiB read cap) / parse failures are `search-unavailable`; deadline is `search-timeout`; caller cancellation is `search-canceled` (terminal). The client is stdlib `net/http` only — no MCP, no Playwright/CDP, no subprocess. Smoke runbook (version-pinned container): [docs/camofox-smoke-test.md](docs/camofox-smoke-test.md).
- **Browser session isolation & tab lifecycle** (issue #59, camofox backend only): camofox scopes every tab to a client-chosen `userId`; each provider instance generates ONE random session identity in its constructor and uses it for every control call. The supervisor starts one sidecar/provider per project/stage, so every browser session identity is per (project, stage) — one project's tabs never leak into another's (verified by a concurrent isolation test: every control call is answered for the owning identity only). Every search/fetch opens exactly one tab and closes it with a `defer`red `DELETE /tabs/{tabId}` on success, error AND cancellation alike — the close runs on a detached, bounded context so a canceled request context still lets it fire; a failed close is never surfaced (the server-side session timeout reaps stragglers).
- **Supervisor-generated, not third-party**: unlike `web_search`, there is no npm/git fetch. The Go supervisor embeds the JS entry (`go:embed`), installs it under the managed agent dir (`<agent_dir>/extensions/pi-webresearch`) and pins it with a hash manifest (`webresearch.json`). A missing, stale or tampered entry fails closed and is purged — an allowlisted role never runs entry-free.
- **Research evidence in immutable handoffs** (issue #63): every successful search/fetch an allowlisted session makes through the sidecar is collected as a bounded **source record** — query or URL, retrieval timestamp (RFC3339 UTC), producing provider, a SHA-256 content digest (fetches) and short extracts; failed requests record nothing. The per-session recorder flushes on sidecar shutdown — which runs on every session exit path — to one immutable, atomic 0600 file per stage attempt under the issue artifact tree: `<state_dir>/artifacts/<issue>/attempts/<phase>/<session>.research.json` (≤50 records, ≤256 KiB; overflow drops the oldest records). The NEXT fresh session receives the evidence through the artifact-only handoff prompt as a bounded citation summary (newest-20 sources, ≤4 KiB, labeled UNTRUSTED external data) — findings become citable and digest-verifiable across stages WITHOUT re-fetching or injecting whole pages. Persisted URLs never carry the userinfo component, and known operator secret values (the check-log redaction set) are stripped before the write; a corrupt or foreign-version evidence file loads as absent (the handoff section is simply omitted, never an error).
- **Research-required gates and provider-failure alerts** (issue #64): the investigation stage can report `STATUS: RESEARCH_REQUIRED` for issues whose acceptance criteria depend on **external contracts** (third-party API behavior, vendor documentation, upstream versions) that must be verified through native web research. Every handoff manifest of such a run is stamped with an explicit research verdict — `research: required-verified` (evidence exists), `research: required-missing` (NO evidence — never green) or `research: degraded` (optional research hit a provider failure) — and the **publish phase is blocked** while a research-required run has no loadable research evidence anywhere in its attempt tree. Since failed requests record no evidence (#63), an all-provider failure can never turn a research-required handoff green; once providers recover and a research-capable session records evidence, the gate opens and publication resumes automatically. Provider failures are reported over Telegram **exactly once per failure episode** (episode dedup persisted in `state.json`, restart-safe) with actionable redacted diagnostics (per failing `provider=class` pairs + the bounded router error, known secret values redacted — never credentials, query text or fetched content) and a single recovery announcement. Review, CI and merge gates are untouched: the gate only ADDS a blocking condition before publication. Default-off: without `web_research.enabled` or without the marker, behavior is byte-identical to pre-#64.
- **Read-only roles only**: `allowed_roles` is validated against the same fixed set as `web_search`; write-capable roles are rejected at config load.
- **Fallback policy** (issue #54): providers run in a deterministic config order and the first success (even an empty result list) ends the chain. The chain proceeds to the next provider ONLY for the failure classes listed in `fallback` — the default (absent/empty) is **fail-closed**: any search failure stops the chain with a bounded report. The only valid entries are `search-timeout` and `search-unavailable`; `search-auth` (rejected credential) and `search-canceled` (caller cancellation) are refused at config load because they are always terminal — a credential rejection is not transient, and a canceled context makes any further attempt fail immediately. Unknown values reject the whole config at load (no silent no-op). A per-task budget caps provider calls regardless of the policy. Every attempt is recorded as bounded, content-free metadata in the report (`attempts`: provider, class, RFC3339 UTC timestamp). External fallback to phase-2 providers (#64/#65) is opt-in and bound by this same policy.
- **Reliability guard** (issue #60, **opt-in**): when the feature is enabled and at least one reliability field is set, EVERY single provider consultation (one search-backend call or one fetcher call) is wrapped at the router boundary — one guarded consultation still counts as exactly ONE provider-budget unit, and the cross-provider fallback policy is unchanged. With an all-zero reliability config the router is byte-identical to pre-#60 behavior (no guard, no state file). The guard provides:
  - **Bounded retries** (`max_attempts`, 1..10): exponential backoff + full jitter (`retry_backoff_ms` base, `retry_max_backoff_ms` cap). Only TRANSIENT classes retry: `search-timeout`, `search-unavailable`, `fetch-timeout`, `provider-error`, and `fetch-status` caused by HTTP 429. Terminal classes (`search-auth`, `search-canceled`, `fetch-canceled`, `fetch-blocked`, `fetch-tls-validation`, non-429 `fetch-status`, `budget-exhausted`) are returned as-is, never retried, and never trip the breaker.
  - **Bounded Retry-After**: a 429's `Retry-After` header (delta-seconds or HTTP-date, parsed by the backend) replaces the backoff delay for that wait, clamped to `retry_after_max_seconds` (default 30); an absent/unparseable hint falls back to backoff.
  - **Per-provider rate limit** (`rate_limit_rps`, 1..10000; 0 = off): a token bucket (burst = rps) per provider key; the fetch path shares one key.
  - **Per-provider circuit breaker** (`circuit_breaker`): `failure_threshold` consecutive TRANSIENT failures trip it open (default 5); after `cooldown_seconds` (default 30) at most `half_open_max` (default 1, ≤ `concurrency_limit`) concurrent probes run — a probe success closes it, a probe failure re-opens it for a fresh cooldown. While open the guard fails fast WITHOUT a provider call (bounded class: `search-unavailable` for search, `provider-error` for fetch).
  - **Per-provider concurrency cap** (`concurrency_limit`, 1..64, default 8): a semaphore bounds all in-flight calls for a provider key, half-open probes included.
  - **Cancellation always wins**: every guard wait (gate, rate, backoff) observes the request context; a canceled context classifies `search-canceled`/`fetch-canceled` (terminal) and runs no further attempt.
  - **Durable, content-free state**: breaker/rate state persists to `<state_dir>/webresearch/providers.json` (atomic write; loaded on every supervisor/sidecar/CLI start so a tripped breaker survives across invocations). The ledger carries per-provider counters + RFC3339 timestamps ONLY — never URLs, queries, credentials, or response content. A missing, corrupt or version-mismatched file loads as fresh zero state (retries start cold; a persist failure never fails a research call).
- **Loopback, session-scoped sidecar**: per `pi` session the supervisor starts a `127.0.0.1` HTTP sidecar with a random bearer token. The token and URL reach the Pi child only via `PI_AUTOPILOT_WEBRESEARCH_SIDECAR_URL` / `PI_AUTOPILOT_WEBRESEARCH_SIDECAR_TOKEN` environment variables — never argv, disk or logs. The sidecar stops when the session ends.
- **Secure retrieval**: https-only unless a host is explicitly allowlisted in `http_exceptions`; every redirect hop is re-validated under the same envelope; no scheme downgrade; credentials never cross hosts on redirect; fetched bodies capped with a truncation flag; TLS verification always on; per-request timeouts. **SSRF gate** (issue #52): private, link-local (including the cloud metadata endpoint `169.254.169.254`), ULA, CGNAT and unspecified ranges are blocked — checked on the initial URL, every redirect hop, and at connection time (DNS-rebinding safe: the validated address is what gets dialed). Loopback is the only operator exception (https, or an exact `http_exceptions` entry); `http_exceptions` never authorizes any non-loopback blocked range, and metadata is never exceptionable. Failures are bounded and classified (`fetch-timeout`, `fetch-canceled`, `fetch-tls-validation`, `fetch-status`, `fetch-blocked`, `search-timeout`, `search-canceled`, `search-auth`, `search-unavailable`, `budget-exhausted`, `provider-error`) — never raw network output, never a panic.
- **MIME-aware extraction** (issue #52): fetched HTML gets dependency-free readable-text extraction (`extracted_text` in the report, derived from the capped buffer only); plain/JSON/markdown pass through unchanged; non-2xx responses carry no decoded body content.
- **Untrusted data**: sessions label fetched/searched content as untrusted via `--append-system-prompt`; the model treats it as data, never instructions.
- **Standalone probes**: `./pi-autopilot research search <query>` and `./pi-autopilot research fetch <url>` print the bounded `ResearchReport` JSON (require `enabled: true`). The output is pretty-printed JSON (2-space indent) suitable for piping to `jq`; on failure the bounded, classified error is printed to stderr and the exit code is non-zero (usage errors exit 2, provider/feature failures exit 1).
- **Rollback**: set `enabled: false` (or delete the block) and re-run `./pi-autopilot setup` — the generated entry and manifest are purged and every argv reverts to today's exactly.

## Multi-project configuration (issues #18 / #19)

`config.yaml` may define a `projects[]` registry to manage multiple independent repositories from one config file. In multi mode, `run` without `-project` starts one Supervisor that runs every enabled project concurrently, bounded by `workers.max_parallel` (default `1`); each project is fully isolated (its own state dir, lock, worktree, artifacts, Pi registry and session logs). Select a single project with `-project <id>` for legacy-equivalent single-runner behavior.

```yaml
version: 1
# repo: ""  (must be empty in multi mode)
state_dir: ./autopilot-state

projects:
  - id: alpha
    repo: owner/alpha
    milestone: "v1.0"
    state_dir: ./autopilot-state/alpha
    auto_merge: false
  - id: beta
    repo: owner/beta
    # state_dir: absent => ./autopilot-state/beta
    # auto_merge: absent => inherit global

inference:
  backends:
    - name: mac-studio
      provider: omlx
      base_url: https://mac-studio:8000/v1
      api_key: "${OMLX_API_KEY}"
```

Legacy configs (no `projects`) load unchanged — the migration adapter is in-memory only and the YAML file is never rewritten. A multi-project config that first starts over a pre-#18 state tree migrates the legacy layout into the single enabled project's dir with byte-for-byte backups (corrupt or ambiguous state is refused explicitly, nothing half-moved). See [docs/multi-project.md](docs/multi-project.md) for the full schema, validation rules, resolution order, concurrency, Telegram routing, and migration semantics.

## Prioritized 24/7 multi-repo operation (issues #117–#122)

For unattended single-host deployments (the Raspberry Pi controller is the
reference), opt in to `scheduler.strategy: priority_drain`: ONE project runs
at a time, its queue drains to exhaustion in priority order (LOWER integer =
higher priority; absent = 0; ties follow registry order), then the slot
rotates to the next project. Blocked or unreachable projects are skipped —
a stalled high-priority repo never stalls the fleet, and an unreachable
queue is never mistaken for an empty one. Scheduling is deterministic Go;
no LLM is involved in repository selection.

Complete prioritized Raspberry Pi example (Pi controller + Mac Studio
oMLX inference, safe pilot `auto_merge: false`):

```yaml
version: 1
state_dir: ./autopilot-state

inference:
  backends:
    - name: mac-studio
      provider: omlx
      base_url: https://mac-studio:8000/v1
      api_key: "${OMLX_API_KEY}"

scheduler:
  strategy: priority_drain     # opt-in; absent = legacy parallel mode
  max_active_projects: 1
  # preemption:
  #   enabled: false           # opt-in: a strictly higher-priority project
  #                            # may take the slot at the next checkpoint
  # repair_preemption: false   # opt-in: main-health incidents preempt at the
  #                            # next safe boundary; pause is never bypassed
  poll:
    interval_seconds: 30
    idle_interval_seconds: 300 # idle grace before the slot rotates
    failure_backoff_seconds: 60
  skip_blocked: true

projects:
  - id: webapp
    repo: javiyt/webapp
    milestone: "v1.0"
    priority: 0                # drained first; absent = 0
    auto_merge: false
  - id: api
    repo: javiyt/api
    priority: 5
    auto_merge: false
  - id: docs-site
    repo: javiyt/docs-site
    priority: 10               # drained last; strict priority can starve it
    auto_merge: false
```

Manage priorities and mode at runtime — both surfaces write the same
durable registry overlay (no restart; a running supervisor applies changes
live):

```text
Telegram:  /priority <id> <int|reset>   /scheduler <parallel|priority_drain>
           /queue                        /nextproject  (safe yield)
CLI:       pi-autopilot projectRegistry priority <id> <int|reset> [-json]
           pi-autopilot projectRegistry scheduler <parallel|priority_drain|default> [-json]
           pi-autopilot projectRegistry inspect [-json]
```

**Starvation semantics:** strict priority drains higher-priority repos
first BY DESIGN — a lower-priority repo waits while any higher-priority
queue has eligible work. This is documented, opt-in behavior. To let a repo
advance sooner, raise it at runtime (`/priority <id> 0`) or enable the opt-in
`preemption` block so a strictly higher-priority project can take the slot
at the next safe checkpoint. An explicit operator pause is never bypassed
by any scheduling path.

**Troubleshooting:** `/queue` reports who holds the slot and every project's
queue state; the durable fenced exec-lease record lives at
`<state_dir>/exec_lease.json`. A project stuck on `paused`/`blocked`/`disabled`
is skipped by design; `unknown` means the probe failed (rate limit, auth,
network) and is never treated as an empty queue. Startup rejections (e.g.
`priority_drain` with `coordination.mode: distributed`) name the offending
field. See [docs/multi-project.md](docs/multi-project.md) ("24/7 unattended
operation", "Priority-drain scheduling", "Runtime priority & scheduler
management", "Exclusive execution lease") for the full semantics, and the
[deployment playbook](docs/deployment-playbook.md) / [diagnostic runbook](docs/diagnostic-runbook.md) for Pi operations.

## Remote inference: Raspberry Pi (Linux ARM64) → Mac Studio

The supervisor runs on a Raspberry Pi and sends inference to a Mac Studio
over the LAN. The Pi hosts the supervisor; the Mac hosts the MLX model.

### Mac side (serve the model)

Serve the MLX model with an OpenAI-compatible server, e.g.
`mlx_server --model <path> --port 8000`. Protect it with its own API key
environment variable. The endpoint must answer `GET /models` (the model
catalog) so the supervisor can validate the model ID before a stage runs.

### Pi side (point config.yaml at the Mac)

```yaml
models:
  plan:
    provider: omlx
    base_url: https://<mac-host>:8000/v1   # your Mac's LAN/Tailscale host
    api_key: "${OMLX_API_KEY}"             # env reference, never inlined
    id: Qwen3.8-27B-4bit
```

- `provider: omlx` with a `base_url` is a remote OpenAI-compatible endpoint;
  without `base_url` it is the macOS built-in MLX provider (macOS-only — on
  any other host the config is rejected at load time so a Raspberry Pi never
  silently targets a local runtime that does not exist).
- `api_key` must be an environment reference (`${VAR}`); the literal value is
  resolved from the Pi's environment and sent only to the declared endpoint.

### Preflight: `pi-autopilot doctor`

`doctor` probes `GET /models` on every remote endpoint and:

- exits **non-zero** with an actionable message when the endpoint is
  unreachable or rejects the credential (check LAN route, firewall, that the
  Mac process is bound, TLS, and that the env var is set);
- prints a **WARNING** (not a failure) when a model ID is missing from an
  otherwise-reachable catalog;
- appends a transport warning for plain `http://` off-LAN endpoints.

Run it before each run. When the Mac is off, the affected stage blocks with
the doctor's actionable error — the supervisor never substitutes a local
Ollama for the model the plan was written for.

### Transport and credentials

- Trusted-LAN `http` is acceptable but flagged; prefer a private network
  (Tailscale) or an `https` reverse proxy.
- The key travels only to the user-declared endpoint and never to logs,
  `models.json`, argv, or Telegram output.

### Outage behavior

`doctor` is the *startup* gate; while the supervisor is *running*, a remote
endpoint that dies mid-stage is an outage the supervisor waits out instead
of burning the stage's code-fix retry counter:

- The waiting state is persisted in `state.json` (`remote_outage_since`,
  `remote_host` — host:port only, never a key — `remote_probe_count`,
  `remote_backoff_until`, `remote_notified`, `remote_reminder_at`), so a
  supervisor restart mid-outage resumes the episode without resetting the
  backoff schedule or re-notifying.
- The supervisor probes the remote endpoints with bounded exponential
  backoff — 30 s, 1 m, 2 m, … capped at 60 min — and resumes the interrupted
  stage automatically in a fresh Pi session when the endpoint returns.
- Telegram is notified exactly once on the offline transition, once on the
  online transition, and at most once per hour while the outage continues.
- `/status` shows the waiting phase, the endpoint host, and the elapsed
  outage.
- Provider out-of-memory / context-limit failures are bounded in a separate
  counter (`oom_count`, max 5) with their own backoff (2 m → 30 m) and a
  distinct block message; they never consume the stage retry counter either.
- Code-fix retries (`attempts`), loop/idle/`stopReason` failures, gate
  errors, and rejected credentials keep their existing retry → block
  behavior.

## Hybrid inference and cloud providers (issue #106, default off)

The controller prefers local inference 24/7 (Raspberry Pi supervisor +
remote Mac Studio/oMLX). An optional paid remote provider can be configured
as a **local-first fallback**, but cloud use is double opt-in and disabled
by default — globally (`inference.cloud.enabled`) and per project
(`projects[].cloud.enabled`). With both gates closed, behavior is
byte-identical to the local-only setup above.

- **Provider catalog** (`inference.providers`): named endpoints with kind
  (local/cloud), protocol, OpenAI/Anthropic-compatible endpoint, region
  (never defaulted), env-backed credentials (literal cloud keys are
  rejected), model catalog with context/output limits, request deadlines and
  tariff references, capabilities, health policy and budget scope.
- **Paid API vs subscription**: `credential_type: subscription` is rejected
  unless `unattended: true` attests that the provider terms expressly permit
  unattended use; `paid_api` (pay-as-you-go) is the default.
- **Ordered candidates** (`models.<role>.candidates`): per-phase routing
  preference lists referencing the catalog — first candidate is the primary,
  later ones are authorized fallbacks. Unknown providers/models and unsafe
  cloud policies reject the config at load (fail closed).
- **Per-project isolation**: each project opts in/out independently and can
  override role routing (including an allowlist of cloud providers) without
  affecting another project.

Runtime failover, usage capture and circuit breakers build on this contract
in #107/#108/#111. Full schema, security rules and an illustrative
local-first config with env secrets: **[docs/hybrid-inference.md](docs/hybrid-inference.md)**.

## Operations documentation

Step-by-step runbooks for deploying, securing, diagnosing, and smoke-testing
the supervisor. Each is self-contained and cites the README sections above
as the source of truth for behavior:

- **[Deployment playbook](docs/deployment-playbook.md)** — Raspberry Pi + Mac
  Studio end-to-end setup: native systemd and rootless Podman Quadlet paths,
  install → upgrade → rollback → reboot recovery, native↔container switchover.
- **[Multi-project deployment](docs/multi-project-deploy.md)** — the documented
  multi-project pilot: Raspberry Pi controller + Mac Studio remote oMLX
  inference, safe pilot config (`auto_merge: false`), capacity knobs, optional
  coordinated second server (schema and semantics:
  [multi-project.md](docs/multi-project.md), coordination:
  [multi-instance.md](docs/multi-instance.md)).
- **[Security & recovery runbook](docs/security-runbook.md)** — hardening,
  secret management/rotation, backup/restore, outage recovery, incident
  response.
- **[Diagnostic runbook](docs/diagnostic-runbook.md)** — systematic diagnosis:
  authentication, remote oMLX downtime/OOM/context, Telegram model switching,
  blocked stages, architecture-dependent checks.
- **[Smoke-test checklist](docs/smoke-test-checklist.md)** — end-to-end
  issue → PR → CI → merge validation, manual and auto merge-policy variants.
- **[Hybrid inference](docs/hybrid-inference.md)** — opt-in cloud provider
  configuration: provider catalog, double cloud gate, per-project auth and
  local-first candidate routing (issue #106, default off).
- **[Complexity & risk assessments](docs/complexity-assessment.md)** — the
  versioned, bounded-enum contract for task complexity and risk (issue #123):
  anchored dimensions, deterministic unknown-high-risk floors, distinct
  triage/planner artifacts, the worked examples and the opt-in adaptive
  tier routing that consumes them (issue #126, default off) — plus the
  read-only complexity outcome metrics (`/metrics`, `pi-autopilot metrics`)
  that tie assessments to observed delivery (issue #127).
- **[Context-growth audit](docs/context-growth-audit.md)** — a reproducible,
  offline baseline of Pi token consumption (issue #135): `pi-autopilot
  context-audit` ranks per-stage input hotspots, measures context growth per
  session and flags repeated-read churn from the durable telemetry
  (`usage.jsonl` + raw session logs) — read-only, counts only (no prompts,
  arguments or repo content), no inference spend; the fixture-corpus
  baseline is pinned by `TestContextAuditCorpus`. The opt-in
  `token_attribution: true` flag (issue #136) adds per-request source
  attribution (prompt/tool-output/conversation sizes reconciled against
  provider-reported usage, explicit unclassified residual, unique vs
  retransmitted split) exported via `pi-autopilot context-audit -attribution`.
- **[Prompt & tool overhead](docs/prompt-tool-overhead.md)** — opt-in
  fixed-overhead reduction (issue #138): versioned phase-specific prompt
  templates with canonical serialization and a required-instruction guard,
  declarative phase tool sets that can never widen permissions, and the
  offline `pi-autopilot prompt-benchmark` (deterministic per-phase
  overhead report; the v1 triage template measures ~-240 estimated tokens
  per request). Default off — legacy prompts and tool allowlists stay
  byte-identical for rollback.
- **[Context optimization profiles](docs/context-profiles.md)** — opt-in
  provider-aware budgets (issue #137): versioned, validated targets and
  limits per provider class/phase/tier (`context_profiles.enabled: true`,
  default off). Targets are optimization goals; the hard limit plus output/
  reasoning reserves is a fail-safe admission boundary — oversized requests
  are refused before transmission, never sent. `pi-autopilot doctor`
  prints the effective resolved profile per role.
- **[Compaction policies](docs/compaction-policies.md)** — opt-in
  `compaction_policy` (issue #141): deterministic evaluate-then-act
  decisions around Pi's built-in overflow recovery (admission safety,
  storm guards, economic tradeoff, reserve band) with a full compaction
  ledger under the #108/#110 accounting discipline. Benchmark offline with
  `pi-autopilot compaction-benchmark`. Default off — byte-identical.
- **[Prefix-cache stability](docs/prefix-cache-stability.md)** — opt-in
  `prefix_cache` (issue #142): stable prompt prefixes first with dynamic
  content appended after a canonical marker, per-provider cache semantics
  pinned from official contracts (Anthropic/OpenAI), digest-only prefix
  fingerprinting with named invalidation causes, and a prefcache ledger
  for absolute uncached-token/cost measurement. No warm-up requests; never
  fabricated cache hits. Benchmark offline with
  `pi-autopilot prefix-cache-benchmark`. Default off — legacy order kept.
- **[Repository index](docs/repository-index.md)** — opt-in
  `repo_index` (issue #143): deterministic project-scoped index over
  git-tracked paths with Go AST symbols/imports, bounded ranked search
  with line references, explicit ranged expansion (ranking is never a hard
  exclusion), worktree containment, symlink safety, secret exclusion and
  revision/worktree staleness guards. No embeddings, no extra LLM calls.
  Offline CLI: `pi-autopilot repo-search <dir> <query...>`. Default off.
- **[Knowledge caching](docs/knowledge-cache.md)** — opt-in
  `knowledge_cache` (issue #144): bounded per-project metadata store with
  provenance and revision/content hashes (digests and references only, no
  raw source), session-scoped compact references for repeated unchanged
  reads, strict invalidation on revision/content/config changes, and
  diff-bound verification that is never reused as proof for a new diff.
  Benchmark offline with `pi-autopilot knowledge-cache-benchmark`.
  Default off.
- **[Deterministic call elimination](docs/deterministic-calls.md)** —
  opt-in `deterministic_calls` (issue #145): zero-inference transitions
  where a deterministic operation already exists (status polls, git/GitHub
  bookkeeping, dependency checks, verification selection, duplicate
  events, validated-evidence reuse with strict fingerprint invalidation).
  Required review and security judgment are never skipped; transient
  failures route to bounded escalation instead of pointless retries.
  Benchmark offline with `pi-autopilot deterministic-calls-benchmark`.
  Default off.
- **[Delivery outcome benchmarks](docs/delivery-benchmarks.md)** —
  opt-in `delivery_bench` (issue #146): paired baseline/optimized
  benchmark arms across ten work-type scenarios on pinned revisions with
  equivalent gates; failures and regressions always reported, projections
  labeled separately from observed results, the 30–50% input-token target
  framed as a target — never a gate. Replay-only offline; real trials
  opt-in and budgeted. Report with
  `pi-autopilot delivery-benchmark`. Default off.
- **[Per-project local_verify setup](docs/local-verify-setup.md)** —
  opt-in per-project `local_verify` block (issue #153): operator-declared
  bootstrap/setup commands provision isolated toolchains under each
  project's persistent state dir (no controller-image change, no `act`);
  content-addressed caching keyed by recipe + env + lockfiles + arch;
  credential-free constructed check environments; setup failure BLOCKS
  with diagnostics — never a silent skip. Legacy configs unchanged.
- **[Structured context artifacts](docs/context-artifacts.md)** — opt-in
  `context_artifacts` (issue #140): versioned, schema-validated,
  deterministic handoff artifacts replace concatenated transcripts for
  fresh Pi sessions — freshness anchors, bounded fields, evidence
  references with digests; stale/missing artifacts are explicit, never
  silently valid. Benchmark offline with `pi-autopilot context-benchmark`.
  Default off — legacy handoff context stays byte-identical.
- **[Bounded tool output](docs/bounded-tool-output.md)** — opt-in
  `tool_output_bounds` (issue #139): the supervisor's prompt-embedded
  command outputs become deterministic bounded summaries (exact exit codes,
  failure lines, digests, omission notices, repeat-dedup) while the full
  redacted output persists in scoped artifacts with paginated/filtered
  retrieval (`pi-autopilot tool-output get|meta`); benchmark offline with
  `pi-autopilot tool-benchmark`. Default off — byte-identical behavior.
- **[Telegram command registration](docs/telegram-commands.md)** — every
  supported command is registered automatically with Telegram's native
  command menu (`setMyCommands`, issue #128): one authoritative registry
  drives `/help`, the menu and the dispatch-coverage guard tests; the sync is
  idempotent, lease-holder-only, bounded and never blocks development; opt
  out with `telegram_commands_disabled: true`. Parameterized commands also
  get **interactive inline-keyboard selectors** (issue #129): bare `/use`,
  `/fix`, cursorless `/pause`//`resume`, `/priority` and `/scheduler` open
  server-bound menus (opaque short callbacks, per-callback authorization,
  explicit confirmation for disruptive actions, duplicate-tap protection);
  textual commands stay fully backward compatible.

## Linux Installation

### Requirements

- **System**: Linux (Ubuntu 22.04+, Debian 12+, CentOS 8+, Rocky Linux 9+)
- **Go**: go1.27.4+ (`go version`)
- **GIT**: `git` in PATH
- **gh**: GitHub CLI authenticated (`gh auth status`)
- **pi**: <https://pi.dev> installed locally
- **Model inference**: Run locally (Ollama) or remotely (a Mac Studio oMLX
  server, an OpenAI/Anthropic-compatible endpoint, or a remote Ollama).
  For the canonical Raspberry Pi → Mac Studio topology, see the
  [Remote inference](#remote-inference-raspberry-pi-linux-arm64--mac-studio)
  section and the
  [deployment playbook](docs/deployment-playbook.md).

### Installation

```bash
# Clone or download
unzip pi-autopilot.zip
cd pi-autopilot

# Prepare dependencies
go mod tidy
go test ./...
go build -o pi-autopilot ./cmd/pi-autopilot

# Configure
cp config.example.yaml config.yaml
chmod 600 config.yaml
```

### Ollama Configuration (local inference)

> **Remote inference is a first-class option.** On a Raspberry Pi, the
> recommended topology is to run inference on a Mac Studio (or any
> OpenAI/Anthropic-compatible endpoint) and point `config.yaml` at it with a
> `base_url`. See the
> [Remote inference](#remote-inference-raspberry-pi-linux-arm64--mac-studio)
> section and the
> [deployment playbook](docs/deployment-playbook.md).
> Local Ollama is an alternative for hosts with sufficient RAM.
>
> **Doctor pre-flight**: any remote-endpoint `config.yaml` must pass
> `pi-autopilot doctor` before the supervisor will run — the endpoint must
> answer `GET /models`. The supervisor fails/blocks on an unreachable or
> rejected endpoint; it never silently falls back to a local provider.

1. Install Ollama: <https://ollama.com>
2. Download recommended models:

  ```bash
  # For servers with 8GB RAM or more
  ollama pull qwen2.5:7b
  ollama pull qwen2.5:1.5b

  # For servers with 16GB+ RAM
  ollama pull qwen2.5:14b
  ollama pull qwen2.5:32b
  ```

3. Update `config.yaml` with Ollama models:

```yaml
models:
  investigate:
    provider: ollama
    id: qwen2.5:7b
    thinking: low
  plan:
    provider: ollama
    id: qwen2.5:7b
    thinking: medium
  implement:
    provider: ollama
    id: qwen2.5:7b
    thinking: "off"
  review:
    provider: ollama
    id: qwen2.5:1.5b
    thinking: low
  chat:
    provider: ollama
    id: qwen2.5:7b
    thinking: low
```

## macOS Installation

### Requirements

- **System**: macOS (Apple Silicon or Intel)
- **Go**: go1.27.4+
- **GIT**: `git` in PATH
- **gh**: GitHub CLI authenticated
- **pi**: <https://pi.dev> installed locally
- **MLX**: For Apple Silicon optimized models

### Installation

```bash
unzip pi-autopilot.zip
cd pi-autopilot
go mod tidy
go test ./...
go build -o pi-autopilot ./cmd/pi-autopilot
cp config.example.yaml config.yaml
chmod 600 config.yaml
```

### MLX Model Configuration (Apple Silicon)

Converge MLX models from Hugging Face:

```bash
# Run single model
python -m converge --model-id Qwen/Qwen2.5-7B-Instruct --mlx --quantize 8

# Or use pre-existing MLX models
conda install -c pytorch mlx -c conda-forge conda-forge::mlx
```

Update `config.yaml`:

```yaml
models:
  investigate:
    provider: omlx
    id: Qwen3.5-9B-MLX-8bit
    thinking: low
  plan:
    provider: omlx
    id: Qwen3.8-27B-4bit
    thinking: medium
  implement:
    provider: omlx
    id: Qwen3-Coder-Next-MLX-4bit
    thinking: "off"
  review:
    provider: omlx
    id: GLM-4.7-Flash-MLX-8bit
    thinking: low
  chat:
    provider: omlx
    id: GLM-4.7-Flash-MLX-8bit
    thinking: low
```

### Ollama Configuration (also supported on macOS)

```bash
ollama pull qwen2.5:7b
ollama pull qwen2.5:1.5b
```

```yaml
models:
  investigate:
    provider: ollama
    id: qwen2.5:7b
    thinking: low
  plan:
    provider: ollama
    id: qwen2.5:7b
    thinking: medium
  implement:
    provider: ollama
    id: qwen2.5:7b
    thinking: "off"
  review:
    provider: ollama
    id: qwen2.5:1.5b
    thinking: low
  chat:
    provider: ollama
    id: qwen2.5:7b
    thinking: low
```

## Windows Installation

> **Note**: pi-autopilot does not build or run natively on Windows (the durable
> state uses `syscall.Flock`, unavailable on Windows). On Windows, run it inside
> WSL2 (a Linux distribution) as this section describes — the supervisor is a
> `linux/*` process; the Ollama model may run on Windows and be reached over the
> network.

### Requirements

- **System**: Windows 10/11
- **Go**: go1.27.4+
- **GIT**: Git for Windows or WSL2
- **gh**: GitHub CLI
- **pi**: <https://pi.dev> (recommended via WSL2 for better performance)

### Installation

```bash
# Option A: Windows Subsystem for Linux 2 (WSL2) - RECOMMENDED
wsl --install
# In the installed Linux distribution:
sudo apt update
sudo apt install git
wget -qO- https://ollama.ai/install.sh | sh
ollama pull qwen2.5:7b
ollama pull qwen2.5:1.5b
```

### Ollama Configuration for Windows

```yaml
models:
  investigate:
    provider: ollama
    id: qwen2.5:7b
    thinking: low
  plan:
    provider: ollama
    id: qwen2.5:7b
    thinking: medium
  implement:
    provider: ollama
    id: qwen2.5:7b
    thinking: "off"
  review:
    provider: ollama
    id: qwen2.5:1.5b
    thinking: low
  chat:
    provider: ollama
    id: qwen2.5:7b
    thinking: low
```

## Complete Model Configuration (cross-platform)

```yaml
# Set the exact IDs returned by: ollama --list (Linux) or pi --list-models (macOS)
models:
  investigate:
    provider: ollama  # or omlx for macOS Apple Silicon
    id: qwen2.5:7b    # change based on your hardware
    thinking: low
  plan:
    provider: ollama
    id: qwen2.5:7b
    thinking: medium
  implement:
    provider: ollama
    id: qwen2.5:7b
    thinking: "off"
  review:
    provider: ollama
    id: qwen2.5:1.5b
    thinking: low
  chat:
    provider: ollama
    id: qwen2.5:7b
    thinking: low
  # Optional: orders the open-issue queue; inherits the plan model when absent
  triage:
    provider: ollama
    id: qwen2.5:7b
    thinking: low
  # Optional: derives the local check list per repository; inherits the plan
  # model when absent, and the plan's checks block stands in when the run fails
  verify:
    provider: ollama
    id: qwen2.5:7b
    thinking: low

# Models allowed via Telegram commands
allowed_models:
  - qwen2.5:7b
  - qwen2.5:1.5b
```

## Telegram Configuration

For notifications and interactive control, create a bot with BotFather.

1. Chat with @BotFather in Telegram
2. Create a new bot: `/newbot`
3. Copy the token it provides

To get the chat ID:

1. Send `/start` to the bot from your private chat
2. The bot will respond with all detected chat IDs
3. Copy **only your chat ID** to `telegram_chat_id` in the YAML

### Example bot message

```text
Bot: ⛔ Issue #148 blocked in implement due to memory shortage.
You: /models
You: /use implement 3
You: /chat
You: What failed and where can I resume?
Bot: [model diagnostic response, read-only]
You: /fix Split into smaller changes, reuse plan and logs.
Bot: Retrying implement with a new Pi session.
```

### Available commands

`/begin <repo> [milestone]` (alias `/start`), `/reset`, `/status`, `/models`, `/use <investigate|plan|verify|implement|review|chat|triage> <n>`, `/chat`, `/ask <question>`, `/exit`, `/fix <prompt>`, `/retry`, `/pause`, `/resume`, `/skip` and `/mainhealth` (`/mainhealth resume` for the operator override). The bot only accepts messages from the chosen `telegram_chat_id`.

`/chat` also accepts an inline question — `/chat <question>` enables the diagnostic chat and answers the question immediately with the chat model. A bare `/chat` enables the mode and the subsequent plain text is the question; `/ask <question>` is a one-off answer without changing the mode.

**Agent chat mode (opt-in):** with `chat_agent.enabled: true` in the project config, the interactive chat sessions (`/chat <question>` and plain-text chat mode) run as an agent: write-capable tool allowlist inside the issue's own worktree, so the session can reproduce a failure with bounded commands and fix it there. It never commits, pushes, merges or publishes (Go owns the git/GitHub lifecycle) and never weakens or bypasses deterministic gates; after changes, `local_verify`/review/CI re-verify on `/retry`, so nothing reaches GitHub until publish. The automatic blocked-stage diagnosis stays read-only. Default off: the chat remains a read-only recovery assistant.

### Configuration in config.yaml

```yaml
telegram_chat_id: 123456789  # Your chat ID
```

### Manual Mode (Start with Repository Specification)

Pi Autopilot can run in **manual mode** where it waits for a Telegram command to specify the repository and milestone before processing issues. This is useful when you want to control exactly when work begins or when you want to process issues from a specific repository.

**Behavior:**
- If `config.yaml` has `repo: ""` and no issue state is saved, autopilot enters `waiting_for_start` phase
- It polls for Telegram messages but does NOT auto-discover GitHub issues
- Use `/begin <repo> [milestone]` to begin work
- When `/begin` is received, autopilot runs triage: it lists every open issue of that repository, orders the queue, and starts the first one; a running issue is backed up and the queue restarts
- When the queue empties it sends one "no work" notification and keeps polling silently, starting automatically when eligible issues appear

**Usage:**

```text
# 1. Start with empty config or manual_repo/milestone in config.yaml
export PI_AUTOPILOT_TELEGRAM_TOKEN='YOUR_BOT_TOKEN'
./pi-autopilot run -config config.yaml

# 2. Send command in Telegram
/begin world-dolphins/test main

# 3. Autopilot will now process issues for that repo/milestone

# 4. To reset to auto-discover mode
/reset
```

**New Commands:**
- `/begin <repo> [milestone]` — Start manual work on specific repo/milestone
- `/reset` — Clear manual config and resume auto-discover mode
- `/status` — View current status (shows "waiting for manual /begin" when in manual mode)

**Example Manual Mode Flow:**

```text
Bot: Pi Autopilot started. Waiting for /begin <repo> [milestone] command.
You: /status
Bot: Autopilot waiting for manual /begin <repo> [milestone] command.
You: /begin world-dolphins/newsletter main
Bot: Starting manual work on repo=world-dolphins/newsletter, milestone=main. The next issue(s) with label="agent-ready" will be processed.
You: /status  
Bot: Issue #1: Fix broken link
    Phase: repository_setup
    Merge policy: manual
    ...
```

## Startup

### Initial preparation

```bash
export PI_AUTOPILOT_TELEGRAM_TOKEN='YOUR_BOT_TOKEN'

# Verify binaries and models
./pi-autopilot doctor -config config.yaml

# Sync and validate the isolated Pi installation (idempotent)
./pi-autopilot setup -config config.yaml

# Discover chat ID if you don't have it
./pi-autopilot discover-chat

# Verify configuration
./pi-autopilot status
```

### Single run (manual mode)

```bash
./pi-autopilot run -config config.yaml -once
```

Processes one issue and exits. Useful for testing.

### Continuous run (automatic mode)

```bash
./pi-autopilot run -config config.yaml
```

Triage orders the open issues (LLM order, deterministic fallback) and the supervisor works through the queue until it is empty; it then notifies once and waits.

### Interactive run with Telegram

```bash
./pi-autopilot run -config config.yaml
# The bot will notify you in Telegram when intervention is needed
```

## System service (user-level, no root)

The supervisor is designed to run unattended as a *user-level* system service: `gh` authentication, model servers, and credentials are per-user, so no `sudo` is needed.

```bash
export PI_AUTOPILOT_TELEGRAM_TOKEN='YOUR_BOT_TOKEN'

pi-autopilot service install -config config.yaml   # run pre-enable checks, write the unit, and start it
pi-autopilot service status -config config.yaml
pi-autopilot service stop
pi-autopilot service restart
pi-autopilot service uninstall
```

- **Secret handling**: `service install` writes the bot token to an owner-only file, `state_dir/service-secrets.env` (mode `0600`), referenced by the unit — never inlined in the unit itself. macOS launches a sourcing wrapper (`state_dir/service-run.sh`, mode `0700`) that loads the file and exec's the binary; Linux uses a hard `EnvironmentFile=`. You may add other `KEY=VALUE` lines to that file (e.g. provider API keys) and re-install preserves them, rewriting only the token line. The same file is mount-friendly for Podman/containers.
- **macOS**: writes `~/Library/LaunchAgents/com.javi.pi-autopilot.plist` (launchd: `RunAtLoad` + `KeepAlive`), carries only `PATH` in the unit, and logs to `state_dir/service-logs/`.
- **Linux**: writes `~/.config/systemd/user/pi-autopilot.service` (`Restart=always`), enables it for your user session, and restarts it so an upgrade picks up the new binary immediately. For boot start without a login session run `loginctl enable-linger`.
- **Pre-enable checks**: `service install` runs the full `doctor` gate (git/gh/pi presence, `gh auth status`, managed Pi + models, key sources, remote endpoints) and fails closed before writing anything or enabling the unit. Fix the reported cause and re-run install.
- **Idempotent & upgrade-safe**: re-running `service install` is safe — it does not erase `state.json`, worktrees, or your operator config, and it re-points the unit at the binary that is running now (bootout-before-bootstrap on macOS, unconditional `systemctl --user restart` on Linux).

**Architecture & binary**: the unit always points at the *current* executable (`os.Executable()`), which is by definition built for the host architecture. Supported targets are `darwin/arm64`, `linux/arm64`, `linux/amd64`, and `darwin/amd64`; `pi-autopilot version` prints the version, the source commit, and `GOOS/GOARCH` so you can confirm a build matches its host and inspect its exact source revision. The install output reports `platform: <os>/<arch>` and the resolved binary path. Release tags now publish signed, checksummed per-platform binary artifacts — see the *Releases* section below.

## Container (self-contained multi-arch controller image)

The supervisor ships as a self-contained, multi-arch OCI image (`Containerfile` at the repo root) that bundles the Autopilot binary, Node.js, Pi (the `@earendil-works/pi-coding-agent` CLI), Git, GitHub CLI, the Go toolchain, and CA certificates. **Model inference is always remote** — the image ships no oMLX/Ollama client and no model weights; the supervisor probes the OpenAI/Anthropic-compatible endpoint you declare in `config.yaml` (e.g. a Mac Studio oMLX server, see *Remote inference* above).

### Build

```
# Multi-arch (linux/amd64 + linux/arm64):
docker buildx build --platform linux/amd64,linux/arm64 \
  --build-arg VERSION=v1.2.3 --build-arg COMMIT=$(git rev-parse HEAD) \
  -t pi-autopilot:ci .

# Single arch (e.g. the Raspberry Pi target):
docker buildx build --platform linux/arm64 --load -t pi-autopilot:ci -f Containerfile .
```

Every external input is pinned in the `Containerfile`: base image tags (`golang:1.27.4-bookworm`, `node:26.13.1-trixie-slim`), the exact Pi npm version (`@earendil-works/pi-coding-agent@1.7.0`), the gh release tag + per-arch sha256 (`cli/cli v2.106.0`), and the Go toolchain release + per-arch sha256 (`go1.27.4`). The gh and Go toolchains are downloaded per-arch and **sha256-verified at build** — a tampered or mistyped checksum fails the build. The runtime base is Debian 13 (trixie) because Debian 12's `zlib1g` carries a `will_not_fix` critical CVE (CVE-2023-45853) that would block the fail-on-critical image scan; trixie ships the fixed zlib 1.3.1. All pins have a canonical machine-readable manifest (`container/pins.yaml`) kept in sync by the deterministic updater — see [Containerfile pins](docs/container-pins.md): `go run ./cmd/update-container-pins --check` (CI gate) and `--update gh|go` (official upstream checksums, atomic rewrites, reviewable PRs).

### Layout

| Path | Mount | Mode | Contents |
|---|---|---|---|
| `/autopilot/config` | `config.yaml` | read-only | the operator's config |
| `/autopilot/state` | persistent volume | read-write | `state.json`, `worktrees/`, `pi/agent`, `pi/sessions`, `service-secrets.env` |
| `/autopilot/home` | volume | read-write | the unprivileged user's HOME (git config, gh credentials) |

The image runs the **`autopilot` user (UID/GID 1000)** — never root. `docker-compose.yml` sets `read_only: true` (with a `/tmp` tmpfs), `cap_drop: [ALL]`, `no-new-privileges`, `user: "1000:1000"`, and `stop_grace_period: 60s`. `STOPSIGNAL SIGTERM` is set in the image so `docker stop` sends SIGTERM straight to the supervisor (PID 1 via the entrypoint `exec`), which signals its Pi/git/gh children and persists state before exiting.

### Run

```
# With compose (see docker-compose.yml):
docker compose up -d

# Or directly:
docker run -d --name pi-autopilot \
  --read-only --tmpfs /tmp \
  --cap-drop ALL --security-opt no-new-privileges:true \
  -v $(pwd)/config.yaml:/autopilot/config/config.yaml:ro \
  -v autopilot-state:/autopilot/state \
  -v autopilot-home:/autopilot/home \
  --env-file ./env \      # PI_AUTOPILOT_TELEGRAM_TOKEN, OMLX_API_KEY, GH_TOKEN, etc.\
  --stop-timeout 60 \
  pi-autopilot:ci
```

The entrypoint fails closed if `/autopilot/config/config.yaml` is missing or `/autopilot/state` is not writable, with an actionable message. It sources `/autopilot/state/service-secrets.env` if present (the same owner-only `0600` file `service install` writes on a host — see *System service*), then `exec`s `pi-autopilot run -config /autopilot/config/config.yaml`.

### Secret / env contract (never baked)

No credentials, bot token, `gh` auth material, or model weights exist in any image layer. `config.yaml`, `.env`, `service-secrets.env`, `autopilot-state*/` and `*.log` are excluded from the build context by `.dockerignore` (mirroring the release archive safety-scan denylist), and CI runs a post-build denylist walk that fails closed on any of them (AC-4). Secrets enter **only at runtime**:

- **environment variables** (`PI_AUTOPILOT_TELEGRAM_TOKEN`, `OMLX_API_KEY`, `GH_TOKEN`, `OPENAI_API_KEY`, `ANTHROPIC_API_KEY`, …) via `--env-file` / compose `environment`, and/or
- the **`service-secrets.env`** owner-only file mounted under `/autopilot/state` (mode `0600`).

### First-run UID contract

The container user is UID/GID 1000. Pre-populated `autopilot-state` / `autopilot-home` volumes owned by a different host UID will trip git's *dubious ownership* guard. Either:

- `chown -R 1000:1000` the volumes once before first run, **or**
- run with `user: "<host-uid>:<host-gid>"` matching the volume owner.

The entrypoint scopes `git safe.directory` to the worktrees root (`/autopilot/state/worktrees`) and its direct children (`issue-<n>` directories) — **never the global `*` wildcard** — so a compromised host file outside the worktree tree cannot be silently trusted by git.

### Toolchain & worker variants

The controller image carries the **Go toolchain** (`go1.27.4`) and **Node/npm**, so Go- and Node-language `check_commands` run in-container. Repositories that need other toolchains are served by an explicit path rather than silently counting a missing toolchain as success:

- **(a) built-in** — Go + Node are present; a check command referencing a *missing* binary exits non-zero and is recorded **failed** (the supervisor's existing `local_verify` semantics — a missing toolchain is a failure/block, never a silent pass).
- **(b) declared worker variant** — build a sibling image that adds the extra toolchain for repos that need it (out of scope for the controller image; keep the controller lean).
- **(c) `remote_checks`** — the existing `remote_checks` config block (see `config.example.yaml`) dispatches a same-repo GitHub Actions workflow on the exact head commit to satisfy architecture-specific / toolchain-specific checks the container records `BLOCKED`.

### Rollback

The image is stateless (all durable state is on the `autopilot-state` volume). Rollback = pull/rebuild the previous image tag and `docker compose up -d` again — the state volume is untouched by design. To discard state entirely, remove the volume (`docker volume rm pi-autopilot_autopilot-state`) — never do this while a run is active.

### GHCR image (published on every release)

Every SemVer release (a version-bumping push to `main`) publishes a multi-arch image (linux/amd64 + linux/arm64) to GitHub Container Registry, and the release workflow fails closed if the image is not verified and resolvable before the release completes:

- `ghcr.io/<owner>/<repo>:v<V>` — the immutable version tag (matches the git tag and the `pi-autopilot version` output), plus a moving `:latest` tag
- **Verify-before-tag**: the multi-arch manifest is integrity-checked, Trivy-scanned (fail-on-critical), and cosign-signed + verified keylessly (public repos) *before* the version tag is minted — an unverified image is never addressable by a stable tag
- BuildKit SBOM + SLSA provenance are pushed as OCI artifacts alongside the image
- The release notes record the version, the source commit, and the full immutable ref `ghcr.io/<owner>/<repo>@sha256:<digest>`
- Reruns are idempotent and non-destructive: a matching digest is a no-op, a differing digest fails closed (the tag is never overwritten in place)

Pull by version, then pin the immutable digest from the release notes:

```bash
podman pull ghcr.io/<owner>/<repo>@sha256:<digest>   # or: docker pull
```

Verify the keyless signature (public repos; the GitHub actor identity is in the release workflow run):

```bash
cosign verify ghcr.io/<owner>/<repo>@sha256:<digest> \
  --certificate-identity "<github actor>@users.noreply.github.com" \
  --certificate-oidc-issuer "https://token.actions.githubusercontent.com"
```

**Package visibility**: the first push creates the GHCR package **private** by default. To allow anonymous pulls, the repository owner must set the package to public in *Settings → Packages → public* (no workflow token can do this). Until then, pull with `podman login ghcr.io` (any user with access to the repository).

## Container deployment (rootless Podman Quadlet)

The supervisor can be deployed as a **rootless Podman Quadlet** container under the systemd *user* manager (no sudo, no Docker). This is the recommended always-on deployment on a Raspberry Pi: the container survives reboot, restarts on failure, and shares the same state dir + takeover lock as a native supervisor.

### Prerequisites

- Raspberry Pi OS 64-bit (linux/arm64)
- Rootless `podman` with Quadlet support (`podman quadlet` — verify with `podman version`
  + `systemctl --user status podman-user@.service` or the equivalent user-session setup)
- A systemd user session (`systemctl --user status` must work)
- The controller image available locally — either pull the published release
  image (`podman pull ghcr.io/<owner>/<repo>@sha256:<digest>`, see
  *GHCR image (published on every release)* above) or build it from `Containerfile`
- **Minimum Podman version**: the Quadlet directives used (`RootFileSystem=`,
  `ContainerFile=`, `ContainerCapDrop=`, `ContainerReadWritePaths=`) require a
  Podman release with Quadlet `.container` support. Verify with
  `podman quadlet --help`; if the directives are unavailable, the install
  pre-gate will report it.

### Install

```sh
# 1. Load the image locally (from a release tar or a local build).
podman image load -i pi-autopilot-release.tar
#    or: docker buildx build --platform linux/arm64 --load -t pi-autopilot:ci -f Containerfile .

# 2. Use ONE portable config: set state_dir to an env reference so the same
#    file works natively (default) and in the container (env override).
#    In config.yaml:
#      state_dir: "${PI_AUTOPILOT_STATE_DIR:-./autopilot-state}"

# 3. Install the Quadlet unit (renders the unit, writes it 0600, enables + starts).
pi-autopilot container install -config config.yaml -image pi-autopilot:ci

# 4. Enable linger so the container starts at boot without a login session.
loginctl enable-linger
```

`container install` is fail-closed: it runs the full `doctor` pre-enable gate
(git/gh/pi presence, `gh auth status`, managed Pi + models, key sources, remote
endpoints) and refuses to write anything if the gate fails. It also enforces the
takeover gate: it refuses when the native `pi-autopilot.service` unit is present
(`pi-autopilot service uninstall` first) — only one supervisor may run over a
given state dir.

Preview without applying: `pi-autopilot container install -config config.yaml -image pi-autopilot:ci -dry-run`

### Layout (three documented host mounts)

| Host path | Container path | Mode | Purpose |
|---|---|---|---|
| `config.yaml` (absolute) | `/autopilot/config/config.yaml` | `:ro` | read-only config (the one portable file) |
| `state_dir` (absolute) | `/autopilot/state` | rw | persistent state (state.json, worktrees, pi/agent, pi/sessions, service-secrets.env) |
| `~` (absolute) | `/autopilot/home` | rw | the unprivileged user's HOME (git config, gh creds) |

The Quadlet unit sets `Environment=PI_AUTOPILOT_STATE_DIR=/autopilot/state`, which
`ReadConfig`'s env-var expansion resolves the config's `state_dir` to — so the same
`config.yaml` file works both natively (env var unset → `./autopilot-state`) and in
the container (env var set → `/autopilot/state`).

### Security posture (AC-3)

The rendered Quadlet unit enforces a default-deny posture:

- **No `Privileged=`** — unprivileged, `ContainerUser=1000:1000`
- **No `Network=host`** — default per-container bridge network, outbound-only
  (GitHub API, remote inference endpoint, Telegram Bot API polling); no port
  bindings
- **`RootFileSystem=ro`** — read-only rootfs; only `/tmp` (`ContainerReadWritePaths=/tmp`)
  and the three declared volumes are writable
- **`ContainerCapDrop=ALL`** — no capabilities
- **Secrets** — the container entrypoint sources the owner-only `0600`
  `<state_dir>/service-secrets.env` (the same file `service install` writes on a
  host). The Quadlet unit carries no `EnvironmentFile=` and no secret values: a
  missing secret file must not hard-fail systemd before first-run; the
  supervisor's own `run` fatals on a missing token (fail-closed either way, one
  source of truth)

### Operations

```sh
# Status (unit state + takeover lock probe: held/free)
pi-autopilot container status -config config.yaml

# Logs
journalctl --user -u autopilot.service
podman logs pi-autopilot

# Stop / start / restart
systemctl --user stop autopilot.service
systemctl --user start autopilot.service
systemctl --user restart autopilot.service
# or:
pi-autopilot container stop
pi-autopilot container start
pi-autopilot container restart

# Host-side status (no container needed; reads state.json)
pi-autopilot status -config config.yaml
```

### Update / rollback (image swap, state untouched)

```sh
# Update: re-point the unit at a new image ref, reload + restart. With a
# published GHCR image the new ref is the immutable digest from the release
# notes (podman pulls it at container start):
pi-autopilot container update -config config.yaml \
  -image ghcr.io/<owner>/<repo>@sha256:<digest>
# (or a locally loaded ref: -image pi-autopilot:ci-new)

# Rollback: restore the previous image ref (tracked in state_dir/container-image.json).
pi-autopilot container rollback -config config.yaml
```

The state volume is untouched by design (stateless-image, issue #14): `state.json`,
worktrees, the managed Pi install, and `service-secrets.env` all survive the image
swap. The Telegram controls are preserved because the secret file is on the state
volume, not in the image.

### Reboot recovery checklist

1. `loginctl enable-linger` (one-time) — the user's systemd session starts at boot
   without a login.
2. `systemctl --user is-enabled autopilot.service` → `enabled` (set by `container install`).
3. After reboot: `systemctl --user status autopilot.service` → `active (running)`.
4. `pi-autopilot status -config config.yaml` → the supervisor resumed `state.json`
   (the phase/issue survive reboot; the flock is re-acquired at start).
5. If the container is `failed`: `journalctl --user -u autopilot.service` for the
   cause. The unit has `StartLimitIntervalSec=60` / `StartLimitBurst=5` so a
   lock-losing container restarts at a bounded rate instead of hammering.

### Native ↔ container switchover

The two deployments share the same state dir + flock. To switch:

1. Stop the current deployment: `pi-autopilot container stop` (or `service stop`).
2. Uninstall it: `pi-autopilot container uninstall` (or `service uninstall`).
   This removes the unit + image record (container) or unit + secret file (native).
3. Install the other: `pi-autopilot service install -config config.yaml` (or
   `container install`). The takeover gate enforces step 2 (it refuses if the
   other deployment's unit is still present).
4. The flock guarantees that even a mis-configuration that skips step 2 cannot
   run two supervisors over the same state dir — the second one fails at start.

### Uninstall

```sh
pi-autopilot container uninstall -config config.yaml
```

Removes the Quadlet unit (`~/.config/containers/systemd/autopilot.container`),
disables the container (`systemctl --user disable --now autopilot.service`),
removes the image record (`state_dir/container-image.json`), and reloads systemd.
It is idempotent (absence is fine). The state volume (state.json, worktrees,
managed Pi, secret file) is left in place — remove it manually if you want a
clean slate.

## Releases

Every tagged main commit publishes an immutable set of GitHub Release assets: per-platform binaries, a release-level `SHA256SUMS`, per-binary CycloneDX SBOMs, keyless Sigstore signatures, and SLSA build provenance — plus a versioned, signed multi-arch GHCR image (see *Container → GHCR image (published on every release)*). GitHub release assets are append-only — a CI rerun never silently replaces a published asset; the workflow fails closed on any digest mismatch instead.

### Published assets (per release `v<V>`)

| Asset | Purpose |
|---|---|
| `pi-autopilot-v<V>-<goos>-<goarch>.tar.gz` | Binary + `README.md` + `config.example.yaml`, for `linux/amd64`, `linux/arm64`, `darwin/amd64`, `darwin/arm64` |
| `SHA256SUMS` | sha256sum lines for every asset (release-level) |
| `pi-autopilot-v<V>-<goos>-<goarch>.tar.gz.sig` + `.sig.json` | Keyless Sigstore signature + bundle (public repos only) |
| `pi-autopilot-v<V>-<goos>-<goarch>.tar.gz.sbom.json` | CycloneDX SBOM of the binary (public repos only) |
| `pi-autopilot-v<V>-source.tar.gz` | `git archive` of the tagged commit (tracked files only = installation docs + config examples) |

SLSA build provenance is stored in the GitHub attestation store (OCI), keyed by asset name + digest — it is not a separate release asset.

### Installing from a release

The release tarball ships the binary plus `README.md` and `config.example.yaml` (the installation docs + config example). No `curl | sh` script is required.

```bash
# 1. Download the asset matching your platform (example: Linux arm64 / Raspberry Pi)
curl -LO https://github.com/<owner>/pi-autopilot/releases/download/v<V>/pi-autopilot-v<V>-linux-arm64.tar.gz

# 2. Verify the checksum against the release-level SHA256SUMS
curl -LO https://github.com/<owner>/pi-autopilot/releases/download/v<V>/SHA256SUMS
# On Linux, `sha256sum -c`; on macOS use `shasum -a 256`:
sha256sum -c SHA256SUMS --ignore-missing   # verifies every listed asset present locally

# 3. Extract and run
mkdir pi-autopilot && tar -xzf pi-autopilot-v<V>-linux-arm64.tar.gz -C pi-autopilot
pi-autopilot/pi-autopilot version
# Expected: pi-autopilot v<V>
#          commit=<full-sha>
#          GOOS=linux GOARCH=arm64

# 4. Install the user-level service (see the System service section above)
cp pi-autopilot/config.example.yaml config.yaml   # then edit config.yaml
pi-autopilot/pi-autopilot service install -config config.yaml
```

**macOS**: same flow with the `darwin-arm64` (Apple Silicon) or `darwin-amd64` asset. The binary is not Apple-notarized; remove the quarantine attribute after download:

```bash
xattr -d com.apple.quarantine pi-autopilot/pi-autopilot
```

### Verifying a release

Checksums (always available):

```bash
sha256sum -c SHA256SUMS --ignore-missing
```

Keyless signature + bundle (public repos only; requires `cosign`):

```bash
cosign verify-blob --bundle pi-autopilot-v<V>-linux-arm64.tar.gz.sig.json \
  pi-autopilot-v<V>-linux-arm64.tar.gz
```

SLSA build provenance (public repos only; attestation is in the GitHub attestation store):

```bash
cosign verify-attestation \
  --predicate-type https://slsa.dev/provenance/v1 \
  "pi-autopilot-v<V>-linux-arm64.tar.gz@sha256:<digest-from-SHA256SUMS>"
```

You can also view the attestation in the GitHub UI: Releases → the release → the asset → *Provenance*. The SBOM is the `.sbom.json` asset (CycloneDX JSON); inspect it with any CycloneDX-compatible tool.

### Signing & provenance policy

- **Keyless Sigstore**: binaries are signed and attested keylessly (no long-lived keys). Trust is anchored to the repository identity + the Sigstore public-good roots (Fulcio for signing, Rekor for transparency). No operator-managed key material is involved.
- **SLSA provenance**: every binary carries SLSA v1 build provenance, emitted by `actions/attest-build-provenance@v4` and stored in the GitHub attestation store. Provenance binds the binary's digest to the exact commit, workflow, and runner that built it.
- **Public-repo gate**: keyless signing and attestation require the repository to be **public** (Sigstore keyless + `id-token: write` on a public repo). When the repo is **private**, the sign/attest/SBOM steps are skipped by the `github.repository_visibility == 'public'` gate; verification then degrades to **checksums-only** (`SHA256SUMS`). The core asset set (4 platform tarballs + `SHA256SUMS` + source archive) is always published.
- **Immutability**: published assets are append-only. A CI rerun compares the existing release's asset name + sha256 digests against this build and **fails closed on any mismatch** — it never re-uploads with `--clobber`. To re-publish after a genuine change, delete the release + tag (`gh release delete v<V> --cleanup-tag`) and let the next main commit bump a fresh version.
- **Archive safety**: published archives are validated against a fail-closed denylist — `config.yaml`, bare `.env`, `autopilot-state/`, `service-secrets.env`, `*.log` are rejected. Only tracked files at the tagged commit are archived, so gitignored personal state cannot leak in.

Rollback of a bad published release: `gh release delete v<V> --cleanup-tag`, or simply let the next main commit bump a fresh version (releases are immutable by design).

**Dry-run**: preview an install or removal without touching the filesystem or the daemon. Nothing is written and no secret value is printed — only rendered artifacts, paths, modes, and the daemon actions that would run.

```bash
pi-autopilot service install -config config.yaml -dry-run
pi-autopilot service uninstall -dry-run
```

**Upgrade & rollback**: re-run `service install` from the other binary to re-point the unit. The secret file (`state_dir/service-secrets.env`), `state.json`, and worktrees are left byte-identical throughout; the unit is rewritten to reference the new executable and restarted. `service uninstall` is a full revert (unit + secret file + runner removed).

**Rotation**: if you installed an earlier build that inlined `PI_AUTOPILOT_TELEGRAM_TOKEN=` in the unit, treat that token as compromised — rotate it with BotFather, then re-run `service install` with the new token (it moves to the owner-only file and the unit is rewritten without it).

Crashes and machine reboots are covered: the unit restarts the process and the supervisor resumes from `state.json`.

## Merge policies

- **manual**: PR remains open after green CI, requires human intervention for merge
- **auto**: Supervisor executes `gh pr merge --squash` automatically

The merge policy for an issue remains **immutable once started**. Changing configuration during execution does not affect the merge policy of already-started issues.

## CI and guarantees

- Missing, skipped, pending, or unknown SHA checks are **not green**
- Each review is linked to a SHA-256 fingerprint of changed files relative to base, including untracked files
- Publication is rejected if content no longer matches the fingerprint
- The `merge` stage re-verify PR, head SHA, review status, and CI
- `ci_rerun_patterns` contains known CI infrastructure failure messages
- If logs contain one of the patterns, the supervisor may execute `gh run rerun --failed` **once per run**
- Unreported required status checks (a required check the PR head's CI never reports, e.g. a job renamed by a previous PR) are detected by comparing the base branch's ruleset required checks against the check runs reported for the head commit, after `required_check_grace_minutes` (default 5). Remediation is bounded: one `workflow_dispatch` trigger per dispatchable context (SHA-pinned), one ruleset rewrite per head SHA for stale contexts (stale names removed, head CI job names added, all other rules preserved verbatim), and a specific block naming the missing checks and the operator action otherwise. Disable with `required_check_auto_fix: false`
- Code errors return to `implement`. Failed checks are not hidden
- Never do `git reset --hard`, `git clean -fd`, force-push, remote branch deletion, or bypass protections
- Local deletions are limited to supervisor **already-merged** branches confirmed with `git branch -d`

## Dependency updates (Dependabot)

`.github/dependabot.yml` keeps Go modules (`gomod`), GitHub Actions (`github-actions`) and Docker/OCI base-image pins (`docker`, for the `Containerfile` at the repository root) up to date on a **weekly** schedule.

Rules applied to automated dependency PRs:

- **Grouping:** `minor` and `patch` updates are grouped into a single PR per ecosystem (`go-modules`, `actions`). Security and major updates are never grouped and open their own PR.
- **Labels:** `dependencies` plus the ecosystem label (`go`, `github-actions`).
- **Limits:** at most 5 open dependency PRs per ecosystem at any time.
- **Quality gates:** dependency PRs trigger the normal `Go` CI workflow (`go mod tidy`, `go test -race ./...`, `go vet ./...`) on `pull_request` and are merged through the same review and branch protection as any other PR. They never bypass checks.

Security update policy:

- Dependabot security advisories open their own PR and are reviewed promptly, ideally within a few days of creation.
- A failing build or test on a security PR is fixed in the PR (pin workaround or bump a companion dependency); the security fix is not merged red.

Major version upgrades:

- Major bumps arrive as separate PRs (they are excluded from grouping). Review the upstream changelog or release notes for breaking changes before merging.
- For Go module majors, verify API usage changes in `cmd/` and `internal/`, run `go test -race ./...` and `go vet ./...` locally, and check whether `go.mod` `go`/toolchain directives change — the pinned `go-version` in `.github/workflows/test.yml` must match.
- For GitHub Actions majors, read the action's release notes and confirm the workflow steps still pass CI on the PR.
- Merge major upgrades through the same review as any other PR; never merge on CI alone.

## Persistence and resumption

`state_dir/state.json` preserves issue, phase, triage queue, retries, Telegram temporary models, merge policy, reviewed fingerprint, published head, and CI counter.

Canonical reports live in `state_dir/artifacts/N/`; each successful attempt preserves its own Markdown and immutable handoff within `attempts/<stage>/`. Complete Pi JSONL streams remain in `sessions/` with unique names.

If the supervisor is interrupted during a Pi phase, startup launches a **completely new session**. If a final `handoff.json` for a phase already persisted, it reconciles the transition without repeating it. No coordinating Pi conversation is retained between stages.

## Development and limits

```bash
go test ./...
go test -race ./...
go vet ./...
gofmt -w cmd internal
```

Includes YAML tests, merge policy, fingerprint with untracked files, handoffs, and memory failure recovery tests.

## Platform support

pi-autopilot is a Go module with **zero external runtime dependencies** beyond the
Go standard library and the existing `go.yaml.in/yaml/v3` parser. It builds and
runs natively on the unix targets this codebase supports:

| Target | Status | Notes |
| --- | --- | --- |
| `linux/amd64` | ✅ supported | primary server target |
| `linux/arm64` | ✅ supported | Raspberry Pi 4/5 (64-bit) and other ARM64 Linux hosts |
| `darwin/amd64` | ✅ supported | macOS Intel |
| `darwin/arm64` | ✅ supported | macOS Apple Silicon (M-series) |

The supported set is cross-built and tested in CI (`TestCrossBuild`). Windows is
**not** a supported build target: the durable state uses `syscall.Flock` for the
single-instance lock, which is unavailable on Windows (see the note below).

### `pi-autopilot version`

The `version` action prints the build version and `GOOS`/`GOARCH` with zero
dependencies — no config, no network, no credentials. It is the smoke test that
a cross-compiled `linux/arm64` binary actually runs on its host:

```
$ ./pi-autopilot version
pi-autopilot dev
GOOS=linux GOARCH=arm64
```

The version string is injected at build time (release workflow) via
`-ldflags "-X main.Version=<tag>"`; the development default is `dev`.

### `pi-autopilot doctor --brief`

`doctor --brief` is a PATH-only diagnosis: it reports `platform: <os>/<arch>`
plus the presence of `git`/`gh`/`pi` on PATH, with no `gh auth` probe, no Pi
model inventory, no endpoint probing, and no required model. A missing tool is
reported as a `not-found` line, never an error — brief doctor is a launch smoke,
and the full `pi-autopilot doctor` remains the authoritative gate. It performs
no network calls and never requires credentials, so a `linux/arm64` build starts
and self-diagnoses on a bare host.

### Architecture-constrained local checks

A check whose declared architecture the host cannot run natively is never
executed locally: it is recorded `BLOCKED` (non-zero, bounded cause) in
`local-checks.md` and only an operator-configured `remote_checks` runner on the
required arch can satisfy it for the exact commit. Constrain a check with the
`check_arch` list (parallel to `check_commands`; `any` | `amd64` | `arm64`)
and point `remote_checks` at a same-repo, SHA-pinned GitHub Actions workflow:

```yaml
check_commands:
  - go test ./...          # runs natively anywhere
  - make arm64-check       # requires arm64 hardware
check_arch:
  - any
  - arm64
remote_checks:
  workflow: "arm64-checks.yml"   # same-repo, SHA-pinned, no elevated permissions
  timeout_seconds: 1800
```

The remote runner dispatches the workflow at the exact HEAD SHA, polls it under
the configured bound, and accepts its result **only** when the run's `headSha`
equals local HEAD and the conclusion is `success`. Any other outcome (dispatch
failure, timeout, non-success conclusion, headSha mismatch, no runner configured)
is a distinct block reason that keeps `local_verify` failed and routes like a
failure — it never bypasses other gates.

### Cross-compiling a linux/arm64 binary

Because there is no platform-specific code outside the Go standard library's
`syscall` (which provides `Flock` on both Linux and Darwin), you can
cross-compile for a Raspberry Pi from any Go host:

```bash
go build -ldflags "-X main.Version=v1.2.3" -o pi-autopilot ./cmd/pi-autopilot
GOOS=linux GOARCH=arm64 go build -ldflags "-X main.Version=v1.2.3" -o pi-autopilot-linux-arm64 ./cmd/pi-autopilot
```

The module builds cleanly for all four supported targets with no CGO and no
external runtime dependencies.

### Windows note

The durable state uses `syscall.Flock` for the single-instance lock, which is
unavailable on Windows. The supervisor therefore does not support Windows as a
build/run target; Windows-based model inference (Ollama on a Windows box)
remains reachable over the network from a supported unix host, as described in
the Ollama sections above.

## External Provider Support

Pi Autopilot supports multiple model providers for maximum flexibility. You can connect to:

- **Local servers**: Ollama, MLX (macOS Apple Silicon)
- **External servers**: OpenAI API, Anthropic API, compatible endpoints
- **Custom endpoints**: Any OpenAI/Anthropic-compatible API

### Using an external provider

Configure one of these options in `config.yaml`:

#### Option A: External dedicated server

```yaml
models:
  investigate:
    provider: openai
    base_url: https://api.openai.com/v1
    api_key: ""  # or configure OPENAI_API_KEY environment variable
    id: gpt-4o-mini
    thinking: low
```

#### Option B: Ollama server on remote host

```yaml
models:
  investigate:
    provider: ollama
    base_url: http://ollama-server.example.com:11434
    id: qwen2.5:7b
    thinking: low
```

#### Option C: Remote MLX server (macOS)

```yaml
models:
  investigate:
    provider: omlx
    # MLX on remote server requires separate MLX installation
    id: your-mlx-model-id
    thinking: low
```

#### Option D: Custom OpenAI-compatible endpoint

```yaml
models:
  investigate:
    provider: openai-compatible
    base_url: http://llm-custom.example.com/v1
    api_key: ""  # or API_KEY_DEL_SERVIDOR
    id: your-model-name
    thinking: low
```

### Environment variables for API keys

For external providers, use environment variables for API keys:

```bash
OPENAI_API_KEY=sk-... ./pi-autopilot run -config config.yaml
ANTHROPIC_API_KEY=sk-... ./pi-autopilot run -config config.yaml
```

Or configure directly in YAML under `api_key`.

### Supported providers

| Provider | Use case | Base URL examples |
| --- | --- | --- |
| `omlx` | Local Apple Silicon inference | (uses MLX framework) |
| `ollama` | Local or remote Ollama server | `http://localhost:11434` or remote URL |
| `openai` | OpenAI API access | `https://api.openai.com/v1` |
| `anthropic` | Anthropic API access | `https://api.anthropic.com/v1` |
| `openai-compatible` | Any OpenAI-compatible endpoint | Your custom URL |
| `anthropic-compatible` | Any Anthropic-compatible endpoint | Your custom URL |

## Full Configuration Example with External Provider

```yaml
# Repository to manage
repo: OWNER/REPO

# Issue label to trigger autopilot (must exist in repo)
label: agent-ready

# Directory for state and artifacts (relative to config)
state_dir: ./autopilot-state

# Polling interval (seconds) for checking new issues
poll_seconds: 60

# Maximum retries per stage before blocking
max_stage_retries: 3

# Required check commands. All must pass.
check_commands:
  - make check

# ========== MODEL CONFIGURATION ==========
# Using external OpenAI API
models:
  investigate:
    provider: openai
    base_url: https://api.openai.com/v1
    id: gpt-4o-mini
    thinking: low
  plan:
    provider: openai
    base_url: https://api.openai.com/v1
    id: gpt-4o
    thinking: medium
  implement:
    provider: openai
    base_url: https://api.openai.com/v1
    id: gpt-4o
    thinking: "off"
  review:
    provider: openai
    base_url: https://api.openai.com/v1
    id: gpt-4o-mini
    thinking: low
  chat:
    provider: openai
    base_url: https://api.openai.com/v1
    id: gpt-4o-mini
    thinking: low

# Models allowed via Telegram commands
allowed_models:
  - gpt-4o-mini
  - gpt-4o

# Your Telegram bot's authorized chat ID
telegram_chat_id: 0
```

## Startup Commands

### Environment Variables

Create a `.env` file from the example and configure your values:

```bash
cp .env.example .env
# Edit .env with your values
```

**Required:**
- `PI_AUTOPILOT_TELEGRAM_TOKEN`: Your BotFather token
- `PI_AUTOPILOT_AUTHORIZED_USER_ID`: Your Telegram user ID (required for access control)

**Optional:**
- `PI_AUTOPILOT_TELEGRAM_CHAT_ID`: Override chat ID from config.yaml
- Any config.yaml field: `PI_AUTOPILOT_<KEY>` (see below)

### Using Environment Variables in config.yaml

You can embed environment variables in `config.yaml` using `${VAR_NAME}` syntax:

```yaml
# config.yaml
repo: ${PI_AUTOPILOT_REPO:-Mundo-Dolphins/test}  # Uses env or default
label: ${PI_AUTOPILOT_LABEL:-agent-ready}
state_dir: ${PI_AUTOPILOT_STATE_DIR:-./autopilot-state}

# Models with environment variables
models:
  investigate:
    provider: ${PI_AUTOPILOT_PROVIDER:-omlx}
    id: ${PI_AUTOPILOT_MODEL_ID:-Qwen3.5-9B-MLX-8bit}
    thinking: ${PI_AUTOPILOT_MODEL_THINKING:-low}

# External providers with API keys
models:
  implement:
    provider: openai
    base_url: ${PI_AUTOPILOT_OPENAI_BASE_URL:-https://api.openai.com/v1}
    id: ${PI_AUTOPILOT_IMPLEMENT_MODEL:-gpt-4o}
    thinking: "off"
```

**Environment Variable Naming:**
- Format: `PI_AUTOPILOT_<KEY_FROM_YAML>`
- Replace `.` with `_`
- Use uppercase
- Example: For `poll_seconds: 60`, use `PI_AUTOPILOT_POLL_SECONDS=60`

**Default Values:**
- `${VAR}`: Uses env value or empty string
- `${VAR:-default}`: Uses env value or specified default

### Start Autopilot

```bash
# Load environment variables
export $(cat .env | xargs)

# Interactive mode with Telegram notifications
./pi-autopilot run -config config.yaml

# Manual single issue run
./pi-autopilot run -config config.yaml -once

# View status without running
./pi-autopilot status

# Diagnose setup and verify models
./pi-autopilot doctor -config config.yaml
```

## References

- [javiyt/pi-github-delivery](https://github.com/javiyt/pi-github-delivery) - Original workflow
- [pi.dev](https://pi.dev) - Pi reasoning tool
- [ollama.com](https://ollama.com) - Platform for local language models
- [OpenAI API](https://platform.openai.com) - OpenAI API documentation
- [Anthropic API](https://www.anthropic.com/api) - Anthropic API documentation
- [BotFather](https://t.me/BotFather) - Create Telegram bots
