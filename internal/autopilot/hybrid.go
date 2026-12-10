package autopilot

// Hybrid inference and cloud provider configuration (issue #106).
//
// The controller runs 24/7 on a Raspberry Pi and prefers local inference
// (e.g. a Mac Studio behind oMLX). A paid remote provider may be used only
// when local inference is genuinely unavailable AND the operator has
// explicitly authorized cloud use — globally (inference.cloud.enabled) and,
// in multi-project mode, per project (projects[].cloud.enabled). Both gates
// default to OFF, so every configuration that does not mention this section
// keeps its pre-#106 local-only behavior byte-for-byte.
//
// This file defines:
//   - the provider catalog (inference.providers): identity, protocol,
//     OpenAI/Anthropic-compatible endpoint, region, env-backed credentials,
//     model catalog with limits/tariff references, capabilities, health
//     policy and budget scope;
//   - the global cloud gate (inference.cloud);
//   - per-project cloud authorization (projects[].cloud);
//   - per-phase ordered candidates (models.<role>.candidates) that reference
//     the catalog;
//   - load-time validation that rejects invalid routes, unknown models and
//     unsafe cloud policies (fail closed, never a silent skip).
//
// Runtime dispatch (actually preferring local and only failing over to an
// authorized cloud provider) is deliberately NOT wired here: it lands with
// the QwenCloud integration (#107), usage capture (#108) and the circuit
// breakers (#111). This ticket defines and validates the configuration
// contract those features build on.

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// InferenceProvider is one entry of the inference.providers catalog: a named
// inference endpoint with its protocol, credential policy, model catalog and
// operating limits. Model candidates (ModelCandidate) reference providers by
// name, so a route is only valid when both the provider and the model exist
// in the catalog.
type InferenceProvider struct {
	// Name uniquely identifies the provider inside the catalog and is the
	// token candidates reference. Pattern: [A-Za-z0-9_-]+.
	Name string `yaml:"name"`
	// Kind is "local" (operator-hosted: Raspberry Pi, Mac Studio, LAN box)
	// or "cloud" (paid remote provider). Cloud providers are subject to the
	// double opt-in gates and the env-backed credential rule.
	Kind string `yaml:"kind"`
	// Protocol is the wire protocol spoken by the endpoint, from the same
	// set the managed Pi registry supports: omlx, ollama, openai, anthropic,
	// openai-compatible, anthropic-compatible.
	Protocol string `yaml:"protocol"`
	// BaseURL is the endpoint URL (OpenAI-compatible, Anthropic-compatible
	// or native). Required for cloud providers; optional for local ones
	// (a local omlx without base_url is the macOS built-in).
	BaseURL string `yaml:"base_url"`
	// Region is an informational deployment region (e.g. "eu-west-1").
	// There is NO default: a region is never hardcoded, it is stated by the
	// operator or left empty.
	Region string `yaml:"region"`
	// APIKey is the credential. Cloud providers require an environment
	// reference (${VAR}); a literal key on a cloud provider rejects the whole
	// config (no hardcoded credentials). Local providers keep the historical
	// free-form behavior.
	APIKey string `yaml:"api_key"`
	// rawAPIKey preserves the pre-expansion YAML value so validateHybrid can
	// tell ${VAR} references from literal keys. Set by ReadConfig; no tags.
	rawAPIKey string
	// CredentialType distinguishes a metered paid API ("paid_api", the
	// default) from subscription/token-plan credentials ("subscription").
	// Subscription credentials are rejected unless Unattended attests that
	// the provider terms expressly permit unattended use: this controller
	// runs unattended 24/7, so an unattested subscription is never used.
	CredentialType string `yaml:"credential_type"`
	// Unattended is the operator attestation for subscription credentials:
	// true = the provider terms expressly permit unattended use. Required
	// (true) for credential_type: subscription; meaningless for paid_api.
	Unattended bool `yaml:"unattended"`
	// TariffReference is an informational pointer to the tariff/pricing
	// page (URL or note). Informational only; usage accounting (#108) does
	// the numeric work.
	TariffReference string `yaml:"tariff_reference"`
	// Capabilities declares what the provider supports, from the enum
	// {chat, thinking, tools, vision}. An unknown value rejects the config.
	Capabilities []string `yaml:"capabilities"`
	// Models is the provider's model catalog. A candidate may only reference
	// a model listed here.
	Models []ProviderModel `yaml:"models"`
	// Health is the per-provider health policy consumed by the health
	// checks / circuit breakers (#111). Validated and stored here; not
	// enforced by this ticket.
	Health ProviderHealth `yaml:"health"`
	// Budget scopes the provider's spend ceiling. Informational until usage
	// capture (#108) lands; negative values reject the config.
	Budget ProviderBudget `yaml:"budget"`
}

