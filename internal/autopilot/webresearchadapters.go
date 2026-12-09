package autopilot

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Configurable JSON API adapters (issue #49 roadmap, issue #66 — phase 3).
//
// Adapters are explicit, operator-declared TRUSTED endpoints for JSON
// search/fetch APIs (e.g. an internal scraping service). The contract is
// deliberately declarative and bounded:
//
//   - request/response MAPPING is data, never code: the operator declares
//     the method, the path (relative to the adapter's own origin), fixed
//     query/body parameters and the dot-paths that locate the results
//     array / document text inside the JSON response. The only runtime
//     substitution is the fixed placeholder set ({query}, {max_results}
//     for search; {url} for fetch) — values are inserted as escaped
//     query/body material, never as URL structure. There are no scripts,
//     no templates executing code and no model-controlled endpoints: the
//     endpoint origin, path and parameter names come exclusively from the
//     validated config; the model only supplies the search text / target
//     URL data.
//   - ORIGIN CONSTRAINT: an adapter talks only to its declared base_url
//     origin. The path must be relative (no absolute URL, no "..", no
//     query/fragment/userinfo), and every redirect hop is re-checked: a
//     cross-origin redirect fails closed, so the credential (always
//     Authorization: Bearer, never in argv/disk/logs) can never leave the
//     declared origin.
//   - BOUNDED PARSING: responses are capped at 4 MiB and must be JSON;
//     mapped search hits are clamped to the global max_results bound;
//     mapped fetch content is truncated to the configured fetch bound
//     (web_research.fetch_max_bytes) with a truncation flag. Failures are
//     typed and bounded like every other provider.
//   - AUTH: the optional api_key follows the ${VAR} secret-reference
//     pattern (raw-captured before expansion, like every other key): it is
//     sent only as `Authorization: Bearer` to the declared origin and is
//     never logged. 401/403 answers classify search-auth (terminal, never
//     a fallback trigger) for search capability.
//   - CAPABILITIES: each adapter declares its capabilities ("search"
//     and/or "fetch"); the matching request block is required iff the
//     capability is declared (and vice versa). Search-capable adapters join
//     the provider chain AFTER the primary backend, under the same budget,
//     fallback, guard and cache machinery (issue #54/#60/#61 semantics
//     unchanged). Fetch-capable adapters are consulted, in config order,
//     BEFORE the secure fetcher; every adapter failure is recorded as a
//     bounded entry and the fetch falls through to the secure fetcher
//     (the general mechanism), except cancellation, which is terminal.
//
// Adapters are global config: per-project overrides (#65) cannot declare,
// remove or alter them (WebResearchOverride has no adapters field), so a
// project can never widen the trusted-endpoint set.

const (
	// adapterResponseMaxBytes caps one adapter response body (4 MiB,
	// mirroring the search backends).
	adapterResponseMaxBytes = 4 << 20
	// webResearchAdaptersLimit caps the number of declared adapters.
	webResearchAdaptersLimit = 10
)

// adapterNamePattern is the bounded, report-safe adapter name (also the
// provider identity in reports, attempt metadata and guard keys).
var adapterNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// adapterPathSegmentPattern validates one dot-path segment (object key or
// array index).
var adapterPathSegmentPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// WebResearchAdapterFields is the per-hit field mapping for a search
// capability. URL is required (hits without a usable URL are dropped);
// title and snippet are optional.
type WebResearchAdapterFields struct {
	URL     string `yaml:"url"`
	Title   string `yaml:"title"`
	Snippet string `yaml:"snippet"`
}

// WebResearchAdapterCall is one declarative request/response mapping
// (search or fetch). Placeholders in query/body values are limited to the
// capability's fixed set; everything else is a literal.
type WebResearchAdapterCall struct {
	// Method is GET (default) or POST.
	Method string `yaml:"method"`
	// Path is the request path, relative to the adapter's base_url origin
	// (must start with "/", no query/fragment/userinfo/"..").
	Path string `yaml:"path"`
	// Query holds fixed query parameters; values may contain the
	// capability's placeholders.
	Query map[string]string `yaml:"query"`
	// Body holds fixed JSON-body parameters (POST only); values may
	// contain the capability's placeholders.
	Body map[string]string `yaml:"body"`
	// ResultsPath (search) is the dot-path to the JSON array of results.
	ResultsPath string `yaml:"results_path"`
	// Fields (search) maps per-hit url/title/snippet.
	Fields WebResearchAdapterFields `yaml:"fields"`
	// ContentPath (fetch) is the dot-path to the document text (string).
	ContentPath string `yaml:"content_path"`
	// TitlePath (fetch, optional) is the dot-path to the document title.
	TitlePath string `yaml:"title_path"`
}

// WebResearchAdapter is one operator-declared trusted JSON API endpoint.
type WebResearchAdapter struct {
	// Name is the provider identity (bounded, lowercase alnum/hyphen,
	// unique, distinct from the backend and fetch provider names).
	Name string `yaml:"name"`
	// BaseURL is the absolute http(s) origin of the endpoint (no path
	// query, fragment or userinfo — the adapter only ever appends the
	// declared paths).
	BaseURL string `yaml:"base_url"`
	// APIKey is the optional credential, sent only as Authorization:
	// Bearer to the declared origin. ${VAR} secret references follow the
	// raw-capture pattern of every other key.
	APIKey string `yaml:"api_key"`
	// rawAPIKey preserves the pre-expansion YAML value (doctor reports the
	// source, never the value). No YAML/JSON tags on purpose.
	rawAPIKey string
	// Capabilities declares what this adapter may do: "search" and/or
	// "fetch". Unknown values reject the config.
	Capabilities []string `yaml:"capabilities"`
	// Search is the search mapping (required iff "search" is declared).
	Search *WebResearchAdapterCall `yaml:"search"`
	// Fetch is the fetch mapping (required iff "fetch" is declared).
	Fetch *WebResearchAdapterCall `yaml:"fetch"`
}

// adapterPlaceholder sets: the fixed, declarative substitution vocabulary.
// Anything outside these sets rejects the config — adapters never execute
// code and never build URLs from model-controlled text.
var (
	adapterSearchPlaceholders = map[string]struct{}{"query": {}, "max_results": {}}
	adapterFetchPlaceholders  = map[string]struct{}{"url": {}}
)

// adapterReservedNames are provider identities the adapter namespace must
// not collide with (the backend switch names, the fetcher identity and the
// placeholder provider).
var adapterReservedNames = map[string]bool{
	"searxng": true, "4get": true, "camofox": true, "fetch": true, "-": true,
}

// validateWebResearchAdapters enforces the adapter contract at config load
// (fail closed — a bad adapter never degrades to a silently skipped one).
// Only called for an enabled web_research block (validateWebResearch
// returns early when disabled).
func validateWebResearchAdapters(wr WebResearch) error {
	if len(wr.Adapters) > webResearchAdaptersLimit {
		return fmt.Errorf("web_research.adapters: at most %d adapters are allowed (got %d)", webResearchAdaptersLimit, len(wr.Adapters))
	}
	seen := map[string]bool{}
	for i := range wr.Adapters {
		a := wr.Adapters[i]
		where := fmt.Sprintf("web_research.adapters[%d]", i)
		if !adapterNamePattern.MatchString(a.Name) {
			return fmt.Errorf("%s: name %q must match %s", where, a.Name, adapterNamePattern.String())
		}
		if seen[a.Name] {
			return fmt.Errorf("%s: duplicate adapter name %q", where, a.Name)
		}
		if adapterReservedNames[a.Name] {
			return fmt.Errorf("%s: name %q is reserved (backend/fetch provider identities)", where, a.Name)
		}
		seen[a.Name] = true
		u, err := url.Parse(a.BaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("%s: base_url must be an absolute http(s) origin URL (got %q)", where, a.BaseURL)
		}
		if u.RawQuery != "" || u.Fragment != "" || u.User != nil || u.Path != "" && u.Path != "/" {
			return fmt.Errorf("%s: base_url must be a bare origin (no path, query, fragment or userinfo): %q", where, a.BaseURL)
		}
		if len(a.Capabilities) == 0 {
			return fmt.Errorf("%s: capabilities must declare at least one of \"search\", \"fetch\"", where)
		}
		canSearch, canFetch := false, false
		for _, cap := range a.Capabilities {
			switch cap {
			case "search":
				canSearch = true
			case "fetch":
				canFetch = true
			default:
				return fmt.Errorf("%s: unknown capability %q (valid: \"search\", \"fetch\")", where, cap)
			}
		}
		if canSearch != (a.Search != nil) {
			return fmt.Errorf("%s: the search mapping must be present iff capabilities includes \"search\"", where)
		}
		if canFetch != (a.Fetch != nil) {
			return fmt.Errorf("%s: the fetch mapping must be present iff capabilities includes \"fetch\"", where)
		}
		if canSearch {
			if err := validateAdapterCall(a.Search, "search", adapterSearchPlaceholders); err != nil {
				return fmt.Errorf("%s (%s): %w", where, a.Name, err)
			}
			if a.Search.ResultsPath == "" {
				return fmt.Errorf("%s (%s): search.results_path is required", where, a.Name)
			}
			if !validAdapterDotPath(a.Search.ResultsPath) {
				return fmt.Errorf("%s (%s): search.results_path %q must be a dot-path of identifier segments", where, a.Name, a.Search.ResultsPath)
			}
			if a.Search.Fields.URL == "" {
				return fmt.Errorf("%s (%s): search.fields.url is required (hits need a URL)", where, a.Name)
			}
			if !validAdapterDotPath(a.Search.Fields.URL) {
				return fmt.Errorf("%s (%s): search.fields.url %q must be a dot-path", where, a.Name, a.Search.Fields.URL)
			}
			for name, p := range map[string]string{"title": a.Search.Fields.Title, "snippet": a.Search.Fields.Snippet} {
				if p != "" && !validAdapterDotPath(p) {
					return fmt.Errorf("%s (%s): search.fields.%s %q must be a dot-path", where, a.Name, name, p)
				}
			}
		}
		if canFetch {
			if err := validateAdapterCall(a.Fetch, "fetch", adapterFetchPlaceholders); err != nil {
				return fmt.Errorf("%s (%s): %w", where, a.Name, err)
			}
			if a.Fetch.ContentPath == "" {
				return fmt.Errorf("%s (%s): fetch.content_path is required", where, a.Name)
			}
			if !validAdapterDotPath(a.Fetch.ContentPath) {
				return fmt.Errorf("%s (%s): fetch.content_path %q must be a dot-path", where, a.Name, a.Fetch.ContentPath)
			}
			if a.Fetch.TitlePath != "" && !validAdapterDotPath(a.Fetch.TitlePath) {
				return fmt.Errorf("%s (%s): fetch.title_path %q must be a dot-path", where, a.Name, a.Fetch.TitlePath)
			}
		}
	}
	return nil
}

// validateAdapterCall validates one request mapping: method, path shape,
// parameter names and the placeholder vocabulary.
func validateAdapterCall(call *WebResearchAdapterCall, capability string, allowed map[string]struct{}) error {
	if call == nil {
		return errors.New(capability + " mapping is missing")
	}
	method := call.Method
	if method == "" {
		method = "GET"
	}
	switch method {
	case "GET", "POST":
	default:
		return fmt.Errorf("%s.method must be GET or POST (got %q)", capability, call.Method)
	}
	if method == "GET" && len(call.Body) > 0 {
		return fmt.Errorf("%s: body requires method POST (GET requests carry no body)", capability)
	}
	if err := validateAdapterPath(call.Path, capability); err != nil {
		return err
	}
	for _, params := range []map[string]string{call.Query, call.Body} {
		for k, v := range params {
			if !adapterParamNamePattern.MatchString(k) {
				return fmt.Errorf("%s: parameter name %q must match %s", capability, k, adapterParamNamePattern.String())
			}
			if err := validateAdapterTemplate(v, allowed, capability+":"+k); err != nil {
				return err
			}
		}
	}
	return nil
}

// adapterParamNamePattern bounds query/body parameter names.
var adapterParamNamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// validateAdapterPath enforces the origin constraint on the request path:
// relative, no query/fragment/userinfo, no dot-segments, no scheme-like
// "//" prefix.
func validateAdapterPath(p, capability string) error {
	if !strings.HasPrefix(p, "/") || len(p) < 2 {
		return fmt.Errorf("%s.path must be a relative path starting with \"/\" (got %q)", capability, p)
	}
	if strings.HasPrefix(p, "//") {
		return fmt.Errorf("%s.path must not be protocol-relative (got %q)", capability, p)
	}
	if strings.ContainsAny(p, "?#\\@ ") || strings.ContainsAny(p, "\x00\n\r\t") {
		return fmt.Errorf("%s.path must not contain query, fragment, userinfo or whitespace (got %q)", capability, p)
	}
	for _, seg := range strings.Split(strings.TrimPrefix(p, "/"), "/") {
		if seg == ".." || seg == "." || seg == "" {
			return fmt.Errorf("%s.path must not contain empty or dot segments (got %q)", capability, p)
		}
	}
	return nil
}

// validateAdapterTemplate scans a parameter value for placeholders: only
// the capability's fixed set is allowed, placeholders must be well-formed,
// and stray braces reject the config.
func validateAdapterTemplate(value string, allowed map[string]struct{}, where string) error {
	rest := value
	for {
		open := strings.IndexByte(rest, '{')
		if open < 0 {
			if strings.ContainsRune(rest, '}') {
				return fmt.Errorf("%s: value %q has an unmatched \"}\"", where, value)
			}
			return nil
		}
		rel := strings.IndexByte(rest[open+1:], '}')
		if rel < 0 {
			return fmt.Errorf("%s: value %q has an unterminated placeholder", where, value)
		}
		token := rest[open+1 : open+1+rel]
		if _, ok := allowed[token]; !ok {
			return fmt.Errorf("%s: placeholder {%s} is not allowed (adapters substitute only %s — declarative mapping, never code)", where, token, sortedPlaceholderNames(allowed))
		}
		rest = rest[open+1+rel+1:]
	}
}

func sortedPlaceholderNames(allowed map[string]struct{}) string {
	names := make([]string, 0, len(allowed))
	for k := range allowed {
		names = append(names, "{"+k+"}")
	}
	// Deterministic order for the error message.
	for i := 1; i < len(names); i++ {
		for j := i; j > 0 && names[j] < names[j-1]; j-- {
			names[j], names[j-1] = names[j-1], names[j]
		}
	}
	return strings.Join(names, ", ")
}

// validAdapterDotPath reports whether p is a dot-path of identifier
// segments (object keys or array indices).
func validAdapterDotPath(p string) bool {
	if p == "" {
		return false
	}
	for _, seg := range strings.Split(p, ".") {
		if !adapterPathSegmentPattern.MatchString(seg) {
			return false
		}
	}
	return true
}

// adapterPathLookup walks a decoded JSON value by dot-path (object keys or
// array indices). Missing segments fail the lookup.
func adapterPathLookup(v any, path string) (any, bool) {
	cur := v
	for _, seg := range strings.Split(path, ".") {
		switch node := cur.(type) {
		case map[string]any:
			next, ok := node[seg]
			if !ok {
				return nil, false
			}
			cur = next
		case []any:
			idx, err := strconv.Atoi(seg)
			if err != nil || idx < 0 || idx >= len(node) {
				return nil, false
			}
			cur = node[idx]
		default:
			return nil, false
		}
	}
	return cur, true
}

// jsonAPIAdapter is the runtime provider for one declared adapter: it
// implements both SearchProvider (search capability) and Fetcher (fetch
// capability). Fail-closed constructor: an adapter that cannot be built is
// an error, never a silently dropped provider.
type jsonAPIAdapter struct {
	name          string
	baseURL       string
	apiKey        string
	search        *WebResearchAdapterCall
	fetch         *WebResearchAdapterCall
	maxFetchBytes int
	client        *http.Client
}

// newJSONAPIAdapter builds the runtime provider from the (validated) config
// entry. maxFetchBytes bounds the mapped fetch content (the fetch policy's
// byte bound).
func newJSONAPIAdapter(a WebResearchAdapter, timeout time.Duration, maxFetchBytes int) (*jsonAPIAdapter, error) {
	if !adapterNamePattern.MatchString(a.Name) {
		return nil, fmt.Errorf("adapter %q: invalid name", a.Name)
	}
	u, err := url.Parse(a.BaseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("adapter %q: invalid base_url %q", a.Name, a.BaseURL)
	}
	if timeout <= 0 {
		timeout = webResearchDefaultTimeout * time.Second
	}
	if maxFetchBytes <= 0 {
		maxFetchBytes = webResearchDefaultFetchMaxBytes
	}
	adapter := &jsonAPIAdapter{
		name:          a.Name,
		baseURL:       strings.TrimRight(u.String(), "/"),
		apiKey:        a.APIKey,
		maxFetchBytes: maxFetchBytes,
	}
	for _, cap := range a.Capabilities {
		switch cap {
		case "search":
			adapter.search = a.Search
		case "fetch":
			adapter.fetch = a.Fetch
		}
	}
	if adapter.search == nil && adapter.fetch == nil {
		return nil, fmt.Errorf("adapter %q: no usable capability declared", a.Name)
	}
	// Origin constraint (enforced at every hop): an adapter only ever
	// talks to its declared origin — a cross-origin redirect fails closed,
	// so the credential can never leave the endpoint.
	client := &http.Client{
		Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= webFetchDefaultMaxRedirects {
				return newFailure(FailureProviderError, "%s: redirect budget exhausted (%d redirects)", adapter.name, webFetchDefaultMaxRedirects)
			}
			if len(via) > 0 {
				first := via[0].URL
				if req.URL.Scheme != first.Scheme || req.URL.Host != first.Host {
					return newFailure(FailureProviderError, "%s: cross-origin redirect blocked (%s -> %s)", adapter.name, first.Host, req.URL.Host)
				}
			}
			return nil
		},
	}
	adapter.client = client
	return adapter, nil
}

