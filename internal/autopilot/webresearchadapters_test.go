package autopilot

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Issue #66: configurable JSON search/fetch API adapters — declarative
// request/response mapping, bounded parsing, auth via secret reference and
// capability declarations. Fixtures run against loopback httptest servers
// only — no real network, no tokens.

// newTestAdapter builds the runtime provider from a validated config entry
// (the constructor is the fail-closed seam; tests pass explicit bounds).
func newTestAdapter(t *testing.T, a WebResearchAdapter, timeout time.Duration, maxFetchBytes int) *jsonAPIAdapter {
	t.Helper()
	ad, err := newJSONAPIAdapter(a, timeout, maxFetchBytes)
	if err != nil {
		t.Fatalf("adapter must build: %v", err)
	}
	return ad
}

func adapterTestConfig() WebResearch {
	return WebResearch{
		Enabled:      true,
		AllowedRoles: []string{"investigate"},
		Search:       WebResearchSearch{Backend: "searxng", BackendURL: "http://searxng.example:8080"},
	}
}

func jsonServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv
}

// --- Mapping (AC: fixtures test mapping) ---

func TestJSONAdapterSearchMapping(t *testing.T) {
	var gotPath, gotQ, gotLimit, gotAccept string
	srv := jsonServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQ = r.URL.Query().Get("q")
		gotLimit = r.URL.Query().Get("limit")
		gotAccept = r.Header.Get("Accept")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"meta":{"ignored":true},"data":{"items":[
			{"url":"https://one.example","title":"One","snippet":"s1"},
			{"url":"https://two.example"},
			{"title":"No URL","snippet":"dropped"},
			{"url":"ftp://bad.example","title":"Bad scheme","snippet":"dropped"},
			{"url":"not a url","title":"Junk","snippet":"dropped"}]}}`)
	})
	a := newTestAdapter(t, WebResearchAdapter{
		Name:         "scraping-service",
		BaseURL:      srv.URL,
		Capabilities: []string{"search"},
		Search: &WebResearchAdapterCall{
			Path:        "/search",
			Query:       map[string]string{"q": "{query}", "limit": "{max_results}"},
			ResultsPath: "data.items",
			Fields:      WebResearchAdapterFields{URL: "url", Title: "title", Snippet: "snippet"},
		},
	}, 5*time.Second, 0)

	hits, err := a.Search(context.Background(), SearchQuery{Query: "test query & more", MaxResults: 2})
	if err != nil {
		t.Fatalf("search must succeed: %v", err)
	}
	if gotPath != "/search" {
		t.Fatalf("declared path must be used: %q", gotPath)
	}
	if gotQ != "test query & more" {
		t.Fatalf("query placeholder must be substituted and escaped: %q", gotQ)
	}
	if gotLimit != "2" {
		t.Fatalf("max_results placeholder must carry the clamped limit: %q", gotLimit)
	}
	if gotAccept != "application/json" {
		t.Fatalf("Accept: application/json expected: %q", gotAccept)
	}
	if len(hits) != 2 {
		t.Fatalf("hits must be clamped to max_results and drop URL-less/non-http entries: %+v", hits)
	}
	if hits[0].URL != "https://one.example" || hits[0].Title != "One" || hits[0].Snippet != "s1" || hits[0].Provider != "scraping-service" {
		t.Fatalf("field mapping mismatch: %+v", hits[0])
	}
	if hits[1].URL != "https://two.example" || hits[1].Title != "" || hits[1].Snippet != "" {
		t.Fatalf("missing optional fields normalize to empty: %+v", hits[1])
	}
}

func TestJSONAdapterPostMapping(t *testing.T) {
	var gotMethod, gotContentType string
	var gotBody map[string]string
	srv := jsonServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotContentType = r.Header.Get("Content-Type")
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Errorf("body decode: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"results":[{"url":"https://one.example","title":"One"}]}`)
	})
	a := newTestAdapter(t, WebResearchAdapter{
		Name:         "svc",
		BaseURL:      srv.URL,
		Capabilities: []string{"search"},
		Search: &WebResearchAdapterCall{
			Method:      "POST",
			Path:        "/v1/search",
			Body:        map[string]string{"query": "{query}", "fixed": "constant"},
			ResultsPath: "results",
			Fields:      WebResearchAdapterFields{URL: "url", Title: "title"},
		},
	}, 5*time.Second, 0)

	if _, err := a.Search(context.Background(), SearchQuery{Query: `quote " and \ backslash`}); err != nil {
		t.Fatalf("search must succeed: %v", err)
	}
	if gotMethod != http.MethodPost || gotContentType != "application/json" {
		t.Fatalf("POST contract mismatch: %s %s", gotMethod, gotContentType)
	}
	if gotBody["query"] != `quote " and \ backslash` {
		t.Fatalf("body values must be JSON-escaped verbatim: %+v", gotBody)
	}
	if gotBody["fixed"] != "constant" {
		t.Fatalf("literal parameters pass through: %+v", gotBody)
	}
}

