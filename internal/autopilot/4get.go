package autopilot

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// 4get provider (issue #49 roadmap, issue #58 — phase 2).
//
// The 4get backend is a 4get meta-search instance (the public instance is
// https://4get.ca; self-hosting is supported by the upstream project). The
// contract is bound to the OFFICIAL API documentation (the 4get "API" link:
// https://4get.ca/api.txt) and the upstream source (git.lolcat.ca/lolcat/4get):
//
//	GET <backend_url>/api/v1/web?s=<query>
//
// The optional token ("pass") travels ONLY as the request cookie
// `Cookie: pass=<token>` — the contract's credential transport (verified
// from the source: lib/bot_protection.php reads $_COOKIE["pass"]). It is
// required only on captcha-protected instances; an unauthenticated request
// to such an instance answers HTTP 401. The token never appears in argv,
// disk, or logs.
//
// Verified status semantics: HTTP 401 = missing/expired pass; HTTP 429 =
// rate limited (burst exceeded or invalid pass); any scraper/API error is
// either a non-2xx status or HTTP 200 with a JSON body whose "status" field
// is anything other than "ok" (the documented success marker). Responses are
// bounded (4 MiB read cap) and must be JSON; anything else is a bounded
// "search-unavailable" failure. The API has no result-count parameter, so
// the max_results bound is applied client-side after normalization.
// Failures are classified exactly like SearXNG (searxng.go): timeout ->
// search-timeout, cancellation -> search-canceled (issue #54, terminal),
// 401/403 -> search-auth, everything else -> search-unavailable.

const fourgetResponseMaxBytes = 4 << 20 // 4 MiB response cap

// fourgetProvider implements SearchProvider against a 4get instance.
type fourgetProvider struct {
	baseURL string
	apiKey  string // the 4get "pass" token (optional, instance-dependent)
	client  *http.Client
}

// New4getProvider builds a provider from the instance base URL and the
// optional pass token.
func New4getProvider(baseURL, apiKey string, timeout time.Duration) (*fourgetProvider, error) {
	u, err := url.Parse(baseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("4get backend_url: must be an absolute http(s) URL (got %q)", baseURL)
	}
	if timeout <= 0 {
		timeout = webResearchDefaultTimeout * time.Second
	}
	return &fourgetProvider{
		baseURL: strings.TrimRight(u.String(), "/"),
		apiKey:  apiKey,
		client: &http.Client{
			Timeout: timeout,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= webFetchDefaultMaxRedirects {
					return newFailure(FailureProviderError, "4get redirect budget exhausted (%d redirects)", webFetchDefaultMaxRedirects)
				}
				// Never leak the pass token (or any credential) to a
				// different host.
				if len(via) > 0 && req.URL.Host != via[0].URL.Host {
					req.Header.Del("Cookie")
					req.Header.Del("Authorization")
				}
				return nil
			},
		},
	}, nil
}

// Name identifies the provider in bounded reports.
func (p *fourgetProvider) Name() string { return "4get" }

// fourgetSearchResponse is the verified 4get /api/v1/web response shape
// (the subset used here). All fields may be null; only "status" and "web"
// entries are consumed — the rest (spelling, npt, answer, image, video,
// news, related, thumb, sublink, table) are intentionally ignored.
type fourgetSearchResponse struct {
	Status string `json:"status"`
	Web    []struct {
		Title       string `json:"title"`
		Description string `json:"description"`
		URL         string `json:"url"`
	} `json:"web"`
}

