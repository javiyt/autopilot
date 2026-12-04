# Implementation — Issue #54: feat: implement deterministic web provider routing and fallback

STATUS: COMPLETE

## Scope

Issue #54 completes the deterministic routing contract of the native web
research stack (roadmap #49): ordered provider routing, the overall
per-request deadline and per-provider timeouts, per-task budgets and
failure classification already existed (phase 1/2 of the roadmap). This
change implements the missing pieces the plan identifies:

1. **Explicit fallback policy** — new `web_research.fallback` config
   (`[]string`, validated enum). The provider chain proceeds to the next
   provider ONLY for the failure classes the operator listed; the default
   (absent/empty) is **fail-closed** — any search failure stops the chain.
   Only `search-timeout` and `search-unavailable` are valid entries;
   `search-auth` and `search-canceled` are refused by name at config load
   (the chain always stops on them), and any unknown value rejects the
   whole config (no silent no-op policy).
2. **Distinct cancellation class** — `search-canceled` (new
   `ResearchFailureClass`), split out of `search-timeout` in
   `classifySearchError` (`errors.Is(err, context.Canceled)`). It is
   terminal at the router: the chain aborts regardless of the configured
   policy — a canceled context makes any further attempt fail immediately,
   so falling through is pure waste and is mechanically impossible to
   configure around.
3. **Provider auth vs target access denial** — `search-auth` (401/403 on
   the *backend credential*) is terminal at the router even if a policy map
   somehow contains it (config validation already refuses it); target
   denials (fetch 4xx → `fetch-status`; search-backend 4xx →
   `search-unavailable`) are not on the default policy, so they do not
   trigger fallback by default.
4. **Attempt metadata** — `ResearchReport` gains two additive `omitempty`
   fields: `provider` (winning search provider) and `attempts`
   (`[]ResearchAttempt{provider, class, at}` — provider name, classified
   enum or `"ok"`, RFC3339 UTC timestamp; bounded, content-free, chain
   order). Pre-#54 payloads round-trip to zero values (wire-compatible,
   mirrors the #52 additive-field convention). The sidecar failure log line
   gains `failures=%d attempts=%d` counts (no content).
5. **Router defense in depth** — the success path now drops empty-URL hits
   as well as clamping to `max_results` (the SearXNG provider already
   drops them; the router re-checks the winning provider's hits).

Behavior delta for existing operators is nil in phase 1: exactly one
provider is registered, so "stop at the first failure" is observationally
identical to today's single-provider behavior. The delta only becomes
real once a second provider exists (phase 2, #64/#65) — and then it is
gated by this explicit policy.

## Files changed

| File | Change |
|---|---|
| `internal/autopilot/webresearch.go` | New terminal class `FailureSearchCanceled` (`"search-canceled"`). New `ResearchAttempt{provider, class, at}` struct. `ResearchReport` gains additive `omitempty` fields `Provider` and `Attempts`. Helper `researchAttemptTime()` (RFC3339 UTC) and `researchAttemptOK` (`"ok"`). |
| `internal/autopilot/searxng.go` | `classifySearchError` splits the combined branch: `context.Canceled` → `search-canceled` ("searxng request canceled"); `context.DeadlineExceeded` / timeout-substring → `search-timeout` (unchanged). Header comment updated. Everything else (4 MiB cap, JSON-only, 401/403 → `search-auth`, 429/other → `search-unavailable`) untouched. |
| `internal/autopilot/webresearchconfig.go` | `WebResearch` gains `Fallback []string \`yaml:"fallback"\``. `validateWebResearch` validates the enum: `search-timeout`/`search-unavailable` accepted; `search-auth`/`search-canceled` rejected with an error naming the value; unknown values rejected (whole config fails to load). `applyWebResearchDefaults` unchanged (empty stays empty). |
| `internal/autopilot/webrouting.go` | `ResearchRouter` gains `fallback map[ResearchFailureClass]struct{}` (built once in `NewResearchRouter` from the validated config; empty = fail-closed). `Search` decision step after a provider error: record failure + attempt, then stop on `search-canceled`/`search-auth` (terminal, regardless of policy), else proceed only if the policy allows the class. Success path sets `report.Provider` and records one `"ok"` attempt; also drops empty-URL hits before clamping (defense in depth). |
| `internal/autopilot/webresearchstage.go` | Sidecar failure log line gains `failures=%d attempts=%d` counts (url/status/size/class-only hygiene preserved — counts only, never content). |
| `internal/autopilot/webresearch_test.go` | `TestResearchRouter` restructured into subtests and extended (see AC-1). `TestSearXNGProvider/context-canceled` now pins `search-canceled` (was `search-timeout`). `TestWebResearchRolePolicy` gains the four `fallback` validation cases (error message names the value) plus a fail-closed assertion on a router built from a fallback-less loaded config. `TestWebResearchSidecar/search-ok` decodes the new `provider`/`attempts` fields and asserts the attempt shape. |
| `config.example.yaml` | `web_research` comment block gains the routing & fallback bullet and the `fallback: []` example line (default fail-closed, the two opt-in classes, `search-auth`/`search-canceled` refused, phase-2 external providers bound by the same policy); the failure-class list gains `search-canceled`. |
| `README.md` | "Native web research" gains the `fallback` yaml line and a **Fallback policy** bullet (deterministic order, fail-closed default, opt-in classes, auth/cancel never fall through, budget caps regardless, attempt metadata, external fallback opt-in until phase 2); the failure-class list gains `search-canceled`. |
| `docs/security-runbook.md` | Web-research invariants: the classification line now names `search-canceled` as a distinct terminal class; new **"Routing & fallback (issue #54)"** subsection (config-validated policy, auth never retried blindly, cancellation propagates, target denial not a default fallback trigger, attempt metadata bounded/content-free). |
| `implementation.md` | This report (replaces the issue #53 report, per repository convention: one current implementation report per file). |

**No changes to** `webfetch.go`, `webextract.go`,
`embedded/webresearch.js` + its hash-pinned manifest machinery
(`webresearchext.go`), `websearch*`, merge/CI/`github.go`/`workflow.go`,
`go.mod`/`go.sum` (no new dependency), or any sidecar auth/bearer/env
logic — the AC-2 "invariants intact" constraint.

## Acceptance criteria

- **AC-1 Tests prove fallback on configured errors, no fallback after
  cancellation or target access denial, no invented results, bounded
  execution and deterministic ordering.**
  *Tests:* `TestResearchRouter/fallback-policy/{search-unavailable,search-timeout}`
  (default fail-closed: second provider never called, single failure;
  configured: second provider called exactly once, results + `provider`
  from the winner, 2 attempts in order); `auth-no-fallback` (hostile policy
  map containing `search-auth` still stops the chain — code-level
  invariant); `canceled-no-fallback` (`search-canceled` terminal even with
  both other classes configured); `backend-404-no-fallback` (real SearXNG
  provider against a 404 httptest backend → `search-unavailable`, second
  fake never called under the default policy); `fetch-404-single-failure`
  (fetch 404 → exactly one `fetch-status` failure, backend saw exactly one
  request — fetch never loops/retries); `no-merge-across-providers`
  (fallback enabled: results are exactly the winner's dropped/clamped
  hits — never merged across providers); `fallback-bounded-by-budget`
  (fallback enabled, budget 1, 3 failing providers → exactly 1 call,
  later providers recorded `budget-exhausted`); `deterministic-order`
  (`ProviderOrder()` and the `attempts` array mirror the chain order even
  when every provider fails); `budget` (kept: budget 2 → exactly 2 calls,
  third recorded `budget-exhausted`, now on the failing class's policy
  since the default fail-closed stops at the first failure); `clamp`
  (kept + winner named + one `"ok"` attempt);
  `empty-success-ends-chain` (kept + `provider`/`attempts` asserted);
  `attempts-wire-round-trip` (new payload carries `provider`/`attempts`;
  attempt entries carry ONLY `provider`/`class`/`at`; pre-#54 payload
  round-trips to zero values).
  `TestSearXNGProvider/context-canceled` now pins `search-canceled`
  (channel-synced mid-flight cancellation, deterministic).
- **AC-2 Existing security and merge invariants remain intact.** No
  non-doc file touched outside the web-research routing stack;
  `TestWebResearchDisabledByDefault` (byte-identity),
  `TestWebResearchCredentialSafety`, `TestWebResearchSidecar` (log
  hygiene sentinels, now with the counts on the failure line),
  `TestSecureFetcherEnvelope`, `TestWebResearchIntegrity`,
  `TestResearchStandalone` all pass; `go.mod`/`go.sum` and the embedded JS
  entry are untouched; the `ResearchReport` change is additive-`omitempty`
  only, so the JS entry (round-trips the JSON opaquely) and older
  consumers are unaffected.
- **AC-3 Add focused tests and update relevant documentation.** Focused
  tests above; `config.example.yaml`, `README.md`,
  `docs/security-runbook.md` updated as listed; this report replaces the
  prior one.

## Verification

Local, from the repository root (Go 1.27.4, darwin/arm64):

| Command | Result |
|---|---|
| `go vet ./...` | PASS |
| `go test ./...` | PASS |
| `go build ./...` | PASS |
| `go test -race ./...` | PASS |
| `go test -race ./test/endtoend/ -count=1` | PASS |
| `go test ./internal/autopilot/ -run 'TestResearchRouter\|TestSearXNGProvider\|TestWebResearchRolePolicy\|TestResearchStandalone\|TestWebResearchSidecar\|TestWebResearchDisabledByDefault\|TestWebResearchCredentialSafety' -count=1` | PASS |
| `CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.Version=dev -X main.Commit=$(git rev-parse HEAD 2>/dev/null \|\| echo unknown)" -o bin/pi-autopilot ./cmd/pi-autopilot` | PASS |

All handoff commands exist as Go-native entrypoints in this repository and
were all run; none skipped. (The plan's final smoke-build line is included
above; the plan's "Parsed local verification commands" list omits it, the
`.github/workflows/test.yml` hard gates are the first five lines and all
pass.) No `REPLAN_REQUIRED` condition was triggered: no untouched
invariant suite failed, no second search provider shipped in this PR, and
no go.mod/toolchain drift occurred.

## Notes / deviations

- **Existing `budget` subtest needed a policy**: under the new
  fail-closed default the chain stops at the first failure, so the
  pre-existing "budget 2 → exactly 2 calls" assertion is only reachable
  with the failing class on the fallback policy. The subtest now seeds
  `fallback: [search-unavailable]` — the budget assertions themselves are
  unchanged (this is exactly plan item 5's "fallback can never exceed the
  budget").
- **Router drops empty-URL hits** (plan item 4, "still clamped/dropped by
  the router"): implemented as defense in depth in `Search`'s success
  path, mirroring the existing `max_results` clamp; phase-1 behavior is
  unchanged (the SearXNG provider already drops them).
- **`search-canceled` is new wire-visible class**: additive and
  non-breaking — the sidecar always returns the bounded report, the JS
  entry treats `failures` as data, and older consumers tolerate unknown
  classes. Pre-#54 payloads round-trip to zero values (pinned).
- **`implementation.md` replacement**: the prior report (issue #53)
  remains in git history; the repository convention is one current report
  per file.