func TestJSONAdapterFetchMapping(t *testing.T) {
	var gotMethod string
	var gotBody map[string]string
	srv := jsonServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"data":{"title":"Page Title","content":"mapped page text"},"extra":1}`)
	})
	a := newTestAdapter(t, WebResearchAdapter{
		Name:         "svc",
		BaseURL:      srv.URL,
		Capabilities: []string{"fetch"},
		Fetch: &WebResearchAdapterCall{
			Method:      "POST",
			Path:        "/content",
			Body:        map[string]string{"url": "{url}"},
			ContentPath: "data.content",
			TitlePath:   "data.title",
		},
	}, 5*time.Second, 0)

	target := mustParseURL(t, "https://target.example/page?a=1")
	doc, err := a.Fetch(context.Background(), target)
	if err != nil {
		t.Fatalf("fetch must succeed: %v", err)
	}
	if gotMethod != http.MethodPost || gotBody["url"] != "https://target.example/page?a=1" {
		t.Fatalf("fetch request mapping mismatch: %s %+v", gotMethod, gotBody)
	}
	if doc.Text != "mapped page text" || doc.Title != "Page Title" {
		t.Fatalf("response mapping mismatch: %+v", doc)
	}
	if doc.URL != "https://target.example/page?a=1" || doc.MIMEType != "text/plain" || doc.StatusCode != 200 {
		t.Fatalf("document envelope mismatch: %+v", doc)
	}
}

// --- Auth (AC: fixtures test auth) ---

func TestJSONAdapterAuth(t *testing.T) {
	t.Run("bearer-sent-when-key-configured", func(t *testing.T) {
		var gotAuth string
		srv := jsonServer(t, func(w http.ResponseWriter, r *http.Request) {
			gotAuth = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"results":[]}`)
		})
		a := newTestAdapter(t, WebResearchAdapter{
			Name: "svc", BaseURL: srv.URL, APIKey: "secret-key",
			Capabilities: []string{"search"},
			Search:       &WebResearchAdapterCall{Path: "/search", ResultsPath: "results", Fields: WebResearchAdapterFields{URL: "url"}},
		}, 5*time.Second, 0)
		if _, err := a.Search(context.Background(), SearchQuery{Query: "q"}); err != nil {
			t.Fatal(err)
		}
		if gotAuth != "Bearer secret-key" {
			t.Fatalf("credential must travel as Authorization: Bearer: %q", gotAuth)
		}
	})
	t.Run("no-header-without-key", func(t *testing.T) {
		var gotAuth string
		srv := jsonServer(t, func(w http.ResponseWriter, r *http.Request) {
			gotAuth = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"results":[]}`)
		})
		a := newTestAdapter(t, WebResearchAdapter{
			Name: "svc", BaseURL: srv.URL,
			Capabilities: []string{"search"},
			Search:       &WebResearchAdapterCall{Path: "/search", ResultsPath: "results", Fields: WebResearchAdapterFields{URL: "url"}},
		}, 5*time.Second, 0)
		if _, err := a.Search(context.Background(), SearchQuery{Query: "q"}); err != nil {
			t.Fatal(err)
		}
		if gotAuth != "" {
			t.Fatalf("no key must send no Authorization header: %q", gotAuth)
		}
	})
	t.Run("401-and-403-search-classify-search-auth", func(t *testing.T) {
		for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden} {
			srv := jsonServer(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(code) })
			a := newTestAdapter(t, WebResearchAdapter{
				Name: "svc", BaseURL: srv.URL,
				Capabilities: []string{"search"},
				Search:       &WebResearchAdapterCall{Path: "/search", ResultsPath: "results", Fields: WebResearchAdapterFields{URL: "url"}},
			}, 5*time.Second, 0)
			_, err := a.Search(context.Background(), SearchQuery{Query: "q"})
			if failureClassOf(err) != FailureSearchAuth {
				t.Fatalf("HTTP %d must classify search-auth: %v", code, err)
			}
		}
	})
	t.Run("401-fetch-classifies-fetch-status", func(t *testing.T) {
		srv := jsonServer(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
		a := newTestAdapter(t, WebResearchAdapter{
			Name: "svc", BaseURL: srv.URL,
			Capabilities: []string{"fetch"},
			Fetch:        &WebResearchAdapterCall{Path: "/content", ContentPath: "content"},
		}, 5*time.Second, 0)
		target := mustParseURL(t, "https://target.example")
		_, err := a.Fetch(context.Background(), target)
		if failureClassOf(err) != FailureFetchStatus {
			t.Fatalf("fetch 401 must classify fetch-status: %v", err)
		}
	})
}

// --- Errors (AC: fixtures test errors) ---

func TestJSONAdapterSearchErrors(t *testing.T) {
	base := func(srv *httptest.Server) WebResearchAdapter {
		return WebResearchAdapter{
			Name: "svc", BaseURL: srv.URL,
			Capabilities: []string{"search"},
			Search:       &WebResearchAdapterCall{Path: "/search", ResultsPath: "results", Fields: WebResearchAdapterFields{URL: "url"}},
		}
	}
	t.Run("500-search-unavailable", func(t *testing.T) {
		srv := jsonServer(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) })
		_, err := newTestAdapter(t, base(srv), 5*time.Second, 0).Search(context.Background(), SearchQuery{Query: "q"})
		if failureClassOf(err) != FailureSearchUnavailable {
			t.Fatalf("500 must classify search-unavailable: %v", err)
		}
	})
	t.Run("429-carries-retry-after", func(t *testing.T) {
		srv := jsonServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(429)
		})
		_, err := newTestAdapter(t, base(srv), 5*time.Second, 0).Search(context.Background(), SearchQuery{Query: "q"})
		if failureClassOf(err) != FailureSearchUnavailable || retryAfterOf(err) != 7*time.Second {
			t.Fatalf("429 must carry the bounded Retry-After hint: %v (retryAfter=%v)", err, retryAfterOf(err))
		}
	})
	t.Run("malformed-json", func(t *testing.T) {
		srv := jsonServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"results": `)
		})
		_, err := newTestAdapter(t, base(srv), 5*time.Second, 0).Search(context.Background(), SearchQuery{Query: "q"})
		if failureClassOf(err) != FailureSearchUnavailable {
			t.Fatalf("malformed JSON must classify search-unavailable: %v", err)
		}
	})
	t.Run("non-json-content-type", func(t *testing.T) {
		srv := jsonServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<html>{"results":[]}</html>`)
		})
		_, err := newTestAdapter(t, base(srv), 5*time.Second, 0).Search(context.Background(), SearchQuery{Query: "q"})
		if failureClassOf(err) != FailureSearchUnavailable {
			t.Fatalf("non-JSON content must classify search-unavailable: %v", err)
		}
	})
	t.Run("missing-results-path", func(t *testing.T) {
		srv := jsonServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"other":[]}`)
		})
		_, err := newTestAdapter(t, base(srv), 5*time.Second, 0).Search(context.Background(), SearchQuery{Query: "q"})
		if failureClassOf(err) != FailureSearchUnavailable || !strings.Contains(err.Error(), "results_path") {
			t.Fatalf("missing results_path must be a bounded mapping failure: %v", err)
		}
	})
	t.Run("results-path-not-array", func(t *testing.T) {
		srv := jsonServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"results":{"not":"an array"}}`)
		})
		_, err := newTestAdapter(t, base(srv), 5*time.Second, 0).Search(context.Background(), SearchQuery{Query: "q"})
		if failureClassOf(err) != FailureSearchUnavailable {
			t.Fatalf("non-array results must classify search-unavailable: %v", err)
		}
	})
	t.Run("timeout-classifies-search-timeout", func(t *testing.T) {
		srv := jsonServer(t, func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(300 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"results":[]}`)
		})
		start := time.Now()
		_, err := newTestAdapter(t, base(srv), 50*time.Millisecond, 0).Search(context.Background(), SearchQuery{Query: "q"})
		if failureClassOf(err) != FailureSearchTimeout {
			t.Fatalf("deadline must classify search-timeout: %v", err)
		}
		if time.Since(start) > 2*time.Second {
			t.Fatal("timeout must bound the request")
		}
	})
	t.Run("cancellation-classifies-search-canceled", func(t *testing.T) {
		srv := jsonServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"results":[]}`)
		})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := newTestAdapter(t, base(srv), 5*time.Second, 0).Search(ctx, SearchQuery{Query: "q"})
		if failureClassOf(err) != FailureSearchCanceled {
			t.Fatalf("cancellation must classify search-canceled: %v", err)
		}
	})
}

func TestJSONAdapterFetchErrors(t *testing.T) {
	base := func(srv *httptest.Server) WebResearchAdapter {
		return WebResearchAdapter{
			Name: "svc", BaseURL: srv.URL,
			Capabilities: []string{"fetch"},
			Fetch:        &WebResearchAdapterCall{Path: "/content", ContentPath: "content"},
		}
	}
	target := mustParseURL(t, "https://target.example")
	t.Run("500-fetch-status", func(t *testing.T) {
		srv := jsonServer(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) })
		_, err := newTestAdapter(t, base(srv), 5*time.Second, 0).Fetch(context.Background(), target)
		if failureClassOf(err) != FailureFetchStatus {
			t.Fatalf("500 must classify fetch-status: %v", err)
		}
	})
	t.Run("429-fetch-rate-limited", func(t *testing.T) {
		srv := jsonServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "3")
			w.WriteHeader(429)
		})
		_, err := newTestAdapter(t, base(srv), 5*time.Second, 0).Fetch(context.Background(), target)
		if failureClassOf(err) != FailureFetchStatus || retryAfterOf(err) != 3*time.Second {
			t.Fatalf("429 must be a retryable fetch-status with the hint: %v", err)
		}
	})
	t.Run("missing-content-path", func(t *testing.T) {
		srv := jsonServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"other":"x"}`)
		})
		_, err := newTestAdapter(t, base(srv), 5*time.Second, 0).Fetch(context.Background(), target)
		if failureClassOf(err) != FailureFetchStatus || !strings.Contains(err.Error(), "content_path") {
			t.Fatalf("missing content_path must be a bounded mapping failure: %v", err)
		}
	})
	t.Run("content-path-not-string", func(t *testing.T) {
		srv := jsonServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"content":{"nested":true}}`)
		})
		_, err := newTestAdapter(t, base(srv), 5*time.Second, 0).Fetch(context.Background(), target)
		if failureClassOf(err) != FailureFetchStatus {
			t.Fatalf("non-string content must classify fetch-status: %v", err)
		}
	})
	t.Run("timeout-classifies-fetch-timeout", func(t *testing.T) {
		srv := jsonServer(t, func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(300 * time.Millisecond)
		})
		_, err := newTestAdapter(t, base(srv), 50*time.Millisecond, 0).Fetch(context.Background(), target)
		if failureClassOf(err) != FailureFetchTimeout {
			t.Fatalf("deadline must classify fetch-timeout: %v", err)
		}
	})
	t.Run("cancellation-classifies-fetch-canceled", func(t *testing.T) {
		srv := jsonServer(t, func(w http.ResponseWriter, r *http.Request) {})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := newTestAdapter(t, base(srv), 5*time.Second, 0).Fetch(ctx, target)
		if failureClassOf(err) != FailureFetchCanceled {
			t.Fatalf("cancellation must classify fetch-canceled: %v", err)
		}
	})
}

// --- Limits (AC: fixtures test limits) ---

func TestJSONAdapterLimits(t *testing.T) {
	t.Run("oversized-response-rejected", func(t *testing.T) {
		srv := jsonServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			// > 4 MiB response: the cap must reject before any parsing.
			big := strings.Repeat("x", adapterResponseMaxBytes+1)
			fmt.Fprintf(w, `{"results":[{"url":"https://one.example","title":"%s"}]}`, big)
		})
		a := newTestAdapter(t, WebResearchAdapter{
			Name: "svc", BaseURL: srv.URL,
			Capabilities: []string{"search"},
			Search:       &WebResearchAdapterCall{Path: "/search", ResultsPath: "results", Fields: WebResearchAdapterFields{URL: "url"}},
		}, 10*time.Second, 0)
		_, err := a.Search(context.Background(), SearchQuery{Query: "q"})
		if failureClassOf(err) != FailureSearchUnavailable || !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("oversized response must be a bounded failure: %v", err)
		}
	})
	t.Run("fetch-content-truncated-to-bound", func(t *testing.T) {
		srv := jsonServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			data, _ := json.Marshal(map[string]any{"content": strings.Repeat("y", 5000)})
			w.Write(data)
		})
		a := newTestAdapter(t, WebResearchAdapter{
			Name: "svc", BaseURL: srv.URL,
			Capabilities: []string{"fetch"},
			Fetch:        &WebResearchAdapterCall{Path: "/content", ContentPath: "content"},
		}, 5*time.Second, 1024)
		target := mustParseURL(t, "https://target.example")
		doc, err := a.Fetch(context.Background(), target)
		if err != nil {
			t.Fatal(err)
		}
		if !doc.Truncated || doc.Bytes != 1024 || len(doc.Text) != 1024 {
			t.Fatalf("mapped content must truncate to the fetch bound with the flag: %+v (bytes=%d)", doc, doc.Bytes)
		}
	})
	t.Run("hit-count-clamped", func(t *testing.T) {
		items := make([]string, 0, 60)
		for i := 0; i < 60; i++ {
			items = append(items, fmt.Sprintf(`{"url":"https://h%d.example"}`, i))
		}
		srv := jsonServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"results":[%s]}`, strings.Join(items, ","))
		})
		a := newTestAdapter(t, WebResearchAdapter{
			Name: "svc", BaseURL: srv.URL,
			Capabilities: []string{"search"},
			Search:       &WebResearchAdapterCall{Path: "/search", ResultsPath: "results", Fields: WebResearchAdapterFields{URL: "url"}},
		}, 5*time.Second, 0)
		hits, err := a.Search(context.Background(), SearchQuery{Query: "q", MaxResults: 60})
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) != webResearchMaxResultsLimit {
			t.Fatalf("hits must clamp to the global bound (%d): got %d", webResearchMaxResultsLimit, len(hits))
		}
	})
}

