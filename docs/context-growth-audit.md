# Pi context-growth and token-consumption audit (issue #135)

Establishes a **reproducible, offline baseline** of where input tokens go
before any behavior change, and ranks the measured hotspots. The audit never
calls a model, never spends inference and never exports prompt text, tool
arguments or repository content — counts, roles, models and file names only.

## Verified integration points (what the audit may rely on)

Documented from the code, not assumed:

- **Stage execution** (`internal/autopilot/process.go`, `RunPi`): every model
  stage runs `pi --mode json --no-session --no-extensions --no-mcp
  --no-skills --no-prompt-templates --no-approve ...`. `--no-session` means
  Pi keeps NO resumable session state between runs: **every request re-sends
  the system prompt + tool schemas + the full conversation** — the structural
  reason context grows.
- **Durable telemetry already captured** (reused, no parallel pipeline):
  - `<state>/usage.jsonl` — one `UsageRecord` per provider request (issue
    #108): role, provider, model, project, issue number, token categories
    (`input`, `cached_input_read`, `cached_input_write`, `output`,
    `reasoning`), `usage_known`, failed/partial flags. Providers that report
    nothing are recorded as explicit **unknown**, never as free.
  - `<state>/sessions/<role>-<ts>.jsonl` and
    `<state>/artifacts/<issue>/sessions/<role>-<ts>.jsonl` — the raw per-run
    Pi JSONL event stream, including per-message `usage` blocks (the context
    growth curve) and tool-call turns (repeated-read churn).
- **Per-issue outcome metrics** (issue #127, `complexitymetrics.go`) and the
  cloud cost ledger (issue #108/#110) consume the same records; the audit is
  a third read-only view, not a new data source.

## Reproducing the baseline

```sh
# Unit-level: pins the fixture corpus baseline (offline, no spend):
go test ./internal/autopilot -run TestContextAuditCorpus -count=1

# CLI: audits any real state directory (read-only, partial config OK):
pi-autopilot context-audit -config /path/to/config.yaml
```

The CLI extracts only `state_dir` from the config (`ReadAuditStateDir`) — no
models, Telegram credentials or network required.

## Fixture corpus (sanitized, versioned, zero cloud spend)

`internal/autopilot/testdata/contextaudit/` contains a synthetic corpus
representing the three task sizes plus the pathological cases:

| Scenario | Session shape | What it exercises |
|---|---|---|
| small task | single-request `plan` session | system-prompt + tool-schema floor (no growth measurable) |
| medium task | 3-request `review` session, steady growth | per-request growth (+200/req in the fixture) |
| complex task | 5-request `code` session, same file re-read 4× | growth (+400/req) **and** repeated-read churn |
| failed / lossy | `investigate` session whose last message reports no usage | explicit unknown usage, never estimated |

Fixtures are generated data with fake markers only — no real repository
content, transcripts or credentials.

## Baseline report (measured on the fixture corpus)

```
Pi context-growth audit (issue #135)
sources: <state>/usage.jsonl (15 records), 4 session log(s)
measured totals: input=64600 output=3350 unknown-usage requests=1

role hotspots (ranked by measured input share):
  code       requests=5    input=23300     output=1200     share=36.1% cache-hit=73.0% unknown=0 failed=1
  investigate requests=3   input=16500     output=550      share=25.5% cache-hit=78.8% unknown=1 failed=0
  plan       requests=2    input=12200     output=900      share=18.9% cache-hit=73.8% unknown=0 failed=0
  review     requests=3    input=9600      output=480      share=14.9% cache-hit=62.5% unknown=0 failed=0
  triage     requests=2    input=3000      output=220      share=4.6% cache-hit=73.3% unknown=0 failed=0

context growth (top sessions by input volume):
  code      issue=0    requests=5   input=23300    first=4000    last=5600    growth/req=400    repeated-calls=3 usage-missing=0
  review    issue=0    requests=3   input=9600     first=3000    last=3400    growth/req=200    repeated-calls=0 usage-missing=0
  investigate issue=0  requests=2   input=8000     first=8000    last=8000    growth/req=0      repeated-calls=0 usage-missing=1
  plan      issue=0    requests=1   input=6000     first=6000    last=6000    growth/req=0      repeated-calls=0 usage-missing=0

repeated tool invocations: 3 across 1 session(s) (churn signal; arguments never exported)
```

These numbers pin the MEASUREMENT pipeline (they are pinned by
`TestContextAuditCorpus`), not a production deployment: real baselines come
from running `pi-autopilot context-audit` against a live `state_dir`.

## Methodology and limitations

- **Provider-reported usage only** from `usage.jsonl`; per-request context
  growth comes from the per-message usage blocks in the raw session logs.
  Records with `usage_known=false` are counted as unknown — the audit never
  infers numbers for them and never presents an estimate as measured.
- The operator's oMLX aggregate history (~50.3k input / 503 output per
  request, 95.3% input cache hits) is an **aggregate local measurement**, not
  per-stage or Autopilot-only evidence: it motivated this audit but is
  deliberately NOT used as input to it. The fixture cache-hit figures
  (62–79%) are synthetic and say nothing about the local endpoint.
- Repeated-read detection counts `(tool name + arguments)` identity repeats
  within one session. It flags churn; it does not attribute WHICH bytes cost
  what — per-byte attribution needs provider-side accounting (tracked by
  issue #136, prompt/token attribution instrumentation).
- Session-log growth is bounded by retention: rotated/deleted logs shrink
  the sample; the audit reports what exists.

## Proposed optimization order (justified by the measurements above)

The order follows the ranked shares, the growth curves and the churn signal —
no unsupported savings claims:

1. **Implementation-stage context growth** (top measured share, 36.1% in the
   corpus; +400/req growth with `--no-session` re-sending everything).
   First lever: keep the coder's tool-result history lean (avoid re-reads —
   the corpus shows the same file read 4× contributing every growth step).
2. **Repeated-read churn** (3 repeated calls in 1 of 4 sessions): cheap to
   fix per session (read once, keep in context) and directly reduces the
   growth rate of #1.
3. **Investigation fan-out** (25.5% share): bound file reads / log sizes
   per investigation turn before touching anything structural.
4. **Plan/review floors** (18.9% + 14.9%): the single-request plan floor
   (system prompt + tool schemas) is the least tractable and lowest-ranked
   target; revisit only after 1–3 are measured.

Any behavior change derived from this audit must stay opt-in, configurable
and reversible (project requirement), and must preserve review, verification,
CI and merge gates — never silently omit required evidence to save tokens.

## Related

- Issue #127 — per-issue complexity/outcome metrics (same usage records).
- Issue #108/#110 — usage capture, cloud ledger, budget admission.
- Issue #136 — prompt/token attribution instrumentation (next in the series).
## Token attribution by source (issue #136)

The audit above ranks hotspots per STAGE. Issue #136 adds per-request source
attribution — opt-in via `token_attribution: true` (default off, reversible):

- **Measured at the trusted boundary**: the serialized stage prompt (bytes),
  tool-output bytes and read counts (`tool_execution_end` events — the same
  events that already feed loop detection), assistant conversation growth,
  plus compaction/retry facts. Content is counted, **never stored**.
- **Reconciled, not assumed**: every record carries the provider-reported
  input/cached/output for that request, the char-estimate (`char-estimate/v1`,
  4 chars/token — declared estimate, version recorded per record) and the
  EXPLICIT error term. Pi-internal system prompt and tool-schema serialization
  are not visible at this boundary (`--no-session`, no gateway hook): those
  bytes land in `unclassified_input_tokens`, recorded separately — never
  silently folded into an estimate.
- **Unique vs retransmitted**: `unique_content_tokens` vs
  `retransmitted_tokens` split the estimate, so repeated transmission of the
  same context (--no-session replays everything each request) is a measured
  number, not an assumption. Cached reads pass through untouched.
- **Ledger**: `<state>/attribution.jsonl`, deduped by the same EventKeys as
  `usage.jsonl`; failed/cancelled sessions recorded with explicit unknown
  usage (never zero); recording never destabilizes a stage.
- **Report**: `pi-autopilot context-audit -attribution` prints per-role AND
  per-project hotspot rankings (estimated input, unclassified residual,
  retransmission, cached reads, estimation error, unknown-usage counts).

Acceptance mapping: synthetic requests with known repeated content pin the
source totals and explicit estimation error (`TestAttributionSyntheticRequestSources`);
unique vs retransmitted and cached vs uncached are distinguished
(`TestAttributionReportRanking`); missing usage is counted as unknown, never
reported as zero (`TestAttributionUnknownUsageNeverZero`).
