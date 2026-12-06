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
	"strconv"
	"strings"
	"time"
)

// SearXNG provider (issue #49, issue #50).
//
// The phase-1 search backend is a SearXNG instance with the JSON format
// enabled. The backend URL is operator-declared (web_research.search) and the
// credential, when configured, is sent ONLY as an Authorization header —
// never argv, disk, or logs. Responses are bounded (4 MiB read cap) and must
// be JSON; anything else is a bounded "search-unavailable" failure.
// Failures are classified: timeout -> search-timeout, cancellation ->
// search-canceled (issue #54, terminal), 401/403 -> search-auth, everything
// else -> search-unavailable.

const searxngResponseMaxBytes = 4 << 20 // 4 MiB response cap

// SearXNGProvider implements SearchProvider against a SearXNG instance.
type SearXNGProvider struct {
	baseURL string
	apiKey  string
	client  *http.Client
}

// NewSearXNGProvider builds a provider from the backend URL and credential.
func NewSearXNGProvider(baseURL, apiKey string, timeout time.Duration) (*SearXNGProvider, error) {
	u, err := url.Parse(baseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("searxng backend_url: must be an absolute http(s) URL (got %q)", baseURL)
	}
	if timeout <= 0 {
		timeout = webResearchDefaultTimeout * time.Second
	}
	return &SearXNGProvider{
		baseURL: strings.TrimRight(u.String(), "/"),
		apiKey:  apiKey,
		client: &http.Client{
			Timeout: timeout,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= webFetchDefaultMaxRedirects {
					return newFailure(FailureProviderError, "searxng redirect budget exhausted (%d redirects)", webFetchDefaultMaxRedirects)
				}
				// Never leak the backend credential to a different host.
				if len(via) > 0 && req.URL.Host != via[0].URL.Host {
					req.Header.Del("Authorization")
				}
				return nil
			},
		},
	}, nil
}

// Name identifies the provider in bounded reports.
func (p *SearXNGProvider) Name() string { return "searxng" }

// searxngSearchResponse is the subset of SearXNG's JSON response used here.
type searxngSearchResponse struct {
	Results []struct {
		URL     string  `json:"url"`
		Title   string  `json:"title"`
		Content string  `json:"content"`
		Score   float64 `json:"score"`
	} `json:"results"`
}

// Search performs one bounded JSON search on the instance.
func (p *SearXNGProvider) Search(ctx context.Context, q SearchQuery) ([]SearchHit, error) {
	maxResults := q.MaxResults
	if maxResults <= 0 {
		maxResults = webResearchDefaultMaxResults
	}
	if maxResults > webResearchMaxResultsLimit {
		maxResults = webResearchMaxResultsLimit
	}
	params := url.Values{}
	params.Set("q", q.Query)
	params.Set("format", "json")
	params.Set("max_results", strconv.Itoa(maxResults))

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.baseURL+"/search?"+params.Encode(), nil)
	if err != nil {
		return nil, newFailure(FailureSearchUnavailable, "searxng: invalid request: %s", boundedError(err))
	}
	if p.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	req.Header.Set("Accept", "application/json")

	res, err := p.client.Do(req)
	if err != nil {
		return nil, classifySearchError(err)
	}
	defer res.Body.Close()

	body, readErr := io.ReadAll(io.LimitReader(res.Body, int64(searxngResponseMaxBytes)+1))
	if readErr != nil {
		return nil, classifySearchError(fmt.Errorf("reading searxng response: %w", readErr))
	}
	if len(body) > searxngResponseMaxBytes {
		return nil, newFailure(FailureSearchUnavailable, "searxng response exceeds %d bytes", searxngResponseMaxBytes)
	}

	switch res.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, newFailure(FailureSearchAuth, "searxng HTTP %d (credential rejected)", res.StatusCode)
	case http.StatusTooManyRequests:
		// Issue #60: carry the server's bounded Retry-After hint (the guard
		// clamps it to retry_after_max_seconds).
		fe := newFailure(FailureSearchUnavailable, "searxng HTTP 429 (rate limited)")
		fe.retryAfter = parseRetryAfter(res.Header.Get("Retry-After"), time.Now())
		return nil, fe
	default:
		if res.StatusCode < 200 || res.StatusCode >= 300 {
			return nil, newFailure(FailureSearchUnavailable, "searxng HTTP %d", res.StatusCode)
		}
	}

	contentType := res.Header.Get("Content-Type")
	if !strings.Contains(contentType, "json") {
		return nil, newFailure(FailureSearchUnavailable, "searxng returned non-JSON content (%s)", contentType)
	}

	var parsed searxngSearchResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, newFailure(FailureSearchUnavailable, "searxng JSON parse failed: %s", boundedError(err))
	}

	hits := make([]SearchHit, 0, len(parsed.Results))
	for _, r := range parsed.Results {
		if r.URL == "" {
			continue
		}
		hits = append(hits, SearchHit{
			URL:      r.URL,
			Title:    r.Title,
			Snippet:  r.Content,
			Provider: p.Name(),
		})
	}
	return hits, nil
}

// classifySearchError maps a search-backend transport error to the bounded
// research failure class.
func classifySearchError(err error) error {
	if err == nil {
		return nil
	}
	var fe *failureError
	if errors.As(err, &fe) {
		return err // already typed (redirect budget)
	}
	var certErr *x509.UnknownAuthorityError
	if errors.As(err, &certErr) {
		return newFailure(FailureSearchUnavailable, "searxng tls verification failed: %s", boundedError(err))
	}
	if errors.Is(err, context.Canceled) {
		return newFailure(FailureSearchCanceled, "searxng request canceled")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return newFailure(FailureSearchTimeout, "searxng request timed out")
	}
	msg := err.Error()
	if strings.Contains(msg, "timeout") || strings.Contains(msg, "deadline") {
		return newFailure(FailureSearchTimeout, "searxng request timed out: %s", boundedError(err))
	}
	return newFailure(FailureSearchUnavailable, "searxng unreachable: %s", boundedError(err))
}