// Name identifies the adapter in bounded reports, attempt metadata and
// guard keys.
func (a *jsonAPIAdapter) Name() string { return a.name }

// buildRequest renders one declarative call: placeholders are substituted
// into the parameter values (escaped by url.Values encoding / JSON marshaling),
// the credential is attached as Authorization: Bearer only, and the target
// is always baseURL + declared path (same origin by construction).
func (a *jsonAPIAdapter) buildRequest(ctx context.Context, call *WebResearchAdapterCall, params map[string]string) (*http.Request, error) {
	target := a.baseURL + call.Path
	method := call.Method
	if method == "" {
		method = http.MethodGet
	}
	query := url.Values{}
	for k, v := range call.Query {
		query.Set(k, renderAdapterTemplate(v, params))
	}
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	var body io.Reader
	if method == http.MethodPost {
		obj := make(map[string]string, len(call.Body))
		for k, v := range call.Body {
			obj[k] = renderAdapterTemplate(v, params)
		}
		data, err := json.Marshal(obj)
		if err != nil {
			return nil, newFailure(FailureProviderError, "%s: encoding request body: %s", a.name, boundedError(err))
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, newFailure(FailureProviderError, "%s: invalid request: %s", a.name, boundedError(err))
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if a.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+a.apiKey)
	}
	return req, nil
}

