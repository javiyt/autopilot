# Bounded tool output with on-demand artifact retrieval (issue #139)

The supervisor embeds command outputs (check logs, git status, CI tails)
into inference prompts. Large outputs inflate **every subsequent request**
— Pi runs with `--no-session`, so the conversation is replayed in full each
time. This feature bounds the supervisor's own prompt-embedded outputs and
makes the full evidence retrievable on demand.

**Opt-in**: `tool_output_bounds.enabled: true` (default off — byte-identical
behavior, no artifact writes).

## What gets bounded

Only the outputs the supervisor OWNS and embeds itself. Today that is the
implement stage's git status block; the same summarizer serves any future
call site (test output, compiler output, lint, search results, directory
listings) behind the same flag:

- **Deterministic bounded summary** — head/tail excerpts, a bounded set of
  failure lines, exact exit code, failed flag, totals, line/byte digest
  (sha256 of the redacted output).
- **Dedup** — verbatim repeats beyond the second occurrence fold into a
  `(repeated Nx total)` marker, so test-log churn stops dominating context
  while still being visible.
- **Explicit omission notices** — omitted line counts plus the artifact
  reference. Omitted lines never pretend not to exist.
- **Conservative failure detection** — failing exit codes and failure
  markers (fail/error/panic/…) flag the summary; unknown formats get a
  conservative bounded excerpt. The flag is display-only: the real
  verification, review and CI gates still execute the commands.

## On-demand retrieval

The FULL output (redacted through the #75 secret scanner, like all
evidence) persists in a project/attempt-scoped artifact:

```
<state>/artifacts/<scope>/tooloutput/<name>        # body
<state>/artifacts/<scope>/tooloutput/<name>.meta.json  # digest, size, source, exit, timestamp
```

Retrieval (read-only, size-bounded, path-contained):

```
pi-autopilot tool-output get  --scope issue-123 --name git-status-….txt --from 1 --to 200 --filter FAIL
pi-autopilot tool-output meta --scope issue-123 --name git-status-….txt
```

- Paginated by line range; `--filter` keeps matching lines and the response
  states that the view was filtered (never presented as complete).
- Fetches stop at the byte limit with an explicit notice.
- Scopes/names are single path segments; traversal and separators are
  rejected on both store and fetch (path containment).
- Outputs larger than the 8 MiB artifact cap store as an explicit prefix
  with a continuation marker — never silently.
- Persistence failures never break a stage: the legacy embedding is used
  and the failure is logged.

## Boundary honesty

Pi-internal tool results (inside a Pi session) are NOT interceptable at the
supervisor boundary — Pi runs with `--no-extensions` and no gateway hook
exists. Their per-request volume remains measurable through the #136
attribution ledger (`tool_output_bytes`), and the #137 context profiles
bound admission. This feature strictly improves what the supervisor
controls; it does not claim to bound Pi's own tool plumbing.

## Benchmark (offline, deterministic)

```
pi-autopilot tool-benchmark
```

Synthetic large test log (repeated PASS churn + failing cases), `--no-session`
replay semantics over 10 requests:

```
original tools (full output embedded per request):
  per request: 205760 bytes | cumulative over 10 requests: 2057600 bytes (~514400 est-tokens)
bounded summaries (summary embedded per request):
  per request: ~1581 bytes | cumulative over 10 requests: ~15810 bytes (~3953 est-tokens)
  reduction: 99.2% of cumulative context bytes

retrieval overhead (on demand, only when needed):
  failure-lines-only retrieval: ~511 bytes (~128 est-tokens)
  full-artifact retrieval:      205760 bytes
```

No network, no model calls, no repo content.

## Guarantees

- Default off: byte-identical behavior.
- Exact exit codes and failing tests stay discoverable; truncation never
  turns failure into success.
- Full verification evidence and independent review access are preserved —
  every summary carries the artifact reference and digest.
- No command suggested by a log is ever auto-run.