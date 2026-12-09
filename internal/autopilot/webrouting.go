package autopilot

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"time"
)

// Ordered provider routing (issue #49, issue #52, issue #54, issue #60).
//
// The router runs providers sequentially in a deterministic, config-ordered
// chain: the first provider that succeeds (even with an empty result list)
// ends the chain. Failures are recorded as bounded entries plus ordered
// attempt metadata, and the next provider is tried ONLY under the explicit
// fallback policy (issue #54): terminal classes (search-auth, search-canceled)
// always stop the chain, and every other class proceeds only if the operator
// listed it in web_research.fallback — the default (empty) policy is
// fail-closed. A per-task budget caps the number of provider calls per
// research task (each tool call is one task — the budget is consumed inside
// Search, never on router state, so a long-lived sidecar router is safe
// across many tool calls).
//
// Issue #60: when the reliability guard is enabled (any web_research
// reliability field set), each provider call — search backend AND fetcher —
// is wrapped in guard.Run: bounded retries (transient classes only, backoff
// + full jitter), bounded Retry-After, per-provider rate limit, per-provider
// circuit breaker and per-provider concurrency cap. Retries are INTERNAL TO
// ONE PROVIDER CONSULTATION: the chain, fallback policy, terminal classes
// and budget semantics above are unchanged (AC-2), and one guarded
// consultation counts as ONE budget unit regardless of its internal retries.

// ResearchRouter runs the ordered provider chain plus the secure fetcher.
type ResearchRouter struct {
	providers  []SearchProvider
	fetcher    Fetcher
	maxResults int
	budget     int
	// camofox holds the camofox backend provider (issue #59) when the
	// active backend is camofox: its NewFetcher replaces the plain-GET
	// secure fetcher for the fetch path.
	camofox *CamofoxProvider
	// fallback holds the failure classes for which the chain proceeds to
	// the next provider (issue #54, explicit fallback policy). Built once
	// in NewResearchRouter from web_research.fallback (validated at config
	// load); empty (the default) is fail-closed. Terminal classes are never
	// honored from this map — Search stops on them before consulting the
	// policy.
	fallback map[ResearchFailureClass]struct{}
	// guard is the reliability guard (issue #60): nil = disabled (all-zero
	// reliability config — pre-#60 behavior byte-identical). When set, it
	// wraps every provider call (search backends and the fetcher).
	guard *ProviderGuard
	// cache is the bounded result cache (issue #61): nil = disabled
	// (all-zero cache config — pre-#61 behavior byte-identical). When set,
	// Search/Fetch consult it BEFORE any provider call (a hit short-
	// circuits: zero budget, zero guard resources) and store successful
	// results after them. The cache sits OUTSIDE the reliability guard.
	cache *ResearchResultCache
	// fetchAdapters holds the fetch-capable JSON API adapters (issue #66)
	// in config order: consulted, in order, BEFORE the secure fetcher —
	// the first mapped document wins; adapter failures are recorded as
	// bounded entries and the fetch falls through to the secure fetcher
	// (the general mechanism), except cancellation, which is terminal.
	// Empty (default) = pre-#66 fetch path, byte-identical.
	fetchAdapters []*jsonAPIAdapter
	// clock drives attempt timestamps and the guard (issue #60 test seam;
	// realClock in production).
	clock Clock
}

