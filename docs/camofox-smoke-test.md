# camofox backend smoke test (issue #59)

End-to-end validation of the **authenticated camofox search + browser-fetch
provider** against a version-pinned camofox-browser container. The provider
contract is pinned to the upstream `v1.19.0` tag (OpenAPI document
`camofox-browser 1.19.0`, https://github.com/jo-inc/camofox-browser); build
the image from that tag so drift in upstream defaults cannot silently change
the contract.

## 1. Start a pinned camofox-browser container

```bash
# Clone the pinned tag. The repo's Makefile pre-downloads the Camoufox
# binaries OUTSIDE the image build — follow it (make fetch / make build);
# do NOT run `docker build` directly (the Dockerfile bind-mounts dist/).
git clone --branch v1.19.0 --depth 1 https://github.com/jo-inc/camofox-browser /tmp/camofox-browser
cd /tmp/camofox-browser
make fetch && make build   # tag the resulting image camofox-browser:v1.19.0

# Run it loopback-bound with the access-key gate ENABLED: the smoke must
# exercise the authenticated path. The key is a random operator secret —
# never a committed literal. (Podman shown; docker works identically.)
podman run -d --name camofox-smoke \
  -p 127.0.0.1:9377:9377 \
  -e CAMOFOX_ACCESS_KEY="<random-operator-secret>" \
  -e CAMOFOX_BIND_HOST=127.0.0.1 \
  camofox-browser:v1.19.0
```

Gate pre-flight:

- [ ] `curl -s http://127.0.0.1:9377/health` answers (health is exempt from
  the access-key gate).
- [ ] `curl -s http://127.0.0.1:9377/tabs` **without** a bearer header
  answers HTTP **403** (the gate is live — this is the `search-auth`
  answer the provider classifies on).

## 2. Configure the supervisor for the camofox backend

```yaml
web_research:
  enabled: true
  allowed_roles: [investigate]     # read-only roles only (enforced at load)
  search:
    backend: camofox
    backend_url: http://127.0.0.1:9377
    api_key: "${CAMOFOX_ACCESS_KEY}"   # env reference (preferred) or literal (child env only)
  http_exceptions: ["127.0.0.1:9377"]  # plain http, loopback only
```

- [ ] `./pi-autopilot doctor -config config.yaml` exits 0 and reports the
  credential source as `env: CAMOFOX_ACCESS_KEY` — the literal key value is
  never printed by doctor or any probe.
- [ ] The key reaches the research child only as
  `PI_AUTOPILOT_WEBRESEARCH_KEY_CAMOFOX` (child environment) — never argv,
  disk, or logs.

## 3. Probes and guarantees

```bash
./pi-autopilot research search "camofox browser"
./pi-autopilot research fetch https://example.com
```

**Search (AC-1/AC-3/AC-6)**

- [ ] Search returns a bounded JSON report with `provider: "camofox"` and
  absolute http(s) result URLs; href-less and non-http(s) entries are
  absent; results are clamped to `max_results`.
- [ ] The server-side flow is one tab: `POST /tabs` (session-scoped
  `userId`) → `POST /tabs/{tabId}/navigate` with the verified
  `@google_search` macro + query → `GET /tabs/{tabId}/links` →
  `DELETE /tabs/{tabId}`.

**Fetch (AC-1/AC-6)**

- [ ] Fetch returns a `text/plain` document (the browser's bounded text
  snapshot) with `status_code: 200`; text is capped by `fetch_max_bytes`
  with a truncation flag when the snapshot is cut.
- [ ] A 400+ target answer fails closed (`search-unavailable`, names the
  status) without snapshotting the error page.

**Credential safety (AC-2)**

- [ ] Wrong key: temporarily point `api_key` at a wrong literal — the probe
  fails closed with `search-auth` (the server's 403) and the chain never
  falls back; the key value appears nowhere in the bounded error, logs,
  `state.json`, or artifacts. Remove the temporary literal afterwards.
- [ ] With `CAMOFOX_ACCESS_KEY` set on the server and `api_key` absent in
  the config: probes fail closed with `search-auth` (403) — the
  unauthenticated gate works.
- [ ] Cross-host redirect safety: a control-endpoint redirect to another
  host must arrive without the `Authorization` header (and without the
  session `userId` query parameter). Unit-tested; observable on the
  receiving host's logs.

**Session isolation & tab lifecycle (AC-4/AC-5)**

- [ ] Every search/fetch opens exactly one tab and closes it — on success,
  on failure, AND after a mid-flight `Ctrl-C` of the probe (cancellation
  still closes the tab; the server's 10-minute session timeout reaps
  stragglers).
- [ ] Concurrent probes for two projects run in distinct browser sessions
  (distinct `userId` on the container side); no tab of one project is
  visible to the other.

**Default-off & invariants (AC-7)**

- [ ] `web_research.enabled: false` (or the block removed) +
  `./pi-autopilot setup` reverts every argv to the pre-#59 byte-identity;
  `go test -race ./...` stays green (router race-clean under concurrent
  sessions).

## 4. Teardown

```bash
podman rm -f camofox-smoke
```

## Failure classification reference

| Server condition | Class | Terminal? |
|---|---|---|
| HTTP 401/403 on any control call (missing/rejected `CAMOFOX_ACCESS_KEY`) | `search-auth` | yes — never a fallback trigger |
| Caller cancellation | `search-canceled` | yes |
| Deadline exceeded | `search-timeout` | no (only if listed in `fallback`) |
| HTTP 429, other non-2xx, non-JSON body, JSON parse failure, >4 MiB response | `search-unavailable` | no (only if listed in `fallback`) |
| Target/navigation `httpStatus` ≥ 400 | `search-unavailable` | no (only if listed in `fallback`) |
| Redirect budget exhausted | `provider-error` | — |