// ProviderModel is one catalog entry: a model identity with its limits.
type ProviderModel struct {
	// ID is the model identifier as the endpoint knows it. Required, unique
	// within the provider.
	ID string `yaml:"id"`
	// ContextWindow is the model's context limit in tokens (0 = unset).
	ContextWindow int `yaml:"context_window"`
	// MaxOutputTokens is the output-token cap (0 = provider/Pi default).
	MaxOutputTokens int `yaml:"max_output_tokens"`
	// RequestTimeoutSeconds is the per-request deadline for this model
	// (0 = inherit the provider/global default).
	RequestTimeoutSeconds int `yaml:"request_timeout_seconds"`
	// TariffReference is the per-model pricing pointer (informational).
	TariffReference string `yaml:"tariff_reference"`
}

// ProviderHealth is the per-provider health policy (validated/stored here,
// enforced by #111). Zero values mean "use the documented default".
type ProviderHealth struct {
	ProbeTimeoutSeconds int `yaml:"probe_timeout_seconds"`
	MaxFailures         int `yaml:"max_failures"`
	CooldownSeconds     int `yaml:"cooldown_seconds"`
	// SaturationFailoverSeconds is the EXPLICIT policy for prolonged backend
	// saturation (issue #111): 0 (default) NEVER fails over to cloud for a
	// busy/saturated local backend — transient load keeps the work local.
	// A positive value allows cloud failover only once the backend has been
	// continuously saturated for at least that long.
	SaturationFailoverSeconds int `yaml:"saturation_failover_seconds"`
}

// ProviderBudget scopes a provider's spend ceiling (informational until #108).
type ProviderBudget struct {
	MaxUSDPerMonth float64 `yaml:"max_usd_per_month"`
}

// CloudGate is the GLOBAL cloud authorization (inference.cloud). Default off:
// with Enabled false no configuration may route to a cloud provider — a
// cloud candidate rejects the whole config at load, and no project can opt
// in on its own.
type CloudGate struct {
	Enabled bool `yaml:"enabled"`
	// Budget holds the shared cloud caps (issue #110). The global monthly
	// cap is REQUIRED when the gate is enabled (cloud stays disabled until
	// an explicit finite budget is configured); the remaining caps are
	// optional hard limits, all in USD.
	Budget CloudBudget `yaml:"budget"`
}

// CloudBudget are the optional/required hard caps (USD) enforced at the
// billable-request admission boundary before the request is transmitted.
// Zero values disable the individual cap (except monthly_usd, required
// when the cloud gate is enabled).
type CloudBudget struct {
	MonthlyUSD    float64 `yaml:"monthly_usd"`
	DailyUSD      float64 `yaml:"daily_usd"`
	PerProjectUSD float64 `yaml:"per_project_usd"`
	PerIssueUSD   float64 `yaml:"per_issue_usd"`
	PerRequestUSD float64 `yaml:"per_request_usd"`
}

// ProjectCloud is the per-project cloud authorization (projects[].cloud).
// Both gates must be open: a project may only use cloud providers when
// inference.cloud.enabled is true AND its own cloud.enabled is true. Default
// off for every project, including newly added ones.
type ProjectCloud struct {
	Enabled bool `yaml:"enabled"`
	// Providers optionally narrows authorization to an allowlist of cloud
	// provider names. Empty = every cloud provider the global gate allows.
	// An entry that is not a cloud provider in the catalog rejects the config.
	Providers []string `yaml:"providers"`
	// MaxUSDPerMonth is the project's budget scope for cloud spend
	// (informational until #108). Negative rejects the config.
	MaxUSDPerMonth float64 `yaml:"max_usd_per_month"`
}

// ModelCandidate is one ordered routing candidate for a phase (role).
// Candidates reference the inference.providers catalog by name; the first
// candidate is the preferred route (local-first when the operator orders the
// list that way) and must match the role's declared model. Cloud candidates
// are only valid when both cloud gates authorize them.
type ModelCandidate struct {
	// Provider is the catalog provider name (inference.providers[].name).
	Provider string `yaml:"provider"`
	// Model is the model id inside that provider's catalog.
	Model string `yaml:"model"`
	// Thinking optionally overrides the role's thinking level for this route.
	Thinking string `yaml:"thinking"`
	// MaxTokens optionally overrides the output cap for this route.
	MaxTokens int `yaml:"max_tokens"`
}

