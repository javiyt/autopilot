# Hybrid inference and cloud provider configuration (issue #106)

The controller is designed to run 24/7 on a Raspberry Pi and prefer local
inference (e.g. a Mac Studio behind oMLX on the LAN). A paid remote provider
may be used only when local inference is genuinely unavailable **and** the
operator has explicitly authorized cloud use — twice:

1. **Globally**: `inference.cloud.enabled: true` (default **false**).
2. **Per project**: `projects[].cloud.enabled: true` (default **false**,
   including for newly added projects).

With both gates closed, every configuration behaves exactly as before:
local-only routing, existing review/verification/CI/merge gates untouched.
Any candidate that routes to a cloud provider while a gate is closed
**rejects the whole config at load** — cloud routing is never a silent skip.

> This ticket defines and validates the configuration contract only. Runtime
> dispatch (actually preferring local and failing over to an authorized cloud
> provider), per-request usage capture and the circuit breakers land with
> #107 (QwenCloud integration), #108 (usage/tariff accounting) and #111
> (health circuit breakers). The fields below are validated and resolved
> now; enforcement follows those tickets.

## Schema overview

```yaml
inference:
  backends: [ ... ]          # existing named backends (issues #18/#20), unchanged

  # Provider catalog (issue #106): named endpoints with identity, protocol,
  # credentials, model catalog, health policy and budget scope.
  providers:
    - name: mac-studio           # unique; referenced by candidates
      kind: local                # local | cloud
      protocol: omlx             # omlx | ollama | openai | anthropic |
                                 # openai-compatible | anthropic-compatible
      base_url: http://mac-studio:8000/v1   # required for kind: cloud
      region: ""                 # informational; there is NO default region
      api_key: "${OMLX_API_KEY}" # cloud: ${VAR} env reference only — literals rejected
      credential_type: paid_api  # paid_api (default) | subscription
      unattended: false          # subscription: must be true (terms attestation)
      tariff_reference: ""       # informational pricing pointer
      capabilities: [chat, thinking]        # chat | thinking | tools | vision
      models:                    # catalog: candidates may only reference these
        - id: Qwen3.8-27B-4bit
          context_window: 32768          # tokens, 0 = unset
          max_output_tokens: 8192        # 0 = provider/Pi default
          request_timeout_seconds: 300   # per-request deadline, 0 = default
          tariff_reference: "local: no tariff"
      health:                    # consumed by #111; validated/stored now
        probe_timeout_seconds: 10
        max_failures: 3
        cooldown_seconds: 60
      budget:
        max_usd_per_month: 0     # informational until #108; must be >= 0

  # Global cloud gate. Default OFF; closed means no cloud routing anywhere.
  cloud:
    enabled: true                # <-- leave false for local-only operation

projects:
  - id: autopilot
    repo: javiyt/autopilot
    # Per-project cloud authorization. Requires the global gate. Default OFF.
    cloud:
      enabled: true
      providers: [qwencloud]     # optional allowlist of cloud provider names
      max_usd_per_month: 10      # budget scope for this project (informational)
    models:
      plan:                      # per-role override; candidates ordered local-first
        provider: omlx
        id: Qwen3.8-27B-4bit
        candidates:
          - provider: mac-studio           # primary: must match models.plan.id
            model: Qwen3.8-27B-4bit
            thinking: medium
          - provider: qwencloud            # fallback: only when authorized
            model: qwen3-coder
```

Candidate lists work on every supported role: `triage`, `investigate`,
`plan`, `implement`, `review`, `chat` and `recover` (recovery). Roles without
a `candidates` list keep the legacy single-model routing byte-for-byte.
(`fix` has no model role in this controller today; the CI/local fix stages
reuse the stage models above.)

## Security rules (fail closed)

- **No hardcoded credentials.** A `kind: cloud` provider must carry its key
  as an environment reference (`api_key: "${QWEN_API_KEY}"`). A literal key
  on a cloud provider rejects the config. Local providers keep the existing
  free-form behavior.
- **No hardcoded region.** `region` is informational and has no default; the
  operator states it or leaves it empty.
- **Paid API vs subscription.** `credential_type: paid_api` is the default
  (metered, pay-as-you-go). `credential_type: subscription` is rejected
  unless `unattended: true` attests that the provider terms expressly permit
  unattended use — this controller runs unattended 24/7, so an unattested
  subscription is never used.
- **Double opt-in for cloud.** A cloud candidate requires the global gate
  (`inference.cloud.enabled`) and, for project overrides, the project's own
  `cloud.enabled`. A project cannot opt in while the global gate is closed;
  the config is rejected at load.
