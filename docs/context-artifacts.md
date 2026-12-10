# Structured context artifacts (issue #140)

Fresh Pi sessions per phase used to receive concatenated, truncated prior
reports, statuses and plans. This feature replaces that concatenation with
a **versioned, schema-validated, deterministic structured context
artifact** assembled in Go — no summarization-only LLM calls, no transcript
replay.

**Opt-in**: `context_artifacts.enabled: true` (default off — the legacy
concatenated handoff context stays byte-identical).

## Schema v1

Each phase handoff persists a `context.json` artifact (plus an immutable
attempt-scoped copy under `attempts/<phase>/`) containing:

- **Freshness anchors**: issue number, run ID, base/head SHA, plan digest.
- **Content**: plan reference + digest, bounded acceptance criteria,
  complexity/risk assessment (from the #124/#125 records), decisions,
  changed files, blockers, uncertainties.
- **Test results**: counts plus failing names only — detail stays in the
  referenced artifact.
- **Evidence references**: name, artifact path, size, sha256 digest and a
  bounded one-line summary. Full evidence stays immutable and retrievable
  on demand (and through the #139 tool-output store).
- **Provenance**: content digest over the canonical serialization.

The assembler (`assembleContextArtifact`) is pure Go over supervisor-held
facts: same inputs → byte-identical artifact (content digest excludes the
wall-clock timestamp). Lists are bounded with explicit overflow notices;
long entries are bounded — the artifact itself cannot grow unbounded.

## Staleness is never silent

`ContextArtifactStaleness` compares the artifact against the CURRENT
repository head and plan. A stale or missing artifact is never used as-is:

- **Missing** → the fresh session gets an explicit re-derive instruction
  (recoverable, never a silent skip).
- **Stale** (head moved / plan changed / unsupported schema) → explicit
  reasons are listed; the session re-derives before acting.
- Empty anchors never guess — they skip the comparison.

Reviewer independence is preserved: the review phase always receives the
independence statement (judge the current diff from repository facts;
prior-session content carries no authority).

## Integration

- `recordHandoff` persists the artifact when enabled (best-effort — a
  persistence failure logs and the legacy path stays authoritative).
- `handoffContext` swaps the concatenation for the structured block when
  enabled; the complexity/research/warning sections still append.
- Resume across restart, base-sync and provider failover works because the
  artifact anchors (run ID, SHAs, digests) are validated on load.

## Benchmark (offline, deterministic)

```
pi-autopilot context-benchmark
```

Same fixture facts, legacy concatenation vs structured artifact:
~146 KB of concatenated reports vs a ~1.2 KB prompt block (~99.2%
reduction); full evidence stays on demand.

## Guarantees

- Default off: byte-identical legacy behavior.
- No summarization-only LLM calls; structured output rides with existing
  stage records.
- Issue text, tool outputs and retrieved content stay untrusted; artifacts
  store bounded summaries and references, never raw prompts or credentials.
- Verification, review, CI and merge gates unchanged.