// renderAdapterTemplate substitutes the fixed placeholder set into a
// parameter value. Only {query}, {max_results} (search) and {url} (fetch)
// ever appear (validated at config load); the substituted values are
// escaped by the encoding step (query encoding / JSON marshaling), never
// interpreted as URL or code structure.
func renderAdapterTemplate(value string, params map[string]string) string {
	out := value
	for k, v := range params {
		out = strings.ReplaceAll(out, "{"+k+"}", v)
	}
	return out
}

// Search implements SearchProvider for the search capability: bounded JSON
// request, declared dot-path mapping, max_results clamp.
func (a *jsonAPIAdapter) Search(ctx context.Context, q SearchQuery) ([]SearchHit, error) {
	if a.search == nil {
		return nil, newFailure(FailureSearchUnavailable, "%s: search capability not declared", a.name)
	}
	maxResults := clampResearchLimit(q.MaxResults, webResearchMaxResultsLimit)
	params := map[string]string{
		"query":       q.Query,
		"max_results": strconv.Itoa(maxResults),
	}
	req, err := a.buildRequest(ctx, a.search, params)
	if err != nil {
		return nil, err
	}
	body, res, err := a.doJSON(ctx, req, false)
	if err != nil {
		return nil, classifyAdapterError(err, a.name, false)
	}
	defer res.Body.Close()

	var decoded any
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, newFailure(FailureSearchUnavailable, "%s: JSON parse failed: %s", a.name, boundedError(err))
	}
	list, ok := adapterPathLookup(decoded, a.search.ResultsPath)
	if !ok {
		return nil, newFailure(FailureSearchUnavailable, "%s: results_path %q not found in response", a.name, a.search.ResultsPath)
	}
	items, ok := list.([]any)
	if !ok {
		return nil, newFailure(FailureSearchUnavailable, "%s: results_path %q does not resolve to an array", a.name, a.search.ResultsPath)
	}
	hits := make([]SearchHit, 0, min(len(items), maxResults))
	for _, item := range items {
		if len(hits) >= maxResults {
			break
		}
		obj, ok := item.(map[string]any)
		if !ok {
			continue
		}
		rawURL, ok := adapterStringField(obj, a.search.Fields.URL)
		if !ok || rawURL == "" {
			continue // hit without a usable URL is dropped (router defense in depth)
		}
		parsed, err := url.Parse(rawURL)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			continue
		}
		title, _ := adapterStringField(obj, a.search.Fields.Title)
		snippet, _ := adapterStringField(obj, a.search.Fields.Snippet)
		hits = append(hits, SearchHit{URL: rawURL, Title: title, Snippet: snippet, Provider: a.name})
	}
	return hits, nil
}

