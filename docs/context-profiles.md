# Provider-aware context optimization profiles (issue #137)

Opt-in via `context_profiles.enabled: true` (default OFF — legacy configs
keep loading and running byte-identically). The feature is **reversible**:
turn the flag off and no budget is validated, resolved or enforced.

## What it is — and what it is NOT

Profiles configure **optimization targets and policy limits**, never model
capabilities:

- `target_input_tokens` is an **optimization goal**. Exceeding it logs a
  warning; it never fails a stage and never truncates instructions or
  evidence.
- `hard_context_limit` is the **admission boundary**. Together with the
  output and reasoning reserves, it decides — before any Pi process is
  spawned — whether a request can fit. A request that cannot fit is
  **refused before transmission**: oversized input is never sent, and
  required quality is never silently lowered.
- `models.<role>.context_window` is optional **declared metadata** for the
  cross-check (the effective hard limit must fit inside it when declared).
  It is not emitted into the managed Pi registry. Undeclared windows are
  flagged by doctor diagnostics — never guessed.

The illustrative profiles (16K/32K/64K targets in `config.example.yaml`)
are operator policy, explicitly NOT hardwired model limits. A larger
authorized profile (`evidence`) is provided for evidence-heavy or
high-risk work: required evidence is never omitted to save tokens.

## Shape

```yaml
context_profiles:
  enabled: true
  version: 1                    # only 1 is supported; others are rejected
  default: { target_input_tokens: 32768, hard_context_limit: 65536,
             output_reserve_tokens: 4096, reasoning_reserve_tokens: 2048 }
  cloud:   { ... }              # INDEPENDENT, auditable cloud budget
  profiles:
    small: { target_input_tokens: 16384 }
    large: { ... }
  overrides:
    - { name: small, phase: triage }
    - { name: large, tier: high }
    - { name: evidence, tier: high, provider: cloud }
```

## Precedence

1. **Class base**: local class → `default`; cloud class → `cloud` when
   set (never inferred from the local default). Unknown providers are
   classified **local** — never silently treated as paid cloud.
2. **Override match**: every non-empty field of an override (`phase`,
   `tier`, `provider`) must match. The **most specific** match wins
   (tier `low/medium/high` comes from the #126 complexity assessment;
   phases are stage names). Ties break by config order.
3. **Field-level merge**: a named profile overlays the base — zero fields
   inherit, so overlays compose instead of duplicating dimensions.

## Validation — no silent acceptance

Rejected at config load when enabled: versions other than 1, negative
budgets, reserves exceeding the hard limit, a target that leaves no room
for the reserves, overrides referencing unknown profiles, invalid tier or
provider matchers, and declared `context_window`s smaller than the
effective hard limit. Legacy (disabled) configs skip validation entirely.

## Runtime integration

- **Request admission** (in front of every Pi session, after the #110
  cloud budget gate): char-estimated prompt (the same `char-estimate/v1`
  estimator as #136 attribution) + reserves must fit the hard limit, or
  the request is refused with an actionable error before transmission.
- **Safe provider switching**: the local-to-cloud transition is a profile
  change (independent cloud budget), not a quality downgrade — the same
  request refused locally may legitimately fit the cloud profile.
- **Diagnostics**: `pi-autopilot doctor` prints the effective profile per
  role (class, provider, hard limit, target, reserves, declared window and
  the trail of applied layers) — no network, no paid requests.
- **Attribution synergy (#136)**: with `token_attribution: true`, the
  per-request records reconcile estimates against reported usage, so the
  target/hard-limit policy is tuned against measured, not assumed, sizes.

## Tests

`contextprofiles137_test.go` (offline): precedence matrix, validation
rejections (bad version, impossible budgets, unknown profiles, invalid
matchers), model-window cross-check and missing-capability diagnostics,
fail-safe admission boundaries (exactly-at-limit admitted, one token over
refused) and the local-to-cloud transition. Full suite + `-race` green.