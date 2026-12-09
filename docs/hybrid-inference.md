# Hybrid inference and cloud provider configuration (issue #106)

The controller is designed to run 24/7 on a Raspberry Pi and prefer local
inference (e.g. a Mac Studio behind oMLX on the LAN). A paid remote provider
may be used only when local inference is genuinely unavailable **and** the
operator has explicitly authorized cloud use — twice:

1. **Globally**: `inference.cloud.enabled: true` (default **false**).
2. **Per project**: `projects[].cloud.enabled: true` (default **false**,
   including for newly added projects).

With both gates closed, every configuration behaves exactly as before:
local-only routing, existing review/verification/CI/merge gates untouched.
Any candidate that routes to a cloud provider while a gate is closed
**rejects the whole config at load** — cloud routing is never a silent skip.

> This ticket defines and validates the configuration contract only. Runtime
> dispatch (actually preferring local and failing over to an authorized cloud
> provider), per-request usage capture and the circuit breakers land with
> #107 (QwenCloud integration), #108 (usage/tariff accounting) and #111
> (health circuit breakers). The fields below are validated and resolved
> now; enforcement follows those tickets.

## Schema overview

```yaml
inference:
  backends: [ ... ]          # existing named backends (issues #18/#20), unchanged

  # Provider catalog (issue #106): named endpoints with identity, protocol,
  # credentials, model catalog, health policy and budget scope.
  providers:
    - name: mac-studio           # unique; referenced by candidates
      kind: local                # local | cloud
      protocol: omlx             # omlx | ollama | openai | anthropic |
                                 # openai-compatible | anthropic-compatible
      base_url: http://mac-studio:8000/v1   # required for kind: cloud
      region: ""                 # informational; there is NO default region
      api_key: "${OMLX_API_KEY}" # cloud: ${VAR} env reference only — literals rejected
      credential_type: paid_api  # paid_api (default) | subscription
      unattended: false          # subscription: must be true (terms attestation)
      tariff_reference: ""       # informational pricing pointer
      capabilities: [chat, thinking]        # chat | thinking | tools | vision
      models:                    # catalog: candidates may only reference these
        - id: Qwen3.8-27B-4bit
          context_window: 32768          # tokens, 0 = unset
          max_output_tokens: 8192        # 0 = provider/Pi default
          request_timeout_seconds: 300   # per-request deadline, 0 = default
          tariff_reference: "local: no tariff"
      health:                    # consumed by #111; validated/stored now
        probe_timeout_seconds: 10
        max_failures: 3
        cooldown_seconds: 60
      budget:
        max_usd_per_month: 0     # informational until #108; must be >= 0

  # Global cloud gate. Default OFF; closed means no cloud routing anywhere.
  cloud:
    enabled: true                # <-- leave false for local-only operation

projects:
  - id: autopilot
    repo: javiyt/autopilot
    # Per-project cloud authorization. Requires the global gate. Default OFF.
    cloud:
      enabled: true
      providers: [qwencloud]     # optional allowlist of cloud provider names
      max_usd_per_month: 10      # budget scope for this project (informational)
    models:
      plan:                      # per-role override; candidates ordered local-first
        provider: omlx
        id: Qwen3.8-27B-4bit
        candidates:
          - provider: mac-studio           # primary: must match models.plan.id
            model: Qwen3.8-27B-4bit
            thinking: medium
          - provider: qwencloud            # fallback: only when authorized
            model: qwen3-coder
```

Candidate lists work on every supported role: `triage`, `investigate`,
`plan`, `implement`, `review`, `chat` and `recover` (recovery). Roles without
a `candidates` list keep the legacy single-model routing byte-for-byte.
(`fix` has no model role in this controller today; the CI/local fix stages
reuse the stage models above.)

## Security rules (fail closed)

- **No hardcoded credentials.** A `kind: cloud` provider must carry its key
  as an environment reference (`api_key: "${QWEN_API_KEY}"`). A literal key
  on a cloud provider rejects the config. Local providers keep the existing
  free-form behavior.
- **No hardcoded region.** `region` is informational and has no default; the
  operator states it or leaves it empty.
- **Paid API vs subscription.** `credential_type: paid_api` is the default
  (metered, pay-as-you-go). `credential_type: subscription` is rejected
  unless `unattended: true` attests that the provider terms expressly permit
  unattended use — this controller runs unattended 24/7, so an unattested
  subscription is never used.
