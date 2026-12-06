package autopilot

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Camofox provider (issue #49 roadmap, issue #59 — phase 2).
//
// The camofox backend is a camofox-browser anti-detection browser server
// (https://github.com/jo-inc/camofox-browser). The contract is pinned to
// the official OpenAPI document shipped with the source (openapi.json,
// "camofox-browser 1.19.0") and the upstream source of that version
// (lib/auth.js for credential transport, lib/macros.js for the search
// macro):
//
//	POST   /tabs                              {"userId","sessionKey","url"?}
//	       -> {"tabId","url","httpStatus"(nullable),"navigationOk"}
//	POST   /tabs/{tabId}/navigate             {"userId","macro","query"?}
//	       -> {"ok","tabId","url","httpStatus"(nullable),"navigationOk"}
//	GET    /tabs/{tabId}/links?userId=        -> {"links":[{"text","href","ref"}]}
//	GET    /tabs/{tabId}/snapshot?userId=&format=text
//	       -> {"url","snapshot","refsCount","truncated","totalChars",
//	            "hasMore","nextOffset"(nullable)}
//	DELETE /tabs/{tabId}?userId=              -> {"ok"}
//
// Credential transport (verified from lib/auth.js): when the server sets
// CAMOFOX_ACCESS_KEY, every route except /health (and the cookie-import /
// stop gates) requires `Authorization: Bearer <CAMOFOX_ACCESS_KEY>`
// compared timing-safe; a missing or rejected key answers HTTP 403
// {"error":"Forbidden"}. The key never appears in argv, on disk, or in
// logs, and is stripped on any cross-host redirect.
//
// Session isolation (AC-4): camofox scopes every tab to a client-chosen
// `userId` (every tab route takes it; DELETE /sessions/{userId} destroys
// one session). Each provider instance generates ONE random userId in its
// constructor and uses it for every control call. The supervisor starts a
// per-session sidecar per project/stage and builds one provider per
// sidecar, so each browser session identity is per (project, stage) — one
// project's tabs never leak into another's.
//
// Search (AC-1): the server has no dedicated search endpoint; its
// documented search surface is the verified @google_search macro
// (lib/macros.js expands it to a Google SERP URL; lib/search-fallbacks.js
// adds server-side engine fallbacks for that macro). The flow is: open a
// tab, navigate it with the macro + query, then extract the page links
// (GET /tabs/{tabId}/links) and normalize them to SearchHit{Title: text,
// URL: href, Provider: "camofox"} — dropping href-less and non-http(s)
// entries and clamping to max_results.
//
// Fetch (AC-1): open a tab at the target URL (the response reports the
// initial document's httpStatus and navigationOk), take the bounded
// accessibility text snapshot (GET /tabs/{tabId}/snapshot?format=text),
// and normalize it into a FetchedDocument (text/plain; capped by the
// fetch policy's byte bound with a truncation flag).
//
// Tab lifecycle (AC-5): every Search/Fetch opens exactly one tab and
// closes it with a deferred DELETE /tabs/{tabId} on success, error, AND
// cancellation — the close runs on a detached, bounded context so a
// canceled request context still lets the close call fire.
//
// Responses are bounded (4 MiB read cap) and must be JSON; anything else
// is a bounded "search-unavailable" failure. Status semantics: control-
// endpoint 401/403 -> search-auth (terminal, never a fallback trigger);
// 429 and every other control non-2xx, target/navigation HTTP >= 400,
// non-JSON, oversized or unparseable -> search-unavailable; deadline ->
// search-timeout; cancellation -> search-canceled (terminal). The client
// is stdlib net/http only — no MCP, no Playwright/CDP, no subprocess.

const (
	camofoxResponseMaxBytes = 4 << 20 // 4 MiB response cap
	camofoxCleanupTimeout   = 5 * time.Second
	camofoxSearchMacro      = "@google_search"
	camofoxSessionPrefix    = "pi-autopilot-"
)

// CamofoxProvider implements SearchProvider against a camofox-browser
// control endpoint. NewFetcher returns the browser-orchestrating Fetcher
// for the same endpoint (the fetch half of issue #59).
type CamofoxProvider struct {
	baseURL   string
	accessKey string // CAMOFOX_ACCESS_KEY (Authorization: Bearer transport)
	client    *http.Client
	sessionID string // per-instance random userId (session isolation, AC-4)
}

// NewCamofoxProvider builds a provider from the control-endpoint base URL
// and the CAMOFOX_ACCESS_KEY value.
func NewCamofoxProvider(baseURL, accessKey string, timeout time.Duration) (*CamofoxProvider, error) {
	u, err := url.Parse(baseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("camofox backend_url: must be an absolute http(s) URL (got %q)", baseURL)
	}
	if timeout <= 0 {
		timeout = webResearchDefaultTimeout * time.Second
	}
	// Per-instance browser-session identity (AC-4): one random userId per
	// provider instance. The supervisor builds one provider per session
	// sidecar, so this is per (project, stage) by construction.
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, fmt.Errorf("camofox session identity: %w", err)
	}
	return &CamofoxProvider{
		baseURL:   strings.TrimRight(u.String(), "/"),
		accessKey: accessKey,
		sessionID: camofoxSessionPrefix + hex.EncodeToString(b[:]),
		client: &http.Client{
			Timeout: timeout,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= webFetchDefaultMaxRedirects {
					return newFailure(FailureProviderError, "camofox redirect budget exhausted (%d redirects)", webFetchDefaultMaxRedirects)
				}
				// Never leak the access key — or the session identifier
				// (which rides in the userId query parameter) — to a
				// different host.
				if len(via) > 0 && req.URL.Host != via[0].URL.Host {
					req.Header.Del("Authorization")
					req.URL.RawQuery = ""
				}
				return nil
			},
		},
	}, nil
}

