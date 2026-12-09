# Raspberry Pi hybrid inference deployment runbook (issue #115)

Operating the hybrid inference controller reliably on **Raspberry Pi OS
ARM64** (Raspberry Pi 5 recommended; native `systemd` or rootless Podman).
The Pi orchestrates; the heavy inference runs on remote local backends
(oMLX on the Mac Studio) and, once explicitly authorized, on QwenCloud
pay-as-you-go.

> Budget discipline: every USD figure in this runbook covers **Autopilot
> inference spend only**. Other services on the account and taxes are NOT
> included unless explicitly accounted for.

## 1. Install (native systemd)

```bash
# ARM64 build (cross-built in CI: Cross-build linux/arm64 job)
sudo mkdir -p /opt/pi-autopilot /var/lib/pi-autopilot
sudo cp pi-autopilot /opt/pi-autopilot/
sudo cp config.yaml /var/lib/pi-autopilot/
sudo useradd -r -s /usr/sbin/nologin piautopilot
sudo chown -R piautopilot:piautopilot /var/lib/pi-autopilot
```

Unit (`/etc/systemd/system/pi-autopilot.service`):

```ini
[Unit]
Description=Pi Autopilot hybrid controller
After=network-online.target
Wants=network-online.target

[Service]
User=piautopilot
EnvironmentFile=/etc/pi-autopilot/env      # mode 0640, root:piautopilot
ExecStart=/opt/pi-autopilot/pi-autopilot run --config /var/lib/pi-autopilot/config.yaml
Restart=on-failure
RestartSec=5s
NoNewPrivileges=true
ProtectSystem=strict
ReadWritePaths=/var/lib/pi-autopilot
PrivateTmp=true

[Install]
WantedBy=multi-user.target
```

Rootless Podman alternative: run the ARM64 image with a persistent
`/var/lib/pi-autopilot` volume; the Quadlet host smoke job in CI covers
the container contract.

## 2. Credentials and environment

- ALL credentials are env-backed `${VAR}` references in `config.yaml`;
  the file itself never contains key material. `doctor` prints key
  **sources** only.
- Minimum env set for a local-only deployment: none (GitHub token via
  `gh auth login` for the service user, or `GH_TOKEN` in the env file).
- QwenCloud (ONLY after authorization): `QWEN_API_KEY` in
  `/etc/pi-autopilot/env` (0640). The key is region-scoped: a key issued
  for one QwenCloud region returns HTTP 401 against another region's
  endpoint — the catalog `region:` must match the key's region.
- Rotation: replace the value in the env file, then
  `sudo systemctl restart pi-autopilot`. No rebuild, no config change;
  rotation never touches state or the ledger.

## 3. Persistent state

Everything durable lives under `state_dir` (default `/var/lib/pi-autopilot/state`):