// Valid enums for the hybrid inference config.
var (
	providerKinds = map[string]bool{"local": true, "cloud": true}
	// The protocol set mirrors the managed Pi registry's supported providers.
	providerProtocols = map[string]bool{
		"omlx": true, "ollama": true, "openai": true, "anthropic": true,
		"openai-compatible": true, "anthropic-compatible": true,
	}
	credentialTypes         = map[string]bool{"paid_api": true, "subscription": true}
	providerCapabilitiesMap = map[string]bool{"chat": true, "thinking": true, "tools": true, "vision": true}
	// envRefPattern matches a bare ${VAR} or ${VAR:-default} reference — the
	// only credential form a cloud provider may carry.
	envRefPattern = regexp.MustCompile(`^\$\{[A-Za-z_][A-Za-z0-9_]*(:-[^}]*)?\}$`)
)

// validateHybridInference runs all issue #106 load-time validation: the
// provider catalog, the cloud gates, per-project cloud policies and every
// role's candidate list (global and per-project models). It is called from
// validateInferenceAndWorkers so it runs in both legacy and multi-project
// modes, and after ReadConfig has finalized the models (triage/recover
// inheritance) and captured the raw (pre-expansion) credentials.
func validateHybridInference(cfg Config) error {
	providers, err := validateProviderCatalog(cfg.Inference.Providers)
	if err != nil {
		return err
	}
	if err := validateProjectCloudPolicies(cfg, providers); err != nil {
		return err
	}
	// Tariff contract (issue #108): versioned, provider-scoped, non-negative.
	if err := validateTariffs(cfg, providers); err != nil {
		return err
	}
	// Ledger contract (issue #109): explicit billing timezone, sane retention.
	if _, err := cfg.Inference.Ledger.ledgerLocation(); err != nil {
		return fmt.Errorf("inference.ledger.timezone %q is not a valid IANA zone: %w", cfg.Inference.Ledger.Timezone, err)
	}
	if cfg.Inference.Ledger.RetentionDays < 0 {
		return fmt.Errorf("inference.ledger.retention_days must be >= 0 (0 keeps detail forever)")
	}
	// Budget contract (issue #110): enabling cloud requires an explicit
	// finite monthly budget AND configured tariffs — the runaway-spend
	// guard is never opt-out once cloud is allowed. Caps must be >= 0.
	if cfg.Inference.Cloud.Enabled {
		b := cfg.Inference.Cloud.Budget
		if b.MonthlyUSD <= 0 {
			return fmt.Errorf("inference.cloud.enabled requires an explicit finite inference.cloud.budget.monthly_usd (> 0): cloud stays disabled until a budget is configured")
		}
		if len(cfg.Inference.Tariffs) == 0 {
			return fmt.Errorf("inference.cloud.enabled requires configured inference.tariffs: paid models without explicit pricing are never allowed")
		}
		for name, v := range map[string]float64{
			"monthly_usd": b.MonthlyUSD, "daily_usd": b.DailyUSD,
			"per_project_usd": b.PerProjectUSD, "per_issue_usd": b.PerIssueUSD,
			"per_request_usd": b.PerRequestUSD,
		} {
			if v < 0 {
				return fmt.Errorf("inference.cloud.budget.%s must be >= 0", name)
			}
		}
	}
	// Global role candidates (already finalized: ids required, triage/recover
	// inherited, providers auto-detected). Global candidates need only the
	// global gate; per-project narrowing happens at selection/resolution.
	for role, profile := range cfg.Models {
		if err := validateRoleCandidates(cfg, providers, "models."+role, profile.ID, profile.Candidates, nil, false); err != nil {
			return err
		}
		// Adaptive tier contract (issue #126).
		if err := validateModelTiers(cfg, providers, "models."+role, profile.Tiers); err != nil {
			return err
		}
	}
	// Per-project role overrides: cloud candidates additionally require the
	// project's own cloud.enabled opt-in.
	for i, p := range cfg.Projects {
		for role, profile := range p.Models {
			if err := validateRoleCandidates(cfg, providers, fmt.Sprintf("projects[%d] (%s) models.%s", i, p.ID, role), profile.ID, profile.Candidates, p.Cloud, true); err != nil {
				return err
			}
			if err := validateModelTiers(cfg, providers, fmt.Sprintf("projects[%d] (%s) models.%s", i, p.ID, role), profile.Tiers); err != nil {
				return err
			}
		}
	}
	return nil
}

