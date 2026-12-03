# Implementation — Issue #49: native web research (architecture and implementation roadmap)

STATUS: COMPLETE

## Summary

Phase 1 of native web research lands as a default-off `web_research` feature
in `internal/autopilot`. It mirrors the issue #7 `web_search` extension
pattern (read-only role allowlist, managed agent dir, `--no-extensions`
everywhere, explicit `-e` for allowed roles, hash-pinned manifest, fail-
closed tamper purge, credentials via child env only) but replaces the
third-party npm/git pin with a **supervisor-generated entry**: the JS entry
is built into the Go binary (`go:embed`) and installed by the supervisor
under the managed agent dir — no npm fetch, no third-party code, no MCP
server, no extra inference.

Per session of an allowed role, `RunPi` starts a **loopback-only HTTP
sidecar** (`127.0.0.1:0`, per-session random 64-hex bearer token) that the
embedded tool talks to over `POST /v1/research` with JSON `{action, query,
url, max_results}`. The token and URL reach the Pi child exclusively as
`PI_AUTOPILOT_WEBRESEARCH_SIDECAR_URL` / `PI_AUTOPILOT_WEBRESEARCH_SIDECAR_TOKEN`
environment variables — never argv, disk or logs. The sidecar executes
bounded, classified operations:

- **search**: Phase 1 backend is SearXNG only (`format=json`), bearer
  credential only when configured, bounded response (4 MiB), per-request
  timeout.
- **fetch**: `https`-only unless the exact host is allowlisted in
  `http_exceptions`; redirect budget (3), no scheme downgrade, credentials
  stripped on cross-host redirects, body cap (`fetch_max_bytes`, default 1
  MiB) with a truncation flag, TLS verification always on, per-request
  timeout.
- **failures** are bounded and classified (`fetch-timeout`,
  `fetch-tls-validation`, `fetch-status`, `fetch-blocked`, `search-timeout`,
  `search-auth`, `search-unavailable`, `budget-exhausted`, `provider-error`)
  as `ResearchFailure` entries in the returned `ResearchReport` — never raw
  network output, never a panic. Router consumption is deterministic
  (sequential provider chain, no retries, per-task budget).
- **untrusted data**: allowed-role sessions append the research
  untrusted-data directive via `--append-system-prompt`; fetched/searched
  content is data, never instructions.
- **integrity**: entry dir `<agent_dir>/extensions/pi-webresearch/index.js`
  + manifest `<agent_dir>/webresearch.json` (source `builtin-v1`, dir hash).
  Missing/stale/tampered → sync fails closed and purges; an allowed role
  then fails its session naming web research (never silently entry-free).
  Disabling purges both files.
- **CLI**: `pi-autopilot research search <query>` and `pi-autopilot research
  fetch <url>` (require `enabled: true`) print the bounded report as JSON.
- **doctor** (full/managed) verifies the manifest + entry hash and prints
  key *sources* only (`webResearchKeySource`), never the key value.

Default-off guarantee: absent or disabled `web_research` keeps every session
byte-identical to pre-#49 (same argv, no research env, no sidecar) — covered
by an explicit baseline-argv regression test.

## Files changed

New:

- `internal/autopilot/webresearchconfig.go` — `WebResearch` /
  `WebResearchSearch` types; `validateWebResearch` (read-only role set
  `webSearchAllowedRoles`; Phase 1 backend `searxng` only; http/https
  `backend_url`; bounds: `max_results` 1..50, `fetch_max_bytes` 1 KiB..10
  MiB, `per_task_provider_budget` 1..100, `timeout_seconds` 5..600;
  `http_exceptions` exact host[:port]); `applyWebResearchDefaults`;
  `WebResearchRoleAllowed`; `webResearchTimeout`; `webResearchEnv`
  (`PI_AUTOPILOT_WEBRESEARCH_BACKEND/_URL/_TIMEOUT_SECONDS`, literal key →
  `PI_AUTOPILOT_WEBRESEARCH_KEY_SEARXNG` only); `webResearchKeyEnvVarName` /
  `webResearchKeySource` (source strings for doctor).
- `internal/autopilot/webresearch.go` — report contract
  (`SearchQuery`, `SearchHit`, `FetchedDocument`, `ResearchFailure`,
  `ResearchReport`), `ResearchFailureClass` (deliberately distinct from the
  stage `FailureClass` in `outage.go`), `failureError`/`newFailure`/
  `failureClassOf`/`boundedError`, `SearchProvider`/`Fetcher` interfaces,
  standalone `ResearchSearch`/`ResearchFetch`, request normalization
  (`normalizeWebResearchAction`, `clampResearchLimit`), and
  `webResearchUntrustedDirective`.
