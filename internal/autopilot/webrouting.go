package autopilot

import (
	"context"
	"fmt"
	"net/url"
	"strings"
)

// Ordered provider routing (issue #49, issue #52).
//
// The router runs providers sequentially in a deterministic, config-ordered
// chain: the first provider that succeeds (even with an empty result list)
// ends the chain; failures are recorded as bounded entries and the next
// provider is tried. A per-task budget caps the number of provider calls per
// research task (each tool call is one task — the budget is consumed inside
// Search, never on router state, so a long-lived sidecar router is safe
// across many tool calls). There are no retries (AC-6).

// ResearchRouter runs the ordered provider chain plus the secure fetcher.
type ResearchRouter struct {
	providers  []SearchProvider
	fetcher    Fetcher
	maxResults int
	budget     int
}

// NewResearchRouter builds a router from the (validated) web_research
// config. Phase 1 registers exactly one search provider (SearXNG) when a
// backend is configured; the secure fetcher is always available. It fails
// closed: a configured backend that cannot be built is an error, never a
// silently provider-less router.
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
	}
	if cfg.WebResearch.Enabled && cfg.WebResearch.Search.Backend == "searxng" {
		p, err := NewSearXNGProvider(cfg.WebResearch.Search.BackendURL, cfg.WebResearch.Search.APIKey, cfg.WebResearchTimeout())
		if err != nil {
			return nil, fmt.Errorf("web research: %w", err)
		}
		r.providers = append(r.providers, p)
	}
	r.fetcher = newSecureFetcher(cfg.webResearchPolicy())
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

// Search runs the ordered provider chain for one task and returns a bounded
// report. The report is always non-nil; err is non-nil when every provider
// failed (the report then carries every bounded failure).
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
		hits, err := p.Search(ctx, q)
		if err != nil {
			lastErr = err
			report.Failures = append(report.Failures, ResearchFailure{
				Provider: p.Name(),
				Class:    string(failureClassOf(err)),
				Message:  boundedError(err),
			})
			continue
		}
		// Success (even empty) ends the chain — deterministic. Clamp to the
		// configured bound (defense in depth over the provider's own cap).
		report.Results = hits[:min(len(hits), r.maxResults)]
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
	doc, err := r.fetcher.Fetch(ctx, u)
	if err != nil {
		report.Failures = append(report.Failures, ResearchFailure{
			Provider: "fetch",
			Class:    string(failureClassOf(err)),
			Message:  boundedError(err),
		})
		return report, err
	}
	report.Docs = []FetchedDocument{*doc}
	return report, nil
}
