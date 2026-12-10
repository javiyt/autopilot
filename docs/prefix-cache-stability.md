# Prefix-cache stability (issue #142)

Provider prompt caches only hit on an **unchanged prefix**. The classic
pipeline was cache-hostile: dynamic handoff/context content was prepended
to every stage prompt, so the cacheable prefix changed on every request.
This opt-in module stabilizes the prefix, fingerprints it safely, and
measures the absolute effect — without fabricating cache hits.

Enable with `prefix_cache.enabled: true` (`version: 1`). Default off is
byte-identical legacy behavior (handoff-first prompt order).

## What it does

1. **Stable prefix ordering.** When enabled, stage prompts are assembled
   as `stable(phase prompt) + marker + dynamic(handoff/context)` via
   `StablePromptAssembly`. The canonical marker `<<dynamic-context>>`
   splits the cacheable prefix from the per-request tail, so providers
   with automatic prefix caching (Anthropic, OpenAI) can hit on the
   unchanged stable prefix across the issue's stage chain. Issue #138
   templates already render deterministic prompts; this fixes the ORDER.

2. **Pinned provider cache semantics.** `ProviderCacheSemanticsFor`
   returns documented cache behavior per provider family, verified against
   official contracts (2026-12-10):
   - **Anthropic** — explicit `cache_control` breakpoints, 1024-token
     minimum (model-dependent), 5-minute TTL, cache reads at 0.1x base,
     writes at 1.25x base:
     `platform.claude.com/docs/en/build-with-claude/prompt-caching`
   - **OpenAI** — automatic (implicit) caching, 1024 visible-token minimum
     (GPT-5.6+; earlier models vary), lifetimes from ~5-10 minutes to 24h,
     reads up to 90-95% off, caches never shared across organizations:
     `developers.openai.com/api/docs/guides/prompt-caching`

   Providers absent from the registry make **no cache claims** — unsupported
   mechanisms remain disabled.

3. **Digest-only prefix fingerprinting.** `FingerprintPrefixSegments`
   SHA-256-digests the stable segments (tool allowlist, phase prompt
   template, repo instructions) with the **project scope mixed into every
   digest** — cache identity is never shareable across projects/tenants,
   and no raw prompt or repository content ever enters telemetry.
   `PrefixInvalidationReason` names the first changed segment when a
   fingerprint changes, so invalidation causes are measurable, not guessed.

4. **Accounting under the #108 discipline.** Every Pi session records a
   `prefcache.jsonl` entry (every exit path, including failures): role,
   provider/model, scope key, fingerprint set, invalidation reason, and
   cached-read/cached-write/uncached token counts taken from the usage
   ledger. Unknown usage stays unknown — never fabricated as a hit.

## Guarantees

- **No warm-up requests.** The feature never sends extra traffic to
  improve a hit ratio; effect is measured from real sessions only.
- **No fabricated hits.** Cache token counts come exclusively from the
  provider-reported usage ledger.
- **Privacy.** Fingerprints are digests only; project scoping prevents
  cross-tenant cache-identity sharing.
- **Reversible.** Default off keeps the legacy handoff-first prompt order
  byte-identical (pinned by `TestPrefixCacheLegacyByteIdentity`).
- **No gate relaxation.** Review, verification, CI and merge gates are
  untouched; compaction interaction (#141) is counted as one explicit
  invalidation event, never hidden.

## Benchmark

```
pi-autopilot prefix-cache-benchmark
```

Offline, deterministic simulation of a delivery-stage request series with
the compaction interaction, comparing legacy dynamic-first ordering with
stable-prefix-first ordering in **absolute uncached tokens and cost** (no
cache-percentage-only claims):

```
provider=anthropic min-prefix=1024 TTL=5m read=10% write=125% base=3000000 micro/Mtok
legacy-dynamic-first   uncached=106000 cached-read=0 cached-write=0 invalidations=1 cost=318000 micro
stable-prefix-first    uncached=64000 cached-read=42000 cached-write=0 invalidations=1 cost=210600 micro
absolute uncached reduction: 42000 tokens (39% of legacy uncached); cost delta: 107400 micro
compaction interaction: the compaction event invalidates the cache once (counted above); no warm-up requests are sent
```

## Operations

`pi-autopilot doctor` prints the effective prefix-cache state and the
pinned semantics per supported provider.