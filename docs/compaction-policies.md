# Adaptive Pi context compaction policies (issue #141)

Long-running Pi sessions must not overflow the model context, and managed
compaction must never become a paid retry storm. This feature adds a
deterministic, opt-in policy layer around Pi's built-in compaction.

**Opt-in**: `compaction_policy.enabled: true` (default off — byte-identical
behavior, no ledger writes, no admission changes).

## Verified Pi surface (pinned pi 1.8.0, docs/compaction.md)

- Auto-compaction triggers at `contextWindow - reserveTokens`; configured
  via **settings** (`compaction.enabled`, `compaction.reserveTokens`,
  `compaction.keepRecentTokens`) — **not** CLI flags.
- Overflow recovery: a provider overflow error or an early `length` stop
  selects **one** compact-and-retry attempt inside the run.
- The `session_before_compact` extension hook can customize or cancel
  compaction — but autopilot runs Pi with `--no-extensions --no-session`,
  so neither the hook nor session compaction applies to ephemeral runs.

**Therefore this module is the documented safe alternative (managed
adapter)**: the supervisor owns evaluation, rate-limiting and recoverable
stop semantics around Pi's in-run overflow recovery. No unsupported
config keys are ever written to Pi.

## Policy engine (pure Go, deterministic)

`EvaluateCompactionPolicy` decides per request boundary, in precedence:

1. **Admission safety** — projected input over the #137 hard limit →
   **refuse before transmission** (fail-safe, never silently lowered).
2. **Failed compaction** → **restart-checkpoint** — recoverable restart,
   never a blind retry.
3. **Storm guards** — per-session cap (`max_compactions_per_session`,
   default 1) + `compaction_cooldown_seconds` → none.
4. **Economic tradeoff** (opt-in) — defer while the projected repeated-
   input cost (growth × remaining requests) is below the compaction
   charge (summary estimate + cache-invalidation re-billing) and the hard
   limit is not at risk.
5. **Reserve band** — projected input entering
   `hard_limit − output/reserve reserves` (or the explicit
   `compaction_threshold_tokens`) → compact now.

Inputs come from real signals: the #137 resolved budget, #136 attribution
growth estimates and the injected clock (fake-clock friendly).

## Accounting (#108/#110 discipline)

Every evaluated decision — **including failures** — is appended to
`<state>/compactions.jsonl` with role/provider/class/phase, action,
rationale, attempt/success/failure flags and explicit unknown-usage
semantics (never recorded as free). `pi-autopilot doctor` summarises the
ledger: records, attempts, failures — counts only.

RunPi records the boundary decision when the policy is enabled; with
ephemeral sessions the in-run overflow recovery remains the only
in-flight fallback, and the admission refusal keeps oversized requests
from ever being transmitted.

## Benchmark (offline, fake clock, deterministic)

```
pi-autopilot compaction-benchmark
```

40-request fixture, 6k-token growth/request, 32k window — legacy vs early
vs late vs cloud-managed policies. Reports cumulative input, compaction
calls, cache-lost input, overflow/recovery events and **cost per
successful task** (input + summaries + cache re-billing) — not only
smaller requests. Legacy overflow recovery is unbounded (23 recovery
events, ~2.08M tokens on the fixture); managed policies pay a bounded
compaction charge and stop recoverably.

## Guarantees

- Default off: byte-identical behavior.
- No retry storms: capped attempts + cooldown; failures restart from the
  validated checkpoint or wait.
- Uncommitted work and evidence are never discarded; budget, CI and merge
  gates unchanged; compaction never bypasses admission.
- Ledger stores facts only — no prompt text, tool contents or credentials.