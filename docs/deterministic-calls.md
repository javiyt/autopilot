# Deterministic call elimination (issue #145)

Avoid inference entirely where a reliable deterministic operation already
exists — without ever weakening a gate.

Enable with `deterministic_calls.enabled: true` (`version: 1`). Default
off: every transition keeps its inference path, byte-identical behavior.

## Decision matrix (`DecideCallSkip`)

| Transition | Behavior |
|---|---|
| `status-poll`, `git-bookkeeping`, `dependency-check`, `verification-command` | **Skipped** — deterministic operations are authoritative; zero inference |
| `triage-repeat`, `duplicate-event`, `noop-handoff` | Skipped **only** when validated evidence exists and the evidence fingerprint is unchanged |
| `required-review`, `security-judgment` | **Never skipped, unconditionally** — independent review and security-sensitive judgment always run |
| `transient-replan`, `implement-retry` | Eligibility is failure-classification driven (below), never an automatic second retry loop |

Every decision carries a ledger-visible reason and evidence reference.

## Evidence fingerprints

`EvidenceFingerprint` digests `issueDigest + headSHA + policyDigest`.
Reuse requires an exact match against the fingerprint recorded when the
evidence was produced; any **issue edit, code change or policy change
invalidates reuse** and forces reevaluation. Incomplete (empty)
fingerprints never authorize a skip — fail-safe.

## Transient vs quality failures

`IsTransientInfraFailure` distinguishes network/rate-limit/budget errors
(`connection/transient` class, 429/too-many-requests, quota/budget/spend
messages) from model-quality failures. `ShouldRetryAfterFailure` routes
transient failures to the **existing bounded escalation/recovery** (#141
restart checkpoints, cloud budget admission) instead of a pointless
replan or a second implementation retry loop. Quality failures keep the
standard retry.

## Ledger

`callskip.jsonl` records every decision: transition, skip flag, reason,
evidence digest and issue number — **why a call was skipped and what
validated evidence was reused**. Digests only; never content or prompts.
Disabled configs write nothing.

## CLI and diagnostics

`pi-autopilot deterministic-calls-benchmark` prints the deterministic
report: 12 candidate transitions per issue chain → 10 zero-inference
skips, 2 kept gates, changed-input invalidation demo, and transient vs
quality routing. `pi-autopilot doctor` reports the feature state.

## Guarantees

- Equivalent delivery gates: required review, security judgment, local
  verification, CI and merge gates are untouched.
- Duplicate events and transient infrastructure failures cannot cause
  duplicate implementation calls or unsafe merges.
- Reuse never substitutes for missing evidence or required approval.
- Project isolation preserved; no content in the ledger.

## Tests

`callskip145_test.go`: gate non-skipping, deterministic transitions,
evidence reuse + full invalidation matrix, fail-safe incomplete
fingerprints, transient/quality routing, ledger round-trip,
disabled-no-writes, validation, benchmark determinism.