- **Per-project isolation.** One project's opt-in never affects another: the
  effective config of a project without `cloud.enabled` has cloud disabled
  regardless of what other projects do. A project allowlist
  (`cloud.providers`) narrows which cloud providers that project may use.
- **Known routes only.** Every candidate must name a catalog provider and a
  model inside that provider's catalog, and the model must also appear in
  `allowed_models`. Unknown providers, unknown models and a first candidate
  that does not match the role's declared primary model all reject the
  config.
- **Platform guard.** A local `omlx` provider without `base_url` is the
  macOS built-in; a candidate referencing it on any other host (e.g. the
  Raspberry Pi) is rejected at load, mirroring the model-profile rule.

## Illustrative local-first configuration

The recommended starting point for a Raspberry Pi controller: everything
local, secrets from the environment, cloud explicitly disabled. Save as
`config.yaml` and set `OMLX_API_KEY` in the service environment.

```yaml
repo: ""

projects:
  - id: autopilot
    repo: javiyt/autopilot
    priority: 1
    enabled: true
    # No cloud block => cloud is disabled for this project (default).

inference:
  providers:
    - name: mac-studio
      kind: local
      protocol: omlx
      base_url: http://mac-studio:8000/v1
      api_key: "${OMLX_API_KEY}"        # env reference; never inlined
      capabilities: [chat, thinking]
      models:
        - id: Qwen3.8-27B-4bit
          context_window: 32768
          max_output_tokens: 8192
          request_timeout_seconds: 300
      health:
        probe_timeout_seconds: 10
        max_failures: 3
        cooldown_seconds: 60

  # Cloud is DISABLED by default. To authorize a paid provider later, set
  # enabled: true here AND on the project(s) that may use it. The design is
  # provider-agnostic; QwenCloud pay-as-you-go would look like:
  # cloud:
  #   enabled: true
  # providers:
  #   - name: qwencloud
  #     kind: cloud
  #     protocol: openai-compatible
  #     base_url: https://dashscope.aliyuncs.com/compatible-mode/v1
  #     region: ap-southeast-1               # stated, never defaulted
  #     api_key: "${QWEN_API_KEY}"           # env reference required
  #     credential_type: paid_api            # pay-as-you-go, not a subscription
  #     tariff_reference: https://www.alibabacloud.com/pricing
  #     capabilities: [chat, tools]
  #     models:
  #       - id: qwen3-coder
  #         context_window: 131072
  #         max_output_tokens: 16384
  #         tariff_reference: pay-as-you-go
  #     budget:
  #       max_usd_per_month: 25

models:
  plan:
    provider: omlx
    base_url: http://mac-studio:8000/v1
    api_key: "${OMLX_API_KEY}"
    id: Qwen3.8-27B-4bit
    thinking: medium
    # Local-first ordered candidates. Enable only together with the cloud
    # gates above; otherwise the cloud candidate rejects the config.
    # candidates:
    #   - provider: mac-studio
    #     model: Qwen3.8-27B-4bit
    #     thinking: medium
    #   - provider: qwencloud
    #     model: qwen3-coder

# ... remaining legacy settings (poll_seconds, telegram_chat_id,
# allowed_models, ...) unchanged.
```

With `allowed_models` extended for any candidate model:

```yaml
allowed_models:
  - Qwen3.8-27B-4bit
  - qwen3-coder        # only needed once a cloud candidate is configured
```

## Validation error examples

```
provider "qwencloud": cloud api_key must be an environment reference
  like ${QWEN_API_KEY}; literal credentials are forbidden
provider "qwencloud": subscription credentials are rejected unless
  unattended: true attests that the provider terms expressly permit
  unattended use (paid_api is the alternative)
projects[0] (autopilot): cloud.enabled requires inference.cloud.enabled: true
  (the global cloud gate is off)
models.plan candidates[1]: routes to cloud provider "qwencloud" but
  inference.cloud.enabled is false (cloud is disabled by default; ...)
models.plan candidates[0]: unknown model "gpt-9" for provider "mac-studio"
  (not in its catalog)
models.plan candidates[2]: model "qwen3-coder" is not in allowed_models
models.plan candidates[0]: must match the role's declared model
  "Qwen3.8-27B-4bit" (got "qwen2.5:7b")
```
## QwenCloud integration (issue #107)

Issue #106 defined the catalog and gates; #107 wires a catalog cloud
provider into the managed Pi integration. No second agent framework is
involved: each catalog provider referenced by a role candidate list is
registered as an isolated provider definition in the managed `models.json`
under its catalog name, and a managed Pi session runs against it with
`--provider <catalog-name> --model <id>`. The catalog name IS the registry
key, so QwenCloud stays isolated from the legacy profile-based entries —
existing oMLX/ollama sessions are untouched.