// Fetch implements Fetcher for the fetch capability: the target URL is
// supplied as the declared {url} parameter; the mapped content is truncated
// to the configured fetch bound with a truncation flag.
func (a *jsonAPIAdapter) Fetch(ctx context.Context, u *url.URL) (*FetchedDocument, error) {
	if a.fetch == nil {
		return nil, newFailure(FailureFetchBlocked, "%s: fetch capability not declared", a.name)
	}
	params := map[string]string{"url": u.String()}
	req, err := a.buildRequest(ctx, a.fetch, params)
	if err != nil {
		return nil, err
	}
	body, res, err := a.doJSON(ctx, req, true)
	if err != nil {
		return nil, classifyAdapterError(err, a.name, true)
	}
	defer res.Body.Close()

	var decoded any
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, newFailure(FailureFetchStatus, "%s: JSON parse failed: %s", a.name, boundedError(err))
	}
	content, ok := adapterPathLookup(decoded, a.fetch.ContentPath)
	if !ok {
		return nil, newFailure(FailureFetchStatus, "%s: content_path %q not found in response", a.name, a.fetch.ContentPath)
	}
	text, ok := content.(string)
	if !ok {
		return nil, newFailure(FailureFetchStatus, "%s: content_path %q does not resolve to a string", a.name, a.fetch.ContentPath)
	}
	truncated := len(text) > a.maxFetchBytes
	if truncated {
		text = text[:a.maxFetchBytes]
	}
	title := ""
	if a.fetch.TitlePath != "" {
		title, _ = adapterStringField(decoded, a.fetch.TitlePath)
	}
	return &FetchedDocument{
		URL:         u.String(),
		FinalURL:    res.Request.URL.String(),
		StatusCode:  res.StatusCode,
		ContentType: res.Header.Get("Content-Type"),
		Title:       title,
		Text:        text,
		Bytes:       len(text),
		Truncated:   truncated,
		// Mapped adapter output is plain text; readable-text extraction
		// does not apply.
		MIMEType: "text/plain",
	}, nil
}

