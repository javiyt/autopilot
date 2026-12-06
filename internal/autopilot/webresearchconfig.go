package autopilot

import (
	"fmt"
	"net/url"
	"strings"
	"time"
)

// Native web research (issue #49) — config contract.
//
// web_research is a supervisor-owned research feature: unlike web_search
// (#7), which ships a JS extension that performs the backend call in-process,
// web_research registers a SUPERVISOR-GENERATED entry under the managed
// agent directory whose only job is to POST JSON to a loopback-only Go
// sidecar. The Go supervisor performs search/fetch, applies the security
// envelope (webfetch.go), routes across providers with deterministic
// budgets (webrouting.go), and returns a bounded report (webresearch.go).
//
// The feature is default-off (Enabled=false, zero value) and read-only roles
// only: validation rejects write-capable roles using the SAME role set as
// web_search (allowed: investigate, plan, verify, triage, chat; implement,
// review, local_fix, ci_fix, repository_setup and local_verify are rejected).

// WebResearchSearch holds the provider configuration for native research.
// Phase 1 (MVP) supports the SearXNG backend; phase 2 adds the 4get
// backend (issue #58) and the camofox backend (issue #59) on the same
// single-backend slot.
type WebResearchSearch struct {
	// Backend is the search backend name. Phase 1: "searxng"; phase 2:
	// "4get" (issue #58) or "camofox" (issue #59). One active backend at
	// a time (single slot).
	Backend string `yaml:"backend"`
	// BackendURL is the absolute http(s) endpoint of the backend
	// (e.g. http://127.0.0.1:8080 for a local SearXNG instance,
	// https://4get.ca for the public 4get instance,
	// http://camofox:9377 for a camofox-browser control endpoint).
	BackendURL string `yaml:"backend_url"`
	// APIKey is the credential for the backend, if any. For SearXNG it is
	// an optional API key (Authorization: Bearer); for 4get it is the
	// optional "pass" token (Cookie: pass=<token>) required only on
	// captcha-protected instances; for camofox it is the
	// CAMOFOX_ACCESS_KEY (Authorization: Bearer), required on any
	// camofox-browser server that sets CAMOFOX_ACCESS_KEY (its 403 answer
	// is the authenticated-rejection, classified search-auth). It may
	// reference an operator env var
	// (${VAR}); the raw value is resolved during ReadConfig before
	// expansion, mirroring web_search.api_key. A literal key is injected
	// into the child process env only
	// (PI_AUTOPILOT_WEBRESEARCH_KEY_<BACKEND>), never argv, disk, or logs.
	APIKey string `yaml:"api_key"`
	// rawAPIKey preserves the pre-expansion YAML value so webResearchEnv can
	// tell ${VAR} references (inherited env, never injected) from literal
	// keys (moved to child env). Set by ReadConfig before expansion; no
	// YAML/JSON tags on purpose (mirrors WebSearch.rawAPIKey).
	rawAPIKey string
}

// WebResearch is the native web research feature (issue #49). The zero value
// (Enabled=false) keeps sessions byte-identical to pre-#49 behavior (AC-1).
type WebResearch struct {
	// Enabled gates the whole feature. Default false.
	Enabled bool `yaml:"enabled"`
	// AllowedRoles grants the web_research tool to these read-only roles.
	// validateWebResearch rejects empty grants and write-capable roles.
	AllowedRoles []string `yaml:"allowed_roles"`
	// Search is the provider configuration.
	Search WebResearchSearch `yaml:"search"`
	// MaxResults caps search results per request (0 -> default 8; 1..50).
	MaxResults int `yaml:"max_results"`
	// FetchMaxBytes caps fetched page bodies (0 -> default 1 MiB; 1 KiB..10 MiB).
	FetchMaxBytes int `yaml:"fetch_max_bytes"`
	// PerTaskProviderBudget caps provider calls per research task (0 ->
	// default 5; 1..100).
	PerTaskProviderBudget int `yaml:"per_task_provider_budget"`
	// Fallback is the explicit fallback policy (issue #54): the failure
	// classes for which the provider chain proceeds to the next provider.
	// Empty/absent (default) is fail-closed — any search failure stops the
	// chain. Only search-timeout and search-unavailable are valid entries;
	// search-auth and search-canceled are rejected (the chain always stops
	// on them — credential rejection is not transient, and a canceled
	// context makes any further attempt fail immediately), and any unknown
	// value rejects the whole config at load (fail closed, never a silent
	// no-op policy). External fallback to phase-2 providers (#64/#65) is
	// bound by this same policy.
	Fallback []string `yaml:"fallback"`
	// TimeoutSeconds bounds each search/fetch request (0 -> default 120;
	// 5..600).
	TimeoutSeconds int `yaml:"timeout_seconds"`
	// HTTPExceptions lists hosts explicitly allowed over plain http
	// (bare host or host:port). Every other fetched URL must be https.
	HTTPExceptions []string `yaml:"http_exceptions"`
}

