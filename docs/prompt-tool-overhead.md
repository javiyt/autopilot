# Prompt & tool overhead optimization (issue #138)

Reduce the fixed per-request input overhead **without weakening
instructions, tool access policy or verification requirements**. Opt-in via
`prompt_optimization.enabled: true` (default OFF — today's prompts and tool
allowlists stay byte-identical; the legacy templates remain the rollback).

## Fixed-overhead inventory

What every stage session already pays for, before any task data:

- **Session flags** (stable, identical for every session):
  `--mode json --no-session --no-extensions --no-mcp --no-skills
  --no-prompt-templates --no-approve` plus provider/model/thinking.
- **Tool allowlist**: `read,grep,find,ls` (read-only roles) or
  `read,grep,find,ls,bash,edit,write` (implement), plus at most one
  allowlisted extension tool. This string is the entire tool-schema
  declaration the model sees.
- **Stage prompts**: long single-paragraph inline instructions. The
  semantic duplication lives here (READ-ONLY policy, untrusted-data
  warnings, artifact conventions repeat per stage) — this is what the
  versioned templates compact, phase by phase.

## What lands (opt-in foundation)

### Versioned phase templates (`promptopt.go`)
- `PhaseTemplate` per phase (investigate, plan, implement, review, triage,
  chat): a deterministic **stable instruction block** (no timestamps,
  random IDs or per-run data) followed by a compact **dynamic section** —
  canonical serialization, fields in declaration order as `key: value`
  lines. `RenderPhasePrompt` is deterministic: identical inputs always
  produce byte-identical output.
- **Required-instruction guard**: `phaseRequiredInstructions` pins the
  exact phrases every downstream parser and gate depends on (`STATUS:
  READY/...`, `## Local verification`, `"checks"`/`"assessment"` fences,
  `REPLAN_REQUIRED`, `DECISION: APPROVE/REQUEST_CHANGES/BLOCKED`, the
  STRICT JSON triage schema...). `ValidatePhaseTemplates()` runs at config
  validation (opt-in) and in tests — a template that drops a required
  contract is a hard failure, never a silent downgrade.

### Declarative phase tool sets
- `PhaseToolSet(role)` declares the minimal relevant tool set per phase;
  `phaseRequiredTools` pins the tools a phase can never work without.
- `ResolvePhaseTools(role, callerAllowlist)` intersects the declaration
  with the caller's existing readOnly-built allowlist: **safe by
  construction** — a read-only caller is never widened, no tool is newly
  enabled, unknown roles keep the legacy list, and tests pin the resolved
  set equal to today's effective allowlist for every role.
- Wiring: in `RunPi` when the flag is on, `--tools` is resolved through
  the phase policy before extension tools are appended.

## Benchmark (before/after, offline)

`pi-autopilot prompt-benchmark` — offline, deterministic, no config, no
network, no inference:

- per phase: rendered template bytes + char-estimate tokens
  (`char-estimate/v1`, the same estimator as #136), legacy vs phase tool
  allowlist, `legacy-tools-match` and `capabilities-kept` checks;
- a **live legacy-vs-optimized comparison** for the triage phase (the one
  stage with a pure legacy builder, `TriagePrompt`): the same synthetic
  input rendered both ways, with the byte/token delta reported. The
  shipped v1 triage template measures ~-970 bytes (~-240 estimated tokens)
  of fixed overhead per triage request.

Method note: "actual serialized overhead" is measured at the trusted
Go boundary against the pinned Pi invocation flags; pinning live provider
tokenizers is a runtime concern (#136 attribution reconciles estimates
against provider-reported usage in production telemetry — CI never spends
inference credits).

## Rollback & migration

Legacy prompts remain the ACTIVE default. The flag gates only the tool-set
policy today; template migration of stage prompts happens per phase behind
the same flag (each migration keeps its required-instruction guard green
and its benchmark line updated). Turning the flag off restores the exact
previous bytes — the feature is reversible.

## Tests

`promptopt138_test.go` (offline): deterministic rendering + no volatile
data in the stable prefix, required-instruction preservation for every
phase, version validation, tool permissions/phase compatibility (resolved
set == current allowlist for every role and both gates; never widened;
capabilities kept), benchmark determinism. Full suite + `-race` green.