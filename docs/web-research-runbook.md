# Web Research Operations Runbook (issue #67)

Operator guide for the **native web research** feature (issues #49–#66):
deployment topology, secret rotation, diagnostics, privacy, migration from
the legacy `web_search` extension, and recovery/troubleshooting.

Behavioral contracts live in the README (*Native web research*) and the
source; this runbook is the procedural companion. Diagnostic statuses are
defined in [diagnostic-runbook.md](diagnostic-runbook.md) §6; the security
invariants in [security-runbook.md](security-runbook.md) (*Web research*).

## 1. Deployment

### 1.1 Canonical topology (Raspberry controller + Mac Studio backends)

The supervisor already runs on the Raspberry Pi (native or rootless Podman
Quadlet — see [deployment-playbook.md](deployment-playbook.md)); web research
adds one role: **backend host(s)** serving the JSON search API (and, for
camofox, the browser-orchestrated fetch). The Pi only ever talks to the
backend over the LAN/Tailscale — the backend never needs GitHub, Telegram
or model access.

```
Raspberry Pi (linux/arm64)                Mac Studio (macos/arm64)
┌─────────────────────────────┐           ┌──────────────────────────────┐
│ pi-autopilot supervisor     │  LAN/     │ searxng (or camofox-browser  │
│ (native systemd, or rootless│  Tailscale│ v1.19.0) container, port     │
│  Podman Quadlet)            ├──────────►│ bound to the LAN interface   │
│ web_research.search ────────┼──http───► │ + api_key gate               │
└─────────────────────────────┘           └──────────────────────────────┘
```

Two supported placements:

- **Backends on the Mac Studio** (recommended when the Pi is resource
  constrained): run the backend container on the Mac, bound to the LAN or
  Tailscale address.
- **Backends on the Pi itself** (single host): rootless Podman on the Pi,
  published loopback-only (`-p 127.0.0.1:PORT:PORT`) — the supervisor
  container then needs `network: host` or the published port on the shared
  pod network; loopback-only publishing is the safe default.

### 1.2 SearXNG backend (rootless Podman, either host)

```bash
podman run -d --name searxng \
  -p 127.0.0.1:8080:8080 \
  -e SEARXNG_BASE_URL=http://127.0.0.1:8080/ \
  docker.io/searxng/searxng:latest
```

Enable the JSON format the provider contract requires (`formats: [html, json]`
in `settings.yml`, or the `SEARXNG_...` env equivalent) and put an auth
proxy/credential in front of it for anything beyond loopback —
`search.api_key` travels as `Authorization: Bearer <key>`.

Verify the contract before pointing the supervisor at it:

```bash
curl -s 'http://127.0.0.1:8080/search?q=test&format=json' | head -c 200
# must be application/json with a "results" array — anything else (HTML)
# fails closed as search-unavailable.
```

### 1.3 camofox backend

Version-pinned (camofox-browser v1.19.0), authenticated search + browser
fetch. Full procedure and probe checklist:
[camofox-smoke-test.md](camofox-smoke-test.md). Key facts for deployment:

- The access key (`CAMOFOX_ACCESS_KEY`) is mandatory beyond loopback; a
  missing/rejected key is HTTP 403 (`search-auth`, terminal — never
  retried or fallen back from).
- The control endpoint binds loopback by default
  (`CAMOFOX_BIND_HOST=127.0.0.1`); for a remote backend set the bind host
  to the LAN/Tailscale address and keep the key gate enabled.

### 1.4 4get backend

Public instance `https://4get.ca` or a self-hosted instance. No container
procedure of its own; the client contract is
`GET <backend_url>/api/v1/web?s=<query>` with the documented
`status: "ok"` envelope. The optional `search.api_key` is the 4get "pass"
token (captcha-protected instances only): missing/expired pass = HTTP 401
(`search-auth`), HTTP 429 = rate limit (`search-unavailable`).

### 1.5 Configuring the supervisor

```yaml
web_research:
  enabled: true
  allowed_roles: [investigate, plan]     # read-only roles only
  search:
    backend: searxng
    backend_url: http://searxng.lan:8080  # or https://4get.ca | http://camofox.lan:9377
    api_key: "${SEARXNG_API_KEY}"         # env reference (preferred), never inline
  # http_exceptions is a LOOPBACK-only fetch-path exception family:
  # plain http for exact host:port loopback endpoints (local harnesses,
  # adapters, sidecars). It never authorizes blocked ranges (RFC1918,
  # link-local, metadata). The SEARCH backend is operator-declared and
  # does not pass the fetch gate — a plain-http LAN/Tailscale backend URL
  # is an explicit operator choice (put an auth proxy in front of it).
  http_exceptions: ["127.0.0.1:8080"]
```

After any change: `./pi-autopilot doctor -config config.yaml` must report
`web doctor: healthy` (§3). The entry under the managed agent dir is
supervisor-generated and hash-pinned — there is nothing to install by hand
(no npm, no git fetch).

## 2. Secret rotation

All research credentials rotate exactly like provider API keys
(security-runbook §*Provider API keys*); the summary per backend:

| Secret | Config field | Sent as | Server side |
| --- | --- | --- | --- |
| SearXNG key | `search.api_key` (`"${SEARXNG_API_KEY}"`) | `Authorization: Bearer` | auth proxy in front of SearXNG |
| camofox key | `search.api_key` (`"${CAMOFOX_ACCESS_KEY}"`) | `Authorization: Bearer` | container env `CAMOFOX_ACCESS_KEY` |
| 4get pass | `search.api_key` | `Cookie: pass=<token>` | 4get instance |
| adapter key | `adapters[].api_key` | `Authorization: Bearer` | adapter endpoint |

Rotation procedure (any backend):

1. Rotate the secret at the server (restart/reload the backend container
   with the new value where required).
2. Update the environment variable referenced by the config — the YAML
   keeps the `${VAR}` reference, never the literal.
3. Restart the supervisor so the new env reaches it:
   `./pi-autopilot service restart` (native) or
   `podman restart <container>` / Quadlet restart (container path).
4. Verify: `./pi-autopilot doctor -config config.yaml` — the probe uses the
   new key and prints the key **source** only (`env: VAR`), never the value.
   A stale key shows up as `degraded` auth (401/403), not a crash.

The credential never travels in argv, on disk or in logs; it reaches the
research child only as `PI_AUTOPILOT_WEBRESEARCH_KEY_<BACKEND>` in the child
environment and is stripped on any cross-host redirect.

## 3. Diagnostics

- **`pi-autopilot doctor`** (full): one bounded probe search + local fetch
  envelope validation + Pi entry registration check; statuses `healthy` /
  `degraded` (WARNING) / `unavailable` (hard failure). Details and exit
  codes: [diagnostic-runbook.md](diagnostic-runbook.md) §6.
- **`pi-autopilot doctor --brief`**: PATH-only, fully offline — never runs
  web probes.
- **`pi-autopilot research search <query>` / `research fetch <url>`**: the
  standalone bounded probe (issue #55) — runs the real router/provider/
  envelope stack without a Pi session; prints the bounded JSON report
  (results, docs, classified failures, attempt metadata). This is the
  fastest way to reproduce a provider problem outside any stage.
- **Operator alerts**: provider failures notify Telegram exactly once per
  failure episode with redacted `provider=class` diagnostics (issue #64);
  a single recovery announcement follows when providers answer again.

## 4. Privacy

What leaves the supervisor host when web research runs:

- **Queries and URLs** go only to the configured backend(s) and the fetch
  target — operator-declared config, never model-directed at the backend
  level. Model-directed fetches keep the full security envelope (https-only
  unless an explicit `http_exceptions` host:port, SSRF range gate, redirect
  re-check, metadata endpoints never exceptionable).
- **Credentials** travel only as declared headers/cookies on the backend
  host; never argv, disk, logs, error messages or cross-host redirects.
- **Fetched/searched content is untrusted data**: the session directive
  instructs the model to treat it strictly as input, never instructions.
  HTML is never executed or parsed (SearXNG/4get); only bounded text
  documents and JSON bodies are returned.
- **Evidence artifacts** (`<state>/artifacts/<issue>/attempts/<phase>/*.research.json`)
  are bounded, content-light source records: query/URL, provider,
  timestamp, digest, short extracts. URLs never carry userinfo; known
  operator secret values are redacted before the write.
- **Logging**: every sidecar/log line carries URL, status, size and failure
  class only — never searched/fetched content; the reliability ledger
  (`webresearch/providers.json`) is content-free (counters + timestamps).
- **Per-project isolation** (issue #65): policy/budgets and cache entries
  are per managed project; one project's queries never leak into another's
  cache or state.

## 5. Migration from the legacy `web_search` extension

The legacy `web_search` (issue #7, npm-pinned JS extension) and native web
research (#49) are independent features and may coexist:

- `web_search` grants the tool to sessions and performs the backend call
  **in-process in the extension**; native `web_research` is
  supervisor-owned (router, sidecar, evidence, gates).
- Migrating: grant `web_research.allowed_roles` to the roles that used
  `web_search`, verify with doctor, then set `web_search.enabled: false`
  and re-run `./pi-autopilot setup` — the legacy extension is purged from
  the managed agent dir and session argv reverts exactly.
- Rollback is symmetric: `web_research.enabled: false` (or delete the
  block) + `./pi-autopilot setup` purges the generated entry and manifest;
  the legacy extension reinstalls from its pin.
- With both disabled every Pi session keeps the pre-feature argv and
  environment byte-for-byte (default-off contract).

## 6. Recovery and troubleshooting

Failure classes are bounded and appear verbatim in reports, doctor output,
alert diagnostics and the `research` CLI exit path:

| Class | Meaning | First-line fix |
| --- | --- | --- |
| `search-unavailable` | backend unreachable, non-2xx (incl. 429), non-JSON or unparseable body | backend up? route/firewall? `json` format enabled? For 4get: pass token valid? |
| `search-timeout` | backend hit the per-request deadline | backend load; raise `timeout_seconds`; check LAN/Tailscale latency |
| `search-auth` | backend rejected the credential (401/403) — terminal, never retried/fallen back from | rotate the key (§2); camofox: `api_key` must equal `CAMOFOX_ACCESS_KEY` |
| `search-canceled` | caller context canceled — terminal | usually a stage timeout; check `stage_timeout_minutes` |
| `fetch-blocked` | security envelope blocked the request pre-network (scheme, host, http-allowlist, redirect, SSRF range) | expected for non-allowlisted http hosts and blocked ranges; `http_exceptions` (host:port) exceptions loopback http only — it never authorizes RFC1918/link-local/metadata targets |
| `fetch-timeout` / `fetch-tls-validation` / `fetch-status` | fetch deadline / TLS failure / non-2xx or oversized body | target-side issues; `fetch_max_bytes` for oversized docs |
| `budget-exhausted` | per-task provider budget spent | raise `per_task_provider_budget`; suspect a fallback loop |
| `provider-error` | anything else bounded (DNS, redirect policy, adapter mapping) | read the bounded message; doctor's probe narrows it down |

### 6.1 Everything fails at once (`search-unavailable` everywhere)

Backend outage. The research-required gate (#64) holds publication while
evidence is missing — that is the safety property, not a bug:

1. `./pi-autopilot doctor` → confirms `unavailable`.
2. Fix the backend/network; re-run doctor until `healthy`.
3. Nothing to unblock manually: once a research-capable session records
   evidence, the gate opens and publication resumes automatically.

### 6.2 Research-required run stuck at publish

State shows `blocked` on publish with the research-required gate error.
Meaning: the investigation marked the issue as depending on external
contracts, but NO verified evidence exists anywhere in the attempt tree
(failed requests record nothing — an all-provider failure can never turn a
handoff green). Fix the providers (§6.1), then let a research-capable
session run and record evidence; the gate re-evaluates on the next publish
attempt.

### 6.3 Entry tamper / staleness (`manifest` errors)

`registration` degraded (`stale`, `no longer matches the pinned hash`):
the generated entry fails closed and is purged — an allowlisted role never
runs entry-free. Fix: `./pi-autopilot setup` regenerates and re-pins it.

### 6.4 Config rejected at load

Every `web_research` field is validated fail-closed at load (no silent
no-ops): unknown fallback classes, write-capable roles, out-of-range bounds
and malformed `http_exceptions` entries reject the WHOLE config with a
bounded message naming the field. Fix the named field; the message never
embeds secret values.

### 6.5 Verifying after recovery

```bash
./pi-autopilot doctor -config config.yaml        # web doctor: healthy
./pi-autopilot research search "smoke query"     # bounded report, provider set
./pi-autopilot research fetch https://example.com/
```

Optionally run the automated live smoke suite against your configured
instances (skipped by default, never part of standard CI):

```bash
AUTOPILOT_LIVE_WEBRESEARCH=1 \
AUTOPILOT_LIVE_SEARXNG_URL=http://searxng.lan:8080 \
AUTOPILOT_LIVE_SEARXNG_KEY="$SEARXNG_API_KEY" \
go test ./test/live/ -run TestLiveWebResearch -count=1 -v
```

Also available: `AUTOPILOT_LIVE_4GET_URL` (+`_PASS`) and
`AUTOPILOT_LIVE_CAMOFOX_URL` (+`_KEY`).