const (
	webResearchDefaultMaxResults     = 8
	webResearchMaxResultsLimit       = 50
	webResearchDefaultFetchMaxBytes  = 1 << 20 // 1 MiB
	webResearchFetchMaxBytesMin      = 1 << 10 // 1 KiB
	webResearchFetchMaxBytesLimit    = 10 << 20
	webResearchDefaultProviderBudget = 5
	webResearchProviderBudgetLimit   = 100
	webResearchDefaultTimeout        = 120 // seconds; matches defaultWebSearchTimeout
	webResearchTimeoutMin            = 5
	webResearchTimeoutMax            = 600
)

// validateWebResearch enforces the web_research contract. Disabled configs
// are always valid (byte-identity, AC-1).
func validateWebResearch(cfg WebResearch) error {
	if !cfg.Enabled {
		return nil
	}
	if len(cfg.AllowedRoles) == 0 {
		return fmt.Errorf("web_research.allowed_roles: at least one role is required when web_research.enabled: true (e.g. [investigate, plan])")
	}
	for _, role := range cfg.AllowedRoles {
		if !webSearchAllowedRoles[role] {
			return fmt.Errorf("web_research.allowed_roles: role %q may not use web research — only read-only roles are allowed: investigate, plan, verify, triage, chat", role)
		}
	}
	if cfg.Search.Backend == "" {
		return fmt.Errorf("web_research.search.backend: required when web_research.enabled: true (supported: \"searxng\", \"4get\", \"camofox\")")
	}
	// Three-value allowlist (phase 1: searxng; phase 2: 4get, issue #58;
	// camofox, issue #59). Anything else is rejected at load — no silent
	// fallback to a default backend.
	if cfg.Search.Backend != "searxng" && cfg.Search.Backend != "4get" && cfg.Search.Backend != "camofox" {
		return fmt.Errorf("web_research.search.backend: unknown backend %q (supported: \"searxng\", \"4get\", \"camofox\")", cfg.Search.Backend)
	}
	if cfg.Search.BackendURL == "" {
		return fmt.Errorf("web_research.search.backend_url: required for backend %q", cfg.Search.Backend)
	}
	u, err := url.Parse(cfg.Search.BackendURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("web_research.search.backend_url: must be an absolute http(s) URL (got %q)", cfg.Search.BackendURL)
	}
	if cfg.MaxResults < 0 || cfg.MaxResults > webResearchMaxResultsLimit {
		return fmt.Errorf("web_research.max_results: must be between 0 (default) and %d", webResearchMaxResultsLimit)
	}
	if cfg.FetchMaxBytes < 0 ||
		(cfg.FetchMaxBytes > 0 && cfg.FetchMaxBytes < webResearchFetchMaxBytesMin) ||
		cfg.FetchMaxBytes > webResearchFetchMaxBytesLimit {
		return fmt.Errorf("web_research.fetch_max_bytes: must be between 0 (default) and %d", webResearchFetchMaxBytesLimit)
	}
	if cfg.PerTaskProviderBudget < 0 ||
		(cfg.PerTaskProviderBudget > 0 && cfg.PerTaskProviderBudget > webResearchProviderBudgetLimit) {
		return fmt.Errorf("web_research.per_task_provider_budget: must be between 0 (default) and %d", webResearchProviderBudgetLimit)
	}
	if cfg.TimeoutSeconds < 0 ||
		(cfg.TimeoutSeconds > 0 && cfg.TimeoutSeconds < webResearchTimeoutMin) ||
		cfg.TimeoutSeconds > webResearchTimeoutMax {
		return fmt.Errorf("web_research.timeout_seconds: must be between 0 (default) and %d", webResearchTimeoutMax)
	}
	for _, exc := range cfg.HTTPExceptions {
		if strings.TrimSpace(exc) == "" || strings.ContainsAny(exc, "/:?#@") {
			return fmt.Errorf("web_research.http_exceptions: %q must be a bare host or host:port without scheme or path", exc)
		}
	}
	// Explicit fallback policy (issue #54): validated enum. Only transient,
	// provider-specific classes may trigger the next provider; terminal
	// classes are recognized and refused by name, unknown values are
	// rejected (the whole config fails to load — no silent no-op).
	for _, f := range cfg.Fallback {
		switch f {
		case string(FailureSearchTimeout), string(FailureSearchUnavailable):
			// operator opt-in: the chain proceeds on these classes
		case string(FailureSearchAuth):
			return fmt.Errorf("web_research.fallback: %q is not configurable — a rejected credential is not transient; the chain always stops on it", f)
		case string(FailureSearchCanceled):
			return fmt.Errorf("web_research.fallback: %q is not configurable — a canceled context makes any further attempt fail immediately; the chain always stops on it", f)
		default:
			return fmt.Errorf("web_research.fallback: unknown class %q (valid values: %s, %s)", f, FailureSearchTimeout, FailureSearchUnavailable)
		}
	}
	return nil
}

