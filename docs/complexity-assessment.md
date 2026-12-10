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

## Worked examples (fixtures in `internal/autopilot/testdata/complexity/`)

| Fixture | Outcome | Lesson |
|---|---|---|
| `docs-fix.json` | low / low | typo-level docs edit, fully evidenced |
| `cross-module-refactor.json` | high / medium | lockstep multi-package change + state migration |
| `oneline-auth.json` | low / **high** | one-line auth change: small edit, high risk |
| `underspecified.json` | unknown / unknown | one-sentence issue: honest unknown |
| `bad-enum.json`, `bad-version.json`, `mismatch-overall.json`, `missing-dims.json`, `secret-evidence.json`, `not-json.txt`, `empty.json` | rejected → unknown | malformed output is unknown, never low |

## Compatibility

- Old artifacts (handoffs, reports, state files) are untouched — the
  contract only ADDS new files.
- Fixed-model configuration behaves exactly as before; assessments have no
  effect on routing until adaptive routing (#126) is explicitly enabled.
- No new configuration keys are introduced by #123.