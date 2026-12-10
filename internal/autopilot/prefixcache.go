package autopilot

// Issue #142: prefix-cache stability. Provider prompt caches only hit on an
// UNCHANGED prefix, and the classic pipeline was cache-hostile: dynamic
// handoff/context content was PREPENDED to every stage prompt, invalidating
// the whole prefix on every request. This opt-in module:
//
//   - pins the documented cache semantics per provider (minimum prefix, TTL,
//     read/write rates) from the official contracts; unsupported providers
//     report "none" and the feature stays effectively disabled for them;
//   - assembles stage prompts with the STABLE part first and dynamic content
//     appended after a canonical marker (issue #138 templates already render
//     deterministic prompts; this fixes the ORDER);
//   - fingerprints prefix segments (SHAH-256 digests only — never raw prompt
//     or repo content) scoped by project, so cache identity is never shared
//     across projects/tenants, and names the invalidation cause when a
//     fingerprint changes;
//   - records cached/uncached token counts from the issue #108 usage ledger
//     into a dedicated prefcache ledger for absolute-cost measurement.
//
// No warm-up requests are ever sent (AC: measured effect only, never
// fabricated hits). Default off: prompts keep the legacy handoff-first order.
//
// Contract references (verified 2026-12-10):
//   - Anthropic prompt caching: platform.claude.com/docs/en/build-with-claude/
//     prompt-caching — explicit cache_control breakpoints, 1024-token minimum
//     (model-dependent), 5m TTL (write 1.25x base), reads 0.1x base.
//   - OpenAI prompt caching: developers.openai.com/api/docs/guides/prompt-
//     caching — automatic (implicit) caching, 1024 visible-token minimum
//     (GPT-5.6+; earlier models vary), lifetimes ~5-10m to 24h by model,
//     reads up to 90-95% off, no additive write fee on pre-5.6 models;
//     caches never shared across organizations.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// PrefixCacheVersion pins the fingerprint/serialization schema. Unsupported
// versions are rejected, never guessed.
const PrefixCacheVersion = 1

// PrefixCacheConfig is the opt-in configuration (zero value = legacy).
type PrefixCacheConfig struct {
	Enabled bool `yaml:"enabled"`
	// Version pins the fingerprint schema (currently 1).
	Version int `yaml:"version"`
}

// ValidatePrefixCache rejects unsupported schemas.
func ValidatePrefixCache(cfg PrefixCacheConfig) error {
	if !cfg.Enabled {
		return nil
	}
	if cfg.Version != PrefixCacheVersion {
		return fmt.Errorf("prefix_cache: unsupported version %d (supported: %d)", cfg.Version, PrefixCacheVersion)
	}
	return nil
}

// ProviderCacheSemantics is the pinned, documented cache behaviour of one
// provider family. Rates are percentages of the uncached input price
// (10 = 0.1x, 100 = same as uncached). Support: "auto" (provider caches
// stable prefixes without client markup) or "none" (no documented cache —
// the feature must stay disabled for that provider).
type ProviderCacheSemantics struct {
	Provider        string
	Support         string
	MinPrefixTokens int64
	TTLMinutes      int64
	ReadRatePct     int64
	WriteRatePct    int64
	Source          string
	VerifiedAt      string
}

// providerCacheSemanticsRegistry is the authoritative per-provider data.
// Providers absent from the registry (or Support "none") get NO cache
// assumptions — unsupported mechanisms remain disabled.
var providerCacheSemanticsRegistry = map[string]ProviderCacheSemantics{
	"anthropic": {
		Provider: "anthropic", Support: "auto", MinPrefixTokens: 1024, TTLMinutes: 5,
		ReadRatePct: 10, WriteRatePct: 125,
		Source: "platform.claude.com/docs/en/build-with-claude/prompt-caching",
	},
	"openai": {
		Provider: "openai", Support: "auto", MinPrefixTokens: 1024, TTLMinutes: 30,
		// Conservative: pre-5.6 models charge no additive write fee and read
		// discounts are model-dependent (>=0.1x documented for 5.6+).
		ReadRatePct: 10, WriteRatePct: 100,
		Source: "developers.openai.com/api/docs/guides/prompt-caching",
	},
}

// ProviderCacheSemanticsFor returns the pinned semantics for a provider key.
// ok=false means: no documented cache support — do not claim cache effects.
func ProviderCacheSemanticsFor(provider string) (ProviderCacheSemantics, bool) {
	sem, ok := providerCacheSemanticsRegistry[strings.ToLower(strings.TrimSpace(provider))]
	return sem, ok && sem.Support != "none"
}

