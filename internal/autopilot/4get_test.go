package autopilot

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Issue #58, AC-1: fixtures derived from the VERIFIED 4get contract (the
// official API documentation at https://4get.ca/api.txt and the upstream
// source, git.lolcat.ca/lolcat/4get): GET /api/v1/web?s=<query>; optional
// "pass" token as Cookie: pass=<token>; HTTP 401 on missing/expired pass;
// HTTP 429 when rate limited; HTTP 200 + status != "ok" for API/scraper
// errors; success envelope {"status":"ok","web":[{title,description,url,
// ...}]}. Loopback httptest servers only — no real network, no tokens.
func Test4getProvider(t *testing.T) {
	// okEnvelope renders the verified success shape (the extra indexes —
	// spelling, npt, answer, image, video, news, related — are present in
	// real responses and must be ignored, not required).
	okEnvelope := func(web string) string {
		return `{"status":"ok","spelling":{"type":"no_correction","using":null,"correction":null},"npt":null,"answer":[],` + web + `,"image":[],"video":[],"news":[],"related":[]}`
	}
	t.Run("success-parse", func(t *testing.T) {
		var gotPath, gotQuery, gotCookie string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			gotQuery = r.URL.Query().Get("s")
			gotCookie = r.Header.Get("Cookie")
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, okEnvelope(`"web":[
				{"title":"One","description":"snippet one","url":"https://one.example","type":"web"},
				{"title":null,"description":null,"url":"https://two.example","type":"web"},
				{"title":"Dropped","description":"no url","url":null,"type":"web"}]`))
		}))
		defer srv.Close()
		p, err := New4getProvider(srv.URL, "", time.Second)
		if err != nil {
			t.Fatal(err)
		}
		hits, err := p.Search(context.Background(), SearchQuery{Query: "test query", MaxResults: 10})
		if err != nil {
			t.Fatalf("search must succeed: %v", err)
		}
		if gotPath != "/api/v1/web" {
			t.Fatalf("contract endpoint must be /api/v1/web: %q", gotPath)
		}
		if gotQuery != "test query" {
			t.Fatalf("contract query param must be s: %q", gotQuery)
		}
		if gotCookie != "" {
			t.Fatalf("no token must send no Cookie header: %q", gotCookie)
		}
		if len(hits) != 2 {
			t.Fatalf("url-less entries must be dropped: %+v", hits)
		}
		if hits[0].URL != "https://one.example" || hits[0].Title != "One" ||
			hits[0].Snippet != "snippet one" || hits[0].Provider != "4get" {
			t.Fatalf("hit must normalize to SearchHit with Provider=4get: %+v", hits[0])
		}
		if hits[1].Title != "" || hits[1].Snippet != "" {
			t.Fatalf("null title/description must normalize to empty strings: %+v", hits[1])
		}
	})
	// Contract-verified credential transport: the optional "pass" token
	// travels ONLY as the request cookie (lib/bot_protection.php reads
	// $_COOKIE["pass"]) — never as an Authorization header.
	t.Run("pass-cookie-when-keyed", func(t *testing.T) {
		var gotCookie, gotAuth string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotCookie = r.Header.Get("Cookie")
			gotAuth = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, okEnvelope(`"web":[]`))
		}))
		defer srv.Close()
		p, err := New4getProvider(srv.URL, "4GET-PASS-1", time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.Search(context.Background(), SearchQuery{Query: "q"}); err != nil {
			t.Fatal(err)
		}
		if gotCookie != "pass=4GET-PASS-1" {
			t.Fatalf("token must travel only as the pass cookie: %q", gotCookie)
		}
		if gotAuth != "" {
			t.Fatalf("the 4get contract carries no Authorization header: %q", gotAuth)
		}
	})
	t.Run("no-token-no-cookie-header", func(t *testing.T) {
		var gotCookie string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotCookie = r.Header.Get("Cookie")
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, okEnvelope(`"web":[]`))
		}))
		defer srv.Close()
		p, err := New4getProvider(srv.URL, "", time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.Search(context.Background(), SearchQuery{Query: "q"}); err != nil {
			t.Fatal(err)
		}
		if gotCookie != "" {
			t.Fatalf("no token must send no Cookie header: %q", gotCookie)
		}
	})
	// AC-1: a successful response with zero results is a success (empty
	// hit list, no error), not a failure.
	t.Run("empty-results", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, okEnvelope(`"web":[]`))
		}))
		defer srv.Close()
		p, err := New4getProvider(srv.URL, "", time.Second)
		if err != nil {
			t.Fatal(err)
		}
		hits, err := p.Search(context.Background(), SearchQuery{Query: "q"})
		if err != nil {
			t.Fatalf("empty success must not error: %v", err)
		}
		if len(hits) != 0 {
			t.Fatalf("empty success must return no hits: %+v", hits)
		}
	})
	// Verified: captcha-protected instances answer missing/expired pass
	// with HTTP 401 -> search-auth (terminal, never a fallback trigger).
	t.Run("pass-missing-401", func(t *testing.T) {
		const token = "4GET-PASS-401"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"status":"The \"pass\" token in your cookies is missing or has expired!!"}`)
		}))
		defer srv.Close()
		p, _ := New4getProvider(srv.URL, token, time.Second)
		_, err := p.Search(context.Background(), SearchQuery{Query: "q"})
		if err == nil {
			t.Fatal("401 must fail")
		}
		if failureClassOf(err) != FailureSearchAuth {
			t.Fatalf("class must be search-auth: %v", err)
		}
		// token-not-in-error: the pass value must appear in no bounded message.
		if strings.Contains(err.Error(), token) {
			t.Fatalf("failure must not carry the token: %v", err)
		}
	})
	t.Run("forbidden-403", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "no", http.StatusForbidden)
		}))
		defer srv.Close()
		p, _ := New4getProvider(srv.URL, "4GET-PASS-1", time.Second)
		if _, err := p.Search(context.Background(), SearchQuery{Query: "q"}); err == nil {
			t.Fatal("403 must fail")
		} else if failureClassOf(err) != FailureSearchAuth {
			t.Fatalf("class must be search-auth: %v", err)
		}
	})
	// Verified: HTTP 429 is the instance's rate-limit (or invalid-pass)
	// answer -> search-unavailable (transient class, distinct from auth).
	t.Run("rate-limited-429", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"status":"You love 4get too much. Try again in 2m05s."}`)
		}))
		defer srv.Close()
		p, _ := New4getProvider(srv.URL, "", time.Second)
		if _, err := p.Search(context.Background(), SearchQuery{Query: "q"}); err == nil {
			t.Fatal("429 must fail")
		} else if failureClassOf(err) != FailureSearchUnavailable {
			t.Fatalf("class must be search-unavailable: %v", err)
		}
	})
	t.Run("server-error-500", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		}))
		defer srv.Close()
		p, _ := New4getProvider(srv.URL, "", time.Second)
		if _, err := p.Search(context.Background(), SearchQuery{Query: "q"}); err == nil {
			t.Fatal("500 must fail")
		} else if failureClassOf(err) != FailureSearchUnavailable {
			t.Fatalf("class must be search-unavailable: %v", err)
		}
	})
	// Verified: the documented success marker is "status" == "ok" —
	// anything else (even at HTTP 200, e.g. disabled API or a scraper
	// exception) is a failure. The server-provided status string is
	// surfaced (as the docs direct), bounded, and never carries the token.
	t.Run("status-not-ok", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"status":"The server administrator disabled the API!"}`)
		}))
		defer srv.Close()
		p, _ := New4getProvider(srv.URL, "4GET-PASS-1", time.Second)
		_, err := p.Search(context.Background(), SearchQuery{Query: "q"})
		if err == nil {
			t.Fatal("status != ok must fail")
		}
		if failureClassOf(err) != FailureSearchUnavailable {
			t.Fatalf("class must be search-unavailable: %v", err)
		}
		if !strings.Contains(err.Error(), "The server administrator disabled the API!") {
			t.Fatalf("failure must surface the bounded status string: %v", err)
		}
		if strings.Contains(err.Error(), "4GET-PASS-1") {
			t.Fatalf("failure must not carry the token: %v", err)
		}
		if len(err.Error()) > 340 {
			t.Fatalf("failure message must stay bounded: %d chars: %v", len(err.Error()), err)
		}
	})
	t.Run("non-json", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, "<html>not json</html>")
		}))
		defer srv.Close()
		p, _ := New4getProvider(srv.URL, "", time.Second)
		if _, err := p.Search(context.Background(), SearchQuery{Query: "q"}); err == nil {
			t.Fatal("non-JSON must fail")
		} else if failureClassOf(err) != FailureSearchUnavailable {
			t.Fatalf("class must be search-unavailable: %v", err)
		}
	})
	// AC-1: a JSON content-type body that fails json.Unmarshal is
	// search-unavailable with a bounded message — no body echo.
	t.Run("malformed-json-no-body-echo", func(t *testing.T) {
		const sentinel = "MALFORMED-4GET-SENTINEL-0123456789"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"web": `+sentinel+`}`)
		}))
		defer srv.Close()
		p, _ := New4getProvider(srv.URL, "", time.Second)
		_, err := p.Search(context.Background(), SearchQuery{Query: "q"})
		if err == nil {
			t.Fatal("malformed JSON must fail")
		}
		if failureClassOf(err) != FailureSearchUnavailable {
			t.Fatalf("class must be search-unavailable: %v", err)
		}
		if strings.Contains(err.Error(), sentinel) {
			t.Fatalf("failure must not echo body content: %v", err)
		}
		if len(err.Error()) > 340 {
			t.Fatalf("failure message must stay bounded: %d chars: %v", len(err.Error()), err)
		}
	})
	t.Run("empty-payload", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
		}))
		defer srv.Close()
		p, _ := New4getProvider(srv.URL, "", time.Second)
		if _, err := p.Search(context.Background(), SearchQuery{Query: "q"}); err == nil {
			t.Fatal("empty body must fail")
		} else if failureClassOf(err) != FailureSearchUnavailable {
			t.Fatalf("class must be search-unavailable: %v", err)
		}
	})
	t.Run("response-cap", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, strings.Repeat(`{"url":"https://x.example","title":"t","description":"c"}`, 100000))
		}))
		defer srv.Close()
		p, _ := New4getProvider(srv.URL, "", time.Second)
		if _, err := p.Search(context.Background(), SearchQuery{Query: "q"}); err == nil {
			t.Fatal("oversized response must fail")
		} else if failureClassOf(err) != FailureSearchUnavailable {
			t.Fatalf("class must be search-unavailable: %v", err)
		}
	})
	// The 4get API has no result-count parameter: the bound is enforced
	// client-side after normalization.
	t.Run("clamps-max-results", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, okEnvelope(`"web":[
				{"title":"1","description":"d","url":"https://a.example"},
				{"title":"2","description":"d","url":"https://b.example"},
				{"title":"3","description":"d","url":"https://c.example"}]`))
		}))
		defer srv.Close()
		p, err := New4getProvider(srv.URL, "", time.Second)
		if err != nil {
			t.Fatal(err)
		}
		hits, err := p.Search(context.Background(), SearchQuery{Query: "q", MaxResults: 2})
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) != 2 {
			t.Fatalf("provider must clamp to the requested bound: %+v", hits)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(300 * time.Millisecond)
			fmt.Fprint(w, okEnvelope(`"web":[]`))
		}))
		defer srv.Close()
		p, err := New4getProvider(srv.URL, "", 50*time.Millisecond)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.Search(context.Background(), SearchQuery{Query: "q"}); err == nil {
			t.Fatal("slow backend must hit the timeout")
		} else if failureClassOf(err) != FailureSearchTimeout {
			t.Fatalf("class must be search-timeout: %v", err)
		}
	})
	// Channel-synced mid-flight cancellation (same deterministic pattern
	// as TestSearXNGProvider): canceled classifies as search-canceled —
	// distinct, terminal, never conflated with search-timeout.
	t.Run("context-canceled", func(t *testing.T) {
		started := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-r.Context().Done()
		}))
		defer srv.Close()
		p, err := New4getProvider(srv.URL, "", 10*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			<-started
			cancel()
		}()
		if _, err := p.Search(ctx, SearchQuery{Query: "q"}); err == nil {
			t.Fatal("canceled context must fail the search")
		} else if failureClassOf(err) != FailureSearchCanceled {
			t.Fatalf("class must be search-canceled: %v", err)
		}
	})
	t.Run("bad-backend-url", func(t *testing.T) {
		if _, err := New4getProvider("ftp://nope", "", time.Second); err == nil {
			t.Fatal("non-http backend URL must be rejected")
		}
	})
	// Redirect safety: the pass token (and any credential) never crosses
	// hosts on a redirect.
	t.Run("cross-host-redirect-strips-pass", func(t *testing.T) {
		var gotCookie string
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotCookie = r.Header.Get("Cookie")
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, okEnvelope(`"web":[]`))
		}))
		defer target.Close()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/api/v1/web", http.StatusFound)
		}))
		defer srv.Close()
		p, err := New4getProvider(srv.URL, "4GET-PASS-1", time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.Search(context.Background(), SearchQuery{Query: "q"}); err != nil {
			t.Fatalf("redirected search must succeed: %v", err)
		}
		if gotCookie != "" {
			t.Fatalf("pass token must not cross hosts: %q", gotCookie)
		}
	})
	// Redirect budget: more than webFetchDefaultMaxRedirects same-host
	// hops is a bounded provider-error, never an unbounded loop.
	t.Run("redirect-budget", func(t *testing.T) {
		hops := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hops++
			http.Redirect(w, r, "/loop", http.StatusFound)
		}))
		defer srv.Close()
		p, err := New4getProvider(srv.URL, "", time.Second)
		if err != nil {
			t.Fatal(err)
		}
		_, err = p.Search(context.Background(), SearchQuery{Query: "q"})
		if err == nil {
			t.Fatal("redirect loop must fail")
		}
		if failureClassOf(err) != FailureProviderError {
			t.Fatalf("class must be provider-error: %v", err)
		}
		if !strings.Contains(err.Error(), "redirect budget exhausted") {
			t.Fatalf("failure must name the redirect budget: %v", err)
		}
		if hops > webFetchDefaultMaxRedirects {
			t.Fatalf("redirects must stop at the budget: %d hops", hops)
		}
	})
}