// NewResearchRouter builds a router from the (validated) web_research
// config. The single active backend (validates to exactly one of
// "searxng", "4get", "camofox") registers exactly one search provider
// when configured; the secure fetcher is always available, EXCEPT for
// the camofox backend (issue #59), whose fetch path is the provider's own
// browser-orchestrating fetcher (session-isolated tabs, bounded text
// snapshots, tab close on every path). It fails closed: a configured
// backend that cannot be built is an error, never a silently
// provider-less router.
func NewResearchRouter(cfg Config) (*ResearchRouter, error) {
	maxResults := cfg.WebResearch.MaxResults
	if maxResults <= 0 {
		maxResults = webResearchDefaultMaxResults
	}
	budget := cfg.WebResearch.PerTaskProviderBudget
	if budget <= 0 {
		budget = webResearchDefaultProviderBudget
	}

	r := &ResearchRouter{
		maxResults: maxResults,
		budget:     budget,
		providers:  []SearchProvider{},
		fallback:   make(map[ResearchFailureClass]struct{}, len(cfg.WebResearch.Fallback)),
		clock:      realClock{},
	}
	// Explicit fallback policy (issue #54): only validated classes load
	// here (validateWebResearch rejects the rest), so the map stays closed.
	for _, c := range cfg.WebResearch.Fallback {
		r.fallback[ResearchFailureClass(c)] = struct{}{}
	}
	if cfg.WebResearch.Enabled {
		// One active backend per config (single slot); validateWebResearch
		// guarantees the name is one of the allowed set, so an empty
		// backend never reaches the switch.
		switch cfg.WebResearch.Search.Backend {
		case "searxng":
			p, err := NewSearXNGProvider(cfg.WebResearch.Search.BackendURL, cfg.WebResearch.Search.APIKey, cfg.WebResearchTimeout())
			if err != nil {
				return nil, fmt.Errorf("web research: %w", err)
			}
			r.providers = append(r.providers, p)
		case "4get": // issue #58: phase 2 backend
			p, err := New4getProvider(cfg.WebResearch.Search.BackendURL, cfg.WebResearch.Search.APIKey, cfg.WebResearchTimeout())
			if err != nil {
				return nil, fmt.Errorf("web research: %w", err)
			}
			r.providers = append(r.providers, p)
		case "camofox": // issue #59: phase 2 backend (authenticated search + browser fetch)
			p, err := NewCamofoxProvider(cfg.WebResearch.Search.BackendURL, cfg.WebResearch.Search.APIKey, cfg.WebResearchTimeout())
			if err != nil {
				return nil, fmt.Errorf("web research: %w", err)
			}
			r.providers = append(r.providers, p)
			r.camofox = p
		}
	}
	policy := cfg.webResearchPolicy()
	// JSON API adapters (issue #66): operator-declared trusted endpoints
	// join the chain AFTER the primary backend (deterministic config order,
	// same budget/fallback/guard/cache machinery); fetch-capable adapters
	// are collected for the fetch path. Fail closed: an adapter that cannot
	// be built is an error, never a silently dropped provider.
	for i := range cfg.WebResearch.Adapters {
		ad, err := newJSONAPIAdapter(cfg.WebResearch.Adapters[i], cfg.WebResearchTimeout(), policy.MaxBytes)
		if err != nil {
			return nil, fmt.Errorf("web research: %w", err)
		}
		if ad.search != nil {
			r.providers = append(r.providers, ad)
		}
		if ad.fetch != nil {
			r.fetchAdapters = append(r.fetchAdapters, ad)
		}
	}
	// issue #59: the camofox backend fetches through its own
	// browser-orchestrating fetcher (the secure plain-GET fetcher cannot
	// drive the tab lifecycle the issue requires); every other backend
	// keeps the secure fetcher unchanged.
	if r.camofox != nil {
		r.fetcher = r.camofox.NewFetcher(policy.MaxBytes)
	} else {
		r.fetcher = newSecureFetcher(policy)
	}
	// Reliability guard (issue #60): active only when the feature is
	// enabled AND at least one reliability field is set (all-zero config
	// keeps pre-#60 behavior byte-identical). The durable ledger lives
	// under the operator state dir; content-free.
	if webResearchReliabilityEnabled(cfg.WebResearch) {
		statePath := ""
		if cfg.StateDir != "" {
			statePath = filepath.Join(cfg.StateDir, "webresearch", "providers.json")
		}
		r.guard = NewProviderGuard(cfg.WebResearch, statePath, r.clock)
	}
	// Result cache (issue #61): active only when the feature is enabled
	// AND at least one cache field is set (all-zero config keeps pre-#61
	// behavior byte-identical: no lookups, no state file, no provenance).
	// The durable file lives under the per-project state dir
	// (<state_dir>/webresearch/cache/cache.json) and the key mixes in the
	// project id, so projects never share entries or files (AC-5).
	if webResearchCacheEnabled(cfg.WebResearch) {
		r.cache = NewResearchResultCache(cfg.WebResearch.Cache, cfg.SelectedProjectID, webResearchCacheStatePath(cfg.StateDir), r.clock)
	}
	return r, nil
}

// ProviderOrder returns the deterministic provider order (test/doctor seam).
func (r *ResearchRouter) ProviderOrder() []string {
	names := make([]string, 0, len(r.providers))
	for _, p := range r.providers {
		names = append(names, p.Name())
	}
	return names
}

// fallbackAllows reports whether the explicit policy (web_research.fallback)
// permits proceeding to the next provider after a failure of this class.
// The default (empty policy) is fail-closed: nothing falls through.
func (r *ResearchRouter) fallbackAllows(cls ResearchFailureClass) bool {
	_, ok := r.fallback[cls]
	return ok
}

