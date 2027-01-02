# Diagnostic Runbook

Systematic diagnosis for each failure class in the issue scope. Each section
follows: **symptom → doctor/check commands → bounded remediation**. Behavioral
contracts are defined in the README and source code; this runbook maps symptoms
to the exact persisted state fields, counters, and commands that own them.

## 1. Authentication failures

### 1.1 GitHub (`gh auth`)

**Symptom**: `doctor` exits non-zero with `gh authentication: …`. The stage
blocks before any Pi call.

**Check**:
```bash
gh auth status
```
Expected: `Logged in to github.com as <user>` with `HTTPS: X` (token valid).

**Remediation**:
- `gh auth login` — re-authenticate interactively.
- If using a `GH_TOKEN` env var: verify it is set and not expired.
- Re-run `./pi-autopilot doctor -config config.yaml`.

### 1.2 Provider key sources (oMLX, OpenAI, etc.)

**Symptom**: `doctor` reports `provider omlx key source: env OMLX_API_KEY` but
the endpoint probe fails with `auth-failed`.

**Check**:
```bash
echo "${OMLX_API_KEY:+set}"   # confirms the env var is non-empty
./pi-autopilot doctor -config config.yaml
```

**Remediation**:
- Verify the env var is set in the **service environment** (not just the
  interactive shell). For a systemd user service, the env var must be in
  `service-secrets.env` or a systemd `Environment=` line.
- Verify the key is valid at the endpoint: `curl -H "Authorization: Bearer $OMLX_API_KEY" https://<mac-host>:8000/v1/models`
- Re-run `doctor`.

### 1.3 Rejected credentials (auth-failed)

**Behavior**: A rejected credential is classified as `execution` (not
`remote-outage`) — it does not self-heal. The supervisor keeps its existing
retry → block behavior (`fail()` path). The operator must act.

**Check**: Read the block message in the Telegram notification or
`state_dir/artifacts/N/attempts/<stage>/` report. It names the endpoint and
the failure kind.

**Remediation**: Rotate the key (see `security-runbook.md` §2), verify with
`doctor`, then `/retry` to resume.

## 2. Remote oMLX endpoint failures

All remote-endpoint states are probed by `doctor` (`GET /models`) and
classified by `ClassifyStageError` in `internal/autopilot/outage.go`. The
persisted state fields are in `state.json`.

### 2.1 Endpoint unreachable (downtime)

**Symptom**: `doctor` exits non-zero: `<roles> endpoint: <host>:8000 unreachable (connection refused / no route / timeout)`.
While running: Telegram notification `⚠️ Inference endpoint <host> unreachable
while running <phase>; waiting — I resume automatically when it returns`.

**Persisted state** (`state.json`):
- `remote_outage_since` — RFC3339 timestamp of the first unhealthy probe
- `remote_host` — `host:port` (never a key)
- `remote_probe_count` — number of probe rounds
- `remote_backoff_until` — next probe deadline (30 s → 1 m → 2 m → … capped at 60 min)
- `remote_notified` — bool (offline notification sent)
- `remote_reminder_at` — next hourly reminder deadline

**Check**:
```bash
# From the Pi:
curl -sS https://<mac-host>:8000/v1/models
# Expected: JSON model catalog

# From the Mac:
# Verify the process is bound and the port is listening
lsof -i :8000   # or: netstat -an | grep 8000
```

**Remediation**:
1. Restart the Mac inference process.
2. Verify network reachability (LAN route, firewall, Tailscale connectivity).
3. Wait for the supervisor's next probe (check `/status` in Telegram for the
   elapsed outage and the endpoint host).
4. When the endpoint returns, the stage resumes automatically in a fresh Pi
   session. No `/retry` needed.

### 2.2 Model ID mismatch (WARNING, not failure)

**Symptom**: `doctor` prints `WARNING: <roles> endpoint: model <id> not found in catalog`.
The stage does **not** block on this alone — it is a warning. However, if the
model is not in the catalog, the Pi call will fail.

**Check**:
```bash
# List the actual model IDs from the endpoint:
curl -sS https://<mac-host>:8000/v1/models | grep '"id"'
# Compare against config.yaml model IDs
```