// validateProviderCatalog validates inference.providers and returns the
// catalog keyed by name for candidate resolution.
func validateProviderCatalog(providers []InferenceProvider) (map[string]InferenceProvider, error) {
	catalog := make(map[string]InferenceProvider, len(providers))
	namePattern := regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	for i, p := range providers {
		where := fmt.Sprintf("inference.providers[%d]", i)
		if strings.TrimSpace(p.Name) == "" {
			return nil, fmt.Errorf("%s: name is required", where)
		}
		if !namePattern.MatchString(p.Name) {
			return nil, fmt.Errorf("%s: provider name %q must match [A-Za-z0-9_-]+", where, p.Name)
		}
		if _, dup := catalog[p.Name]; dup {
			return nil, fmt.Errorf("duplicate provider %q (%s)", p.Name, where)
		}
		if !providerKinds[p.Kind] {
			return nil, fmt.Errorf("provider %q: kind must be \"local\" or \"cloud\" (got %q)", p.Name, p.Kind)
		}
		if !providerProtocols[p.Protocol] {
			return nil, fmt.Errorf("provider %q: protocol %q is not supported (use omlx, ollama, openai, anthropic, openai-compatible or anthropic-compatible)", p.Name, p.Protocol)
		}
		if p.Kind == "cloud" && strings.TrimSpace(p.BaseURL) == "" {
			return nil, fmt.Errorf("provider %q: cloud providers require base_url", p.Name)
		}
		if p.BaseURL != "" {
			if err := validateEndpointURL(p.BaseURL); err != nil {
				return nil, fmt.Errorf("provider %q: %w", p.Name, err)
			}
		}
		// Credentials: cloud providers must use environment-backed keys.
		// The pre-expansion value decides: a literal key never passes.
		if p.Kind == "cloud" && p.rawAPIKey != "" && !envRefPattern.MatchString(p.rawAPIKey) {
			return nil, fmt.Errorf("provider %q: cloud api_key must be an environment reference like ${QWEN_API_KEY}; literal credentials are forbidden", p.Name)
		}
		credType := p.CredentialType
		if credType == "" {
			credType = "paid_api"
		}
		if !credentialTypes[credType] {
			return nil, fmt.Errorf("provider %q: credential_type must be \"paid_api\" or \"subscription\" (got %q)", p.Name, p.CredentialType)
		}
		// Subscription credentials are only acceptable with an express
		// attestation that the provider terms permit unattended use: this
		// controller runs unattended, so fail closed otherwise.
		if credType == "subscription" && !p.Unattended {
			return nil, fmt.Errorf("provider %q: subscription credentials are rejected unless unattended: true attests that the provider terms expressly permit unattended use (paid_api is the alternative)", p.Name)
		}
		for _, cap := range p.Capabilities {
			if !providerCapabilitiesMap[cap] {
				return nil, fmt.Errorf("provider %q: unknown capability %q (use chat, thinking, tools or vision)", p.Name, cap)
			}
		}
		if p.Health.ProbeTimeoutSeconds < 0 || p.Health.MaxFailures < 0 || p.Health.CooldownSeconds < 0 || p.Health.SaturationFailoverSeconds < 0 {
			return nil, fmt.Errorf("provider %q: health limits must not be negative", p.Name)
		}
		if p.Budget.MaxUSDPerMonth < 0 {
			return nil, fmt.Errorf("provider %q: budget.max_usd_per_month must not be negative", p.Name)
		}
		modelIDs := map[string]bool{}
		for j, m := range p.Models {
			mWhere := fmt.Sprintf("provider %q models[%d]", p.Name, j)
			if strings.TrimSpace(m.ID) == "" {
				return nil, fmt.Errorf("%s: id is required", mWhere)
			}
			if modelIDs[m.ID] {
				return nil, fmt.Errorf("%s: duplicate model %q", mWhere, m.ID)
			}
			modelIDs[m.ID] = true
			if m.ContextWindow < 0 || m.MaxOutputTokens < 0 || m.RequestTimeoutSeconds < 0 {
				return nil, fmt.Errorf("%s: context_window, max_output_tokens and request_timeout_seconds must not be negative", mWhere)
			}
		}
		catalog[p.Name] = p
	}
	return catalog, nil
}

