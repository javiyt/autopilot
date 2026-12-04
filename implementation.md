# Implementation — Issue #55: feat: add native web search and fetch CLI commands

STATUS: COMPLETE

## Scope

The native web research stack (roadmap #49) was already shipped by #49/#52/#53/#54:
`ResearchSearch`/`ResearchFetch`, the secure fetcher, the SearXNG provider,
deterministic routing with fallback, and the `research` CLI subcommand in
`cmd/pi-autopilot/main.go`. The only missing piece for issue #55's acceptance
criteria — "CLI tests cover both commands, malformed input, provider failure
and output bounds; works alongside running supervisor on macOS/Linux" — was
**CLI-level tests** for the `research` subcommand plus the documentation
note. The plan (artifacts/55/plan.md) prescribes exactly that: extract the
dispatch into a testable helper (the `runProjectRegistry` convention from
issue #23) without changing CLI behavior, then add the five focused tests in
`cmd/pi-autopilot/main_test.go`.

What this change does:

1. **Pure refactor of the `research` case in `main()`** — the dispatch moves
   into `runResearch(ctx, cfg, args) (*autopilot.ResearchReport, error)` and
   the default-off gate moves into `researchGateError(cfg) error` (pure
   decision, `main()` keeps the `log.Fatal` mapping — the same seam as
   `runMode`/`runProjectRegistry`). Behavior is byte-identical: same gate
   message, same usage→`usage()`+`os.Exit(2)` mapping, same
   `log.Fatal`→exit 1 for provider failures, same
   `json.MarshalIndent(report, "", "  ")` stdout. Verified against the built
   binary (see Verification).
2. **Five focused CLI tests** in `cmd/pi-autopilot/main_test.go`
   (`TestResearchCLISearch`, `TestResearchCLIFetch`,
   `TestResearchCLIMalformed`, `TestResearchCLIProviderFailure`,
   `TestResearchCLIOutputBounds`) — see Acceptance criteria.
3. **Documentation** (AC-3): the README "Standalone probes" bullet now states
   the output is pretty-printed JSON (2-space indent, `jq`-friendly) and the
   failure contract (stderr + non-zero exit; 2 for usage, 1 for
   provider/feature failures).

The research CLI takes no supervisor locks and launches no worker (the issue
scope requirement): it is `ReadConfig` + the research stack, so it works
alongside a running supervisor. `go test ./...` includes the end-to-end
fixtures (stub `pi`/`gh`, loopback remotes), which settle a real supervisor
pipeline deterministically; cross-builds for linux/amd64, linux/arm64 and
darwin/arm64 all pass (macOS/Linux requirement).

## Files changed

| File | Change |
|---|---|
| `cmd/pi-autopilot/main.go` | New unexported `runResearch(ctx, cfg, args) (*autopilot.ResearchReport, error)` — dispatches `search`/`fetch` to `autopilot.ResearchSearch`/`ResearchFetch`, returns a `usage:` error for any other arg shape. New unexported `researchGateError(cfg) error` — the default-off gate decision (nil = proceed). `main()` `case "research":` now: gate → `log.Fatal`; `runResearch` error containing `usage:` → `usage()` + `os.Exit(2)` (the same probe the usage text carries); other errors → `log.Fatal`; success → `json.MarshalIndent(report, "", "  ")` + `Println`. Added `errors` import. |
| `cmd/pi-autopilot/main_test.go` | Added helpers `researchCLIBaseYAML` (minimal valid config, same shape as `webresearch_test.go`'s `baseResearchYAML`), `writeResearchCLICfg` (write + `ReadConfig`) and `researchEnabledBlock` (web_research YAML block builder). Added `TestResearchCLISearch`, `TestResearchCLIFetch`, `TestResearchCLIMalformed` (5 subtests), `TestResearchCLIProviderFailure` (3 subtests), `TestResearchCLIOutputBounds` (4 subtests). |
| `README.md` | "Standalone probes" bullet extended: pretty-printed 2-space-indent JSON output suitable for `jq`; bounded classified error on stderr with non-zero exit (usage → 2, provider/feature → 1). |
| `implementation.md` | This report (replaces the issue #54 report, per repository convention: one current implementation report per file). |

**No changes to** `internal/autopilot/*` (backend untouched —
`ResearchSearch`/`ResearchFetch`/`ResearchRouter`/`webresearchconfig.go`
/etc.), no new dependency, no `go.mod`/`go.sum` drift, no merge/CI
machinery touched — the AC-2 "invariants intact" constraint.

## Acceptance criteria

- **AC-1 CLI tests cover both commands, malformed input, provider failure
  and output bounds; works alongside running supervisor on macOS/Linux.**
  *Tests (all in `cmd/pi-autopilot/main_test.go`, package main):*
  - `TestResearchCLISearch` — `runResearch(ctx, cfg, ["search", "test query"])`
    against a loopback `httptest` SearXNG stand-in returns the bounded
    report: `action=search`, `query` echoed, `provider=searxng`, one hit
    (`url=https://a.example`, `provider=searxng`), exactly one `"ok"`
    attempt (issue #54 metadata); the report marshals to JSON carrying
    `action`/`query`/`provider` — the exact JSON `main()` prints.
  - `TestResearchCLIFetch` — `["fetch", page.URL]` under the security
    envelope (plain http only for the allowlisted loopback host; the
    `http_exceptions` entry is set in memory on the loaded config, same
    convention as `webresearch_test.go`'s sidecar fetch tests) returns one
    document with the bounded body (`text=page-body-12345`, `status=200`,
    exact `bytes`, `truncated=false`), `action=fetch`, `url` echoed.
  - `TestResearchCLIMalformed` — five subtests (`missing-query`,
    `extra-arg`, `unknown-subcommand`, `missing-url`, `no-args`): every
    wrong arg shape returns a non-nil error carrying `usage:` (the probe
    `main()` uses to map to `usage()` + `os.Exit(2)`) and no report.
  - `TestResearchCLIProviderFailure` — `disabled-feature-gate`: a
    `web_research.enabled: false` config fails the pure gate decision with
    the message naming the disabled feature; the same config enabled passes
    the gate (gate tested as a pure decision per the `TestRunModeRouting`
    pattern, not via `log.Fatal`). `search-backend-down`: 500 `httptest`
    backend → non-nil error carrying the `search-unavailable` class and the
    report recording exactly one bounded `search-unavailable` failure.
    `fetch-blocked-unallowlisted`: plain http fetch of a nonexistent
    non-allowlisted host fails `fetch-blocked` before any DNS/connection —
    deterministic without network.
  - `TestResearchCLIOutputBounds` — `json-format`: the report JSON carries
    ONLY the bounded `ResearchReport` fields (`action`, `query`, `url`,
    `provider`, `results`, `docs`, `failures`, `attempts`), `results` is an
    array bounded by `max_results`, output is pretty-printed (2-space
    indent). `bounded-failure-message`: dead backend → recorded failure
    message ≤ 303 bytes (`boundedError` cap: 300 + ellipsis) and the CLI
    error `main()` log.Fatals ≤ 340 chars (class prefix + router one-line
    wrapper; the repo's own bound convention in `TestSearXNGProvider`).
    `fetch-body-cap`: `fetch_max_bytes: 1024` + 2 KiB body →
    `truncated=true`, `bytes=1024`. `results-clamped`: 100-hit backend
    response + `max_results: 5` → exactly 5 results.
  - *Alongside a running supervisor:* the research CLI reads config and
    runs the research stack with no locks, no state mutation, no worker
    launch; the end-to-end fixture suite (deterministic supervisor pipelines
    with stub `pi`/`gh` and loopback remotes, including `TestE2EWebResearch`)
    passes under `-race` in the same run. Cross-builds (linux/amd64,
    linux/arm64 verified as ARM aarch64 ELF, darwin/arm64) all pass.
- **AC-2 Existing security and merge invariants remain intact.** No file
  outside `cmd/pi-autopilot` (plus this report) touched; the full
  `internal/autopilot` suite passes unchanged — `TestWebResearchDisabledByDefault`
  (byte-identity), `TestWebResearchCredentialSafety`, `TestWebResearchSidecar`
  (auth, log hygiene), `TestSecureFetcherEnvelope`, `TestWebResearchIntegrity`,
  `TestResearchStandalone`, merge/CI workflow tests. The `main.go` change is a
  pure refactor: gate message, dispatch, JSON output and exit codes are
  unchanged (smoke-verified below).
- **AC-3 Add focused tests and update relevant documentation.** The five
  focused tests above; README "Standalone probes" bullet updated (output
  format + failure/exit-code contract). `config.example.yaml` already
  documents the standalone probes (no change needed, per plan §10).

## Verification

Local, from the repository root (Go 1.27.4, darwin/arm64):

| Command | Result |
|---|---|
| `go vet ./...` | PASS |
| `go test ./...` | PASS |
| `go build ./...` | PASS |
| `go test -race ./...` | PASS |
| `go test -race ./test/endtoend/ -count=1` | PASS |
| `go test ./cmd/pi-autopilot/ -run 'TestResearchCLI' -count=1` | PASS |
| `make build` | PASS |
| `make test` | PASS |
| `go build -o /tmp/pi-autopilot ./cmd/pi-autopilot` | PASS |
| `GOOS=linux GOARCH=amd64 go build -o /tmp/pi-autopilot-linux-amd64 ./cmd/pi-autopilot` | PASS |
| `GOOS=darwin GOARCH=arm64 go build -o /tmp/pi-autopilot-darwin-arm64 ./cmd/pi-autopilot` | PASS |
| `GOOS=linux GOARCH=arm64 go build -ldflags "-X main.Version=ci" -o /tmp/pi-autopilot-linux-arm64 ./cmd/pi-autopilot` + `file` ARM aarch64 ELF check | PASS |

No listed check was skipped: every command above is a Go-native entrypoint
present in this repository (the `.github/workflows/test.yml` hard gates are
the first five plus the cross-builds, all PASS).

Behavioral smoke of the built binary (pre- vs post-refactor parity):
`research` with `enabled: false` → `web_research is disabled in
config.yaml (set web_research.enabled: true to use research commands)`,
exit 1; `research bogus` with enabled config → usage text, exit 2;
`research search q` against a dead backend → `all web research providers
failed (1 recorded): search-unavailable: searxng unreachable: ...`, exit 1.

## Notes / deviations

- **Gate extracted as `researchGateError`** (plan §4.4): the plan's revised
  `runResearch` kept the gate inline in `main()` and prescribed testing the
  disabled case "as a sub-test of the gate … test the pure decision, not the
  `log.Fatal`". To make that decision testable the one-liner gate became the
  pure `researchGateError(cfg)` helper (`main()` maps its error to the same
  `log.Fatal`); `runResearch` matches the plan's revised sketch exactly
  (returns `(*autopilot.ResearchReport, error)`, `usage:` error for
  malformed input, `main()` does the `json.MarshalIndent` + `Println`).
- **`http_exceptions` set in memory in the fetch tests**: pre-existing,
  out-of-scope discrepancy observed while writing the tests —
  `validateWebResearch` rejects any `http_exceptions` entry containing `:`
  (`strings.ContainsAny(exc, "/:?#@")`, introduced with #49) while its own
  error message, the field doc comment and the README example
  (`http_exceptions: ["127.0.0.1:8080"]`) all say bare host **or host:port**
  is allowed. The tests therefore set the loopback allowlist entry in
  memory on the loaded config, exactly as `webresearch_test.go`'s sidecar
  fetch tests already do (they too never load a `host:port` exception
  through YAML). Not fixed here: the plan prescribes no changes to
  `internal/autopilot/*`, and changing config validation is a schema
  behavior change beyond issue #55's scope. Flagged for a follow-up issue.
- **Bounded-message bound**: asserted at ≤ 340 chars for the CLI error and
  ≤ 303 bytes for the recorded report failure message (plan says "≤ 300
  chars, the `boundedError` cap"; the actual caps are 300 + ellipsis on the
  message plus the `failureError` class prefix and the router's one-line
  wrapper — 340 matches the repo's existing bound assertion in
  `TestSearXNGProvider/malformed-json`).
- **`implementation.md` replacement**: the prior report (issue #54) remains
  in git history; the repository convention is one current report per file.

No `REPLAN_REQUIRED` condition was triggered: no untouched invariant suite
failed, the `ResearchReport` wire contract is unchanged, and the
`web_research` config schema is unchanged.