// Name identifies the provider in bounded reports.
func (p *CamofoxProvider) Name() string { return "camofox" }

// SessionID exposes the provider's browser-session identity (the userId
// used for every control call). It is a test/observability seam: the
// supervisor starts one provider per session sidecar, and the operator
// can correlate server-side session usage with one provider's identity.
func (p *CamofoxProvider) SessionID() string { return p.sessionID }

// NewFetcher returns the browser-orchestrating fetcher for the same
// control endpoint, bounded by maxBytes (the fetch policy's cap; <=0
// keeps the documented default).
func (p *CamofoxProvider) NewFetcher(maxBytes int) *camofoxFetcher {
	if maxBytes <= 0 {
		maxBytes = webResearchDefaultFetchMaxBytes
	}
	return &camofoxFetcher{provider: p, maxBytes: maxBytes}
}

// doJSON issues one bounded JSON control-plane request with the bearer
// credential (when configured) and decodes the JSON response into out
// (nil out: body validated, not decoded).
func (p *CamofoxProvider) doJSON(ctx context.Context, method, path string, body any, out any) error {
	var rdr io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return newFailure(FailureSearchUnavailable, "camofox request encode failed: %s", boundedError(err))
		}
		rdr = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, p.baseURL+path, rdr)
	if err != nil {
		return newFailure(FailureSearchUnavailable, "camofox: invalid request: %s", boundedError(err))
	}
	// Contract-verified credential transport: the CAMOFOX_ACCESS_KEY
	// travels ONLY as the Bearer header on the control endpoint.
	if p.accessKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.accessKey)
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	res, err := p.client.Do(req)
	if err != nil {
		return classifyCamofoxSearchError(err)
	}
	defer res.Body.Close()

	raw, readErr := io.ReadAll(io.LimitReader(res.Body, int64(camofoxResponseMaxBytes)+1))
	if readErr != nil {
		return classifyCamofoxSearchError(fmt.Errorf("reading camofox response: %w", readErr))
	}
	if len(raw) > camofoxResponseMaxBytes {
		return newFailure(FailureSearchUnavailable, "camofox response exceeds %d bytes", camofoxResponseMaxBytes)
	}

	switch res.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		// Verified: the access-key gate answers 403 for a missing or
		// rejected key; 401 is the fixed auth class for the chain.
		return newFailure(FailureSearchAuth, "camofox HTTP %d (access key rejected or missing)", res.StatusCode)
	case http.StatusTooManyRequests:
		// Issue #60: carry the server's bounded Retry-After hint (the guard
		// clamps it to retry_after_max_seconds).
		fe := newFailure(FailureSearchUnavailable, "camofox HTTP 429 (rate limited or tab/session limit reached)")
		fe.retryAfter = parseRetryAfter(res.Header.Get("Retry-After"), time.Now())
		return fe
	default:
		if res.StatusCode < 200 || res.StatusCode >= 300 {
			return newFailure(FailureSearchUnavailable, "camofox HTTP %d", res.StatusCode)
		}
	}

	contentType := res.Header.Get("Content-Type")
	if !strings.Contains(contentType, "json") {
		return newFailure(FailureSearchUnavailable, "camofox returned non-JSON content (%s)", contentType)
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return newFailure(FailureSearchUnavailable, "camofox JSON parse failed: %s", boundedError(err))
		}
	}
	return nil
}

