# Implementation — Issue #53: feat: implement SearXNG JSON search provider

STATUS: COMPLETE

## Scope

Issue #53 closes the acceptance criteria of the SearXNG JSON search provider
(shipped by the native web research roadmap #49/#50/#51/#52): the provider
code was already in place and green, but the AC enumerates **test** coverage
for six mock-server scenarios (success, empty results, malformed JSON,
401/403, 429 and cancellation) plus **docs** explaining how to enable the
JSON API. Per the plan, this change is tests + docs only — no provider
code, no `go.mod`, no embedded JS entry, no merge/CI code.

1. **Mock-server tests** — four new `TestSearXNGProvider` subtests
   (`empty-results`, `malformed-json`, `unauthorized-401`, `context-canceled`)
   plus one router-level assertion that an empty successful response ends
   the provider chain (no error, no results, no failures, no later provider
   consulted). Cancellation is channel-deterministic
   (`<-r.Context().Done()` handler, no wall-clock), mirroring
   `TestSecureFetcherCancellation`.
2. **Docs** — `config.example.yaml` documents enabling the JSON API on the
   SearXNG instance (`json` in the instance's `formats` list), the
   fail-closed `search-unavailable` behavior for HTML-only instances, and
   the operator-declared backend asymmetry + `api_key` recommendation;
   `README.md` gains a "JSON backend contract" bullet with the same three
   facts; `docs/security-runbook.md` gains a `SEARXNG_API_KEY` rotation
   subsection (rotate → `service restart` → `doctor` prints the key *source*
   only) and a web-research invariants subsection (Bearer-header-only
   credential, 4 MiB cap, classified search failures, the documented
   backend-vs-fetch SSRF-gate asymmetry).

## Files changed

| File | Change |
|---|---|
| `internal/autopilot/webresearch_test.go` | `TestSearXNGProvider` gains four subtests: `empty-results` (200 + `application/json` + `{"results":[]}` → `err == nil`, zero hits), `malformed-json` (JSON content-type body that fails `json.Unmarshal` → `search-unavailable`, bounded message, sentinel body content never echoed), `unauthorized-401` (401 → `search-auth`, complementing the existing 403 case), `context-canceled` (channel-synced mid-flight cancellation against a `<-r.Context().Done()` handler → `search-timeout`, deterministic, no sleeps). `TestResearchRouter` gains the empty-success-ends-the-chain assertion (no error, empty `Results`, empty `Failures`, later provider never called). |
| `config.example.yaml` | `web_research` comment block: the instance must serve the JSON API (`json` in settings.yml `formats`; `GET <backend_url>/search?format=json` → `application/json`), HTML-only fails closed as `search-unavailable` (HTML never executed), backend_url is operator-declared and outside the fetch-path SSRF gate, and non-LAN instances need `search.api_key` (query leakage). |
| `README.md` | "Native web research" gains a **JSON backend contract** bullet stating the same three facts (JSON must be served at the configured endpoint; non-JSON fails `search-unavailable`, HTML never executed; operator-declared backend asymmetry + `api_key` for reachable-beyond-LAN instances). |
| `docs/security-runbook.md` | §2 gains **SearXNG web research key (`SEARXNG_API_KEY`)** rotation (rotate → update env ref → `service restart` → `doctor` prints source only, never the value) and **Web research invariants (issue #53)** (Bearer-header-only credential stripped on cross-host redirect; 4 MiB JSON-only cap; `search-timeout`/`search-auth`/`search-unavailable` classification; deliberate backend-vs-fetch SSRF-gate asymmetry documented explicitly). |
| `implementation.md` | This report (replaces the issue #52 report, per repository convention: one current implementation report per file). |

**No changes to** `searxng.go`, `webfetch.go`, `webextract.go`,
`webrouting.go`, `webresearch.go`, `webresearchconfig.go`,
`webresearchstage.go`, `webresearchext.go`, `embedded/webresearch.js`,
`go.mod`/`go.sum` (no new dependency), or any merge/CI code — the
AC-2 "invariants intact" constraint. The malformed-JSON path
(`searxng.go`: `json.Unmarshal` → `search-unavailable`) and cancellation
classification (`classifySearchError`: `context.Canceled` →
`search-timeout`) were already implemented; only their tests were missing.

## Acceptance criteria

- **AC-1 Mock server tests cover success, empty results, malformed JSON,
  401/403, 429 and cancellation; docs explain enabling JSON.**
  *Tests: `TestSearXNGProvider/success-parse` (existing), `empty-results`
  (new), `malformed-json` (new), `auth-rejected` (403, existing),
  `unauthorized-401` (new), `rate-limited` (429, existing),
  `context-canceled` (new), plus `TestResearchRouter`
  empty-success-ends-the-chain (new). Docs: `config.example.yaml`,
  `README.md`, `docs/security-runbook.md`.*
- **AC-2 Existing security and merge invariants remain intact.** No
  non-test, non-doc file touched; byte-identity
  (`TestWebResearchDisabledByDefault`), credential-safety
  (`TestWebResearchCredentialSafety`), sidecar log hygiene
  (`TestWebResearchSidecar`), envelope (`TestSecureFetcherEnvelope`),
  credential-strip (`TestSecureFetcherCredentialStrip`) suites all pass
  unchanged; `go.mod`/`go.sum` and the embedded JS entry are untouched.
- **AC-3 Add focused tests and update relevant documentation.** Focused
  tests above; docs updated as listed; this report replaces the prior one.

## Verification

Local, from the repository root (Go 1.27.4, darwin/arm64):

| Command | Result |
|---|---|
| `go vet ./...` | PASS |
| `go test ./...` | PASS |
| `go build ./...` | PASS |
| `go test -race ./...` | PASS |
| `go test -race ./test/endtoend/ -count=1` | PASS |
| `make build` | PASS |
| `make test` | PASS |

All seven handoff commands exist in this repository (Makefile `build`/`test`
targets) and were all run; none skipped. Baseline (pre-edit) `go vet`,
`go test`, `go build`, `go test -race ./...` and
`go test -race ./test/endtoend/ -count=1` were green before any edit — no
`REPLAN_REQUIRED` condition was triggered.

Key focused runs: `go test ./internal/autopilot/ -run 'TestSearXNGProvider|TestResearchRouter' -count=1` — PASS (13 provider subtests + router incl. empty-success chain).

## Notes / deviations

- **No plan deviations.** The plan's caveat ("in `Search` the
  Content-Type check happens after the status switch") was verified against
  `searxng.go`: a 200 + `application/json` + unparseable body exercises the
  `json.Unmarshal` branch exactly; no reordering needed, no code change.
- **Cancellation class**: the search path maps *both* deadline and
  cancellation to `search-timeout` (`classifySearchError`,
  `errors.Is(err, context.Canceled)`) — this predates #53 and is the
  behavior the new `context-canceled` subtest pins; the fetch path keeps its
  distinct `fetch-canceled` class from #52.
- **`implementation.md` replacement**: the prior report (issue #52) remains
  in git history; the repository convention is one current report per file.