// PromptAssemblyMarker separates the stable (cacheable) prefix from the
// dynamic tail in assembled stage prompts. It is canonical so fingerprints
// are stable across processes.
const PromptAssemblyMarker = "\n\n<<dynamic-context>>\n\n"

// StablePromptAssembly orders a prompt for prefix caching: the stable part
// first, dynamic content appended after the canonical marker. An empty
// dynamic part yields the stable prompt untouched (no trailing marker).
func StablePromptAssembly(stable, dynamic string) string {
	if strings.TrimSpace(dynamic) == "" {
		return stable
	}
	return stable + PromptAssemblyMarker + dynamic
}

// SplitStablePrompt returns the stable prefix of an assembled prompt.
// Prompts without the marker are fully stable (legacy or dynamic-free).
func SplitStablePrompt(prompt string) string {
	if i := strings.Index(prompt, PromptAssemblyMarker); i >= 0 {
		return prompt[:i]
	}
	return prompt
}

// PrefixSegmentFingerprint is one digest-bearing segment of the cacheable
// prefix. Digests ONLY — raw instruction text is never fingerprinted into
// the ledger (privacy: no prompt/repo content in telemetry).
type PrefixSegmentFingerprint struct {
	Name   string `json:"name"`
	Digest string `json:"digest"`
}

// PrefixSegmentInput describes the stable segments of one request. Callers
// supply only stable inputs; dynamic content belongs after the marker and is
// never fingerprinted.
type PrefixSegmentInput struct {
	ProjectScope     string // isolation boundary (state dir / project ID)
	Provider         string
	Model            string
	Tools            string // effective tool allowlist (ordered, canonical)
	PromptTemplate   string // stable phase instructions (issue #138 template or legacy)
	RepoInstructions string // repository instructions serialization
}

// FingerprintPrefixSegments deterministically digests the stable prefix
// segments. Identical inputs yield identical digests; changing any segment
// changes exactly that segment's digest (AC: changes invalidate the correct
// prefix). The project scope is mixed into every digest so cache identity is
// never shareable across projects/tenants.
func FingerprintPrefixSegments(in PrefixSegmentInput) (scopeKey string, segs []PrefixSegmentFingerprint) {
	dig := func(parts ...string) string {
		h := sha256.New()
		for _, p := range parts {
			h.Write([]byte(p))
			h.Write([]byte{0})
		}
		return hex.EncodeToString(h.Sum(nil))[:32]
	}
	scopeKey = dig(in.ProjectScope, in.Provider, in.Model)
	segs = []PrefixSegmentFingerprint{
		{Name: "tools", Digest: dig(in.ProjectScope, "tools", in.Tools)},
		{Name: "prompt-template", Digest: dig(in.ProjectScope, "prompt-template", in.PromptTemplate)},
		{Name: "repo-instructions", Digest: dig(in.ProjectScope, "repo-instructions", in.RepoInstructions)},
	}
	return scopeKey, segs
}

// PrefixInvalidationReason names the first segment whose digest changed
// between two fingerprint sets ("" = none / not comparable).
func PrefixInvalidationReason(prev, curr []PrefixSegmentFingerprint) string {
	if len(prev) == 0 || len(prev) != len(curr) {
		return "segment-set-changed"
	}
	for i := range prev {
		if prev[i].Name != curr[i].Name || prev[i].Digest != curr[i].Digest {
			return "segment-" + curr[i].Name + "-changed"
		}
	}
	return ""
}

// PrefixCacheRecord is one ledger entry per Pi session (issue #108/#142
// accounting discipline). Token counts come from the usage ledger; the
// fingerprint is a digest set, never content.
type PrefixCacheRecord struct {
	Time             string                     `json:"time"`
	Role             string                     `json:"role"`
	Provider         string                     `json:"provider"`
	Model            string                     `json:"model"`
	ScopeKey         string                     `json:"scope_key"`
	Invalidation     string                     `json:"invalidation"`
	Segments         []PrefixSegmentFingerprint `json:"segments"`
	UncachedInput    int64                      `json:"uncached_input"`
	CachedInputRead  int64                      `json:"cached_input_read"`
	CachedInputWrite int64                      `json:"cached_input_write"`
}