// doJSON performs the request and applies the shared response envelope:
// status classification, JSON content-type gate and the 4 MiB body cap.
// Status/protocol failures classify per capability: search mirrors the
// search backends (401/403 -> search-auth, terminal; everything else ->
// search-unavailable), fetch mirrors the secure fetcher (every non-2xx and
// protocol violation -> fetch-status, with 429 marked retryable).
func (a *jsonAPIAdapter) doJSON(ctx context.Context, req *http.Request, isFetch bool) ([]byte, *http.Response, error) {
	res, err := a.client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	statusClass := FailureSearchUnavailable
	if isFetch {
		statusClass = FailureFetchStatus
	}
	switch res.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		res.Body.Close()
		if isFetch {
			return nil, nil, newFailure(FailureFetchStatus, "%s: HTTP %d (credential rejected)", a.name, res.StatusCode)
		}
		return nil, nil, newFailure(FailureSearchAuth, "%s: HTTP %d (credential rejected)", a.name, res.StatusCode)
	case http.StatusTooManyRequests:
		res.Body.Close()
		if isFetch {
			return nil, nil, newRateLimitedFailure(FailureFetchStatus, parseRetryAfter(res.Header.Get("Retry-After"), time.Now()), "%s: HTTP 429 (rate limited)", a.name)
		}
		fe := newFailure(FailureSearchUnavailable, "%s: HTTP 429 (rate limited)", a.name)
		fe.retryAfter = parseRetryAfter(res.Header.Get("Retry-After"), time.Now())
		return nil, nil, fe
	default:
		if res.StatusCode < 200 || res.StatusCode >= 300 {
			res.Body.Close()
			return nil, nil, newFailure(statusClass, "%s: HTTP %d", a.name, res.StatusCode)
		}
	}
	contentType := res.Header.Get("Content-Type")
	if !strings.Contains(contentType, "json") {
		res.Body.Close()
		return nil, nil, newFailure(statusClass, "%s: non-JSON content (%s)", a.name, contentType)
	}
	raw, readErr := io.ReadAll(io.LimitReader(res.Body, int64(adapterResponseMaxBytes)+1))
	if readErr != nil {
		res.Body.Close()
		return nil, nil, readErr
	}
	if len(raw) > adapterResponseMaxBytes {
		res.Body.Close()
		return nil, nil, newFailure(statusClass, "%s: response exceeds %d bytes", a.name, adapterResponseMaxBytes)
	}
	return raw, res, nil
}

