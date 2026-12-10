# Repository knowledge caching (issue #144)

Reuse **verified** repository knowledge across requests and phases without
serving stale or unauthorized content. Bounded per-project metadata with
provenance and revision/content hashes — digests and references only.

Enable with `knowledge_cache.enabled: true` (`version: 1`). Default off:
no cross-phase read reuse, byte-identical behavior.

## Store

`knowledge.json` under the project state dir (per-project isolation; never
shared across repositories). Entries carry:

- `Key` / `Kind` — `module-layout`, `build-command`, `test-command`,
  `symbols`, `conventions`, `evidence-ref`, `verification`.
- `Provenance` — how the entry was produced (`command`, `repo-index`,
  `config`, `manual`). Generated provenance is **advisory**: the store
  never holds raw source content and generated summaries are never
  treated as authoritative source code.
- `Revision` (HEAD at record time), `ContentDigest`, `ConfigDigest`
  (models, allowed models, check commands, prompt/tool/index config),
  `Session`, `Ref`, `RecordedAt`, `Bytes`.

Bounded retention: `max_entries` (default 512) with newest-first eviction
and `max_bytes` (default 2 MiB) on the serialized store. Corrupt or
wrong-version stores degrade to empty, never blocking a stage.

## Repeated-read contract

`KnowledgeReadOrRecord` serves a compact reference
(`knowledge://<key>@<digest8>`) **only when all hold**:

1. same session (fresh sessions always resolve real content themselves —
   a fresh review session inspects real code/evidence independently),
2. entry revision matches the live HEAD (base updates invalidate),
3. entry content digest matches the live content (worktree edits/renames
   invalidate; changed files return current content),
4. entry config digest matches the live configuration (instruction and
   command/environment changes invalidate),
5. the entry is not a `verification` record.

Anything else returns full current content and refreshes the entry.

## Verification is never portable

`KnowledgeVerificationFresh` binds verification entries to the exact
`DiffDigest` they verified. Old verification is **never** proof for a new
diff, and verification entries are never compacted into references —
review, verification, CI and merge gates keep real evidence.

## Explicit refresh and diagnostics

`KnowledgeCacheRefresh(cfg, live)` drops entries whose revision/content/
config digests no longer match live values. `pi-autopilot doctor` reports
the store state; `pi-autopilot knowledge-cache-benchmark` prints the
deterministic repeated-read vs full re-read report.

## Guarantees

- No cross-repository sharing (state-dir-scoped store).
- No mandatory LLM-generated knowledge refresh (pure-Go digests).
- No raw source content or prompt text in the store or telemetry.
- Retention and size always bounded; explicit refresh available.

## Tests

`knowledgecache144_test.go`: repeated-read contract, full invalidation
matrix (revision/content/config/session), verification portability,
restart persistence, project isolation, no-raw-content check, bounded
storage + corrupt-store degradation, refresh/diagnostics, benchmark
determinism, disabled-no-writes.