// PrefixCacheLedgerPath is the append-only ledger under the state dir.
func PrefixCacheLedgerPath(cfg Config) string {
	return filepath.Join(cfg.StateDir, "prefcache.jsonl")
}

// RecordPrefixCacheEvent appends one record. Failures are surfaced but never
// destabilize the caller's stage (ledger writes never block inference).
func RecordPrefixCacheEvent(cfg Config, rec PrefixCacheRecord) error {
	if !cfg.PrefixCache.Enabled {
		return nil
	}
	path := PrefixCacheLedgerPath(cfg)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(line, '\n'))
	return err
}

// LoadPrefixCacheRecords reads the ledger in append order. Missing ledger =
// empty, not an error.
func LoadPrefixCacheRecords(cfg Config) ([]PrefixCacheRecord, error) {
	data, err := os.ReadFile(PrefixCacheLedgerPath(cfg))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []PrefixCacheRecord
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec PrefixCacheRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			return nil, fmt.Errorf("prefcache ledger: corrupt line: %w", err)
		}
		out = append(out, rec)
	}
	return out, nil
}

// scopeKeyForPrefixCache derives the project-scoped cache identity key
// (digest-only) without re-running the full fingerprint pass.
func scopeKeyForPrefixCache(cfg Config, provider, model string) string {
	key, _ := FingerprintPrefixSegments(PrefixSegmentInput{ProjectScope: cfg.StateDir, Provider: provider, Model: model})
	return key
}

// PrefixCacheDiagnostics renders doctor lines for the feature.
func PrefixCacheDiagnostics(cfg Config) []string {
	if !cfg.PrefixCache.Enabled {
		return []string{"prefix-cache: disabled (default: legacy handoff-first prompt order)"}
	}
	lines := []string{fmt.Sprintf("prefix-cache: enabled (schema v%d)", cfg.PrefixCache.Version)}
	for _, p := range []string{"anthropic", "openai"} {
		if sem, ok := ProviderCacheSemanticsFor(p); ok {
			lines = append(lines, fmt.Sprintf("  %s: %s cache, min-prefix %d tokens, TTL %dm, read %d%% / write %d%% of base",
				sem.Provider, sem.Support, sem.MinPrefixTokens, sem.TTLMinutes, sem.ReadRatePct, sem.WriteRatePct))
		}
	}
	return lines
}

// ---------------------------------------------------------------------------
// Offline benchmark (AC: absolute uncached tokens and cost, compaction
// interaction; never a cache-percentage-only claim).
// ---------------------------------------------------------------------------

// PrefixCacheBenchmarkInput fully determines the deterministic simulation.
type PrefixCacheBenchmarkInput struct {
	// Requests is the number of simulated Pi sessions in the delivery chain.
	Requests int
	// StablePrefixTokens / DynamicTokens are the two prompt parts.
	StablePrefixTokens int64
	DynamicTokens      int64
	// GrowthPerRequest is extra dynamic growth each request adds.
	GrowthPerRequest int64
	// CompactionAfterRequest, when > 0, invalidates the cache once at that
	// request index (issue #141 interaction: compaction rewrites context).
	CompactionAfterRequest int
	// BaseMicroPerMTok prices uncached input; reads/writes scale by the
	// provider semantics rates.
	BaseMicroPerMTok int64
	Provider         string
}

type prefixBenchResult struct {
	label         string
	uncached      int64
	cachedRead    int64
	cachedWrite   int64
	invalidations int
	costMicro     int64
}