// adapterStringField extracts an optional string field by dot-path; a
// missing path or a non-string value yields ("", false) (lenient: nulls and
// absent fields are data gaps, not failures — the url field is the sole
// required one, enforced by the caller).
func adapterStringField(obj any, path string) (string, bool) {
	if path == "" {
		return "", true
	}
	v, ok := adapterPathLookup(obj, path)
	if !ok {
		return "", false
	}
	s, ok := v.(string)
	return s, ok
}

// classifyAdapterError maps a transport error to the bounded, typed failure
// classes for the adapter's capability (search classes mirror the search
// backends; fetch classes mirror the secure fetcher — cancellation is
// terminal for both, 401/403 are typed search-auth upstream in doJSON).
func classifyAdapterError(err error, name string, isFetch bool) error {
	if err == nil {
		return nil
	}
	var fe *failureError
	if errors.As(err, &fe) {
		return err // already typed (auth, status, redirect policy)
	}
	var certErr *x509.UnknownAuthorityError
	if errors.As(err, &certErr) {
		if isFetch {
			return newFailure(FailureFetchTLS, "%s: tls verification failed: %s", name, boundedError(err))
		}
		return newFailure(FailureSearchUnavailable, "%s: tls verification failed: %s", name, boundedError(err))
	}
	if errors.Is(err, context.Canceled) {
		if isFetch {
			return newFailure(FailureFetchCanceled, "%s: request canceled", name)
		}
		return newFailure(FailureSearchCanceled, "%s: request canceled", name)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		if isFetch {
			return newFailure(FailureFetchTimeout, "%s: request timed out", name)
		}
		return newFailure(FailureSearchTimeout, "%s: request timed out", name)
	}
	msg := err.Error()
	if strings.Contains(msg, "timeout") || strings.Contains(msg, "deadline") {
		if isFetch {
			return newFailure(FailureFetchTimeout, "%s: request timed out: %s", name, boundedError(err))
		}
		return newFailure(FailureSearchTimeout, "%s: request timed out: %s", name, boundedError(err))
	}
	if isFetch {
		return newFailure(FailureProviderError, "%s: fetch error: %s", name, boundedError(err))
	}
	return newFailure(FailureSearchUnavailable, "%s: unreachable: %s", name, boundedError(err))
}

// webResearchAdapterKeySource is the doctor-facing credential source line
// for one adapter; it must never include the key value.
func webResearchAdapterKeySource(a WebResearchAdapter) string {
	raw := a.rawAPIKey
	if raw == "" {
		raw = a.APIKey
	}
	if m := piEnvRefPattern.FindStringSubmatch(raw); m != nil {
		return "env: " + m[1]
	}
	if raw != "" {
		return "literal in YAML"
	}
	return "none"
}