### QwenCloud endpoint facts (verified against docs.qwencloud.com)

| Fact | Value |
| --- | --- |
| Pay-as-you-go OpenAI-compatible base URL | `https://{region}.maas.qwencloudapi.com/compatible-mode/v1` |
| Anthropic-compatible base URL | `https://{region}.maas.qwencloudapi.com/apps/anthropic` |
| Regions | `ap-southeast-1` (Singapore), `cn-beijing`, `eu-central-1` (Frankfurt), `cn-hongkong`, `ap-northeast-1` (Tokyo), `us-east-1` (Virginia) |
| Model IDs (examples) | `qwen4-max` (complex reasoning/coding), `qwen3.7-plus` (balanced), `qwen3.8-flash` (fast, cost-effective) |
| Tool calling | OpenAI-compatible function calling, streaming and non-streaming; streaming usage in the last chunk with `stream_options.include_usage` |

Region is **stated by the operator, never defaulted**: API keys are
region-scoped, so a key from one region cannot call another region's
endpoint — a mismatch returns HTTP 401, which the probe reports as a typed
`auth` error pointing at the region/key mismatch. Marketing names are never
assumed to be API model IDs: put exactly the IDs the regional endpoint
serves into the provider catalog.

### Minimal QwenCloud configuration

```yaml
inference:
  cloud:
    enabled: true          # global gate (off by default)
  providers:
    - name: qwencloud
      kind: cloud
      protocol: openai-compatible
      base_url: https://ap-southeast-1.maas.qwencloudapi.com/compatible-mode/v1
      region: ap-southeast-1
      api_key: ${QWEN_API_KEY}      # env reference only — never a literal
      credential_type: paid_api
      capabilities: [chat, tools]   # every managed Pi session passes a tool allowlist
      models:
        - id: qwen3.8-flash
          max_output_tokens: 8192
        - id: qwen4-max             # stronger candidate for review/escalation
models:
  plan:
    provider: ollama
    id: qwen2.5:7b
    thinking: medium
    candidates:                     # local-first; cloud only as fallback
      - provider: ollama
        model: qwen2.5:7b
        thinking: medium
      - provider: qwencloud
        model: qwen3.8-flash
```

Secret hygiene: the credential travels as `${QWEN_API_KEY}` in
`models.json`; the value itself is read from the process environment at
request time. Cloud endpoints must use TLS (`https`) — a plaintext cloud
`base_url` fails the config with a typed `tls` error (loopback HTTP is the
only exception, reserved for mocked/local test endpoints). No credential
value is ever logged, passed in argv or embedded in a URL.

### Typed provider errors and doctor

`autopilot.CheckCloudProviders` / `ProbeCloudProvider` verify a provider
**without spending inference tokens**: TLS policy, declared capabilities
(fail closed on missing `chat`/`tools`), credential presence, endpoint
reachability in the configured region, credential acceptance via
`GET /models` and catalog coverage of the routed model IDs. Failures are
typed `CloudProviderError`s (`missing-credential`, `auth`, `model`,
`region`, `capability`, `tls`, `unreachable`), and `autopilot doctor`
surfaces them per provider: every class is a hard failure except a routed
model missing from an otherwise healthy catalog (a warning).

### Optional paid smoke test (off by default)

The live smoke test never runs in CI and never spends tokens unless the
operator enables it:

```
AUTOPILOT_LIVE_QWENCLOUD=1 \
AUTOPILOT_LIVE_QWENCLOUD_KEY=sk-... \
AUTOPILOT_LIVE_QWENCLOUD_REGION=ap-southeast-1 \
AUTOPILOT_LIVE_QWENCLOUD_MODEL=qwen3.8-flash \
go test ./test/live/ -run QwenCloud -count=1
```

It runs one zero-token probe (credential acceptance + catalog coverage) and
one minimal chat completion capped at 64 output tokens — one bounded
request, no retries, no answer-quality assertions.

## Usage and cost accounting (issue #108)

Every managed Pi request is accounted in `<state_dir>/usage.jsonl`
(append-only JSONL). The unit is ONE provider request/attempt, captured
from the `message_end` usage blocks of the managed JSONL stream — covering
all roles (investigate/plan/implement/review/chat/triage), retries,
failed and cancelled sessions, and compaction; local-only runs are
accounted the same way.

### Rules

- **Counted once**: usage events deduplicate by the reported message ID, or
  by a SHA-256 fingerprint of the record fields when the provider reports
  no ID. A request reported by multiple events (streaming replays) is
  counted exactly once.