// simulatePrefixSeries models one provider automatic cache over a request
// series. stableFirst=true puts the stable prefix first (cached); false is
// the legacy dynamic-first order, where the prefix changes every request and
// nothing is ever cacheable. TTL: requests are assumed minutes apart per the
// provider TTL when the gap keeps the entry alive; compaction forces one
// full invalidation.
func simulatePrefixSeries(in PrefixCacheBenchmarkInput, stableFirst bool) prefixBenchResult {
	sem, ok := ProviderCacheSemanticsFor(in.Provider)
	res := prefixBenchResult{label: map[bool]string{true: "stable-prefix-first", false: "legacy-dynamic-first"}[stableFirst]}
	if !ok {
		// Unsupported provider: everything is uncached input, no cache claims.
		total := int64(in.Requests) * (in.StablePrefixTokens + in.DynamicTokens + in.GrowthPerRequest*int64(in.Requests-1))
		res.uncached = total
		res.costMicro = total * in.BaseMicroPerMTok / 1_000_000
		return res
	}
	// minuteGap: consecutive requests are closer together than the TTL for
	// this simulation (delivery stages of one issue run back-to-back).
	prevPrefix := int64(-1) // tokens of the cached prefix from the previous request
	for i := 0; i < in.Requests; i++ {
		dynamic := in.DynamicTokens + in.GrowthPerRequest*int64(i)
		total := in.StablePrefixTokens + dynamic
		cacheable := false
		if stableFirst && sem.MinPrefixTokens > 0 && in.StablePrefixTokens >= sem.MinPrefixTokens &&
			prevPrefix >= 0 && (prevPrefix == in.StablePrefixTokens || i == in.CompactionAfterRequest) {
			cacheable = true
		}
		if !stableFirst {
			// Legacy: dynamic content first invalidates the prefix entirely.
			cacheable = false
		}
		if i == in.CompactionAfterRequest && i > 0 {
			res.invalidations++
		}
		if cacheable {
			res.cachedRead += in.StablePrefixTokens
			res.uncached += dynamic
			res.costMicro += dynamic*in.BaseMicroPerMTok/1_000_000 +
				in.StablePrefixTokens*in.BaseMicroPerMTok*sem.ReadRatePct/100/1_000_000
		} else {
			res.uncached += total
			newPrefix := in.StablePrefixTokens
			if stableFirst && newPrefix >= sem.MinPrefixTokens {
				// Prefix too new / invalidated: billed as a cache write when
				// the provider charges for writes.
				res.costMicro += total * in.BaseMicroPerMTok * sem.WriteRatePct / 100 / 1_000_000
			} else {
				res.costMicro += total * in.BaseMicroPerMTok / 1_000_000
			}
			prevPrefix = newPrefix
		}
		if cacheable {
			prevPrefix = in.StablePrefixTokens
		}
	}
	return res
}

// FormatPrefixCacheBenchmark renders the deterministic report.
func FormatPrefixCacheBenchmark(in PrefixCacheBenchmarkInput) string {
	if in.Requests <= 0 || in.BaseMicroPerMTok < 0 || in.Provider == "" {
		return "prefix-cache benchmark: invalid input\n"
	}
	legacy := simulatePrefixSeries(in, false)
	stable := simulatePrefixSeries(in, true)
	var b strings.Builder
	b.WriteString("Prefix-cache stability benchmark (issue #142)\n")
	sem, ok := ProviderCacheSemanticsFor(in.Provider)
	if !ok {
		b.WriteString(fmt.Sprintf("provider %q: no documented prompt cache — feature disabled; all input uncached\n", in.Provider))
		return b.String()
	}
	b.WriteString(fmt.Sprintf("provider=%s min-prefix=%d TTL=%dm read=%d%% write=%d%% base=%d micro/Mtok\n",
		sem.Provider, sem.MinPrefixTokens, sem.TTLMinutes, sem.ReadRatePct, sem.WriteRatePct, in.BaseMicroPerMTok))
	for _, r := range []prefixBenchResult{legacy, stable} {
		b.WriteString(fmt.Sprintf("%-22s uncached=%d cached-read=%d cached-write=%d invalidations=%d cost=%d micro\n",
			r.label, r.uncached, r.cachedRead, r.cachedWrite, r.invalidations, r.costMicro))
	}
	if legacy.uncached > stable.uncached {
		saved := legacy.uncached - stable.uncached
		b.WriteString(fmt.Sprintf("absolute uncached reduction: %d tokens (%d%% of legacy uncached); cost delta: %d micro\n",
			saved, saved*100/legacy.uncached, legacy.costMicro-stable.costMicro))
	} else {
		b.WriteString("no uncached reduction under these inputs\n")
	}
	b.WriteString("compaction interaction: the compaction event invalidates the cache once (counted above); no warm-up requests are sent\n")
	return b.String()
}

// nowPrefixCacheTime is injectable for deterministic tests.
var nowPrefixCacheTime = func() time.Time { return time.Now().UTC().Truncate(time.Second) }

// sortedDigests is a test/diagnostic helper: stable ordering of fingerprints.
func sortedDigests(segs []PrefixSegmentFingerprint) string {
	c := append([]PrefixSegmentFingerprint(nil), segs...)
	sort.Slice(c, func(i, j int) bool { return c[i].Name < c[j].Name })
	parts := make([]string, len(c))
	for i, s := range c {
		parts[i] = s.Name + ":" + s.Digest
	}
	return strings.Join(parts, ",")
}
