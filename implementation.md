# Implementation — Issue #52: feat: implement secure direct HTTP web content retrieval

STATUS: COMPLETE

## Scope

Issue #52 extends the native web research secure-fetch path (built in
issues #49/#51) with direct, secure HTTP content retrieval:

1. **SSRF/IP gate** on the fetch envelope — private, link-local (including
   the cloud metadata endpoint `169.254.169.254`), ULA, CGNAT and
   unspecified ranges are blocked, with a strict operator exception for
   loopback only.
2. **DNS-rebinding policy** — resolved addresses are validated and the
   *exact validated address* is what gets dialed, so a rebinding response
   that arrives after the check is never used (TOCTOU-safe by construction).
3. **Dependency-free HTML extraction** — `text/html` documents gain
   readable text (`FetchedDocument.ExtractedText`); every other MIME type
   passes through unchanged. No new Go module dependency.
4. **Additive contract** — `FetchedDocument` gains `extracted_text` /
   `mime_type` (both `omitempty`); the existing wire shape, failure
   classes, sidecar contract, log hygiene, and JS entry are preserved.

## Files changed

| File | Change |
|---|---|
| `internal/autopilot/webfetch.go` | SSRF gate: `isBlockedIP` (single block table, v4/v6, IPv4-mapped + deprecated v4-compatible unwrap), `ssrfAllowed` (loopback exception: https or exact allowlist entry; metadata never exceptionable), `ssrfCheckURL` (preflight: literal IP classified directly, non-literal hosts require ALL resolved addresses to pass), `ssrfGuard.DialContext` (connection-time gate: seam-resolved IPs validated, exact validated IP dialed), `FetchPolicy.ResolveIP` seam (nil → `net.DefaultResolver.LookupIP`), per-hop `CheckRedirect` re-validation (http-allowlist + SSRF on every redirect), status gate moved **before** body read (non-2xx bodies never decoded/extracted/echoed), `classifyFetchError` now distinguishes `context.DeadlineExceeded` → `fetch-timeout` and `context.Canceled` → `fetch-canceled`. |
| `internal/autopilot/webextract.go` | **New.** `processFetchedContent` (normalized `MIMEType` via `mime.ParseMediaType`; `text/html` → extraction; everything else pass-through) and `extractReadableHTML` (dependency-free: script/style/noscript/template blocks + comments dropped, tags → line breaks, small deterministic entity set decoded, output collapsed and bounded by input length). |
| `internal/autopilot/webresearch.go` | Additive `FetchedDocument.ExtractedText` (`json:"extracted_text,omitempty"`) and `FetchedDocument.MIMEType` (`json:"mime_type,omitempty"`); new failure class `fetch-canceled` (issue #52, AC-4). |
| `internal/autopilot/webresearchstage.go` | Sidecar fetch-ok log line gains `extracted=%d` (byte count only — log hygiene unchanged: URL/status/size/class, never content). |
| `internal/autopilot/webfetch_test.go` | **New.** `TestIsBlockedIP` (full block table incl. mapped/v4-compatible forms), `TestSSRFGuardDialContext` (connection gate: blocked literals fail pre-dial, loopback dials, seam-resolved addresses validated), `TestSecureFetcherDNSRebinding` (AC-2: literal metadata blocked even when allowlisted, resolved-to-blocked blocked, mixed answers rejected — zero bytes reach the decoy handler), `TestSSRFLoopbackExceptions` (AC-3), `TestSecureFetcherCancellation` (AC-4: pre-request + deterministic mid-body cancellation, channel-synced, no wall-clock), `TestExtractReadableHTML`, `TestFetchedContentProcessing` (AC-7 incl. `*+json`), `TestFetchedDocumentWireShape` (AC-9 omitempty wire contract). |
| `internal/autopilot/webresearch_test.go` | `TestSecureFetcherEnvelope` gains: `redirect-chain-within-budget` (3 hops → `FinalURL` = last hop, `doc.URL` = original), `redirect-into-unallowlisted-host-blocked` (blocked hop never reached), `redirect-into-blocked-ip-allowlisted-still-blocked` (allowlist never overrides the SSRF gate), `body-cap-extraction-bounded` (oversized HTML: extraction operates only on the capped buffer — lead present, tail past the cap absent), `non-2xx-no-body-echo` (sentinel body never echoed). `TestWebResearchSidecar` gains `fetch-timeout-log-hygiene` (AC-4: timed-out fetch → bounded `fetch-timeout` 502; no body content in report or logs). |
| `config.example.yaml` | `web_research` section documents the SSRF gate, the loopback exception, and the never-exceptionable metadata endpoint; `fetch-canceled` added to the class list. |
| `README.md` | Secure-retrieval bullet updated (SSRF gate + exceptions + `fetch-canceled`); new MIME-aware extraction bullet. |
| `implementation.md` | This report (replaces the issue #49 report, per repository convention). |

## Acceptance criteria

- **AC-1 Redirects bounded and re-validated.** Budget stays 5; `CheckRedirect`
  now re-applies the http-allowlist rule and the SSRF gate to every hop
  (not just the initial URL). Scheme-downgrade block, credential stripping,
  and budget exhaustion unchanged. *Tests: `redirect-budget` (existing),
  `redirect-chain-within-budget`, `redirect-into-unallowlisted-host-blocked`,
  `redirect-into-blocked-ip-allowlisted-still-blocked`,
  `TestSecureFetcherCredentialStrip`.*
- **AC-2 DNS rebinding.** `FetchPolicy.ResolveIP` seam (nil → default
  resolver); preflight validates all resolved addresses of non-literal
  hosts; the connection-time `ssrfGuard` resolves again and dials the exact
  validated IP literal — the kernel never dials a fresh DNS answer for the
  URL host (TLS SNI/cert verification still use the URL host, which
  `http.Transport` derives independently of the dial target). Block →
  `fetch-blocked` with `ssrf:` message, zero bytes on the wire. *Tests:
  `TestSecureFetcherDNSRebinding` (decoy handler asserts zero requests),
  `TestSSRFGuardDialContext`.*
- **AC-3 Range blocklist + strict exceptions.** Single table in
  `isBlockedIP`: unspecified (0.0.0.0/8, ::), loopback (127.0.0.0/8, ::1),
  RFC1918 (10/8, 172.16/12, 192.168/16), link-local (169.254/16, fe80::/10)
  with `169.254.169.254` called out as `metadata`, ULA (fc00::/7), CGNAT
  (100.64/10). IPv4-mapped (`::ffff:a.b.c.d`) and deprecated v4-compatible
  forms unwrap to the IPv4 table. Exceptions (loopback only): https, or
  exact `http_exceptions` entry over http. Metadata and every non-loopback
  blocked range are never exceptionable — an allowlist entry for them
  cannot authorize a fetch. *Tests: `TestIsBlockedIP`,
  `TestSSRFLoopbackExceptions`,
  `redirect-into-blocked-ip-allowlisted-still-blocked`,
  `literal-metadata-allowlisted-still-blocked`.*
- **AC-4 Cancellation.** `context.DeadlineExceeded` → `fetch-timeout`,
  `context.Canceled` → new `fetch-canceled` (bounded, classified, distinct
  from timeout); sidecar failure path unchanged (bounded 502 report, log
  hygiene preserved). *Tests: `TestSecureFetcherCancellation` (pre-request +
  mid-body, channel-deterministic), `per-request-timeout` (existing),
  `fetch-timeout-log-hygiene` (sidecar).*
- **AC-5 Oversized bodies.** Cap unchanged (default 1 MiB); truncation flag
  unchanged; extraction runs only on the capped buffer. *Test:
  `body-cap-extraction-bounded`.*
- **AC-6 Non-2xx responses.** Status gate now precedes the body read: no
  decode, no extraction, no body echo in the bounded failure. 429 and
  non-2xx keep `fetch-status`. *Tests: `non-2xx-classified` (existing),
  `non-2xx-no-body-echo`.*
- **AC-7 MIME-aware processing.** `mime.ParseMediaType` normalization →
  `MIMEType`; `text/html` → `ExtractedText` (dependency-free regex/entity
  pass — no HTML parser, no new module dependency); plain/JSON/markdown and
  `*+json`/`*markdown` pass through with empty `ExtractedText`; raw `Text`
  retained unchanged; extraction output bounded by input length and
  deterministic. *Tests: `TestFetchedContentProcessing`,
  `TestExtractReadableHTML`, `end-to-end-via-fetch`.*
- **AC-8 Invariants intact.** HTTPS-only unless allowlisted; redirect
  budget 5; no scheme downgrade; cross-host credential stripping; 1 MiB cap;
  TLS verification always on; per-request timeout; sidecar log hygiene
  (url/status/size/class/extracted-count only); no new Go module dependency
  (`go.mod` unchanged); no new config schema knobs (only code + docs +
  `fetch-canceled` class). *Tests: full existing suite green +
  `TestFetchedDocumentWireShape`.*
- **AC-9 Tests + docs.** Focused tests above; `config.example.yaml` and
  `README.md` updated; JS entry intentionally untouched (minimal blast
  radius — no manifest hash churn; extracted text is available via the
  sidecar/CLI JSON report).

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

Baseline (pre-edit) `go test -race ./...`,
`go test -race ./test/endtoend/ -count=1`, `make build` and `make test`
were all green before implementation (no `REPLAN_REQUIRED` conditions
triggered). All commands listed in the handoff exist in this repository
(Makefile `build`/`test` targets), so none were skipped.

Key focused runs: `go test ./internal/autopilot/ -run 'TestIsBlockedIP|TestSSRFGuardDialContext|TestSecureFetcherDNSRebinding|TestSSRFLoopbackExceptions|TestSecureFetcherCancellation|TestExtractReadableHTML|TestFetchedContentProcessing|TestFetchedDocumentWireShape|TestSecureFetcherEnvelope|TestWebResearchSidecar' -count=1` — PASS.

## Notes / deviations

- **Toolchain note**: this repository's Go toolchain (1.27.4) ships the
  redesigned `net/http/httptest` (in-memory fake net; `SetHost` removed).
  The plan's `httptest.NewUnstartedServer()`+`SetHost` convention is
  therefore not usable; the equivalent deterministic seam is the planned
  `FetchPolicy.ResolveIP` injection plus IP-literal URLs pointing at a live
  loopback decoy listener (gate blocks pre-dial; decoy asserts zero
  requests). Same guarantees, CI-safe, no live network.
- **Failure class set evolved** since the plan snapshot (the router now
  carries `search-auth` / `search-unavailable` / `budget-exhausted` and a
  shared `provider-error`). The plan's malformed-config sidecar subtest no
  maps to a `malformed-config` class (malformed bodies are HTTP 400 at the
  sidecar layer, covered by `TestWebResearchSidecar/malformed-body`); the
  AC coverage was mapped onto the current class set instead.
- **JS entry untouched**: per the plan's smallest-safe-solution decision,
  the embedded entry still renders `text`; `extracted_text` is additive in
  the JSON report (sidecar + `research fetch` CLI) with no manifest hash
  churn.