// camofoxTabCreated is the verified POST /tabs response shape.
type camofoxTabCreated struct {
	TabID        string `json:"tabId"`
	URL          string `json:"url"`
	HttpStatus   *int   `json:"httpStatus"` // nullable per spec
	NavigationOk bool   `json:"navigationOk"`
}

// openTab creates one tab in the provider's session. initialURL is the
// optional initial document (fetch path); empty for search.
func (p *CamofoxProvider) openTab(ctx context.Context, initialURL string) (*camofoxTabCreated, error) {
	body := map[string]string{"userId": p.sessionID, "sessionKey": p.sessionID}
	if initialURL != "" {
		body["url"] = initialURL
	}
	var out camofoxTabCreated
	if err := p.doJSON(ctx, http.MethodPost, "/tabs", body, &out); err != nil {
		return nil, err
	}
	if out.TabID == "" {
		return nil, newFailure(FailureSearchUnavailable, "camofox tab open returned no tabId")
	}
	return &out, nil
}

// closeTab ends one tab. It is deferred by Search/Fetch so it fires on
// success, error, and cancellation alike: it runs on a detached, bounded
// context (the request context is already dead on cancel) and is
// best-effort — a failed close is never surfaced, and the server-side
// session timeout reaps stragglers.
func (p *CamofoxProvider) closeTab(tabID string) {
	ctx, cancel := context.WithTimeout(context.Background(), camofoxCleanupTimeout)
	defer cancel()
	q := url.Values{}
	q.Set("userId", p.sessionID)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, p.baseURL+"/tabs/"+url.PathEscape(tabID)+"?"+q.Encode(), nil)
	if err != nil {
		return
	}
	if p.accessKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.accessKey)
	}
	req.Header.Set("Accept", "application/json")
	res, err := p.client.Do(req)
	if err != nil {
		return
	}
	_ = res.Body.Close()
}

// camofoxNavigateResponse is the verified POST /tabs/{tabId}/navigate
// response shape.
type camofoxNavigateResponse struct {
	Ok           bool   `json:"ok"`
	TabID        string `json:"tabId"`
	URL          string `json:"url"`
	HttpStatus   *int   `json:"httpStatus"` // nullable per spec
	NavigationOk bool   `json:"navigationOk"`
}

// camofoxLinksResponse is the verified GET /tabs/{tabId}/links response
// shape (the subset used here).
type camofoxLinksResponse struct {
	Links []struct {
		Text string `json:"text"`
		Href string `json:"href"`
		Ref  string `json:"ref"`
	} `json:"links"`
}

// camofoxSnapshotResponse is the verified GET /tabs/{tabId}/snapshot
// response shape (the subset used here; structure is a server-bounded DOM
// summary that is intentionally ignored).
type camofoxSnapshotResponse struct {
	URL        string `json:"url"`
	Snapshot   string `json:"snapshot"`
	RefsCount  int    `json:"refsCount"`
	Truncated  bool   `json:"truncated"`
	TotalChars int    `json:"totalChars"`
	HasMore    bool   `json:"hasMore"`
}

// Search performs one bounded macro search: open tab -> navigate with the
// verified @google_search macro -> extract links -> normalize. Exactly one
// tab is opened and it is closed on every path (AC-5).
func (p *CamofoxProvider) Search(ctx context.Context, q SearchQuery) ([]SearchHit, error) {
	maxResults := q.MaxResults
	if maxResults <= 0 {
		maxResults = webResearchDefaultMaxResults
	}
	if maxResults > webResearchMaxResultsLimit {
		maxResults = webResearchMaxResultsLimit
	}

	tab, err := p.openTab(ctx, "")
	if err != nil {
		return nil, err
	}
	defer p.closeTab(tab.TabID) // AC-5: fires on success, error, and cancellation

	var nav camofoxNavigateResponse
	navBody := map[string]string{"userId": p.sessionID, "macro": camofoxSearchMacro, "query": q.Query}
	if err := p.doJSON(ctx, http.MethodPost, "/tabs/"+url.PathEscape(tab.TabID)+"/navigate", navBody, &nav); err != nil {
		return nil, err
	}
	if !nav.Ok {
		return nil, newFailure(FailureSearchUnavailable, "camofox search navigation failed")
	}
	// The destination status (the search engine's answer): 400+ means the
	// SERP could not be loaded; nothing to extract.
	navStatus := 200
	if nav.HttpStatus != nil {
		navStatus = *nav.HttpStatus
	}
	if !nav.NavigationOk && navStatus < 400 {
		return nil, newFailure(FailureSearchUnavailable, "camofox search navigation failed without a status")
	}
	if navStatus >= 400 {
		return nil, newFailure(FailureSearchUnavailable, "camofox search engine answered HTTP %d", navStatus)
	}

	var links camofoxLinksResponse
	lq := url.Values{}
	lq.Set("userId", p.sessionID)
	if err := p.doJSON(ctx, http.MethodGet, "/tabs/"+url.PathEscape(tab.TabID)+"/links?"+lq.Encode(), nil, &links); err != nil {
		return nil, err
	}

	hits := make([]SearchHit, 0, len(links.Links))
	for _, l := range links.Links {
		if l.Href == "" {
			continue // href-less entries are dropped
		}
		// Only absolute http(s) destinations normalize to a usable hit
		// (the downstream fetch path accepts http(s) only).
		lu, err := url.Parse(l.Href)
		if err != nil || (lu.Scheme != "http" && lu.Scheme != "https") || lu.Host == "" {
			continue
		}
		hits = append(hits, SearchHit{
			URL:      l.Href,
			Title:    l.Text,
			Provider: p.Name(),
		})
		if len(hits) >= maxResults {
			break // clamp client-side (the links endpoint has no count parameter)
		}
	}
	return hits, nil
}