// Search runs the ordered provider chain for one task and returns a bounded
// report. The report is always non-nil; err is non-nil when every provider
// failed (the report then carries every bounded failure). Attempt metadata
// (report.Attempts) records one bounded entry per provider consulted, in
// chain order, plus one "ok" entry for the winning provider on success.
func (r *ResearchRouter) Search(ctx context.Context, q SearchQuery) (*ResearchReport, error) {
	report := &ResearchReport{Query: q.Query, Results: []SearchHit{}}
	if strings.TrimSpace(q.Query) == "" {
		report.Failures = append(report.Failures, ResearchFailure{Provider: "-", Class: string(FailureProviderError), Message: "empty search query"})
		return report, newFailure(FailureProviderError, "empty search query")
	}
	if len(r.providers) == 0 {
		report.Failures = append(report.Failures, ResearchFailure{Provider: "-", Class: string(FailureSearchUnavailable), Message: "no search providers configured"})
		return report, newFailure(FailureSearchUnavailable, "no search providers configured")
	}
	// Result cache (issue #61): consulted after validation, before the
	// provider chain — a hit short-circuits with zero budget and zero
	// guard resources (the guard never sees a cache hit). The key mixes in
	// the producing provider, so a chain consults each member in order and
	// the first live hit wins. A hit report carries cache provenance and
	// NO attempt entries (no provider call was made).
	if r.cache != nil {
		if entry, ok := r.cache.GetSearch(r.ProviderOrder(), q.Query); ok {
			if data, ok := decodeResearchCacheData(entry.Data); ok {
				report.Provider = entry.Provider
				report.Results = data.Hits
				report.Cache = researchCacheProvenance(entry, r.clock)
				return report, nil
			}
		}
	}

	remaining := r.budget // per-task budget (never on router state)
	var lastErr error
	for _, p := range r.providers {
		if remaining <= 0 {
			report.Failures = append(report.Failures, ResearchFailure{
				Provider: p.Name(),
				Class:    string(FailureBudget),
				Message:  "per-task provider budget exhausted",
			})
			continue
		}
		remaining--
		// Issue #60: the guard wraps ONE provider consultation (bounded
		// retries + breaker + rate limit + concurrency gate). The budget
		// unit above is this single consultation, retries included.
		var hits []SearchHit
		do := func(ctx context.Context) error {
			var err error
			hits, err = p.Search(ctx, q)
			return err
		}
		var err error
		if r.guard != nil {
			err = r.guard.Run(ctx, guardActionSearch, p.Name(), do)
		} else {
			err = do(ctx)
		}
		if err != nil {
			lastErr = err
			cls := failureClassOf(err)
			report.Failures = append(report.Failures, ResearchFailure{
				Provider: p.Name(),
				Class:    string(cls),
				Message:  boundedError(err),
			})
			report.Attempts = append(report.Attempts, ResearchAttempt{
				Provider: p.Name(),
				Class:    string(cls),
				At:       researchAttemptTime(r.clock),
			})
			// Terminal classes never fall through (issue #54): a canceled
			// context makes any further attempt fail immediately, and a
			// rejected credential is not transient — retrying other
			// providers is blind retry, never a fallback. This is enforced
			// regardless of the configured policy.
			if cls == FailureSearchCanceled || cls == FailureSearchAuth {
				break
			}
			// Explicit fallback policy: only classes the operator listed in
			// web_research.fallback trigger the next provider; the default
			// (empty) policy is fail-closed.
			if !r.fallbackAllows(cls) {
				break
			}
			continue
		}
		// Success (even empty) ends the chain — deterministic, never a
		// fallback trigger. Drop URL-less hits and clamp to the configured
		// bound (both defense in depth over the provider's own cap).
		report.Provider = p.Name()
		valid := make([]SearchHit, 0, len(hits))
		for _, h := range hits {
			if h.URL == "" {
				continue
			}
			valid = append(valid, h)
		}
		report.Results = valid[:min(len(valid), r.maxResults)]
		report.Attempts = append(report.Attempts, ResearchAttempt{
			Provider: p.Name(),
			Class:    researchAttemptOK,
			At:       researchAttemptTime(r.clock),
		})
		// Result cache (issue #61): store the SUCCESSFUL, clamped result
		// (success includes an empty hit list — issue #53). Best effort:
		// an oversized entry is silently not cached.
		if r.cache != nil {
			r.cache.StoreSearch(p.Name(), q.Query, report.Results)
		}
		return report, nil
	}
	if lastErr == nil {
		lastErr = newFailure(FailureSearchUnavailable, "all web research providers failed")
	}
	return report, fmt.Errorf("all web research providers failed (%d recorded): %w", len(report.Failures), lastErr)
}