**Remediation**:
- Update `config.yaml` with the correct model ID (must match exactly what the
  endpoint reports).
- Re-run `./pi-autopilot setup -config config.yaml` (syncs the managed registry).
- Re-run `./pi-autopilot doctor -config config.yaml` to confirm the warning is
  gone.

### 2.3 OOM / context-limit errors

**Symptom**: Telegram notification with an OOM-specific block message. The
failure kind is `memory/context` or `process-killed (possible OOM)`.

**Persisted state**: `oom_count` (separate from `max_stage_retries`; max 5,
backoff 2 m → 30 m).

**Check**:
```bash
# From the Mac:
# Check the MLX server logs for OOM / killed
# Verify available RAM and model size
free -h   # or: vm_stat
```

**Remediation**:
1. Lower the model's memory load (smaller model, lower concurrency) or change
   the model in `config.yaml`.
2. Re-run `setup` + `doctor`.
3. `/retry` to reset the `oom_count` and resume, or `/fix <prompt>` for a new
   Pi session with operator guidance.

### 2.4 Transport warning (plain http off-LAN)

**Symptom**: `doctor` appends a transport warning for plain `http://` endpoints
that are not on a private LAN range.

**Remediation**: Switch to `https://` or a Tailscale private network. The
warning is informational — it does not block the stage.

## 3. Telegram model switching

### 3.1 `/use` model not in managed registry

**Symptom**: `/use <role> <model>` fails or the model is not listed by
`/models`.

**Root cause**: The model must satisfy **both** conditions:
1. It is in `allowed_models` in `config.yaml`.
2. It is registered in the managed Pi registry (synced via `setup`).

**Check**:
```bash
# List allowed models from config
grep -A 20 'allowed_models:' config.yaml

# List models in the managed registry
./pi-autopilot doctor -config config.yaml
# (doctor runs pi --list-models under the managed agent dir)
```

**Remediation**:
1. Add the model ID to `allowed_models` in `config.yaml` (exact ID from
   `pi --list-models` or the endpoint catalog).
2. Re-run `./pi-autopilot setup -config config.yaml` (idempotent; re-syncs the
   managed registry).
3. Verify: `./pi-autopilot doctor -config config.yaml` — the model should appear
   as `<role> model: <id> (registered)`.
4. Retry `/use <role> <model>` in Telegram.

### 3.2 `/models` shows unexpected models

The managed registry contains every role model plus every `allowed_models`
entry. If a model should not be available, remove it from `allowed_models` and
re-run `setup`.

## 4. Blocked stages

### 4.1 Reading the block message

When a stage blocks, the Telegram notification names:
- The stage (e.g. `implement`, `local_verify`, `review`)
- The failure class (`execution`, `remote-outage`, `oom`)
- The specific error text

The full report is in `state_dir/artifacts/N/attempts/<stage>/`.

With `block_diagnosis.enabled` (see `config.example.yaml`), a blocked stage is
also handed to the read-only chat model automatically: a `🩺 Blocked stage
diagnosis` message classifies the failure (CODE / INFRASTRUCTURE /
CONFIGURATION / UNKNOWN), explains it from the evidence trail and lists the
operator next steps. The diagnostic chat stays open afterwards — plain text
keeps the discussion going (`/exit` closes it).

### 4.2 `local_verify` blocked (checks failed)

**Symptom**: `local_verify` reports failed checks. The report is in
`state_dir/artifacts/N/attempts/local_verify/local-checks.md`.

**Check**:
```bash
cat state_dir/artifacts/N/attempts/local_verify/local-checks.md
```
Each command's exit code and (for arch-blocked checks) the BLOCKED cause are
recorded.

**Remediation**:
- For arch-blocked checks (`check_arch` mismatch): the check is recorded
  BLOCKED with a bounded cause. Only the `remote_checks` runner (SHA-pinned
  GitHub Actions workflow) can satisfy it. Verify the workflow is configured
  and the runner completed successfully.
- For failed checks: the stage routes back to `implement` automatically (up
  to `max_local_fixes`), and each implementation session receives the check
  evidence (`local-checks.md`) so the model fixes the root cause. `/fix`
  refuses deterministic stages by design — use `/chat` for diagnosis.