// --- Origin constraints (AC: fixtures test origin constraints) ---

func TestJSONAdapterOriginConstraints(t *testing.T) {
	t.Run("cross-origin-redirect-blocked", func(t *testing.T) {
		var otherHits int
		other := jsonServer(t, func(w http.ResponseWriter, r *http.Request) {
			otherHits++
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"results":[]}`)
		})
		srv := jsonServer(t, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, other.URL+"/stolen", http.StatusFound)
		})
		a := newTestAdapter(t, WebResearchAdapter{
			Name: "svc", BaseURL: srv.URL, APIKey: "secret-key",
			Capabilities: []string{"search"},
			Search:       &WebResearchAdapterCall{Path: "/search", ResultsPath: "results", Fields: WebResearchAdapterFields{URL: "url"}},
		}, 5*time.Second, 0)
		_, err := a.Search(context.Background(), SearchQuery{Query: "q"})
		if err == nil || !strings.Contains(err.Error(), "cross-origin redirect blocked") {
			t.Fatalf("cross-origin redirect must fail closed: %v", err)
		}
		if otherHits != 0 {
			t.Fatal("the blocked redirect target must never be contacted (no credential leakage)")
		}
	})
	t.Run("same-origin-redirect-followed", func(t *testing.T) {
		srv := jsonServer(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/search" {
				http.Redirect(w, r, "/v2/search", http.StatusFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"results":[{"url":"https://one.example"}]}`)
		})
		a := newTestAdapter(t, WebResearchAdapter{
			Name: "svc", BaseURL: srv.URL,
			Capabilities: []string{"search"},
			Search:       &WebResearchAdapterCall{Path: "/search", ResultsPath: "results", Fields: WebResearchAdapterFields{URL: "url"}},
		}, 5*time.Second, 0)
		hits, err := a.Search(context.Background(), SearchQuery{Query: "q"})
		if err != nil || len(hits) != 1 {
			t.Fatalf("same-origin redirect must be followed: %v %+v", err, hits)
		}
	})
}