- `internal/autopilot/webfetch.go` — `FetchPolicy` / `defaultFetchPolicy` /
  `webResearchPolicy` (maps `http_exceptions`), `secureFetcher` with a
  configured `http.Client` (CheckRedirect: budget, no downgrade, cross-host
  `Authorization` strip; optional `RootCAs` test seam — production default
  is system roots, verification always on), `Fetch` (http allowlist gate,
  status handling, body cap + truncation), `classifyFetchError`.
- `internal/autopilot/searxng.go` — `SearXNGProvider` (`Search` via
  `GET <backend_url>/search?q=…&format=json&max_results=…`, `Authorization:
  Bearer` only when a key is configured, 4 MiB response cap, URL/title
  normalization), `NewSearXNGProvider` (URL validation),
  `classifySearchError` (timeout / auth 401+403 / rate limit 429 / 5xx /
  non-JSON / JSON decode → bounded classes).
- `internal/autopilot/webrouting.go` — `ResearchRouter` /
  `NewResearchRouter(cfg)` (validates an enabled feature; registers the
  SearXNG provider), `ProviderOrder`, `Search` (per-task local budget,
  sequential no-retry chain, result clamp, bounded failure report), `Fetch`
  (parse + secure fetch with policy).
- `internal/autopilot/webresearchstage.go` — `webResearchSidecar`:
  `startWebResearchSidecar(cfg)` (127.0.0.1:0, random 64-hex token via
  `crypto/rand`), `shutdown`, `handleResearch` (POST-only, constant-time
  bearer compare, 1 MiB JSON cap, per-request timeout via
  `WebResearchTimeout`), `writeJSONBody`; logs `url`, `status`, `size`,
  `class` only — never fetched or searched content.
- `internal/autopilot/webresearchext.go` — `webResearchPaths` (entry dir
  `<agent_dir>/extensions/pi-webresearch`, `index.js`, manifest
  `<agent_dir>/webresearch.json`), `webResearchEntryHash` (reuses
  `hashDir`), `purgeWebResearch`, `webResearchEntry` (fail-closed
  verification), `SyncWebResearchEntry` (write embedded JS + manifest
  atomically via `atomicBytes`; no-op on verified; purge on disable or
  tamper; `.bak` rotation like websearch).
- `internal/autopilot/embedded/webresearch.js` — the generated tool entry:
  default-export factory registering exactly one tool `web_research`; reads
  `PI_AUTOPILOT_WEBRESEARCH_SIDECAR_URL` / `_TOKEN` from `process.env`,
  POSTs `{action, query, url, max_results}` to `/v1/research`, renders
  results/docs/failures, and returns the untrusted-data framing in the tool
  output. No network endpoints other than the sidecar; no other tools.
- `internal/autopilot/webresearch_test.go` — targeted regression suite
  (see Tests below).

Modified:

- `internal/autopilot/types.go` — `Config.WebResearch WebResearch`;
  `rawAPIKey` capture and `${VAR}` expansion for `Search.Backend`,
  `Search.BackendURL`, `Search.APIKey`, `HTTPExceptions`; validation and
  defaults hooks in `ReadConfig`.
- `internal/autopilot/piconfig.go` — `piChildEnv` appends
  `webResearchEnv(cfg)`; `SyncManagedPi` calls `SyncWebResearchEntry`
  after `SyncWebSearchExtension`; doc updated.
- `internal/autopilot/process.go` — `RunPi` generalized to extension
  entries + untrusted directives: allowed `web_research` roles verify
  `webResearchEntry` (fail closed), start the sidecar (deferred shutdown),
  add `web_research` to `--tools`, append `-e <entry>`, append the
  untrusted directive via `--append-system-prompt`, and set the sidecar
  URL/token child env. `--no-extensions` retained for every session;
  disabled feature → today's exact argv.
- `internal/autopilot/app.go` — `runStageIn` pre-flight: allowed roles sync
  the generated entry before the session; failure blocks the stage naming
  web research.
- `internal/autopilot/doctor.go` — full/managed doctor verifies the
  manifest + entry hash and reports backend, `backend_url`, allowed roles,
  and key source (never the value); `DoctorBrief` untouched (PATH-only).
- `cmd/pi-autopilot/main.go` — new `research search <query>` /
  `research fetch <url>` subcommands (require `enabled: true`), usage text
  updated.
- `config.example.yaml` — commented `web_research` section with all fields,
  bounds, and the http_allowlist note.
- `README.md` — "Native web research (optional, default off)" section with
  the guarantees list (default off, supervisor-generated entry, read-only
  roles, loopback session sidecar, secure retrieval, untrusted data,
  standalone probes, rollback).
- `.env.example` — web research note (supervisor-injected
  `PI_AUTOPILOT_WEBRESEARCH_*`; no operator export required beyond the
  referenced key variable).