- `max_local_fixes` (default 3) bounds the number of automatic local fix
  rounds before the stage blocks for manual resolution. The block error names
  the unsatisfied checks and the evidence file.
- To continue after such a block, send `/retry`: it replenishes the fix
  budget and re-runs the gate. If the checks still fail, the pipeline returns
  to implementation carrying the check evidence — the gate is never bypassed.

### 4.3 `max_*` limits reached

| Limit | Default | Meaning |
|---|---|---|
| `max_stage_retries` | 3 | Max code-fix retries per stage |
| `max_review_rounds` | 3 | Max review REQUEST_CHANGES rounds |
| `max_ci_fixes` | 2 | Max CI fix attempts |
| `max_local_fixes` | 3 | Max local fix attempts |
| `max_base_sync_rounds` | 3 | Max base-sync (rebase) rounds |
| `oom_count` | 5 (separate) | Max OOM/context failures |

When a limit is reached, the stage blocks with a message naming the limit and
the operator action. **Manual unblock**:
- `/retry` — reset the stage attempt counter AND the stage's own rework
  budget (`max_local_fixes`, `max_review_rounds`, `max_ci_fixes`,
  `max_base_sync_rounds`) and retry the stage. Without the budget replenishment
  a limit-based block would re-hit the limit on the first attempt and block
  again, making `/retry` a dead end for code failures.
- `/fix <prompt>` — retry with operator guidance.
- `/skip` — skip the stage (use with caution; the stage's guarantees are
  waived).

### 4.4 `review` blocked (REQUEST_CHANGES repeated)

**Check**: Read the review report in `state_dir/artifacts/N/attempts/review/`.
The Pi reviewer's feedback is the source of truth for what to fix.

### 4.5 Automatic block diagnosis (`block_diagnosis`)

**Symptom**: after a block, a `🩺 Blocked stage diagnosis (...)` message
arrives with a CLASSIFICATION / EXPLANATION / NEXT STEPS / MISSING EVIDENCE
structure, and the diagnostic chat is open (plain text is answered by the
chat model).

**Check**:
```bash
cat state_dir/state.json | jq -r '.chat_history[]'   # the diagnosis entry
grep -n "block_diagnosis" config.yaml                # enabled? stage allowlist?
```

**Remediation**:
- The diagnosis is a READ-ONLY analyst session (chat role, `/use chat <number>`):
  it explains and proposes, never edits code or weakens a gate. Its answer is
  appended to `chat_history`, so every follow-up chat carries the context.
- Classification CODE: rework the change through the workflow (the gate must
  be satisfied, never bypassed).
- Classification INFRASTRUCTURE / CONFIGURATION: fix the host, toolchain or
  YAML, then `/retry`.
- If the diagnosis session itself failed (model outage), the operator is
  pointed at `/chat` for a manual diagnosis; the blocked state is untouched.
- The feature is opt-in (`block_diagnosis.enabled`); with it off, the block
  message is byte-identical to the legacy behavior.

**Remediation**: Address the review feedback in the code, then `/retry`.

## 5. Architecture-dependent checks

### 5.1 `check_arch` BLOCKED semantics

A check whose declared architecture the host cannot run natively (e.g. an
`arm64` constraint on a `linux/amd64` host) is **never executed locally**. It
is recorded `BLOCKED` in `local-checks.md` with a bounded cause (non-zero,
never a silent skip).

**Check**:
```bash
# In local-checks.md:
# check: make arm64-check
# arch: arm64
# status: BLOCKED
# cause: host arch amd64 cannot run arm64 check natively
```

### 5.2 `remote_checks` SHA-pinned runner