// --- Invalid config (AC: fixtures test invalid config) ---

func TestJSONAdapterConfigValidation(t *testing.T) {
	valid := func() WebResearchAdapter {
		return WebResearchAdapter{
			Name:         "scraping-service",
			BaseURL:      "https://scraping.example",
			Capabilities: []string{"search"},
			Search: &WebResearchAdapterCall{
				Path:        "/search",
				Query:       map[string]string{"q": "{query}", "limit": "{max_results}"},
				ResultsPath: "results.items",
				Fields:      WebResearchAdapterFields{URL: "url", Title: "title"},
			},
		}
	}
	withAdapters := func(adapters ...WebResearchAdapter) WebResearch {
		wr := adapterTestConfig()
		wr.Adapters = adapters
		return wr
	}
	t.Run("valid-config-passes", func(t *testing.T) {
		if err := validateWebResearch(withAdapters(valid())); err != nil {
			t.Fatalf("valid adapter must pass: %v", err)
		}
	})
	cases := []struct {
		name    string
		adapter WebResearchAdapter
		wantErr string
	}{
		{"uppercase-name", func() WebResearchAdapter { a := valid(); a.Name = "Scraping"; return a }(), "name"},
		{"reserved-name", func() WebResearchAdapter { a := valid(); a.Name = "fetch"; return a }(), "reserved"},
		{"backend-name-collision", func() WebResearchAdapter { a := valid(); a.Name = "searxng"; return a }(), "reserved"},
		{"duplicate-name", WebResearchAdapter{}, "duplicate"}, // handled below (needs two adapters)
		{"empty-base-url", func() WebResearchAdapter { a := valid(); a.BaseURL = ""; return a }(), "base_url"},
		{"base-url-with-path", func() WebResearchAdapter { a := valid(); a.BaseURL = "https://scraping.example/api"; return a }(), "bare origin"},
		{"base-url-with-query", func() WebResearchAdapter { a := valid(); a.BaseURL = "https://scraping.example?k=***"; return a }(), "bare origin"},
		{"no-capabilities", func() WebResearchAdapter { a := valid(); a.Capabilities = nil; a.Search = nil; return a }(), "capabilities"},
		{"unknown-capability", func() WebResearchAdapter { a := valid(); a.Capabilities = []string{"execute"}; return a }(), "unknown capability"},
		{"search-block-without-capability", func() WebResearchAdapter { a := valid(); a.Capabilities = []string{"fetch"}; return a }(), "iff"},
		{"capability-without-search-block", func() WebResearchAdapter { a := valid(); a.Search = nil; return a }(), "iff"},
		{"absolute-path", func() WebResearchAdapter { a := valid(); a.Search.Path = "https://evil.example/search"; return a }(), "path"},
		{"protocol-relative-path", func() WebResearchAdapter { a := valid(); a.Search.Path = "//evil.example/search"; return a }(), "protocol-relative"},
		{"dot-segment-path", func() WebResearchAdapter { a := valid(); a.Search.Path = "/../etc"; return a }(), "dot segments"},
		{"query-in-path", func() WebResearchAdapter { a := valid(); a.Search.Path = "/search?x=1"; return a }(), "query"},
		{"get-with-body", func() WebResearchAdapter { a := valid(); a.Search.Body = map[string]string{"x": "1"}; return a }(), "POST"},
		{"unknown-placeholder", func() WebResearchAdapter { a := valid(); a.Search.Query["x"] = "{command}"; return a }(), "not allowed"},
		{"unterminated-placeholder", func() WebResearchAdapter { a := valid(); a.Search.Query["x"] = "{query"; return a }(), "unterminated"},
		{"unmatched-brace", func() WebResearchAdapter { a := valid(); a.Search.Query["x"] = "}"; return a }(), "unmatched"},
		{"fetch-uses-search-placeholder", func() WebResearchAdapter {
			a := valid()
			a.Capabilities = []string{"fetch"}
			a.Search = nil
			a.Fetch = &WebResearchAdapterCall{Method: "POST", Path: "/content", Body: map[string]string{"q": "{query}"}, ContentPath: "content"}
			return a
		}(), "not allowed"},
		{"empty-results-path", func() WebResearchAdapter { a := valid(); a.Search.ResultsPath = ""; return a }(), "results_path"},
		{"invalid-results-path", func() WebResearchAdapter { a := valid(); a.Search.ResultsPath = "results..items"; return a }(), "dot-path"},
		{"missing-fields-url", func() WebResearchAdapter { a := valid(); a.Search.Fields.URL = ""; return a }(), "fields.url"},
		{"invalid-fields-url", func() WebResearchAdapter { a := valid(); a.Search.Fields.URL = "a..b"; return a }(), "dot-path"},
		{"bad-method", func() WebResearchAdapter { a := valid(); a.Search.Method = "DELETE"; return a }(), "GET or POST"},
		{"bad-param-name", func() WebResearchAdapter {
			a := valid()
			a.Search.Query = map[string]string{"q;drop": "{query}"}
			return a
		}(), "parameter name"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "duplicate-name" {
				err := validateWebResearch(withAdapters(valid(), valid()))
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("duplicate adapter names must reject: %v", err)
				}
				return
			}
			err := validateWebResearch(withAdapters(tc.adapter))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("invalid adapter must reject with %q: %v", tc.wantErr, err)
			}
		})
	}
	t.Run("adapter-count-limit", func(t *testing.T) {
		adapters := make([]WebResearchAdapter, 0, webResearchAdaptersLimit+1)
		for i := 0; i <= webResearchAdaptersLimit; i++ {
			a := valid()
			a.Name = fmt.Sprintf("svc-%d", i)
			adapters = append(adapters, a)
		}
		if err := validateWebResearch(withAdapters(adapters...)); err == nil {
			t.Fatal("more than the adapter limit must reject")
		}
	})
	t.Run("fetch-mapping-validation", func(t *testing.T) {
		a := valid()
		a.Capabilities = []string{"search", "fetch"}
		a.Fetch = &WebResearchAdapterCall{Path: "/content", ContentPath: "data.content", TitlePath: "data.title"}
		if err := validateWebResearch(withAdapters(a)); err != nil {
			t.Fatalf("valid dual-capability adapter must pass: %v", err)
		}
		a.Fetch.ContentPath = ""
		if err := validateWebResearch(withAdapters(a)); err == nil {
			t.Fatal("fetch without content_path must reject")
		}
	})
}