// Issue #58, AC-2/AC-3: router dispatch for the 4get backend — exactly one
// provider registered, credential safety in the child env, config
// validation of the widened allowlist.
func Test4getRouterIntegration(t *testing.T) {
	t.Run("dispatch-4get", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"status":"ok","web":[{"title":"One","description":"s","url":"https://one.example"}]}`)
		}))
		defer srv.Close()
		stateDir := t.TempDir()
		cfg := testConfig(stateDir)
		cfg.WebResearch = WebResearch{
			Enabled:      true,
			AllowedRoles: []string{"investigate"},
			Search: WebResearchSearch{
				Backend:    "4get",
				BackendURL: srv.URL,
			},
			TimeoutSeconds: 60,
		}
		router, err := NewResearchRouter(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if got := router.ProviderOrder(); len(got) != 1 || got[0] != "4get" {
			t.Fatalf("router must register exactly one 4get provider: %v", got)
		}
		report, err := router.Search(context.Background(), SearchQuery{Query: "q"})
		if err != nil {
			t.Fatalf("router search must succeed: %v", err)
		}
		if report.Provider != "4get" || len(report.Results) != 1 ||
			report.Results[0].URL != "https://one.example" || report.Results[0].Provider != "4get" {
			t.Fatalf("router must surface the 4get hits: %+v", report)
		}
	})
	t.Run("dispatch-searxng-unchanged", func(t *testing.T) {
		stateDir := t.TempDir()
		cfg := testConfig(stateDir)
		cfg.WebResearch = WebResearch{
			Enabled:      true,
			AllowedRoles: []string{"investigate"},
			Search: WebResearchSearch{
				Backend:    "searxng",
				BackendURL: "http://127.0.0.1:8080",
			},
			TimeoutSeconds: 60,
		}
		router, err := NewResearchRouter(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if got := router.ProviderOrder(); len(got) != 1 || got[0] != "searxng" {
			t.Fatalf("searxng dispatch must be unchanged: %v", got)
		}
	})
	t.Run("bad-backend-url-fails-closed", func(t *testing.T) {
		stateDir := t.TempDir()
		cfg := testConfig(stateDir)
		cfg.WebResearch = WebResearch{
			Enabled:      true,
			AllowedRoles: []string{"investigate"},
			Search: WebResearchSearch{
				Backend:    "4get",
				BackendURL: "ftp://nope",
			},
		}
		if _, err := NewResearchRouter(cfg); err == nil {
			t.Fatal("unbuildable backend must fail closed")
		}
	})
	// Credential safety for the 4get backend: a literal token reaches the
	// child env exactly once as PI_AUTOPILOT_WEBRESEARCH_KEY_4GET; ${VAR}
	// references pass through inherited env only (PI_AUTOPILOT_WEBRESEARCH_KEY_*
	// is never injected for them).
	t.Run("credential-child-env", func(t *testing.T) {
		const secret = "SENTINEL-4GET-PASS"
		stateDir := t.TempDir()
		cfg := testConfig(stateDir)
		cfg.WebResearch = WebResearch{
			Enabled:      true,
			AllowedRoles: []string{"investigate"},
			Search: WebResearchSearch{
				Backend:    "4get",
				BackendURL: "https://4get.ca",
				APIKey:     secret,
			},
		}
		env := webResearchEnv(cfg)
		text := strings.Join(env, "\n")
		if strings.Count(text, secret) != 1 {
			t.Fatalf("secret must appear exactly once in child env: %s", text)
		}
		if !strings.Contains(text, "PI_AUTOPILOT_WEBRESEARCH_KEY_4GET="+secret) {
			t.Fatalf("literal token must reach child env as PI_AUTOPILOT_WEBRESEARCH_KEY_4GET: %s", text)
		}
		if !strings.Contains(text, "PI_AUTOPILOT_WEBRESEARCH_BACKEND=4get") {
			t.Fatalf("backend identity must reach child env: %s", text)
		}
		// Env reference: no PI_AUTOPILOT_WEBRESEARCH_KEY_* injection.
		cfg.WebResearch.Search.rawAPIKey = "${FOURGET_PASS}"
		cfg.WebResearch.Search.APIKey = secret
		env = webResearchEnv(cfg)
		text = strings.Join(env, "\n")
		if strings.Contains(text, "PI_AUTOPILOT_WEBRESEARCH_KEY_") || strings.Contains(text, secret) {
			t.Fatalf("env references must not be injected: %s", text)
		}
	})
	// Config validation: the widened two-value allowlist accepts 4get,
	// still rejects unknown backends, and 4get requires backend_url.
	t.Run("config-validation", func(t *testing.T) {
		base := func(backend, url string) WebResearch {
			return WebResearch{
				Enabled:      true,
				AllowedRoles: []string{"investigate"},
				Search: WebResearchSearch{
					Backend:    backend,
					BackendURL: url,
				},
			}
		}
		if err := validateWebResearch(base("4get", "https://4get.ca")); err != nil {
			t.Fatalf("4get backend must validate: %v", err)
		}
		if err := validateWebResearch(base("searxng", "http://127.0.0.1:8080")); err != nil {
			t.Fatalf("searxng backend must validate: %v", err)
		}
		if err := validateWebResearch(base("google", "https://example.com")); err == nil {
			t.Fatal("unknown backend must be rejected")
		}
		if err := validateWebResearch(base("4get", "")); err == nil {
			t.Fatal("4get without backend_url must be rejected")
		}
	})
}