- **Unknown is explicit**: a session that spent tokens without reporting
  usage records `usage_known: false, cost_source: "unknown"` — missing data
  is never treated as free, in the ledger or in aggregations.
- **Reported vs estimated**: the provider-reported charge
  (`reported_cost_micro`) is kept separate from the local tariff estimate
  (`estimated_cost_nanos` + `tariff_version`). Normal inference never
  requires billing credentials.
- **Fixed point, ceil rounding**: tariff prices are integer MICRO currency
  units per MILLION tokens; costs are stored in NANO currency units and
  rounded UP, so an estimate never rounds below the true cost.
- **No double counting**: `input` is the TOTAL input count; cached read and
  cache write are subsets. `reasoning` may be a subset of `output`
  (OpenAI/Qwen semantics) — a tariff model declares
  `reasoning_included_in_output: true` and reasoning is then never billed
  a second time.
- **Unknown pricing blocks paid requests**: a cloud request proceeds only
  when an explicit tariff entry exists for its model; otherwise the request
  is blocked with an actionable error. Local providers are never gated.

### Tariff configuration

```yaml
inference:
  tariffs:
    - provider: qwencloud        # must name a catalog provider
      currency: USD              # ISO 4217 (required)
      version: 2026-12-01        # recorded with every estimate (required)
      models:
        - id: qwen3.8-flash      # exact model ID; prices in micro USD per 1M tokens
          input_per_mtok: 200000            # $0.20 / 1M uncached input
          cached_input_read_per_mtok: 40000 # cache-hit reads
          cache_write_per_mtok: 0           # 0 = free at this revision (explicit)
          output_per_mtok: 1500000          # $1.50 / 1M output
          reasoning_per_mtok: 0
          reasoning_included_in_output: true
          context_tiers:          # optional long-context surcharges,
            - max_context_tokens: 128000    # ascending; first tier covering
              input_per_mtok: 200000        # the request context applies,
            - max_context_tokens: 0         # 0 = unbounded
              input_per_mtok: 400000
              output_per_mtok: 3000000
```

Aggregation is available through `SummarizeUsage` / `GroupUsage` (token
totals, per-currency cost totals, and separate `UnknownUsageRequests` /
`TariffUnknownRequests` counters so missing data stays visible).