// applyWebResearchDefaults fills zero values with the documented defaults.
func applyWebResearchDefaults(cfg *Config) {
	if !cfg.WebResearch.Enabled {
		return
	}
	if cfg.WebResearch.MaxResults == 0 {
		cfg.WebResearch.MaxResults = webResearchDefaultMaxResults
	}
	if cfg.WebResearch.FetchMaxBytes == 0 {
		cfg.WebResearch.FetchMaxBytes = webResearchDefaultFetchMaxBytes
	}
	if cfg.WebResearch.PerTaskProviderBudget == 0 {
		cfg.WebResearch.PerTaskProviderBudget = webResearchDefaultProviderBudget
	}
	if cfg.WebResearch.TimeoutSeconds == 0 {
		cfg.WebResearch.TimeoutSeconds = webResearchDefaultTimeout
	}
}

// WebResearchRoleAllowed reports whether a role is granted the web_research
// tool: the feature must be enabled AND the role must be listed in
// allowed_roles. Write-capable roles can never appear in allowed_roles
// (validateWebResearch rejects them at config load).
func (c Config) WebResearchRoleAllowed(role string) bool {
	if !c.WebResearch.Enabled {
		return false
	}
	for _, r := range c.WebResearch.AllowedRoles {
		if r == role {
			return true
		}
	}
	return false
}

// WebResearchTimeout returns the per-request bound with the default applied.
func (c Config) WebResearchTimeout() time.Duration {
	s := c.WebResearch.TimeoutSeconds
	if s <= 0 {
		s = webResearchDefaultTimeout
	}
	return time.Duration(s) * time.Second
}

// webResearchEnv returns the PI_AUTOPILOT_WEBRESEARCH_* child-environment
// entries: backend identity, endpoint URL, timeout and — only for a literal
// YAML key — the key value itself as PI_AUTOPILOT_WEBRESEARCH_KEY_<BACKEND>.
// ${VAR} references are NOT injected: the referenced variable passes through
// the inherited environment merge in piChildEnv. The key value never appears
// in argv, on disk or in logs (mirrors webSearchEnv).
func webResearchEnv(cfg Config) []string {
	wr := cfg.WebResearch
	if !wr.Enabled {
		return nil
	}
	env := []string{"PI_AUTOPILOT_WEBRESEARCH_BACKEND=" + wr.Search.Backend}
	if wr.Search.BackendURL != "" {
		env = append(env, "PI_AUTOPILOT_WEBRESEARCH_URL="+wr.Search.BackendURL)
	}
	if wr.TimeoutSeconds > 0 {
		env = append(env, fmt.Sprintf("PI_AUTOPILOT_WEBRESEARCH_TIMEOUT_SECONDS=%d", wr.TimeoutSeconds))
	}
	raw := wr.Search.rawAPIKey
	if raw == "" {
		raw = wr.Search.APIKey
	}
	if piEnvRefPattern.MatchString(raw) {
		return env
	}
	if raw != "" {
		env = append(env, webResearchKeyEnvVarName(wr.Search.Backend)+"="+wr.Search.APIKey)
	}
	return env
}

// webResearchKeyEnvVarName derives the child-environment variable that
// carries a literal web_research api_key:
// PI_AUTOPILOT_WEBRESEARCH_KEY_<sanitized backend>.
func webResearchKeyEnvVarName(backend string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(backend) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteRune('_')
		}
	}
	return "PI_AUTOPILOT_WEBRESEARCH_KEY_" + b.String()
}

// webResearchKeySource is the doctor-facing credential source line; it must
// never include the key value.
func webResearchKeySource(cfg Config) string {
	raw := cfg.WebResearch.Search.rawAPIKey
	if raw == "" {
		raw = cfg.WebResearch.Search.APIKey
	}
	if m := piEnvRefPattern.FindStringSubmatch(raw); m != nil {
		return "env: " + m[1]
	}
	if raw != "" {
		return "literal in YAML (child env: " + webResearchKeyEnvVarName(cfg.WebResearch.Search.Backend) + ")"
	}
	return "none"
}