- **Double opt-in for cloud.** A cloud candidate requires the global gate
  (`inference.cloud.enabled`) and, for project overrides, the project's own
  `cloud.enabled`. A project cannot opt in while the global gate is closed;
  the config is rejected at load.
- **Per-project isolation.** One project's opt-in never affects another: the
  effective config of a project without `cloud.enabled` has cloud disabled
  regardless of what other projects do. A project allowlist
  (`cloud.providers`) narrows which cloud providers that project may use.
- **Known routes only.** Every candidate must name a catalog provider and a
  model inside that provider's catalog, and the model must also appear in
  `allowed_models`. Unknown providers, unknown models and a first candidate
  that does not match the role's declared primary model all reject the
  config.
- **Platform guard.** A local `omlx` provider without `base_url` is the
  macOS built-in; a candidate referencing it on any other host (e.g. the
  Raspberry Pi) is rejected at load, mirroring the model-profile rule.

## Illustrative local-first configuration

The recommended starting point for a Raspberry Pi controller: everything
local, secrets from the environment, cloud explicitly disabled. Save as
`config.yaml` and set `OMLX_API_KEY` in the service environment.

```yaml
repo: ""

projects:
  - id: autopilot
    repo: javiyt/autopilot
    priority: 1
    enabled: true
    # No cloud block => cloud is disabled for this project (default).

inference:
  providers:
    - name: mac-studio
      kind: local
      protocol: omlx
      base_url: http://mac-studio:8000/v1
      api_key: "${OMLX_API_KEY}"        # env reference; never inlined
      capabilities: [chat, thinking]
      models:
        - id: Qwen3.8-27B-4bit
          context_window: 32768
          max_output_tokens: 8192
          request_timeout_seconds: 300
      health:
        probe_timeout_seconds: 10
        max_failures: 3
        cooldown_seconds: 60

  # Cloud is DISABLED by default. To authorize a paid provider later, set
  # enabled: true here AND on the project(s) that may use it. The design is
  # provider-agnostic; QwenCloud pay-as-you-go would look like:
  # cloud:
  #   enabled: true
  # providers:
  #   - name: qwencloud
  #     kind: cloud
  #     protocol: openai-compatible
  #     base_url: https://dashscope.aliyuncs.com/compatible-mode/v1
  #     region: ap-southeast-1               # stated, never defaulted
  #     api_key: "${QWEN_API_KEY}"           # env reference required
  #     credential_type: paid_api            # pay-as-you-go, not a subscription
  #     tariff_reference: https://www.alibabacloud.com/pricing
  #     capabilities: [chat, tools]
  #     models:
  #       - id: qwen3-coder
  #         context_window: 131072
  #         max_output_tokens: 16384
  #         tariff_reference: pay-as-you-go
  #     budget:
  #       max_usd_per_month: 25

models:
  plan:
    provider: omlx
    base_url: http://mac-studio:8000/v1
    api_key: "${OMLX_API_KEY}"
    id: Qwen3.8-27B-4bit
    thinking: medium
    # Local-first ordered candidates. Enable only together with the cloud
    # gates above; otherwise the cloud candidate rejects the config.
    # candidates:
    #   - provider: mac-studio
    #     model: Qwen3.8-27B-4bit
    #     thinking: medium
    #   - provider: qwencloud
    #     model: qwen3-coder

# ... remaining legacy settings (poll_seconds, telegram_chat_id,
# allowed_models, ...) unchanged.
```

With `allowed_models` extended for any candidate model:

```yaml
allowed_models:
  - Qwen3.8-27B-4bit
  - qwen3-coder        # only needed once a cloud candidate is configured
```

## Validation error examples

```
provider "qwencloud": cloud api_key must be an environment reference
  like ${QWEN_API_KEY}; literal credentials are forbidden
provider "qwencloud": subscription credentials are rejected unless
  unattended: true attests that the provider terms expressly permit
  unattended use (paid_api is the alternative)
projects[0] (autopilot): cloud.enabled requires inference.cloud.enabled: true
  (the global cloud gate is off)
models.plan candidates[1]: routes to cloud provider "qwencloud" but
  inference.cloud.enabled is false (cloud is disabled by default; ...)
models.plan candidates[0]: unknown model "gpt-9" for provider "mac-studio"
  (not in its catalog)
models.plan candidates[2]: model "qwen3-coder" is not in allowed_models
models.plan candidates[0]: must match the role's declared model
  "Qwen3.8-27B-4bit" (got "qwen2.5:7b")
```