| Path | Purpose |
|---|---|
| `state.json` | queue/stage state per project |
| `ledger/` | cost ledger document + lock (budget enforcement, #109/#110) |
| `usage.jsonl` | usage log (#108) |
| `routing-decisions.jsonl` | routing audit trail (#112, rotates at 5 MB) |
| `pi/agent/` | managed Pi agent dir (models.json with `${VAR}` refs only) |
| `mainhealth.json` | post-merge watchdog state (#75) |

Backup: `tar` the state dir nightly; recovery = restore + restart. The
ledger is a single JSON document with flock — copy it while the service
is stopped (or copy both `ledger/` files together) to get a consistent
snapshot. Ledger detail is prunable (`retention_days`) but period TOTALS
and outstanding reservations are never lost.

## 4. Network, TLS and privacy/data residency

- The Pi only needs outbound HTTPS to GitHub and (if authorized) the
  QwenCloud region endpoint, plus LAN access to the local oMLX backend.
- Cloud traffic is **HTTPS-only** (loopback HTTP is test-only). The local
  oMLX endpoint stays on the LAN.
- Privacy default: local-only. Nothing leaves the LAN unless the global
  cloud gate AND the project cloud opt-in are both open, the model is
  allowlisted, a tariff is priced and the budget admits the request
  (#107/#110). Data residency: QwenCloud region selection pins the
  serving region; pick the region your data policy requires.

## 5. Diagnosis and recovery commands

```bash
pi-autopilot doctor          # full gate: tools, gh auth, registry, endpoints,
                             # ledger, budgets, concurrency (#115 free checks)
pi-autopilot doctor --brief  # PATH-only launch smoke; zero network
```

Telegram (authorized user): `/status`, `/usage`, `/budget`,
`/providers`, `/models`, `/pause`, `/resume`, `/retry`, `/skip`, `/cloud
on|off`, `/help`.

- **Pause everything**: `/pause` (stages stop between sessions).
- **Disable cloud immediately**: `/cloud off` — every paid request is
  refused at routing AND at the request boundary; local inference keeps
  running; audited in project state. Re-enable within the configured
  scope only: `/cloud on`.
- **Circuit breakers** (#111): a failing endpoint opens after
  `max_failures`; open circuits deny without probing; half-open admits
  exactly one probe. `/providers` shows the state per endpoint.
- **Restart safety**: durable state means a restart resumes exactly where
  it stopped; the daily digest is date-keyed and never re-delivers.

## 6. One-week USD 5 pilot checklist

1. Start **local-only**: `inference.cloud.enabled: false`. Run the normal
   queue for a few days; watch `doctor` and `/usage`.
2. Authorize cloud with a conservative gate: `monthly_usd: 5`,
   `daily_usd: 1`, tariffs priced, project opt-in for ONE pilot project,
   candidate list ending in the cloud model.
3. Day-by-day: check `/budget` (committed vs cap) and the daily digest;
   alerts fire once at 80% and 100% of the cap per period.
4. Measure success cost: `/usage` reports **cost per successful merge**
   (divide-by-zero safe; failed-attempt spend stays disclosed). Real
   tokens land in `usage.jsonl`; reported vs estimated costs are kept
   separate, unknown-usage requests are counted explicitly.
5. Abort criteria: any privacy concern → `/cloud off` immediately (paid
   requests already in flight finish; no new paid request is admitted).
6. After the pilot: keep the gate closed or raise caps deliberately —
   never by editing state; caps are config-validated.

## 7. Upgrade path for existing local-only installations

Upgrading to this build changes nothing by default: no cloud credential is
required, `inference.cloud` absent means disabled, and `doctor` renders
`cloud gate: disabled (local-only by default...)`. Existing review,
verification, CI and merge gates are untouched.

## Verified endpoint facts (issue #115)

- Alibaba Cloud Model Studio (the pay-as-you-go backend used here) exposes
  an OpenAI-compatible API at `https://dashscope-intl.aliyuncs.com/compatible-mode/v1`
  (international) / `https://dashscope.aliyuncs.com/compatible-mode/v1`
  (mainland), plus workspace-scoped regional endpoints of the form
  `https://{WorkspaceId}.{region}.maas.aliyuncs.com/compatible-mode/v1`
  (regions include `ap-southeast-1`, `us-east-1`, `cn-hongkong`,
  `ap-northeast-1`) — verified 2026-12 against the official English
  documentation
  (alibabacloud.com/help/en/model-studio/compatibility-of-openai-with-dashscope).
  Streaming usage accounting uses `stream_options={"include_usage": true}`;
  the last SSE event carries the token counts. Model IDs on that page
  include `qwen4-max`, `qwen3.8-max` and `qwen3.5-flash`; production model
  IDs and the exact endpoint MUST be re-verified against the current
  official documentation before enabling the gate — the catalog probes
  (#107) fail closed on model mismatch with a typed error naming the
  provider.
- The managed Pi registry (#107) registers only catalog entries with the
  required capabilities (`chat` + `tools`), env-backed credentials and
  HTTPS endpoints; a zero-token `GET /models` probe validates the
  catalog before any stage runs.