// Fetch fetches one URL under the security envelope and returns a bounded
// report. The report is always non-nil; err is non-nil on failure and the
// report carries the bounded failure entry.
func (r *ResearchRouter) Fetch(ctx context.Context, rawURL string) (*ResearchReport, error) {
	report := &ResearchReport{URL: rawURL, Docs: []FetchedDocument{}}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		report.Failures = append(report.Failures, ResearchFailure{Provider: "fetch", Class: string(FailureFetchBlocked), Message: "invalid URL: " + boundedError(err)})
		return report, newFailure(FailureFetchBlocked, "invalid URL: %s", boundedError(err))
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		report.Failures = append(report.Failures, ResearchFailure{Provider: "fetch", Class: string(FailureFetchBlocked), Message: "only absolute http(s) URLs are allowed"})
		return report, newFailure(FailureFetchBlocked, "only absolute http(s) URLs are allowed")
	}
	// Result cache (issue #61): after URL validation, before the fetcher —
	// a hit short-circuits (zero guard resources). The fetch key mixes in
	// the "fetch" provider identity and normalizes the URL (sorted params,
	// no fragment — AC-12).
	if r.cache != nil {
		if entry, ok := r.cache.GetFetch(rawURL); ok {
			if data, ok := decodeResearchCacheData(entry.Data); ok {
				report.Docs = []FetchedDocument{*data.Doc}
				report.Cache = researchCacheProvenance(entry, r.clock)
				return report, nil
			}
		}
	}
	// Fetch-capable JSON API adapters (issue #66): operator-declared fetch
	// endpoints are consulted in config order BEFORE the secure fetcher;
	// the first mapped document wins. Each failure is a bounded entry and
	// the fetch falls through to the next adapter, then to the secure
	// fetcher (the general mechanism — the fetch chain is deterministic,
	// not governed by the search fallback policy, which is search-class
	// only). Cancellation is terminal: a dead context stops the chain.
	// With no adapters configured this loop is a no-op (pre-#66 path,
	// byte-identical).
	var doc *FetchedDocument
	for _, ad := range r.fetchAdapters {
		do := func(ctx context.Context) error {
			var err error
			doc, err = ad.Fetch(ctx, u)
			return err
		}
		var gerr error
		if r.guard != nil {
			gerr = r.guard.Run(ctx, guardActionFetch, "fetch:"+ad.Name(), do)
		} else {
			gerr = do(ctx)
		}
		if gerr == nil {
			break // the adapter produced the document — success ends the chain
		}
		report.Failures = append(report.Failures, ResearchFailure{
			Provider: "fetch:" + ad.Name(),
			Class:    string(failureClassOf(gerr)),
			Message:  boundedError(gerr),
		})
		if failureClassOf(gerr) == FailureFetchCanceled {
			return report, gerr
		}
	}
	// Issue #60: the guard wraps the single fetcher call (bounded retries
	// + breaker + rate limit + concurrency gate, key "fetch").
	if doc == nil {
		do := func(ctx context.Context) error {
			var err error
			doc, err = r.fetcher.Fetch(ctx, u)
			return err
		}
		var err error
		if r.guard != nil {
			err = r.guard.Run(ctx, guardActionFetch, "fetch", do)
		} else {
			err = do(ctx)
		}
		if err != nil {
			report.Failures = append(report.Failures, ResearchFailure{
				Provider: "fetch",
				Class:    string(failureClassOf(err)),
				Message:  boundedError(err),
			})
			return report, err
		}
	}
	report.Docs = []FetchedDocument{*doc}
	// Result cache (issue #61): store the SUCCESSFUL document (2xx only —
	// the fetcher returns a doc only on 2xx; StoreFetch re-checks as
	// defense in depth). Best effort.
	if r.cache != nil {
		r.cache.StoreFetch(rawURL, doc)
	}
	return report, nil
}

// researchCacheProvenance builds the additive cache-hit provenance from a
// cache entry (issue #61, AC-6): the producing provider, the original
// fetch time (entry stored_at) and the hit-serving time, all RFC3339 UTC.
func researchCacheProvenance(e *cacheEntry, c Clock) *CacheProvenance {
	return &CacheProvenance{
		Provider: e.Provider,
		CachedAt: e.StoredAt.UTC().Format(time.RFC3339),
		ServedAt: researchAttemptTime(c),
	}
}

// decodeResearchCacheData decodes a cached payload (issue #61). A missing
// doc (fetch entries always carry one) fails the decode and the router
// falls through to a fresh fetch; a missing hits list normalizes to an
// empty, non-nil slice (wire-identical to a fresh empty success).
func decodeResearchCacheData(data json.RawMessage) (*researchCacheData, bool) {
	var d researchCacheData
	if err := json.Unmarshal(data, &d); err != nil {
		return nil, false
	}
	if d.Doc != nil {
		return &d, true
	}
	if d.Hits == nil {
		d.Hits = []SearchHit{}
	}
	return &d, true
}