// validateProjectCloudPolicies enforces the cloud gates: a project may opt in
// only when the global gate is open, its allowlist may only name cloud
// providers that exist in the catalog, and its budget must be sane.
func validateProjectCloudPolicies(cfg Config, catalog map[string]InferenceProvider) error {
	for i, p := range cfg.Projects {
		pc := p.Cloud
		if pc == nil {
			continue
		}
		if pc.Enabled && !cfg.Inference.Cloud.Enabled {
			return fmt.Errorf("projects[%d] (%s): cloud.enabled requires inference.cloud.enabled: true (the global cloud gate is off)", i, p.ID)
		}
		if pc.MaxUSDPerMonth < 0 {
			return fmt.Errorf("projects[%d] (%s): cloud.max_usd_per_month must not be negative", i, p.ID)
		}
		seen := map[string]bool{}
		for j, name := range pc.Providers {
			if seen[name] {
				return fmt.Errorf("projects[%d] (%s): duplicate cloud provider %q in allowlist", i, p.ID, name)
			}
			seen[name] = true
			prov, ok := catalog[name]
			if !ok {
				return fmt.Errorf("projects[%d] (%s): cloud.providers[%d] references unknown provider %q", i, p.ID, j, name)
			}
			if prov.Kind != "cloud" {
				return fmt.Errorf("projects[%d] (%s): cloud.providers may only list cloud providers; %q is kind %q", i, p.ID, name, prov.Kind)
			}
		}
	}
	return nil
}

// validateRoleCandidates validates one role's ordered candidate list: every
// candidate must be a known route (provider + model in the catalog), the
// model must be allowed, the first candidate must be the role's declared
// primary, and cloud candidates must pass the cloud gates. where labels the
// offending location; for a project override (isProject) cloud candidates
// additionally require the project's own cloud.enabled opt-in.
func validateRoleCandidates(cfg Config, catalog map[string]InferenceProvider, where, primaryID string, candidates []ModelCandidate, cloud *ProjectCloud, isProject bool) error {
	return validateRoleCandidatesForPlatform(cfg, catalog, where, primaryID, candidates, cloud, isProject, detectPlatform())
}

// validateRoleCandidatesForPlatform is validateRoleCandidates with an
// injectable platform string so the omlx platform guard is testable on any
// host (load-time validation always uses detectPlatform()).
func validateRoleCandidatesForPlatform(cfg Config, catalog map[string]InferenceProvider, where, primaryID string, candidates []ModelCandidate, cloud *ProjectCloud, isProject bool, platform string) error {
	if len(candidates) == 0 {
		return nil
	}
	mac := isMacPlatform(platform)
	for i, c := range candidates {
		cWhere := fmt.Sprintf("%s candidates[%d]", where, i)
		prov, ok := catalog[c.Provider]
		if !ok {
			return fmt.Errorf("%s: unknown provider %q (not in inference.providers)", cWhere, c.Provider)
		}
		known := false
		for _, m := range prov.Models {
			if m.ID == c.Model {
				known = true
				break
			}
		}
		if !known {
			return fmt.Errorf("%s: unknown model %q for provider %q (not in its catalog)", cWhere, c.Model, c.Provider)
		}
		if !cfg.ModelAllowed(c.Model) {
			return fmt.Errorf("%s: model %q is not in allowed_models", cWhere, c.Model)
		}
		if c.Thinking != "" {
			switch c.Thinking {
			case "off", "minimal", "low", "medium", "high", "xhigh", "max":
			default:
				return fmt.Errorf("%s: thinking is invalid: %q", cWhere, c.Thinking)
			}
		}
		if c.MaxTokens < 0 {
			return fmt.Errorf("%s: max_tokens must not be negative", cWhere)
		}
		// Platform guard for local omlx routes, mirroring the model-profile
		// rule: a base_url-less omlx is the macOS built-in and cannot run
		// on any other host.
		if prov.Protocol == "omlx" && prov.BaseURL == "" && !mac {
			return fmt.Errorf("%s: provider %q is omlx without base_url (macOS-only); on this host set base_url to your remote endpoint or choose another provider", cWhere, c.Provider)
		}
		if prov.Kind == "cloud" {
			if !cfg.Inference.Cloud.Enabled {
				return fmt.Errorf("%s: routes to cloud provider %q but inference.cloud.enabled is false (cloud is disabled by default; enable it explicitly to authorize cloud routing)", cWhere, c.Provider)
			}
			// Project overrides need the project's own opt-in: an absent or
			// disabled cloud block rejects the candidate at load (fail closed).
			if isProject && cloud == nil {
				return fmt.Errorf("%s: routes to cloud provider %q but the project has no cloud.enabled opt-in (projects[].cloud)", cWhere, c.Provider)
			}
			if isProject && !cloud.Enabled {
				return fmt.Errorf("%s: routes to cloud provider %q but the project cloud policy is not enabled (projects[].cloud.enabled)", cWhere, c.Provider)
			}
			if cloud != nil && len(cloud.Providers) > 0 && !containsString(cloud.Providers, c.Provider) {
				return fmt.Errorf("%s: cloud provider %q is not in the project cloud.providers allowlist", cWhere, c.Provider)
			}
		}
	}
	// The first candidate is the preferred route and must be the role's
	// declared primary model (models.<role>.id): candidates order the
	// fallback chain, they never silently replace the primary.
	if candidates[0].Model != primaryID {
		return fmt.Errorf("%s candidates[0]: must match the role's declared model %q (got %q)", where, primaryID, candidates[0].Model)
	}
	return nil
}