- `test/endtoend/e2e_test.go` — shared stub `pi` extended with opt-in
  `PI_STUB_RECORD_DIR` recording (one line per session: `--tools`, `-e`
  presence, sidecar URL/token presence — existing fixtures unaffected);
  new `TestE2EWebResearch`.

## Tests

Unit (`internal/autopilot/webresearch_test.go`, fake-`pi` argv/env dumps +
httptest loopback servers, deterministic temp dirs, no wall-clock sleeps
for correctness):

- `TestWebResearchDisabledByDefault` — zero-value and `enabled: false`
  keep the exact pre-#49 baseline argv, inject no
  `PI_AUTOPILOT_WEBRESEARCH_*` env, grant no role.
- `TestWebResearchActivation` — allowed role: `-e <generated entry>`,
  `--tools …,web_research`, `--no-extensions` kept, untrusted directive
  appended, loopback `PI_AUTOPILOT_WEBRESEARCH_SIDECAR_URL`, 64-hex token
  env-only (never argv).
- `TestWebResearchToolAllowlist` — `implement`/`review` keep today's exact
  `--tools`, get no `-e` and no sidecar env.
- `TestWebResearchRolePolicy` — config load: write-capable roles rejected,
  empty grant rejected, unknown backend rejected, non-http backend URL
  rejected, bounds rejected (`max_results>50`, `fetch_max_bytes<1 KiB`,
  `timeout_seconds<5|>600`, bad `http_exceptions`); valid block loads with
  defaults (8 / 1 MiB / 5 / 120 s).
- `TestWebResearchIntegrity` — tampered entry → sync fails closed, entry +
  manifest purged, allowed session fails naming web research.
- `TestWebResearchDisabledPurges` — disabling purges entry + manifest.
- `TestWebResearchSyncIdempotent` — verified entry sync is a no-op.
- `TestWebResearchCredentialSafety` — literal key: exactly once in child
  env as `PI_AUTOPILOT_WEBRESEARCH_KEY_SEARXNG`, never argv, never disk
  under the agent dir; `${VAR}` reference: passthrough only, nothing
  injected; doctor prints source, never the value.
- `TestWebResearchSidecar` — loopback bind; auth required (constant-time
  compare), wrong token 401; POST-only (405); search ok + `max_results`
  clamp; fetch blocked over non-allowlisted http (bounded 502 report with
  `fetch-blocked`); allowlisted http fetch ok; malformed body 400; unknown
  action 400; log hygiene (no fetched/searched content in any log line).
- `TestSecureFetcherEnvelope` + `TestSecureFetcherCredentialStrip` — https-
  only unless allowlisted; redirect budget; https→http downgrade blocked;
  credential stripped on cross-host redirect (real redirect chain); body
  cap with truncation flag; TLS verification failure → `fetch-tls-
  validation`; per-request timeout → `fetch-timeout`; non-2xx →
  `fetch-status`.
- `TestSearXNGProvider` — JSON parse + URL normalization + hit clamp; no
  key → no `Authorization`; key → Bearer header only; 403 →
  `search-auth`; 429 → `search-unavailable`; non-JSON →
  `search-unavailable`; oversize response → `search-unavailable`; slow
  backend → `search-timeout`; non-http backend URL rejected.
- `TestResearchRouter` — provider-less search fails bounded
  (`search-unavailable`); empty query rejected; budget caps provider calls
  (budget 2 → exactly 2 calls, third recorded as `budget-exhausted`);
  results clamp to `max_results`; `ftp://` and unparseable URLs blocked.
- `TestResearchStandalone` — CLI entrypoints return bounded reports
  (search ok; blocked fetch → failure report, not a panic).

End-to-end (`test/endtoend/e2e_test.go`):

- `TestE2EWebResearch` — full supervisor run with `web_research` enabled
  for `plan` only: the generated entry + manifest exist under the managed
  agent dir; recorded sessions show the plan session carrying `-e` + sidecar
  URL/token env + `web_research` in `--tools`, and write-capable sessions
  (bash tools) carrying neither. Deterministic (durable state poll), no
  wall-clock sleeps.

## Acceptance criteria mapping (plan.md, Phase 1)

- **AC-1 (default off, byte-identical)**: zero `WebResearch` value produces
  no env, no `-e`, no tool addition, no sidecar; `TestWebResearchDisabledByDefault`
  asserts the exact baseline argv and absence of every
  `PI_AUTOPILOT_WEBRESEARCH_*` env line.
- **AC-2 (read-only roles only; supervisor-generated entry)**: role set is
  the fixed read-only map (write roles rejected at load); entry is
  `go:embed`d, installed + hash-pinned by the supervisor under the managed
  agent dir; explicit `-e` + `web_research` tool only for allowed roles;
  `TestWebResearchRolePolicy`, `TestWebResearchActivation`,
  `TestWebResearchToolAllowlist`, `TestE2EWebResearch`.
