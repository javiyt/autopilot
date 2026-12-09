package autopilot

import (
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strconv"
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

// WebResearchCircuitBreaker holds the per-provider circuit breaker policy
// (issue #60): consecutive transient failures trip the breaker to open
// (fail-fast, no provider call), and after cooldown the breaker admits at
// most half_open_max concurrent half-open probes before re-opening on a
// probe failure or closing on a probe success. All-zero takes the
// documented defaults (only meaningful when the guard is enabled — see
// WebResearch reliability fields).
type WebResearchCircuitBreaker struct {
	// FailureThreshold trips the breaker after this many consecutive
	// transient failures (0 -> default 5; 1..100). Terminal outcomes
	// (search-auth, *_canceled, 404, ...) never count toward the
	// threshold and never reset it.
	FailureThreshold int `yaml:"failure_threshold"`
	// CooldownSeconds is the open duration before a half-open probe is
	// admitted (0 -> default 30; 1..600).
	CooldownSeconds int `yaml:"cooldown_seconds"`
	// HalfOpenMax bounds concurrent half-open probes (0 -> default 1;
	// 1..64, and <= concurrency_limit when both are set). Probes beyond
	// the cap fail fast without a provider call.
	HalfOpenMax int `yaml:"half_open_max"`
}

// WebResearchCache holds the bounded, TTL-based result cache policy
// (issue #61): successful search hits and fetched documents are cached per
// normalized query/URL + provider + project scope, and identical requests
// inside the TTL window are served from the cache without a provider call.
// All-zero disables the cache (byte-identical behavior to pre-#61); when
// enabled, zero sub-fields take the documented defaults (see
// resolveWebResearchCache). State persists to
// <state_dir>/webresearch/cache/cache.json (0600, atomic writes, content-
// free SHA256 keys — never query text or credentials).
type WebResearchCache struct {
	// TTLSeconds is the cache entry lifetime (0 -> default 300; 1..86400).
	TTLSeconds int `yaml:"ttl_seconds"`
	// MaxEntries bounds the number of cached entries (0 -> default 200;
	// 1..10000). Least-recently-used entries are evicted first (oldest
	// last-access, ties broken by key sort).
	MaxEntries int `yaml:"max_entries"`
	// MaxBytes bounds the total cached payload bytes (0 -> default 5 MiB;
	// 1 KiB..50 MiB). Least-recently-used entries are evicted first; an
	// entry larger than the bound is rejected (never cached).
	MaxBytes int `yaml:"max_bytes"`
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
	// Adapters are the explicit, operator-declared trusted JSON API
	// adapters (issue #66): declarative request/response mappings against
	// fixed endpoints (e.g. an internal scraping service). Empty/absent
	// (default) keeps pre-#66 behavior byte-identical. Adapters are GLOBAL
	// config: per-project overrides (#65) inherit them unchanged and can
	// never declare, remove or alter them. Validated fail-closed at load
	// (validateWebResearchAdapters); search-capable adapters join the
	// provider chain after the primary backend, fetch-capable adapters are
	// consulted before the secure fetcher.
	Adapters []WebResearchAdapter `yaml:"adapters"`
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

	// --- Reliability (issue #60): bounded retries, per-provider rate
	// limits and per-provider circuit breakers for web research
	// providers. All-zero (the default) DISABLES the guard: behavior is
	// byte-identical to pre-#60 (no retries, no rate limiting, no breaker,
	// no state file). Setting ANY reliability field activates the guard;
	// zero sub-fields then take the documented defaults (see
	// resolveWebResearchReliability). rate_limit_rps is individually
	// opt-in: 0 disables rate limiting even inside an active guard.
	// Reliability state persists to <state_dir>/webresearch/providers.json
	// (content-free: breaker/rate counters + timestamps only).

	// MaxAttempts caps provider calls per guarded action (search or fetch)
	// (0 -> default 3; 1..10). Retries apply to TRANSIENT classes only
	// (search-timeout, search-unavailable, fetch-timeout, provider-error,
	// fetch-status 429); search-auth and the *_canceled classes are
	// terminal and are never retried.
	MaxAttempts int `yaml:"max_attempts"`
	// RetryBackoffMS is the exponential backoff base in milliseconds
	// (0 -> default 500; 1..60000).
	RetryBackoffMS int `yaml:"retry_backoff_ms"`
	// RetryMaxBackoffMS caps the backoff in milliseconds (0 -> default
	// 15000; 1..60000; >= retry_backoff_ms when both are set).
	RetryMaxBackoffMS int `yaml:"retry_max_backoff_ms"`
	// RetryAfterMaxSeconds bounds a server Retry-After hint in seconds
	// (0 -> default 30; 0..300).
	RetryAfterMaxSeconds int `yaml:"retry_after_max_seconds"`
	// ConcurrencyLimit caps in-flight calls per provider (0 -> default 8;
	// 1..64), half-open probes included.
	ConcurrencyLimit int `yaml:"concurrency_limit"`
	// RateLimitRPS is the per-provider token-bucket rate in requests per
	// second (0 = disabled; 1..10000).
	RateLimitRPS int `yaml:"rate_limit_rps"`
	// CircuitBreaker is the per-provider breaker policy.
	CircuitBreaker WebResearchCircuitBreaker `yaml:"circuit_breaker"`

	// --- Result cache (issue #61): bounded, TTL-based deduplication of
	// successful search/fetch results at the router boundary. All-zero (the
	// default) DISABLES the cache: behavior is byte-identical to pre-#61
	// (no lookups, no state file, no provenance on the report). Setting ANY
	// cache field activates it; zero sub-fields then take the documented
	// defaults (see resolveWebResearchCache). The cache sits OUTSIDE the
	// reliability guard: a cache hit consumes zero budget and zero guard
	// resources. Only successful results are stored — credentials, auth
	// failures (401/403) and non-2xx responses are never cached.
	Cache WebResearchCache `yaml:"cache"`
}

// WebResearchOverride is the per-project web_research override (issue #65).
// It rides on a projects[] entry (Project.WebResearch) and merges OVER the
// global web_research block: every zero field inherits the global value, and
// every set field is an explicit per-project override. The reliability guard
// fields (issue #60) are deliberately NOT overridable — guard/rate-limit
// policy stays global; only the guard's durable state is already per-project
// (each project's own state dir), so concurrent projects never share it.
//
// Security invariant (issue #65 AC-1): a project override can NARROW the
// global security policy but can never silently WIDEN it. resolveProjectWebResearch
// enforces at config load (fail closed, never a silent widening):
//
//   - allowed_roles must be a subset of the global grant;
//   - http_exceptions entries must already be in the global allowlist;
//   - fetch_max_bytes may only LOWER the global fetched-body bound.
type WebResearchOverride struct {
	// Enabled: nil => inherit (global is on). false opts THIS project out
	// of web research (its roles never get the tool); true is accepted only
	// because the global block is enabled (the feature gate stays global).
	Enabled *bool `yaml:"enabled"`
	// AllowedRoles: nil => inherit the global grant; a set list replaces it
	// and must be a subset of the global allowed_roles.
	AllowedRoles []string `yaml:"allowed_roles"`
	// Search overrides the provider slot field-by-field: zero fields inherit
	// the global search block. api_key follows the same ${VAR} raw-capture
	// pattern as the global key (ReadConfig captures rawAPIKey before
	// expansion; the key value itself never reaches argv, disk or logs).
	Search WebResearchSearch `yaml:"search"`
	// MaxResults: 0 => inherit (1..50).
	MaxResults int `yaml:"max_results"`
	// FetchMaxBytes: 0 => inherit; a set value may only LOWER the global
	// bound (never widen the fetched-body cap).
	FetchMaxBytes int `yaml:"fetch_max_bytes"`
	// PerTaskProviderBudget: 0 => inherit (1..100). The per-project budget is
	// the point of the override: each project's research tasks draw on their
	// own budget, never a sibling's.
	PerTaskProviderBudget int `yaml:"per_task_provider_budget"`
	// Fallback: nil => inherit; a set list replaces the global policy and is
	// validated by the same enum (only transient classes; terminal classes
	// and unknown values reject the config).
	Fallback []string `yaml:"fallback"`
	// TimeoutSeconds: 0 => inherit (5..600).
	TimeoutSeconds int `yaml:"timeout_seconds"`
	// HTTPExceptions: nil => inherit; a set list replaces the global allowlist
	// and every entry must already appear in the global list (no new hosts).
	HTTPExceptions []string `yaml:"http_exceptions"`
	// Cache overrides the result-cache policy field-by-field: zero sub-fields
	// inherit the global cache block. Cache/guard state files live under each
	// project's own state dir, so overrides never share cache entries.
	Cache WebResearchCache `yaml:"cache"`
}

// resolveProjectWebResearch merges a project override over the global
// (defaults-applied, validated) web_research block and validates the merged
// result. ov == nil returns the global block unchanged (inherit).
//
// Fail-closed rules (issue #65 AC-1): the global block must be enabled (the
// feature gate is global; projects may only opt out), override integers must
// be non-negative (a negative value is a loud error, never a silently
// dropped one), and the security surfaces (allowed_roles, http_exceptions,
// fetch_max_bytes) may only narrow. The merged block then passes the same
// validateWebResearch rules as a global config.
func resolveProjectWebResearch(global WebResearch, ov *WebResearchOverride) (WebResearch, error) {
	if ov == nil {
		return global, nil
	}
	if !global.Enabled {
		return global, errors.New("web_research: per-project overrides require the global web_research.enabled: true (the feature gate is global; projects may only opt out with enabled: false)")
	}
	// Negative override values are rejected here: the merge treats zero as
	// "inherit", so a negative would otherwise be silently dropped.
	if ov.MaxResults < 0 {
		return global, fmt.Errorf("web_research.max_results: must be >= 0 (0 inherits the global value)")
	}
	if ov.FetchMaxBytes < 0 {
		return global, fmt.Errorf("web_research.fetch_max_bytes: must be >= 0 (0 inherits the global value)")
	}
	if ov.PerTaskProviderBudget < 0 {
		return global, fmt.Errorf("web_research.per_task_provider_budget: must be >= 0 (0 inherits the global value)")
	}
	if ov.TimeoutSeconds < 0 {
		return global, fmt.Errorf("web_research.timeout_seconds: must be >= 0 (0 inherits the global value)")
	}
	if ov.Cache.TTLSeconds < 0 || ov.Cache.MaxEntries < 0 || ov.Cache.MaxBytes < 0 {
		return global, fmt.Errorf("web_research.cache: sub-fields must be >= 0 (0 inherits the global value)")
	}
	merged := global
	if ov.Enabled != nil {
		merged.Enabled = *ov.Enabled
	}
	if ov.AllowedRoles != nil {
		for _, role := range ov.AllowedRoles {
			found := false
			for _, g := range global.AllowedRoles {
				if g == role {
					found = true
					break
				}
			}
			if !found {
				return global, fmt.Errorf("web_research.allowed_roles: project override grants %q, which the global allowed_roles (%s) does not — a project cannot widen role grants beyond the global allowlist", role, strings.Join(global.AllowedRoles, ", "))
			}
		}
		merged.AllowedRoles = ov.AllowedRoles
	}
	if ov.Search.Backend != "" {
		merged.Search.Backend = ov.Search.Backend
	}
	if ov.Search.BackendURL != "" {
		merged.Search.BackendURL = ov.Search.BackendURL
	}
	if ov.Search.APIKey != "" {
		merged.Search.APIKey = ov.Search.APIKey
		merged.Search.rawAPIKey = ov.Search.rawAPIKey
	}
	if ov.MaxResults > 0 {
		merged.MaxResults = ov.MaxResults
	}
	if ov.FetchMaxBytes > 0 {
		if global.FetchMaxBytes > 0 && ov.FetchMaxBytes > global.FetchMaxBytes {
			return global, fmt.Errorf("web_research.fetch_max_bytes: project override %d raises the global bound %d — a project cannot widen the fetched-body cap beyond the global policy", ov.FetchMaxBytes, global.FetchMaxBytes)
		}
		merged.FetchMaxBytes = ov.FetchMaxBytes
	}
	if ov.PerTaskProviderBudget > 0 {
		merged.PerTaskProviderBudget = ov.PerTaskProviderBudget
	}
	if ov.Fallback != nil {
		merged.Fallback = ov.Fallback
	}
	if ov.TimeoutSeconds > 0 {
		merged.TimeoutSeconds = ov.TimeoutSeconds
	}
	if ov.HTTPExceptions != nil {
		for _, exc := range ov.HTTPExceptions {
			found := false
			for _, g := range global.HTTPExceptions {
				if g == exc {
					found = true
					break
				}
			}
			if !found {
				return global, fmt.Errorf("web_research.http_exceptions: project override %q is not in the global allowlist (%s) — a project cannot add plain-http exceptions beyond the global policy", exc, strings.Join(global.HTTPExceptions, ", "))
			}
		}
		merged.HTTPExceptions = ov.HTTPExceptions
	}
	cc := merged.Cache
	if ov.Cache.TTLSeconds > 0 {
		cc.TTLSeconds = ov.Cache.TTLSeconds
	}
	if ov.Cache.MaxEntries > 0 {
		cc.MaxEntries = ov.Cache.MaxEntries
	}
	if ov.Cache.MaxBytes > 0 {
		cc.MaxBytes = ov.Cache.MaxBytes
	}
	merged.Cache = cc
	// The merged block passes the same rules as a global config (ranges,
	// backend allowlist, fallback enum, read-only roles).
	if err := validateWebResearch(merged); err != nil {
		return global, err
	}
	return merged, nil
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

// Reliability defaults (issue #60) — applied when the guard is enabled and
// a sub-field is left zero. Documented in the WebResearch field comments.
const (
	webResearchDefaultMaxAttempts     = 3
	webResearchMaxAttemptsLimit       = 10
	webResearchDefaultRetryBackoffMS  = 500
	webResearchRetryBackoffMSLimit    = 60000
	webResearchDefaultRetryMaxBackoff = 15000 // ms
	webResearchDefaultRetryAfterMax   = 30    // seconds
	webResearchRetryAfterMaxLimit     = 300   // seconds
	webResearchDefaultConcurrency     = 8
	webResearchConcurrencyLimitCap    = 64
	webResearchRateLimitRPSLimit      = 10000
	webResearchDefaultCBThreshold     = 5
	webResearchCBThresholdLimit       = 100
	webResearchDefaultCBCooldown      = 30 // seconds
	webResearchCBCooldownLimit        = 600
	webResearchDefaultCBHalfOpenMax   = 1
	webResearchCBHalfOpenMaxLimit     = 64
)

// Result cache defaults (issue #61) — applied when the cache is enabled and
// a sub-field is left zero. Documented in the WebResearch.Cache field
// comments.
const (
	webResearchDefaultCacheTTL     = 300   // seconds
	webResearchCacheTTLLimit       = 86400 // seconds (1 day)
	webResearchDefaultCacheEntries = 200
	webResearchCacheEntriesLimit   = 10000
	webResearchDefaultCacheBytes   = 5 << 20  // 5 MiB
	webResearchCacheBytesMin       = 1 << 10  // 1 KiB
	webResearchCacheBytesLimit     = 50 << 20 // 50 MiB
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
		exc = strings.TrimSpace(exc)
		// A bare host or host:port only: no scheme, path, query, userinfo
		// or fragment. The optional port must be numeric 1..65535 (issue
		// #67: the allowlist matches the URL's Host, which carries the
		// port -- a host:port entry is the only way to exception a
		// non-default-port endpoint).
		if exc == "" || strings.ContainsAny(exc, "/?#@") {
			return fmt.Errorf("web_research.http_exceptions: %q must be a bare host or host:port without scheme or path", exc)
		}
		if host, port, hasPort := strings.Cut(exc, ":"); hasPort {
			pn, err := strconv.Atoi(port)
			if host == "" || err != nil || pn < 1 || pn > 65535 {
				return fmt.Errorf("web_research.http_exceptions: %q must be a bare host or host:port without scheme or path", exc)
			}
		}
	}
	// Reliability bounds (issue #60): rejected at load like every other
	// web_research field (fail closed, never a silent no-op policy).
	if cfg.MaxAttempts != 0 && (cfg.MaxAttempts < 1 || cfg.MaxAttempts > webResearchMaxAttemptsLimit) {
		return fmt.Errorf("web_research.max_attempts: must be between 0 (default) and %d", webResearchMaxAttemptsLimit)
	}
	if cfg.RetryBackoffMS != 0 && (cfg.RetryBackoffMS < 1 || cfg.RetryBackoffMS > webResearchRetryBackoffMSLimit) {
		return fmt.Errorf("web_research.retry_backoff_ms: must be between 1 and %d (0 takes the default)", webResearchRetryBackoffMSLimit)
	}
	if cfg.RetryMaxBackoffMS != 0 && (cfg.RetryMaxBackoffMS < 1 || cfg.RetryMaxBackoffMS > webResearchRetryBackoffMSLimit) {
		return fmt.Errorf("web_research.retry_max_backoff_ms: must be between 1 and %d (0 takes the default)", webResearchRetryBackoffMSLimit)
	}
	if cfg.RetryBackoffMS > 0 && cfg.RetryMaxBackoffMS > 0 && cfg.RetryMaxBackoffMS < cfg.RetryBackoffMS {
		return fmt.Errorf("web_research.retry_max_backoff_ms: must be >= retry_backoff_ms")
	}
	if cfg.RetryAfterMaxSeconds < 0 || cfg.RetryAfterMaxSeconds > webResearchRetryAfterMaxLimit {
		return fmt.Errorf("web_research.retry_after_max_seconds: must be between 0 and %d", webResearchRetryAfterMaxLimit)
	}
	if cfg.ConcurrencyLimit != 0 && (cfg.ConcurrencyLimit < 1 || cfg.ConcurrencyLimit > webResearchConcurrencyLimitCap) {
		return fmt.Errorf("web_research.concurrency_limit: must be between 1 and %d (0 takes the default)", webResearchConcurrencyLimitCap)
	}
	if cfg.RateLimitRPS != 0 && (cfg.RateLimitRPS < 1 || cfg.RateLimitRPS > webResearchRateLimitRPSLimit) {
		return fmt.Errorf("web_research.rate_limit_rps: must be between 1 and %d (0 disables rate limiting)", webResearchRateLimitRPSLimit)
	}
	cb := cfg.CircuitBreaker
	if cb.FailureThreshold != 0 && (cb.FailureThreshold < 1 || cb.FailureThreshold > webResearchCBThresholdLimit) {
		return fmt.Errorf("web_research.circuit_breaker.failure_threshold: must be between 1 and %d (0 takes the default)", webResearchCBThresholdLimit)
	}
	if cb.CooldownSeconds != 0 && (cb.CooldownSeconds < 1 || cb.CooldownSeconds > webResearchCBCooldownLimit) {
		return fmt.Errorf("web_research.circuit_breaker.cooldown_seconds: must be between 1 and %d (0 takes the default)", webResearchCBCooldownLimit)
	}
	if cb.HalfOpenMax != 0 && (cb.HalfOpenMax < 1 || cb.HalfOpenMax > webResearchCBHalfOpenMaxLimit) {
		return fmt.Errorf("web_research.circuit_breaker.half_open_max: must be between 1 and %d (0 takes the default)", webResearchCBHalfOpenMaxLimit)
	}
	if cb.HalfOpenMax > 0 && cfg.ConcurrencyLimit > 0 && cb.HalfOpenMax > cfg.ConcurrencyLimit {
		return fmt.Errorf("web_research.circuit_breaker.half_open_max: must be <= concurrency_limit")
	}
	// Result cache bounds (issue #61): rejected at load like every other
	// web_research field (fail closed, never a silent no-op policy).
	cc := cfg.Cache
	if cc.TTLSeconds < 0 || cc.TTLSeconds > webResearchCacheTTLLimit {
		return fmt.Errorf("web_research.cache.ttl_seconds: must be between 0 (disabled/default) and %d", webResearchCacheTTLLimit)
	}
	if cc.MaxEntries < 0 || (cc.MaxEntries > 0 && cc.MaxEntries > webResearchCacheEntriesLimit) {
		return fmt.Errorf("web_research.cache.max_entries: must be between 0 (disabled/default) and %d", webResearchCacheEntriesLimit)
	}
	if cc.MaxBytes < 0 ||
		(cc.MaxBytes > 0 && cc.MaxBytes < webResearchCacheBytesMin) ||
		cc.MaxBytes > webResearchCacheBytesLimit {
		return fmt.Errorf("web_research.cache.max_bytes: must be between 0 (disabled/default) and %d", webResearchCacheBytesLimit)
	}
	// JSON API adapters (issue #66): validated fail-closed at load — a bad
	// adapter rejects the whole config, never a silently skipped provider.
	if err := validateWebResearchAdapters(cfg); err != nil {
		return err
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

// webResearchCacheStatePath derives the durable cache location:
// <state_dir>/webresearch/cache/cache.json ("" when the state dir is empty
// — the cache then keeps entries in memory only, like the guard's ledger).
func webResearchCacheStatePath(stateDir string) string {
	if stateDir == "" {
		return ""
	}
	return filepath.Join(stateDir, "webresearch", "cache", "cache.json")
}

// webResearchCacheEnabled reports whether the result cache (issue #61) is
// active: the feature must be enabled AND at least one cache field must be
// set. All-zero cache = disabled = pre-#61 byte-identical behavior (no
// lookups, no state file, no provenance field on the report).
func webResearchCacheEnabled(wr WebResearch) bool {
	if !wr.Enabled {
		return false
	}
	c := wr.Cache
	return c.TTLSeconds != 0 || c.MaxEntries != 0 || c.MaxBytes != 0
}

// resolvedCache is the cache config with the documented defaults applied
// (issue #61).
type resolvedCache struct {
	TTL        time.Duration
	MaxEntries int
	MaxBytes   int
}

// resolveWebResearchCache applies the documented defaults to the
// (validated) cache fields; every zero sub-field takes its default.
func resolveWebResearchCache(c WebResearchCache) resolvedCache {
	res := resolvedCache{
		TTL:        webResearchDefaultCacheTTL * time.Second,
		MaxEntries: webResearchDefaultCacheEntries,
		MaxBytes:   webResearchDefaultCacheBytes,
	}
	if c.TTLSeconds > 0 {
		res.TTL = time.Duration(c.TTLSeconds) * time.Second
	}
	if c.MaxEntries > 0 {
		res.MaxEntries = c.MaxEntries
	}
	if c.MaxBytes > 0 {
		res.MaxBytes = c.MaxBytes
	}
	return res
}

// webResearchReliabilityEnabled reports whether the reliability guard
// (issue #60) is active: the feature must be enabled AND at least one
// reliability field must be set. All-zero reliability = guard disabled =
// pre-#60 byte-identical behavior (no retries, no rate limiting, no
// breaker, no state file).
func webResearchReliabilityEnabled(wr WebResearch) bool {
	if !wr.Enabled {
		return false
	}
	return wr.MaxAttempts != 0 || wr.RetryBackoffMS != 0 || wr.RetryMaxBackoffMS != 0 ||
		wr.RetryAfterMaxSeconds != 0 || wr.ConcurrencyLimit != 0 || wr.RateLimitRPS != 0 ||
		wr.CircuitBreaker.FailureThreshold != 0 || wr.CircuitBreaker.CooldownSeconds != 0 ||
		wr.CircuitBreaker.HalfOpenMax != 0
}

// resolvedReliability is the reliability config with the documented
// defaults applied (issue #60).
type resolvedReliability struct {
	MaxAttempts      int
	BaseDelay        time.Duration
	MaxDelay         time.Duration
	RetryAfterMax    time.Duration // 0 = Retry-After waits are clamped to zero
	ConcurrencyLimit int
	RateLimitRPS     int // 0 = rate limiting disabled
	CBThreshold      int
	CBCooldown       time.Duration
	CBHalfOpenMax    int
}

// resolveWebResearchReliability applies the documented defaults to the
// (validated) reliability fields. A zero RetryAfterMaxSeconds alongside an
// otherwise-active guard keeps the literal zero (Retry-After waits clamp to
// zero); every other zero sub-field takes its default.
func resolveWebResearchReliability(wr WebResearch) resolvedReliability {
	res := resolvedReliability{
		MaxAttempts:      webResearchDefaultMaxAttempts,
		BaseDelay:        webResearchDefaultRetryBackoffMS * time.Millisecond,
		MaxDelay:         webResearchDefaultRetryMaxBackoff * time.Millisecond,
		RetryAfterMax:    webResearchDefaultRetryAfterMax * time.Second,
		ConcurrencyLimit: webResearchDefaultConcurrency,
		RateLimitRPS:     0, // individually opt-in
		CBThreshold:      webResearchDefaultCBThreshold,
		CBCooldown:       webResearchDefaultCBCooldown * time.Second,
		CBHalfOpenMax:    webResearchDefaultCBHalfOpenMax,
	}
	if wr.MaxAttempts > 0 {
		res.MaxAttempts = wr.MaxAttempts
	}
	if wr.RetryBackoffMS > 0 {
		res.BaseDelay = time.Duration(wr.RetryBackoffMS) * time.Millisecond
	}
	if wr.RetryMaxBackoffMS > 0 {
		res.MaxDelay = time.Duration(wr.RetryMaxBackoffMS) * time.Millisecond
	}
	if wr.RetryAfterMaxSeconds > 0 {
		res.RetryAfterMax = time.Duration(wr.RetryAfterMaxSeconds) * time.Second
	}
	if wr.ConcurrencyLimit > 0 {
		res.ConcurrencyLimit = wr.ConcurrencyLimit
	}
	if wr.RateLimitRPS > 0 {
		res.RateLimitRPS = wr.RateLimitRPS
	}
	if wr.CircuitBreaker.FailureThreshold > 0 {
		res.CBThreshold = wr.CircuitBreaker.FailureThreshold
	}
	if wr.CircuitBreaker.CooldownSeconds > 0 {
		res.CBCooldown = time.Duration(wr.CircuitBreaker.CooldownSeconds) * time.Second
	}
	if wr.CircuitBreaker.HalfOpenMax > 0 {
		res.CBHalfOpenMax = wr.CircuitBreaker.HalfOpenMax
	}
	return res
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