// isMacPlatform reports whether the platform string denotes a macOS host
// (the omlx built-in exception).
func isMacPlatform(platform string) bool {
	return platform == "macos-arm64" || platform == "macos-amd64"
}

// validateEndpointURL checks a catalog base_url: http(s) scheme + host.
func validateEndpointURL(baseURL string) error {
	u, err := url.Parse(baseURL)
	if err != nil || u.Host == "" {
		return fmt.Errorf("base_url %q is not a valid URL", baseURL)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("base_url %q must use http or https", baseURL)
	}
	return nil
}

// ResolvedCandidate is a candidate resolved against the provider catalog:
// the concrete route a session would use, with the cloud authorization state
// attached. Cloud candidates are only usable when Authorized is true.
type ResolvedCandidate struct {
	Provider   string // catalog provider name
	Kind       string // local | cloud
	Protocol   string // wire protocol
	BaseURL    string
	Region     string
	Model      string
	Thinking   string
	MaxTokens  int
	Cloud      bool
	Authorized bool // cloud: true only when both gates + allowlist authorize
}

// ResolveRoleCandidates resolves a role's ordered candidate list into
// concrete routes (issue #106). It returns the candidates in configured
// order — local-first when the operator ordered them so — with each cloud
// candidate flagged by whether this config's cloud authorization allows it
// (global gate AND, in multi-project mode, the selected project's gate and
// allowlist). Roles without candidates return nil: legacy single-model
// routing is untouched.
func ResolveRoleCandidates(cfg Config, role string) []ResolvedCandidate {
	profile, ok := cfg.Models[role]
	if !ok || len(profile.Candidates) == 0 {
		return nil
	}
	out := make([]ResolvedCandidate, 0, len(profile.Candidates))
	for _, c := range profile.Candidates {
		// The catalog was validated at load; a missing entry here means the
		// Config was built in memory without validation (tests): surface it
		// as an unauthorized, unresolved route rather than panicking.
		prov, known := providerByName(cfg.Inference.Providers, c.Provider)
		rc := ResolvedCandidate{
			Provider:  c.Provider,
			Model:     c.Model,
			Thinking:  c.Thinking,
			MaxTokens: c.MaxTokens,
		}
		if known {
			rc.Kind = prov.Kind
			rc.Protocol = prov.Protocol
			rc.BaseURL = prov.BaseURL
			rc.Region = prov.Region
		}
		rc.Cloud = known && prov.Kind == "cloud"
		rc.Authorized = !rc.Cloud || cfg.CloudProviderAllowed(c.Provider)
		out = append(out, rc)
	}
	return out
}

// CloudProviderAllowed reports whether the effective config may route to the
// named cloud provider: the global gate is open, and in multi-project mode
// the selected project opted in and (when its allowlist is set) named the
// provider. Local providers are not gated here (they carry no cloud
// authorization requirement).
func (c Config) CloudProviderAllowed(provider string) bool {
	// The runtime operator override (/cloud off, issue #114) can only
	// NARROW access: it never re-enables anything the config gates closed.
	if c.CloudDisabled || !c.Inference.Cloud.Enabled || !c.CloudEnabled {
		return false
	}
	if len(c.CloudProviders) > 0 && !containsString(c.CloudProviders, provider) {
		return false
	}
	return true
}

func providerByName(providers []InferenceProvider, name string) (InferenceProvider, bool) {
	for _, p := range providers {
		if p.Name == name {
			return p, true
		}
	}
	return InferenceProvider{}, false
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