// Search performs one bounded JSON search on the instance.
func (p *fourgetProvider) Search(ctx context.Context, q SearchQuery) ([]SearchHit, error) {
	maxResults := q.MaxResults
	if maxResults <= 0 {
		maxResults = webResearchDefaultMaxResults
	}
	if maxResults > webResearchMaxResultsLimit {
		maxResults = webResearchMaxResultsLimit
	}
	params := url.Values{}
	params.Set("s", q.Query)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.baseURL+"/api/v1/web?"+params.Encode(), nil)
	if err != nil {
		return nil, newFailure(FailureSearchUnavailable, "4get: invalid request: %s", boundedError(err))
	}
	// Contract-verified credential transport: the optional "pass" token
	// travels ONLY as a request cookie.
	if p.apiKey != "" {
		req.Header.Set("Cookie", "pass="+p.apiKey)
	}
	req.Header.Set("Accept", "application/json")

	res, err := p.client.Do(req)
	if err != nil {
		return nil, classify4getSearchError(err)
	}
	defer res.Body.Close()

	body, readErr := io.ReadAll(io.LimitReader(res.Body, int64(fourgetResponseMaxBytes)+1))
	if readErr != nil {
		return nil, classify4getSearchError(fmt.Errorf("reading 4get response: %w", readErr))
	}
	if len(body) > fourgetResponseMaxBytes {
		return nil, newFailure(FailureSearchUnavailable, "4get response exceeds %d bytes", fourgetResponseMaxBytes)
	}

	switch res.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		// Verified: HTTP 401 is the instance's missing/expired-pass
		// answer; 403 is the fixed auth class for the chain.
		return nil, newFailure(FailureSearchAuth, "4get HTTP %d (pass rejected or missing)", res.StatusCode)
	case http.StatusTooManyRequests:
		// Issue #60: carry the server's bounded Retry-After hint (the guard
		// clamps it to retry_after_max_seconds).
		fe := newFailure(FailureSearchUnavailable, "4get HTTP 429 (rate limited)")
		fe.retryAfter = parseRetryAfter(res.Header.Get("Retry-After"), time.Now())
		return nil, fe
	default:
		if res.StatusCode < 200 || res.StatusCode >= 300 {
			return nil, newFailure(FailureSearchUnavailable, "4get HTTP %d", res.StatusCode)
		}
	}

	contentType := res.Header.Get("Content-Type")
	if !strings.Contains(contentType, "json") {
		return nil, newFailure(FailureSearchUnavailable, "4get returned non-JSON content (%s)", contentType)
	}

	var parsed fourgetSearchResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, newFailure(FailureSearchUnavailable, "4get JSON parse failed: %s", boundedError(err))
	}

	// Documented success marker: anything other than "ok" is a failure,
	// even at HTTP 200. The status string is server-provided, intended to
	// be surfaced, and bounded by newFailure — never raw body echo.
	if parsed.Status != "ok" {
		return nil, newFailure(FailureSearchUnavailable, "4get status %q", parsed.Status)
	}

	hits := make([]SearchHit, 0, len(parsed.Web))
	for _, r := range parsed.Web {
		if r.URL == "" {
			continue // null/absent URLs normalize to "" — dropped
		}
		hits = append(hits, SearchHit{
			URL:      r.URL,
			Title:    r.Title,
			Snippet:  r.Description,
			Provider: p.Name(),
		})
		if len(hits) >= maxResults {
			break // the API has no count parameter: clamp client-side
		}
	}
	return hits, nil
}

// classify4getSearchError maps a search-backend transport error to the
// bounded research failure class (mirrors searxng.go classifySearchError).
func classify4getSearchError(err error) error {
	if err == nil {
		return nil
	}
	var fe *failureError
	if errors.As(err, &fe) {
		return err // already typed (redirect budget)
	}
	var certErr *x509.UnknownAuthorityError
	if errors.As(err, &certErr) {
		return newFailure(FailureSearchUnavailable, "4get tls verification failed: %s", boundedError(err))
	}
	if errors.Is(err, context.Canceled) {
		return newFailure(FailureSearchCanceled, "4get request canceled")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return newFailure(FailureSearchTimeout, "4get request timed out")
	}
	msg := err.Error()
	if strings.Contains(msg, "timeout") || strings.Contains(msg, "deadline") {
		return newFailure(FailureSearchTimeout, "4get request timed out: %s", boundedError(err))
	}
	return newFailure(FailureSearchUnavailable, "4get unreachable: %s", boundedError(err))
}