// --- Router integration (chain order, fallback, fetch fall-through) ---

func TestResearchRouterSearchAdapter(t *testing.T) {
	// The primary backend fails; the adapter (declared after it) serves
	// the search under the explicit fallback policy.
	searxng := jsonServer(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) })
	adapterSrv := jsonServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"results":[{"url":"https://adapter.example","title":"Adapter hit"}]}`)
	})
	stateDir := t.TempDir()
	cfg := testConfig(stateDir)
	cfg.WebResearch = adapterTestConfig()
	cfg.WebResearch.Search.BackendURL = searxng.URL
	cfg.WebResearch.Fallback = []string{string(FailureSearchUnavailable)}
	cfg.WebResearch.Adapters = []WebResearchAdapter{{
		Name:         "scraping-service",
		BaseURL:      adapterSrv.URL,
		Capabilities: []string{"search"},
		Search:       &WebResearchAdapterCall{Path: "/search", Query: map[string]string{"q": "{query}"}, ResultsPath: "results", Fields: WebResearchAdapterFields{URL: "url", Title: "title"}},
	}}
	router, err := NewResearchRouter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	order := router.ProviderOrder()
	if len(order) != 2 || order[0] != "searxng" || order[1] != "scraping-service" {
		t.Fatalf("adapter must join the chain after the backend, in config order: %v", order)
	}
	report, err := router.Search(context.Background(), SearchQuery{Query: "q"})
	if err != nil {
		t.Fatalf("fallback to the adapter must succeed: %v", err)
	}
	if report.Provider != "scraping-service" || len(report.Results) != 1 || report.Results[0].URL != "https://adapter.example" {
		t.Fatalf("adapter result mismatch: %+v", report)
	}
	if len(report.Failures) != 1 || report.Failures[0].Provider != "searxng" {
		t.Fatalf("the backend failure must be recorded: %+v", report.Failures)
	}
	if len(report.Attempts) != 2 || report.Attempts[0].Class != string(FailureSearchUnavailable) || report.Attempts[1].Class != researchAttemptOK {
		t.Fatalf("attempt metadata must record both consultations: %+v", report.Attempts)
	}

	// Default fail-closed policy: without fallback the adapter is never
	// consulted (pre-#54 semantics unchanged for adapters too).
	cfg.WebResearch.Fallback = nil
	router2, err := NewResearchRouter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := router2.Search(context.Background(), SearchQuery{Query: "q"}); err == nil {
		t.Fatal("search must fail when the backend fails and fallback is not configured")
	}
}

func TestResearchRouterFetchAdapter(t *testing.T) {
	adapterSrv := jsonServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"content":"adapter-mapped-content"}`)
	})
	page := jsonServer(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "secure-fetcher-body")
	})
	stateDir := t.TempDir()
	cfg := testConfig(stateDir)
	cfg.WebResearch = adapterTestConfig()
	cfg.WebResearch.Adapters = []WebResearchAdapter{{
		Name:         "scraping-service",
		BaseURL:      adapterSrv.URL,
		Capabilities: []string{"fetch"},
		Fetch:        &WebResearchAdapterCall{Path: "/content", Query: map[string]string{"url": "{url}"}, ContentPath: "content"},
	}}

	t.Run("adapter-wins-before-secure-fetcher", func(t *testing.T) {
		router, err := NewResearchRouter(cfg)
		if err != nil {
			t.Fatal(err)
		}
		report, err := router.Fetch(context.Background(), "https://target.example/page")
		if err != nil {
			t.Fatalf("adapter fetch must succeed: %v", err)
		}
		if len(report.Docs) != 1 || report.Docs[0].Text != "adapter-mapped-content" {
			t.Fatalf("adapter document mismatch: %+v", report.Docs)
		}
	})

	t.Run("adapter-failure-falls-through-to-secure-fetcher", func(t *testing.T) {
		broken := cfg
		broken.WebResearch.Adapters[0].BaseURL = "http://127.0.0.1:1" // connection refused
		broken.WebResearch.HTTPExceptions = []string{strings.TrimPrefix(page.URL, "http://")}
		router, err := NewResearchRouter(broken)
		if err != nil {
			t.Fatal(err)
		}
		report, err := router.Fetch(context.Background(), page.URL)
		if err != nil {
			t.Fatalf("fall-through fetch must succeed: %v", err)
		}
		if len(report.Failures) != 1 || report.Failures[0].Provider != "fetch:scraping-service" {
			t.Fatalf("adapter failure must be recorded: %+v", report.Failures)
		}
		if len(report.Docs) != 1 || report.Docs[0].Text != "secure-fetcher-body" {
			t.Fatalf("secure fetcher must serve the fall-through: %+v", report.Docs)
		}
	})

	t.Run("no-adapters-keeps-secure-fetcher", func(t *testing.T) {
		plain := cfg
		plain.WebResearch.Adapters = nil
		plain.WebResearch.HTTPExceptions = []string{strings.TrimPrefix(page.URL, "http://")}
		router, err := NewResearchRouter(plain)
		if err != nil {
			t.Fatal(err)
		}
		report, err := router.Fetch(context.Background(), page.URL)
		if err != nil {
			t.Fatal(err)
		}
		if len(report.Docs) != 1 || report.Docs[0].Text != "secure-fetcher-body" {
			t.Fatalf("pre-#66 fetch path must be unchanged: %+v", report.Docs)
		}
	})
}

