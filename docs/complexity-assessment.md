# Task complexity & risk assessment contract (issue #123)

This document defines the versioned schema used to represent **task
complexity independently from urgency, repository priority, risk and
estimated inference cost**. Adaptive model routing (#126) consumes it; the
triage (#124) and planner (#125) phases produce it. The contract is purely
additive: legacy artifacts, fixed-model configuration and every existing
gate keep working unchanged, and adaptive routing stays opt-in.

## Design rules

- **Bounded enums only.** Every rating is one of `low | medium | high |
  unknown`. There is no numeric confidence: `uncertainty` is bounded free
  text and is **never** treated as a calibrated probability.
- **No provider selection inside assessments.** The schema has no provider,
  backend or model field — unknown JSON fields are refused at parse time, so
  an LLM response cannot name infrastructure by accident.
- **Unknown, never low.** Malformed, missing, over-long, secret-bearing or
  internally inconsistent output parses to `unknown/unknown` with an error.
  A corrupt or absent artifact reads as unknown, never as an implicit low
  rating.
- **Deterministic floors.**
  - Missing evidence forces `unknown/unknown` (an unevidenced rating is not
    a rating).
  - ANY `unknown` dimension propagates to an `unknown` overall — an
    unanchored dimension is never averaged away.
  - Otherwise the overall rating is the deterministic **max of its
    dimensions**: a single high dimension forces the overall high.
- **Small edits can be high risk.** Risk comes from dimensions, not diff
  size: a one-line auth change is low complexity and high risk.
- **Estimates ≠ spend.** Nothing in the contract reads or writes the usage
  ledger; estimated scope stays separate from actual inference cost.
- **No secrets.** Evidence, uncertainty, capabilities and scope are bounded
  and scanned for credential-looking material; anything resembling a secret
  is refused before persistence.

## Anchored dimensions

Complexity (`complexity_dimensions`):

| Field | Anchor |
|---|---|
| `scope_coupling` | blast radius; how many modules/components change in lockstep |
| `architectural_novelty` | established pattern vs. new structure |
| `external_unknowns` | external services, unverified assumptions, unexplored paths |
| `testability` | coverage by existing offline tests and gates |
| `migration_compat` | data migration, state layout, public API compatibility |

Risk (`risk_dimensions`):

| Field | Anchor |
|---|---|
| `auth_security` | authentication/authorization paths, credentials |
| `data_loss` | destructive or irreversible data operations |
| `public_contracts` | public APIs, artifact schemas, wire formats |
| `concurrency` | locks, races, lease/fence semantics |
| `production_deployment` | service topology, restarts, rollout risk |
| `financial_controls` | budgets, spend accounting, cost gates |

## Schema (version 1)

```json
{
  "schema_version": 1,
  "complexity": "low|medium|high|unknown",
  "risk": "low|medium|high|unknown",
  "complexity_dimensions": { "...5 fields..." : "low|medium|high|unknown" },
  "risk_dimensions":       { "...6 fields..." : "low|medium|high|unknown" },
  "evidence": ["bounded, secret-scanned facts (1..32 items)"],
  "uncertainty": "bounded free text (<= 2000 chars)",
  "required_capabilities": ["capability NAMES — never provider/model IDs"],
  "estimated_scope": "bounded free text (<= 2000 chars)",
  "issue_number": 0, "run_id": "", "base_sha": "",
  "source_phase": "triage|plan", "revision_reason": "",
  "assessed_at": "RFC3339"
}
```

The overall `complexity`/`risk` MUST equal the floored max of the
dimensions; a contradiction is rejected as malformed.

Go API (`internal/autopilot/complexity.go`):

- `ParseComplexityAssessment(raw)` — strict validation; any failure yields
  an `unknown/unknown` record plus an error.
- `ValidateComplexityAssessment(a)` — full contract on a decoded record.
- `(*App).RecordComplexityAssessment(ctx, state, phase, reason, a)` —
  persists an assessment (writer stamps issue/run/base SHA, schema version,
  source phase, revision reason).
- `(*App).LatestComplexityAssessment(issue, phase)` — canonical latest copy;
  missing/corrupt reports `ok=false`.

## Artifacts

Triage and planner assessments are **distinct immutable streams**:

```
<state_dir>/artifacts/issue-N/complexity-triage.json     # latest triage view
<state_dir>/artifacts/issue-N/complexity-plan.json       # latest planner view
<state_dir>/artifacts/issue-N/attempts/<phase>/<ts>.complexity.json  # attempt copies (never overwritten)
```

Each record carries the issue number, run ID, base SHA (best-effort from
the issue worktree), schema version, source phase, evidence and revision
reason. Re-assessments append a new attempt copy and move the canonical
latest view; earlier attempts stay immutable.

## Triage-produced preliminary assessments (#124)

The regular triage LLM call — the same one that orders the queue — also
returns a preliminary assessment per issue in the `assessments` array of
its answer. **No extra model round trip is spent on classification:**

- Go validates every entry against the schema above. Invalid entries
  degrade to unknown/unknown with the reason recorded as evidence; they
  are never silently treated as routine.
- Missing evidence or any unknown dimension floors to unknown (the
  deterministic policy floors of #123 apply). A vague issue therefore
  rates unknown/uncertain, and a narrow auth-touching change rates low
  complexity / high risk — it is never routed as routine.
- Assessments never change the triage order, never justify skipping or
  closing an issue, and stay separate from readiness, severity and the
  scheduling priority labels.
- Persistence: assessments ship in the stamped `triage/order-*.json`
  artifact (per-issue `complexity`, `risk`, `assessment_evidence`,
  `assessment_uncertainty` fields) and in `state.json` as
  `triaged_complexity`. When the issue starts, `beginIssue` materializes
  the preliminary record as `complexity-triage.json` (immutable attempt
  copy included), and the handoff context offered to fresh sessions cites
  it. An issue without a stored assessment gets no artifact — unknown
  stays unknown.
- The planner's FINAL assessment (#125) is recorded separately as
  `complexity-plan.json`; the preliminary triage view never overwrites it.
- Consumers: preliminary ratings may only inform investigation/planning
  model tiers once adaptive routing (#126) is explicitly enabled. With
  fixed-model configuration nothing changes.

## Planner-finalized assessment (#125)

After the repository has been inspected, the PLANNER owns the
authoritative classification for implementation and review routing:

- The planning prompt requires a fenced ```assessment block with strict
  JSON: the #123 contract plus the plan-scoped evidence —
  `relevant_modules`, `dependency_edges`, `contract_changes`,
  `migration_needs`, `test_strategy`, `unknowns` — and a mandatory
  `triage_reassessment` verdict (`upgrade`, `downgrade` or `unchanged`)
  with an evidence-backed `reassessment_rationale` whenever the verdict is
  not `unchanged`. Both upgrades and justified downgrades are recorded;
  invented precise token counts and provider/model IDs are refused.
- **Deterministic safety policy stays on top**: the supervisor re-applies
  the #123 floors, so the model can never override a risk floor or turn an
  unknown/invalid classification into a low rating. A missing or invalid
  assessment block is logged and stays unknown — the routing policy
  decides whether to wait or use a stronger allowed tier (#126). The plan
  itself always proceeds; review and CI requirements are never relaxed.
- **Base binding**: `RecordPlanAssessment` stamps the issue number, run
  ID, source phase and the base SHA resolved from the issue worktree, and
  deterministically computes the delta against the triage assessment
  (`computed_delta`) — never model-authored. History is retained: every
  recording appends an immutable `attempts/plan/<ts>.complexity.json`
  copy before moving the canonical `complexity-plan.json`.
- **Staleness**: `PlanAssessmentFreshness` reports stale when the record
  is missing, invalid, unbound or the base moved since planning. The
  implement phase appends the warning to the session prompt so a stale
  plan is never reused blindly.
- Fresh implementation/review sessions receive the validated plan and
  assessment through the handoff context (ratings, triage verdict, delta,
  relevant modules, evidence, rationale).
- No new configuration keys: #125 adds no knobs; the adaptive routing
  consumption of these ratings remains opt-in via #126.

## Worked examples (fixtures in `internal/autopilot/testdata/complexity/`)

| Fixture | Outcome | Lesson |
|---|---|---|
| `docs-fix.json` | low / low | typo-level docs edit, fully evidenced |
| `cross-module-refactor.json` | high / medium | lockstep multi-package change + state migration |
| `oneline-auth.json` | low / **high** | one-line auth change: small edit, high risk |
| `underspecified.json` | unknown / unknown | one-sentence issue: honest unknown |
| `bad-enum.json`, `bad-version.json`, `mismatch-overall.json`, `missing-dims.json`, `secret-evidence.json`, `not-json.txt`, `empty.json` | rejected → unknown | malformed output is unknown, never low |

## Routing by assessed complexity and risk (#126)

Opt-in per-role **tier routing** consumes the assessments above. A role
profile gains a `tiers` block (`internal/autopilot/tiers.go`):

```yaml
models:
  implement:
    tiers:
      enabled: true
      unknown_policy: wait   # or: strongest
      tiers:                 # weakest -> strongest
        - name: economy
          profile: {provider: mac-studio, id: Qwen3.8-4B-4bit}
        - name: strong
          profile: {provider: mac-studio, id: Qwen3.5-122B-4bit}
```

Deterministic rules (no LLM involvement, no inference spend to decide):

| Assessment | Tier |
|---|---|
| low complexity AND low risk | weakest tier |
| medium complexity or medium risk | middle tier (strongest when only two are configured) |
| high complexity OR high risk | strongest tier — risk floors are never traded down |
| unknown / invalid / stale | `unknown_policy`: **wait** (default, resumable pause) or **strongest** — never a cheap default |

- **Sources per role**: investigate/plan/triage use the triage stream
  (#124); implement/review use the planner's assessment (#125) and only
  while it is fresh and bound to the current base SHA — a stale plan
  assessment is treated as unknown, never reused blindly.
- **Independent review floor**: the review role is bumped one tier above
  its assessed strength whenever a stronger tier exists; review never runs
  on the assessed tier itself.
- **Precedence**: an explicit per-session `/use` override wins over tiers;
  tiers win over the legacy role profile. Configurations without a `tiers`
  block route exactly as before.
- **No new egress**: the selected tier's profile flows through the
  unchanged candidate router (#112) — consent, tariffs, budget,
  circuit breakers, privacy gates and capacity all still apply, and the
  effective tier, assessed ratings and rejection reasons are persisted per
  attempt in `routing-decisions.jsonl` alongside the actual model.
- **Escalation stays #113**: tier selection is not a second escalation
  loop. Failure-driven promotion still runs through the role/tier profile's
  bounded escalation chain, and infrastructure failures never count as
  task-complexity evidence.

## Compatibility

- Old artifacts (handoffs, reports, state files) are untouched — the
  contract only ADDS new files.
- Fixed-model configuration behaves exactly as before; assessments have no
  effect on routing until adaptive routing (#126) is explicitly enabled
  (`models.<role>.tiers.enabled`).
- No new configuration keys are introduced by #123.