The live smoke test (`test/live/qwencloud_live_test.go`, issue #107)
remains token-capped; usage accounting adds no network calls of its own.

## Shared inference cost ledger (issue #109)

One durable source of truth for cloud spending across all managed
repositories and concurrent workers: `<state_dir>/ledger/cost-ledger.json`,
mutated strictly under an exclusive flock on `<state_dir>/ledger/ledger.lock`
(the same lock primitive the supervisor uses) and persisted atomically
(temp file + fsync + rename) — a crash leaves the old or the new document,
never a torn one.

### Primitives and durability guarantees

- **Reserve / Settle / Release** are atomic transactional primitives.
  Reservations are conservative pre-request holds; settlements book the
  real (or uncertain) charge and mark their reservation settled.
- **Idempotent settlement**: every settlement carries a request key
  (derived from the #108 usage event keys). Duplicate settlements — retries,
  replayed events, a second controller — are rejected, never double-charged.
- **Restart-safe**: outstanding reservations survive restarts and keep
  blocking spend; monthly period totals are running totals, so a restart
  never resets monthly spending.
- **Pruning preserves budget totals**: `retention_days` removes DETAIL
  (settlements, settled reservations) but never touches `PeriodTotals`, and
  never prunes outstanding reservations.
- **Aggregation**: `Aggregate` groups settlements by
  day/period/project/issue/provider/model with the ledger's explicit
  timezone and per-record currency; uncertain charges are counted
  conservatively and stay visible (`UncertainMicro`).

### Budget enforcement

`inference.providers[].budget.max_usd_per_month` bounds each cloud
provider: a paid request is blocked while settled + outstanding spend in
the current billing period (explicit `inference.ledger.timezone`, default
UTC) reaches the budget. **A ledger that cannot be read or written BLOCKS
new paid work** (fail closed); local-only inference never touches the
ledger and remains available.

### Single-controller guarantee (read this)

The flock coordinates every process sharing the SAME ledger directory on
the SAME host. **Independent local ledgers on multiple hosts do NOT enforce
a global limit** — a shared cloud budget across hosts requires a shared
transactional coordinator or exclusive ledger ownership on one host.

```yaml
inference:
  ledger:
    timezone: Europe/Madrid   # IANA zone for day/month billing periods
    retention_days: 365       # detail retention; period totals always kept
```

The ledger stores accounting metadata only — never prompts, code,
authorization headers or secrets (the usage capture upstream already
excludes them).

## Hard budget caps at the request boundary (issue #110)

Runaway paid inference is prevented by admitting every billable cloud
request through one **atomic** ledger transaction (`CostLedger.Admit`):
the caps are evaluated against settled totals + outstanding reservations
(conservative) and the reservation is placed in the SAME locked step —
parallel requests can never over-reserve the same budget, and a denied
request is **never transmitted**.

```yaml
inference:
  cloud:
    enabled: true          # stays disabled until the budget below exists
    budget:
      monthly_usd: 16.25   # REQUIRED (> 0) when cloud is enabled
      daily_usd: 0.55      # optional hard daily cap (all providers)
      per_project_usd: 5   # optional per-project monthly cap
      per_issue_usd: 1     # optional per-issue monthly cap
      per_request_usd: 0.25 # optional single-request worst-case cap
```

Load-time contract: `inference.cloud.enabled` is rejected unless an
explicit finite `budget.monthly_usd` (> 0) AND non-empty `inference.tariffs`
are configured. All caps must be >= 0. Per-provider
`budget.max_usd_per_month` (#106) composes with the global caps — the
strictest applicable cap wins. USD caps apply to USD amounts; other
currencies are aggregated but not capped (no conversion is invented).

### Reservation semantics

- Pre-request reservation uses a **conservative upper bound**: full context
  at input price (worst-case cache miss — no cached-read discount), max
  output tokens at output price, and max reasoning tokens when reasoning
  is billed independently. Output tokens are capped via `models.json`.
- Settlement happens on every session exit path from reliable usage;
  failed sessions with unknown usage settle their hold as an **uncertain**
  charge (conservative, visible, reconcilable via `Outstanding()`).
- Ambiguous billable requests are never retried blindly: the ledger keeps
  the hold outstanding until reconciliation, and settlement deduplication
  prevents double charges on retry.
- Rollover is automatic: period totals are keyed by the billing period in
  the explicit `inference.ledger.timezone`; a new day/month re-admits.

### On exhaustion

Paid requests are denied with a typed error naming the exhausted cap; the
work in flight is preserved (stage fails, state persists), deterministic
stages and **local inference keep running** (they never touch the ledger),
and admission resumes when spend drops (reconciliation, pruning of
stale holds) or the period rolls over. Operator caps cannot be overridden
by the LLM — the gate lives in the controller, not the prompt.

### Known limits (client-side guarantees)

These caps bound what the CONTROLLER transmits; they cannot see usage
outside it: keys extracted by a compromised host, usage through other
tools with the same API key, provider-side billing anomalies (retries
billed server-side) and taxes are out of scope. Use a **dedicated API
key/account** for autopilot and provider-side spend controls where
available — documented as the required operational practice.

## Inference health circuit breakers (issue #111)

The supervisor KNOWS when the Mac Studio (or any remote inference
endpoint) is genuinely unavailable and recovers automatically when it
returns — extending the #6 remote pre-flight and sharing health state
across every project worker of the process (#20 pool).

### State machine

`closed → open` after `health.max_failures` consecutive trip-class
failures; `open → half-open` once the (jittered) `health.cooldown_seconds`
elapses; the half-open state admits **exactly one** in-flight recovery
probe (no thundering herd when the Mac boots); probe success closes,
failure re-opens with a fresh cooldown.

- **Bounded and cheap**: the probe is the existing zero-token
  `GET /models` pre-flight — never a paid generation. Open circuits deny
  WITHOUT probing, so probe frequency is bounded by the cooldown.
- **Deterministic jitter**: the cooldown carries a ±10% adjustment derived
  from the endpoint key hash — no `rand` source, fully reproducible under
  fake-clock tests.
- **Classification** (`ClassifyProbeFailure`): unavailable host, model
  loading, saturation, auth, invalid config, rate limit, cancellation and
  deadline are distinct. TRANSIENT classes (model loading, saturation,
  rate limit) and cancellations NEVER trip the breaker — a temporarily
  busy backend stays the preferred local route by default, and a user
  cancellation is never a health signal (AC-3).
- **Auth/invalid config open IMMEDIATELY** with a sticky, credential-free
  reason: surfaced to the operator, never silently turned into paid
  requests (AC-2).
- **Session outcomes feed the same registry**: connection/transient
  failures count as host-unavailable; credential/auth failures count as
  auth; success closes. Shared registry: one per Supervisor, every runner
  probes through it.

### Prolonged saturation policy (explicit opt-in)

```yaml
inference:
  providers:
    - name: mac-studio
      kind: local
      health:
        max_failures: 3
        cooldown_seconds: 60
        saturation_failover_seconds: 0   # default: NEVER cloud on busy
```

`0` (default) keeps saturated backends local regardless of duration. A
positive value is the ONLY way cloud may take over for saturation, and
only once saturation has persisted that long (`SaturationFailoverDecides`).

### Tests

Fake-clock-driven, fully offline: shutdown trips after the threshold;
startup recovers via a single half-open probe; failed probes re-open with
a fresh cooldown; temporary model loading/saturation/rate-limit never
trip; cancellation never trips; auth opens immediately with a surfaced
reason; jitter is bounded (±10%) and deterministic; concurrent workers
share one registry.

## Budget-aware local-first stage routing and failover (issue #112)

When a role carries an ordered `candidates:` list (issue #106), every
stage session picks its route through ONE deterministic evaluation
(`RouteStage`):

1. **Project consent** — cloud candidates require the global gate AND the
   project's opt-in/allowlist (`CloudProviderAllowed`). A project that
   disallows cloud NEVER routes to QwenCloud: private code cannot reach the
   provider through the router (verified by test).
2. **Tariffs** — a cloud candidate without configured pricing is rejected
   (`no-tariff`): paid requests are never assumed free.
3. **Availability** — an endpoint with an open circuit (#111) is rejected
   without probing.
4. **Budget** — committed spend (settled current period + outstanding
   reservations, #109/#110) at or above the provider ceiling rejects the
   candidate. An unreadable ledger **fails closed**: paid work is never
   routed through an unverifiable budget.
5. **Capacity** — a candidate `max_tokens` above the model's output cap is
   rejected.

The first fully-permitted candidate in the operator's configured order
wins — local-first when ordered so. The session is PINNED to the selected
provider/model; the legacy #21 fallback pair is superseded by candidate
routing when a candidate list exists.

### Failover semantics

- **Local → cloud**: a confirmed local outage (open circuit / unreachable)
  moves the NEXT session to the first permitted cloud candidate. The failed
  session is already safely terminated; branch/worktree (including
  untracked changes), immutable artifacts and stage receipts are retained,
  and the fresh Pi session resumes from the validated checkpoint/handoff —
  the router NEVER replays irreversible GitHub actions.
- **Cloud → local**: candidates are evaluated PER SESSION, never pinned
  across stages — when the local backend recovers (#111 breaker closes),
  the next stage boundary routes back automatically, including after cloud
  budget exhaustion reverses at period rollover.
- **No permitted candidate**: self-healing blockers (circuit open, budget
  exhausted) pause the supervisor in the RECOVERABLE waiting state (the
  remote-outage path: bounded backoff, no retry-counter burn, no tight
  loop). Operator-actionable blockers (unauthorized, missing tariff) fail
  visibly instead.

### Per-attempt routing records

Every decision is appended to `<state_dir>/routing-decisions.jsonl`
(bounded, rotated at 5 MB): role, reason, selected provider/model,
endpoint identity (`host:port`, never credentials) and every rejection
with its deterministic reason. The audit record never contains credential
material (tested).

### Dependencies

Task ordering uses the EXISTING scheduling support (the triage dependency
graph from `Depends on #N` bodies). Advisory Markdown links are not
enforced dependencies and the router never invents dependency edges from
issue prose.

### Tests

Offline: local→cloud→local failover with fake breakers; budget exhaustion
transient pause; unreadable ledger fails closed; missing tariff is
operator-actionable; unauthorized cloud never selected (and the decision
audit trail is durable and secret-free); capacity gate; legacy routing
unchanged; concurrent projects; decision durability.

## Bounded model escalation (issue #113)

Routine work stays on inexpensive models. An EXPLICITLY configured
escalation chain may promote a stronger model when validated failure
evidence warrants it:

```yaml
models:
  implement:
    provider: ollama
    id: qwen2.5:7b
    escalation:
      chain: [qwen2.5:1.5b, qwen3-coder]   # attempt N -> entry N (clamped)
      max_attempts: 2                      # escalated sessions per issue per role
      max_incremental_usd: 1.0             # recorded incremental spend cap
      min_failures: 2                      # repeated-failure trigger threshold
```

### Deterministic triggers (quality failures only)

- repeated validated failures in the phase (code-fix `Attempts` >=
  `min_failures`);
- structured review rejection (`ReviewRounds` >= `min_failures`);
- exhausted context (one OOM episode).

**Infrastructure/provider failures never escalate** — they belong to the
outage wait path (#6/#111). The escalation engine distinguishes the two by
the failure class; only `execution` and `oom` evidence qualifies.

### Bounds and gates

- `max_attempts` caps escalated sessions per issue per role (durable
  `escalations` state; reset per issue). Exhaustion notifies the operator
  ONCE and recovery stays resumable on the configured model.
- `max_incremental_usd` caps the recorded incremental spend: the
  escalated session's usage-log cost (#108) accrues to the escalation
  record before the next escalation is allowed.
- Allowlists: legacy roles may only escalate to `allowed_models`; roles
  with a candidate list may only escalate to models IN the candidate
  list. A promoted cloud candidate still requires project consent (#112)
  and passes the same request-boundary budget admission (#110) — the
  router and the gate are never bypassed.
- Escalation NEVER bypasses checks or weakens tests: it only changes
  WHICH model executes the same work behind the same gates. Recovery-agent
  and post-merge sessions run through the same routing and admission
  policy (they all go through the stage runner).

### Recording

Every escalation decision is logged and recorded durably per role
(`state.escalations`): attempts, current model, last reason, incremental
USD. The reason names the deterministic trigger.

### Tests

Offline: routine work never escalates; deterministic triggers; at most
`max_attempts`; infrastructure never escalates; cost cap; allowlist,
candidate and consent gates; validation; usage-log cost accounting;
notifier dedup.

## Usage, budget and provider reports (issue #114)

"Tell me what it did overnight and what it spent" — operator-visible usage,
budget and inference-health reporting through the existing authorized
Telegram command framework, with restart-safe scheduled digests.

### Commands (authorized users only)

- `/usage` — per provider/model aggregates from the usage log (#108):
  request counts (failed and unknown-usage counted EXPLICITLY, never
  folded into cost), input/cached/output/reasoning tokens, reported vs
  estimated money kept separate, outstanding reservations, per-provider
  budget remaining and cost per successful merge (never divides by zero;
  with no confirmed merges it reports n/a and discloses the total).
- `/budget` — every capped cloud provider: committed (settled +
  outstanding) vs cap, remaining, exhaustion, and visible `ledger
  UNAVAILABLE` rows when the ledger is unreadable (admission stays
  closed; reports never invent numbers).
- `/providers` — circuit-breaker snapshot (#111) per endpoint: state,
  last failure class, consecutive failures. Endpoint identities only.
- `/cloud on|off` — project-scoped privacy override. `off` refuses every
  paid request at routing AND at the request-boundary admission
  (`cloud_disabled`), while local-only inference keeps running; `on`
  restores exactly the CONFIGURED scope (global gate, project consent,
  budgets, tariffs). The override can only NARROW access — no command can
  bypass hard budgets or privacy policy. Toggles are audited (durable
  timestamp + note in project state).

All payloads contain identities, counts and money only — never
credentials, URLs with keys or source code. Unauthorized callers get the
existing single access-denied reply and no state changes.

### Scheduled daily summary (opt-in)

```yaml
reports:
  daily_summary:
    enabled: false       # default: local-only operation stays silent
    time: "08:00"        # 24h local time
    timezone: Europe/Madrid
```

The reports monitor ticks once a minute in the background. The delivered
date key (in the configured IANA zone, DST-correct) is durable project
state, so a restart never re-delivers the same day's summary. Offline
Telegram drops the message without a delivery guarantee (documented
limitation); the dedup key still prevents storms.

### Deduplicated alerts

Budget alerts fire at 80% (threshold) and 100% (exhaustion) of a
provider's monthly cap — EXACTLY once per level per period
(`<provider>:<period>:<level>` episode keys in project state). Provider-
switch notifications fire once per actual routing transition (durable last
routed provider), never per session.

### Scope

Reports cover the runner's project scope (usage log `project` field);
`/usage` with no scope arguments reports the global aggregate. Concurrent
repositories aggregate correctly: per-model rows merge across projects in
the global view and filter cleanly per project, uncertain (unknown-usage)
requests are disclosed explicitly, and the aggregates match the ledger
fixtures (settled + outstanding totals under the ledger lock).

### Tests

Offline: fixture aggregates (concurrent projects, failed attempts,
uncertain requests); cost-per-merge divide-by-zero guards; ledger
fixture budget rows incl. unreadable-ledger visibility; secret-free
health/usage/budget payloads; unauthorized denial with no state change;
`/cloud off` refusing paid admission while local stays up; alert dedup
per period; daily-summary schedule, timezone and restart dedup; config
validation (HH:MM + IANA zone).

## Hybrid doctor and Raspberry deployment (issue #115)

The full `doctor` grew a FREE hybrid-inference section (`hybridDoctor`):
cloud gate state (local-only default visible), tariff validation, cost
ledger usability + current position (outstanding reservations, settled
total under the lock), per-provider cap positions (uncapped cloud
providers are flagged — their admissions would be refused), routing
candidate summary, health/failback policy, the concurrency ceiling
(issue #20) and an explicit guarantee line: doctor issues ZERO-TOKEN
capability checks only and NEVER paid generation requests. A ledger
permission problem degrades to an actionable WARNING (admission fails
closed on its own); legacy single-backend installations keep the old
output with no cloud mentions at all. Secrets are never printed: key
SOURCES, identities and cap numbers only.

Operation on Raspberry Pi OS ARM64 (native systemd or rootless Podman),
credential setup (env files, rotation), persistent state mounts and
backup, network/TLS/privacy, diagnosis commands, the one-week USD 5
pilot checklist (with cost per successful merge from `/usage`) and the
immediate `/cloud off` kill-switch are documented in
`docs/raspberry-runbook.md`. The commented Raspberry pilot profile in
`config.example.yaml` shows: local oMLX preferred, QwenCloud fallback
present but gate-closed until authorized, conservative caps, cheaper
implement model with bounded stronger-model escalation, health/failback
policy and the opt-in daily Telegram digest.

### Verified endpoint facts

Endpoint and streaming facts re-verified 2026-12 against the official
Alibaba Cloud Model Studio documentation: OpenAI-compatible
`dashscope-intl.aliyuncs.com/compatible-mode/v1` (international),
workspace-scoped `{WorkspaceId}.{region}.maas.aliyuncs.com/compatible-mode/v1`
and `stream_options.include_usage` for token accounting.

### Tests

Offline: local-only default rendering; uncapped-provider flagging; ledger
warning degradation; concurrency/candidate/health summaries; legacy
no-cloud output; secret-free payloads.

## Unattended operation validation (issue #116, extends #25)

`test/endtoend/unattended_e2e_test.go` proves the unattended
inference-operation contract end to end — fully offline: fake
OpenAI-compatible endpoints on loopback (plaintext allowed for loopback
mocks only), an injectable fake breaker clock, isolated state dirs and
zero live credentials.

What it simulates and asserts:

- **Multi-day local→cloud→local**: day 1 routes local; an overnight
  outage trips the circuit (3 host-unavailable failures on the fake
  clock); day 2 fails over to cloud and the paid request is admitted at
  the request boundary BEFORE transmission; day 3 the half-open probe
  succeeds past the jittered cooldown and local wins again automatically.
  A cancellation never affects circuit state.
- **Caps never exceeded**: repeated admissions stop at the monthly cap,
  committed spend never exceeds it, and tampering with the routing audit
  log (`routing-decisions.jsonl`) cannot lift the cap — the boundary
  reads config + ledger only.
- **No consent, no cloud**: with the global gate open but no project
  cloud consent, the cloud candidate is unauthorized — even during an
  outage the stage surfaces the failure instead of paying.
- **Concurrent repositories**: 8 repos contend on one ledger document;
  all admissions serialize under flock and nothing over-reserves or loses
  outstanding holds.
- **Restart safety**: budget position survives a fresh config load +
  ledger reopen over the same state dir; delivered daily-summary dedupe
  keys prevent duplicate deliveries after restart. A full sweep asserts
  the API secret appears in NO durable artifact.
- **Missing usage / unknown prices / ambiguous charges**: requests
  without reported usage are counted explicitly (never assumed free),
  tariff-unknown records stay visible, and uncertain estimated settlements
  count toward spend conservatively (`UncertainMicro`).
- **Kill switch**: after `/cloud off` cloud candidates are never selected
  and the kill switch only narrows access — local inference keeps
  running, and with local down the stage refuses instead of paying.

Review/verification/CI/merge invariants are unchanged and covered by the
existing e2e suite and unit tests (#110–#114); this suite adds the
inference-operation dimension. The optional live smoke tests remain
separately env-gated in `test/live/` and never run in normal CI. The same
race-enabled suite runs on linux/amd64, linux/arm64 (Raspberry Pi) and
darwin/arm64 in CI.

### Measurable trial success criteria

The reports from #114 turn the pilot into measurable outcomes:
automatic switching (routing-decisions audit + provider-switch
notifications, no duplicates), reconciled estimated vs actual spend
(`/usage` reported vs estimated columns, unknown-usage count), spend vs
cap (`/budget`), and cost per completed issue (`CostPerSuccessfulMerge`
from `/usage` after merges, per the runbook's one-week USD 5 pilot).