// --- Config loading (secret reference + expansion) ---

func TestReadConfigWebResearchAdapters(t *testing.T) {
	t.Setenv("ADAPTER_SECRET", "expanded-secret-value")
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	yaml := `repo: owner/repo
state_dir: ./work
check_commands: ["go test ./..."]
models:
  investigate: {provider: ollama, id: reviewer, thinking: low}
  plan: {provider: ollama, id: planner, thinking: medium}
  implement: {provider: ollama, id: coder, thinking: "off"}
  review: {provider: ollama, id: reviewer, thinking: low}
  chat: {provider: ollama, id: reviewer, thinking: low}
allowed_models: [planner, coder, reviewer]
telegram_chat_id: 123
web_research:
  enabled: true
  allowed_roles: [investigate]
  search:
    backend: searxng
    backend_url: http://searxng.example:8080
  adapters:
    - name: scraping-service
      base_url: "${ADAPTER_BASE}"
      api_key: "${ADAPTER_SECRET}"
      capabilities: [search]
      search:
        path: /search
        query: {q: "{query}"}
        results_path: results
        fields: {url: url}
`
	if err := os.WriteFile(path, []byte(yaml), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ADAPTER_BASE", "https://scraping.example")
	cfg, err := ReadConfig(path)
	if err != nil {
		t.Fatalf("valid adapter config must load: %v", err)
	}
	if len(cfg.WebResearch.Adapters) != 1 {
		t.Fatalf("adapter must load: %+v", cfg.WebResearch.Adapters)
	}
	a := cfg.WebResearch.Adapters[0]
	if a.BaseURL != "https://scraping.example" || a.APIKey != "expanded-secret-value" {
		t.Fatalf("base_url and api_key must expand: %+v", a)
	}
	if a.rawAPIKey != "${ADAPTER_SECRET}" {
		t.Fatalf("raw api_key must be preserved for source reporting: %q", a.rawAPIKey)
	}
	if got := webResearchAdapterKeySource(a); got != "env: ADAPTER_SECRET" {
		t.Fatalf("key source must report the env reference, never the value: %q", got)
	}
}

// mustParseURL is the test seam for target URLs (fixtures never hit the
// network for these targets — adapters map them into request parameters).
func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}