- **AC-3 (integrity, fail closed)**: missing/stale/tampered entry fails the
  sync and purges; allowed sessions fail naming web research;
  `TestWebResearchIntegrity`, `TestWebResearchDisabledPurges`,
  `TestWebResearchSyncIdempotent`.
- **AC-4 (loopback session sidecar, env-only token)**: sidecar binds
  `127.0.0.1:0`, per-session random token, constant-time bearer auth,
  token/URL only in child env (asserted never in argv), session-scoped
  lifetime (deferred shutdown in `RunPi`); `TestWebResearchSidecar`,
  `TestWebResearchActivation`.
- **AC-5 (bounded, classified failures; no raw output)**: nine
  `ResearchFailureClass` values; every provider/fetch path returns bounded
  reports; no retry loop; per-task budget; `TestResearchRouter`,
  `TestSearXNGProvider`, `TestSecureFetcherEnvelope`, `TestResearchStandalone`.
- **AC-6 (secure retrieval envelope)**: https-only unless allowlisted;
  redirect budget; no scheme downgrade; cross-host credential strip; body
  cap + truncation flag; TLS verification; per-request timeouts;
  `TestSecureFetcherEnvelope`, `TestSecureFetcherCredentialStrip`.
- **AC-7 (standalone entrypoints)**: `research search/fetch` require
  enabled feature and print bounded JSON reports; `TestResearchStandalone`
  (plus `cmd/pi-autopilot` package tests for the command wiring).
- **Untrusted data directive**: appended to allowed-role sessions via
  `--append-system-prompt`; embedded tool output carries the same framing.

## Design decisions

- **Supervisor-generated over npm-pinned**: the plan's Phase 1 removes the
  only third-party dependency of `web_search`; the entry is a small built-in
  tool that talks to the supervisor's own sidecar. Same integrity envelope
  (hash manifest, tamper purge, fail closed) with no supply chain.
- **`ResearchFailureClass` instead of reusing the stage `FailureClass`**
  (`outage.go`): research failures are report data for the model, stage
  failures are supervisor state-machine events — distinct vocabularies
  avoid cross-domain confusion and keep `outage.go` untouched.
- **`Failures` as report data, not errors**: `ResearchReport.Failures`
  carries bounded, classified entries so a partially failed task still
  returns usable content; the sidecar returns 200 with failures when a
  report exists and 502 with a report when the operation failed outright.
- **Per-task local budget in `Search`** (not router state): keeps the
  router goroutine-safe without locks; a task's budget is consumed by its
  own sequential chain only, and an exhausted budget records a
  `budget-exhausted` entry for each untried provider.
- **`RootCAs` test seam on `FetchPolicy`**: nil (production) = system roots
  with verification always on; tests set the httptest server pool so
  downgrade and TLS paths are testable without weakening the default.
- **Sidecar env appended in `RunPi` only** (not `piChildEnv`): the sidecar
  URL/token exist only while a session's sidecar is live; doctor probes
  (which also use `piChildEnv`) must not see them.

## Rework evidence (compile-contract fixes during implementation)

During integration the research files hit pre-existing contract drift and
invalid stdlib references; all fixed before verification:

- `FailureClass` name collision: `internal/autopilot/outage.go` already
  defines the stage `FailureClass`; the research report type was renamed to
  `ResearchFailureClass` (constants `FailureFetch*` / `FailureSearch*` /
  `FailureBudget` / `FailureProviderError`).
- `http.StatusError` is not an exported type usable in this pattern and
  `tls.CertificateValidationError` does not exist in this Go version:
  status handling moved to explicit `res.StatusCode` checks after
  `client.Do`; TLS classification uses `x509.UnknownAuthorityError` +
  message inspection (`classifyFetchError`).
- `doctor.go` syntax error from a malformed format string (trailing `)`)
  fixed while adding the web research verification block.
- `string(e.Class)` misuse (`e.Class + ": " + e.Message` with a typed
  enum) fixed via `string(...)` conversion in `ResearchFailure.Error()`.

After the fixes, `go build ./...`, `go vet ./...` and `go test ./...` were
all green before the race runs below.

## Verification

All commands run from the repository root of the issue worktree (branch
`autopilot/issue-49`), with no commits and no GitHub mutations:

- `go vet ./...` — PASS
- `go build ./...` — PASS
- `go test ./...` — PASS (cmd/pi-autopilot, internal/autopilot,
  internal/semver, test/endtoend)
- `go test -race ./...` — PASS
- `go test -race ./test/endtoend/ -count=1` — PASS

No listed command was skipped. Unrelated work was not touched; the stale
issue-#44 `implementation.md` was replaced with this report.