// camofoxFetcher is the browser-orchestrating fetcher for the camofox
// backend (issue #59 fetch half): it opens a session-isolated tab at the
// target URL, takes one bounded text snapshot, and closes the tab on
// every path (AC-5). Control-plane failures carry this backend's
// search-* classes: 401/403 -> search-auth (terminal), deadline ->
// search-timeout, cancellation -> search-canceled (terminal), everything
// else -> search-unavailable.
type camofoxFetcher struct {
	provider *CamofoxProvider
	maxBytes int
}

// Fetch performs one bounded browser fetch of u. The snapshot is the
// page's accessibility text (text/plain), capped by the fetch policy's
// byte bound with a truncation flag (AC-6).
func (f *camofoxFetcher) Fetch(ctx context.Context, u *url.URL) (*FetchedDocument, error) {
	p := f.provider
	tab, err := p.openTab(ctx, u.String())
	if err != nil {
		return nil, err
	}
	defer p.closeTab(tab.TabID) // AC-5: fires on success, error, and cancellation

	// The target page's status (reported by the initial navigation): a
	// 400+ answer is a bounded failure — the body of an error page is
	// never decoded, extracted or echoed.
	status := 200
	if tab.HttpStatus != nil {
		status = *tab.HttpStatus
	}
	if !tab.NavigationOk && status < 400 {
		return nil, newFailure(FailureSearchUnavailable, "camofox navigation to target failed without a status")
	}
	if status >= 400 {
		return nil, newFailure(FailureSearchUnavailable, "camofox target answered HTTP %d", status)
	}

	q := url.Values{}
	q.Set("userId", p.sessionID)
	q.Set("format", "text")
	var snap camofoxSnapshotResponse
	if err := p.doJSON(ctx, http.MethodGet, "/tabs/"+url.PathEscape(tab.TabID)+"/snapshot?"+q.Encode(), nil, &snap); err != nil {
		return nil, err
	}

	text := snap.Snapshot
	truncated := snap.Truncated
	if len(text) > f.maxBytes {
		text = text[:f.maxBytes]
		truncated = true
	}
	return &FetchedDocument{
		URL:         u.String(),
		FinalURL:    snap.URL,
		StatusCode:  status,
		ContentType: "text/plain",
		Text:        text,
		Bytes:       len(text),
		Truncated:   truncated,
		MIMEType:    "text/plain",
	}, nil
}

// classifyCamofoxSearchError maps a camofox transport error to the bounded
// research failure class (mirrors searxng.go classifySearchError and
// 4get.go classify4getSearchError).
func classifyCamofoxSearchError(err error) error {
	if err == nil {
		return nil
	}
	var fe *failureError
	if errors.As(err, &fe) {
		return err // already typed (redirect budget)
	}
	var certErr *x509.UnknownAuthorityError
	if errors.As(err, &certErr) {
		return newFailure(FailureSearchUnavailable, "camofox tls verification failed: %s", boundedError(err))
	}
	if errors.Is(err, context.Canceled) {
		return newFailure(FailureSearchCanceled, "camofox request canceled")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return newFailure(FailureSearchTimeout, "camofox request timed out")
	}
	msg := err.Error()
	if strings.Contains(msg, "timeout") || strings.Contains(msg, "deadline") {
		return newFailure(FailureSearchTimeout, "camofox request timed out: %s", boundedError(err))
	}
	return newFailure(FailureSearchUnavailable, "camofox unreachable: %s", boundedError(err))
}