The `remote_checks` config block dispatches a same-repo GitHub Actions workflow
on the exact head commit to satisfy BLOCKED checks. The workflow is:
- Operator-named (bare filename, no path separator)
- Same-repo
- SHA-pinned (the run's `headSha` must equal local HEAD)
- No elevated permissions
- Accepted **only** when the conclusion is `success`

Any other outcome (dispatch failure, timeout, non-success, headSha mismatch,
no runner configured) is a distinct block reason that keeps `local_verify`
failed and routes like a failure.

**Check**:
```bash
# Verify the workflow ran at the correct SHA:
gh run list --workflow <workflow-name> --limit 5
gh run view <run-id>  # check headSha matches local HEAD
```

**Remediation**:
- If the workflow is not configured: add the `remote_checks` block to
  `config.yaml`.
- If the workflow failed: fix the workflow, re-dispatch, and `/retry`.
- If `timeout_seconds` was exceeded: increase it or optimize the workflow.

### 5.3 `doctor --brief` as bare-host smoke

`doctor --brief` is a PATH-only diagnosis: it reports `platform: <os>/<arch>`
plus the presence of `git`/`gh`/`pi` on PATH, with no `gh auth` probe, no Pi
model inventory, no endpoint probing, and no required model. A missing tool is
reported as a `not-found` line, never an error.

**Use**: After installing a cross-compiled `linux/arm64` binary on a bare
Raspberry Pi host (before any config is written), run:
```bash
./pi-autopilot doctor --brief
```
Expected output:
```
platform: linux/arm64
git: /usr/bin/git
gh: /usr/local/bin/gh
pi: /usr/local/bin/pi
```
(or `not-found` lines for missing tools — this is a launch smoke, not an
error). The full `pi-autopilot doctor` remains the authoritative gate.

## 6. Web research provider diagnostics (web doctor)

When `web_research.enabled: true`, the full `pi-autopilot doctor` runs the
web provider diagnostics (issue #62) AFTER the managed Pi check and appends
a `web doctor: <status> (backend: <name>)` summary plus one line per
component (`search`, `fetch`, `registration`):

- **search**: ONE bounded probe search (10s cap, or the configured shorter
  `timeout_seconds`) against `search.backend_url`. The provider itself
  verifies connectivity, the credential and the documented JSON contract,
  so a healthy probe proves all three. Latency is reported per probe.
- **fetch**: no network for the plain backends — the secure envelope is
  validated locally (https-only, SSRF gate, body cap, timeout). For the
  camofox backend the fetch path IS the control endpoint, so the check
  inherits the search probe outcome (no second probe).
- **registration**: local verification of the supervisor-generated Pi entry
  (`webresearch.json` manifest + entry content hash).

`doctor --brief` is untouched: PATH-only, fully offline, no web probes.

### 6.1 Statuses and exit code

| Status | Meaning | Doctor exit |
| --- | --- | --- |
| `healthy` | probe + envelope + entry all verified | 0 |
| `degraded` | reachable but wrong: 401/403 auth, JSON contract/schema mismatch, invalid `backend_url`, unregistered/tampered Pi entry | 0 with `WARNING:` lines |
| `unavailable` | provider unreachable: dial failure, DNS, timeout, cancellation | non-zero (hard failure, like remote endpoints) |

The distinction is deliberate: **401/403 is an auth failure** (the service
is up — fix the credential), **not a network or configuration failure**;
network failures are `unavailable`; invalid local config and
response-contract mismatches are `degraded`.

**Symptom**: `doctor` exits non-zero with
`web search: unavailable: searxng unreachable: ... (fix: check network reachability ...)`. The single configured backend being unreachable makes every research stage fail, so the operator fixes the network before any stage burns an attempt.

**Remediation**:
- `unavailable`: verify the backend service is up and the route/firewall
  allows the supervisor host to reach `backend_url` (DNS, port, VPN).
- `degraded` auth (`HTTP 401`/`403` in the detail): refresh the credential —
  the fix line names the field and the key *source* (`env: VAR` or
  `literal in YAML`), never the key value. camofox:
  `web_research.search.api_key` must be the server's `CAMOFOX_ACCESS_KEY`;
  4get: the "pass" token is required only on captcha-protected instances.
- `degraded` schema (e.g. `4get status "error"`, `non-JSON content`): the
  instance answers but violates the documented contract — check the backend
  version/format settings (SearXNG must have `json` in `formats`).
- `degraded` registration (`manifest missing`, `stale`, `no longer matches
  the pinned hash`): re-run `./pi-autopilot setup`.
- Re-run `./pi-autopilot doctor -config config.yaml` until the `web doctor`
  summary is `healthy` (or acceptable `WARNING`s for optional backends).

Full recovery/troubleshooting guide (deployment, secret rotation,
failure-class table, gate recovery): [web-research-runbook.md](web-research-runbook.md) §6.
