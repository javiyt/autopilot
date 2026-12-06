package autopilot

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// Issue #59: fixtures derived from the VERIFIED camofox-browser contract
// (openapi.json "camofox-browser 1.19.0" + lib/auth.js + lib/macros.js of
// https://github.com/jo-inc/camofox-browser): POST /tabs
// {"userId","sessionKey","url"?} -> {"tabId","url","httpStatus",
// "navigationOk"}; POST /tabs/{tabId}/navigate {"userId","macro","query"}
// (the verified @google_search macro); GET /tabs/{tabId}/links?userId= ->
// {"links":[{"text","href","ref"}]}; GET /tabs/{tabId}/snapshot?userId=
// &format=text -> {"url","snapshot","truncated",...}; DELETE
// /tabs/{tabId}?userId= -> {"ok"}. Credential: Authorization: Bearer
// <CAMOFOX_ACCESS_KEY> on every route (403 on rejection). Loopback
// httptest servers only — no real network, no real tokens.
//
// The mock enforces the contract's session scoping: every tab belongs to
// the userId that created it, and tab operations for a different userId
// answer 404 — a cross-session leak in the provider fails the test.

type camofoxMockLink struct {
	text string
	href string
}

type camofoxMockTab struct {
	owner    string
	url      string
	links    []camofoxMockLink
	snapshot string
	status   int // httpStatus of the initial navigation (0 = absent/null)
}

type camofoxMock struct {
	mu            sync.Mutex
	tabs          map[string]*camofoxMockTab
	created       []string
	closed        []string
	auths         []string
	userIDs       map[string]int // userId -> observed call count
	navBody       map[string]string
	createBody    map[string]string
	snapshotCalls int
	seq           int

	// behavior knobs (set before the call under test)
	snapshot      string
	links         []camofoxMockLink
	tabStatus     int // initial-navigation httpStatus when a URL is given (0 -> 200)
	navStatus     *int
	navOK         *bool
	navNavOK      *bool
	errStatus     map[string]int    // endpoint -> non-2xx answer
	rawBody       map[string]string // endpoint -> raw (possibly non-JSON) body
	rawType       map[string]string // endpoint -> content-type for rawBody
	delay         time.Duration
	blockEndpoint string // endpoint that blocks until the request context ends
	blockedHit    string // set (under lock) when a request enters the block branch

	srv *httptest.Server
}

func newCamofoxMock(t *testing.T) *camofoxMock {
	t.Helper()
	m := &camofoxMock{
		tabs:       map[string]*camofoxMockTab{},
		userIDs:    map[string]int{},
		navBody:    map[string]string{},
		createBody: map[string]string{},
	}
	m.srv = httptest.NewServer(http.HandlerFunc(m.handle))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *camofoxMock) url() string { return m.srv.URL }

func camofoxEndpointOf(r *http.Request) string {
	p := r.URL.Path
	switch {
	case r.Method == http.MethodPost && p == "/tabs":
		return "create"
	case r.Method == http.MethodPost && strings.HasSuffix(p, "/navigate"):
		return "navigate"
	case r.Method == http.MethodGet && strings.HasSuffix(p, "/links"):
		return "links"
	case r.Method == http.MethodGet && strings.HasSuffix(p, "/snapshot"):
		return "snapshot"
	case r.Method == http.MethodDelete && strings.HasPrefix(p, "/tabs/"):
		return "close"
	}
	return "other"
}

func camofoxTabIDFromPath(p string) string {
	// /tabs/{tabId} or /tabs/{tabId}/{op}
	rest := strings.TrimPrefix(p, "/tabs/")
	if i := strings.Index(rest, "/"); i >= 0 {
		rest = rest[:i]
	}
	return rest
}

func (m *camofoxMock) handle(w http.ResponseWriter, r *http.Request) {
	endpoint := camofoxEndpointOf(r)
	userID := r.URL.Query().Get("userId")

	m.mu.Lock()
	m.auths = append(m.auths, r.Header.Get("Authorization"))
	if userID != "" {
		m.userIDs[userID]++
	}
	if endpoint == "other" {
		m.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	if m.delay > 0 {
		select {
		case <-time.After(m.delay):
		case <-r.Context().Done():
			m.mu.Unlock()
			return
		}
	}
	if m.blockEndpoint == endpoint {
		// Record (under lock) that the blocking request arrived BEFORE the
		// test may cancel on it: the test polls this instead of
		// createdTabs, so the cancel fires only after the provider already
		// holds the tabId (the client serializes requests — the blocked
		// call is only sent after the previous response was fully read).
		m.blockedHit = endpoint
		m.mu.Unlock()
		// Drain any request body before blocking: the client's cancel
		// propagates to r.Context() (server side) only when no body read
		// is still pending on the connection — a blocked handler that
		// never reads a POST body would hang past the test's cancel.
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
		return
	}
	if raw, ok := m.rawBody[endpoint]; ok {
		ct := m.rawType[endpoint]
		if ct == "" {
			ct = "text/html"
		}
		status := http.StatusOK
		if s, ok := m.errStatus[endpoint]; ok {
			status = s
		}
		w.Header().Set("Content-Type", ct)
		w.WriteHeader(status)
		fmt.Fprint(w, raw)
		m.mu.Unlock()
		return
	}
	if s, ok := m.errStatus[endpoint]; ok {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(s)
		fmt.Fprint(w, `{"error":"injected failure"}`)
		m.mu.Unlock()
		return
	}

	switch endpoint {
	case "create":
		var body struct {
			UserID     string `json:"userId"`
			SessionKey string `json:"sessionKey"`
			URL        string `json:"url"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.UserID == "" {
			m.mu.Unlock()
			http.Error(w, `{"error":"userId required"}`, http.StatusBadRequest)
			return
		}
		userID = body.UserID
		m.userIDs[userID]++
		m.createBody["userId"] = body.UserID
		m.createBody["sessionKey"] = body.SessionKey
		m.createBody["url"] = body.URL
		m.seq++
		tabID := fmt.Sprintf("tab-%d", m.seq)
		status := m.tabStatus
		if status == 0 {
			status = 200
		}
		tab := &camofoxMockTab{owner: body.UserID, url: body.URL, links: m.links, snapshot: m.snapshot, status: status}
		m.tabs[tabID] = tab
		m.created = append(m.created, tabID)
		resp := map[string]any{"tabId": tabID, "url": body.URL}
		if body.URL != "" {
			resp["httpStatus"] = status
			resp["navigationOk"] = status < 400
		}
		data, _ := json.Marshal(resp)
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, string(data))
	case "navigate":
		tabID := camofoxTabIDFromPath(r.URL.Path)
		var body struct {
			UserID string `json:"userId"`
			Macro  string `json:"macro"`
			Query  string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		tab, ok := m.tabs[tabID]
		if body.UserID != "" {
			m.userIDs[body.UserID]++
		}
		if ok && userID == "" {
			userID = body.UserID
		}
		m.navBody["macro"] = body.Macro
		m.navBody["query"] = body.Query
		if !ok || tab.owner != userID {
			m.mu.Unlock()
			http.Error(w, `{"error":"tab not found"}`, http.StatusNotFound)
			return
		}
		nav := map[string]any{"ok": true, "tabId": tabID, "url": "https://www.google.com/search?q=" + url.QueryEscape(body.Query)}
		if m.navOK != nil {
			nav["ok"] = *m.navOK
		}
		if m.navStatus != nil {
			nav["httpStatus"] = *m.navStatus
		}
		if m.navNavOK != nil {
			nav["navigationOk"] = *m.navNavOK
		} else if m.navStatus == nil {
			nav["navigationOk"] = true
		} else {
			nav["navigationOk"] = *m.navStatus < 400
		}
		data, _ := json.Marshal(nav)
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, string(data))
	case "links":
		tabID := camofoxTabIDFromPath(r.URL.Path)
		tab, ok := m.tabs[tabID]
		if !ok || tab.owner != userID {
			m.mu.Unlock()
			http.Error(w, `{"error":"tab not found"}`, http.StatusNotFound)
			return
		}
		links := tab.links
		resp := map[string]any{"links": []any{}}
		for _, l := range links {
			resp["links"] = append(resp["links"].([]any), map[string]any{"text": l.text, "href": l.href, "ref": "e1"})
		}
		data, _ := json.Marshal(resp)
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, string(data))
	case "snapshot":
		tabID := camofoxTabIDFromPath(r.URL.Path)
		tab, ok := m.tabs[tabID]
		if !ok || tab.owner != userID {
			m.mu.Unlock()
			http.Error(w, `{"error":"tab not found"}`, http.StatusNotFound)
			return
		}
		m.snapshotCalls++
		resp := map[string]any{
			"url":        tab.url,
			"snapshot":   tab.snapshot,
			"refsCount":  0,
			"truncated":  false,
			"totalChars": len(tab.snapshot),
			"hasMore":    false,
			"nextOffset": nil,
		}
		data, _ := json.Marshal(resp)
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, string(data))
	case "close":
		tabID := camofoxTabIDFromPath(r.URL.Path)
		tab, ok := m.tabs[tabID]
		if !ok || tab.owner != userID {
			m.mu.Unlock()
			http.Error(w, `{"error":"tab not found"}`, http.StatusNotFound)
			return
		}
		delete(m.tabs, tabID)
		m.closed = append(m.closed, tabID)
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":true}`)
	}
}

// state readers (lock-safe).
func (m *camofoxMock) closedTabs() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string{}, m.closed...)
}
func (m *camofoxMock) createdTabs() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string{}, m.created...)
}
func (m *camofoxMock) authHeaders() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string{}, m.auths...)
}
func (m *camofoxMock) userCallCounts() map[string]int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.userIDs
}
func (m *camofoxMock) snapshotCallCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.snapshotCalls
}
func (m *camofoxMock) blockedHitEndpoint() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.blockedHit
}
func (m *camofoxMock) createBodySnapshot() map[string]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.createBody
}
func (m *camofoxMock) navBodySnapshot() map[string]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.navBody
}

func TestCamofoxProvider(t *testing.T) {
	defaultLinks := []camofoxMockLink{
		{text: "One", href: "https://one.example"},
		{text: "", href: "https://two.example"},
		{text: "Dropped", href: ""},
		{text: "JS", href: "javascript:void(0)"},
	}
	t.Run("success-parse", func(t *testing.T) {
		m := newCamofoxMock(t)
		m.links = defaultLinks
		p, err := NewCamofoxProvider(m.url(), "", time.Second)
		if err != nil {
			t.Fatal(err)
		}
		hits, err := p.Search(context.Background(), SearchQuery{Query: "test query", MaxResults: 10})
		if err != nil {
			t.Fatalf("search must succeed: %v", err)
		}
		// Pinned contract: POST /tabs with userId+sessionKey, then
		// navigate with the verified @google_search macro + query, then
		// links on the same tab.
		cb := m.createBodySnapshot()
		if cb["userId"] == "" || cb["userId"] != p.SessionID() {
			t.Fatalf("POST /tabs must carry the provider's userId: %+v", cb)
		}
		if cb["sessionKey"] == "" {
			t.Fatalf("POST /tabs must carry sessionKey: %+v", cb)
		}
		nav := m.navBodySnapshot()
		if nav["macro"] != "@google_search" {
			t.Fatalf("navigate must use the verified @google_search macro: %+v", nav)
		}
		if nav["query"] != "test query" {
			t.Fatalf("navigate must carry the query: %+v", nav)
		}
		// href-less and non-http(s) entries are dropped; http(s) normalize
		// to SearchHit with Provider=camofox.
		if len(hits) != 2 {
			t.Fatalf("only absolute http(s) hrefs with URLs survive normalization: %+v", hits)
		}
		if hits[0].URL != "https://one.example" || hits[0].Title != "One" || hits[0].Provider != "camofox" {
			t.Fatalf("hit must normalize with Provider=camofox: %+v", hits[0])
		}
		if hits[1].URL != "https://two.example" || hits[1].Title != "" {
			t.Fatalf("empty text must normalize to an empty title: %+v", hits[1])
		}
		// The single tab is closed after a successful search.
		if got := m.closedTabs(); len(got) != 1 {
			t.Fatalf("the opened tab must be closed after success: %v", got)
		}
	})
	t.Run("bearer-header-when-keyed", func(t *testing.T) {
		const token = "CAMOFOX-ACCESS-KEY-1"
		m := newCamofoxMock(t)
		p, err := NewCamofoxProvider(m.url(), token, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.Search(context.Background(), SearchQuery{Query: "q"}); err != nil {
			t.Fatalf("keyed search must succeed: %v", err)
		}
		// Every control call (create + navigate + links + close) carries
		// the Bearer header; nothing else.
		auths := m.authHeaders()
		if len(auths) != 4 {
			t.Fatalf("search must make exactly 4 control calls: %d", len(auths))
		}
		for _, a := range auths {
			if a != "Bearer "+token {
				t.Fatalf("every control call must carry the Bearer key: %q", a)
			}
		}
	})
	t.Run("no-key-no-auth-header", func(t *testing.T) {
		m := newCamofoxMock(t)
		p, err := NewCamofoxProvider(m.url(), "", time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.Search(context.Background(), SearchQuery{Query: "q"}); err != nil {
			t.Fatal(err)
		}
		for _, a := range m.authHeaders() {
			if a != "" {
				t.Fatalf("no key must send no Authorization header: %q", a)
			}
		}
	})
	// AC-1: a successful search with zero links is a success (empty hit
	// list, no error).
	t.Run("empty-results", func(t *testing.T) {
		m := newCamofoxMock(t)
		p, err := NewCamofoxProvider(m.url(), "", time.Second)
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
	// Verified: the access-key gate answers 403 for a missing or rejected
	// key -> search-auth (terminal, never a fallback trigger).
	t.Run("access-key-rejected-403", func(t *testing.T) {
		const token = "CAMOFOX-ACCESS-KEY-403"
		m := newCamofoxMock(t)
		m.errStatus = map[string]int{"create": http.StatusForbidden}
		p, _ := NewCamofoxProvider(m.url(), token, time.Second)
		_, err := p.Search(context.Background(), SearchQuery{Query: "q"})
		if err == nil {
			t.Fatal("403 must fail")
		}
		if failureClassOf(err) != FailureSearchAuth {
			t.Fatalf("class must be search-auth: %v", err)
		}
		// token-not-in-error: the key value must appear in no bounded message.
		if strings.Contains(err.Error(), token) {
			t.Fatalf("failure must not carry the token: %v", err)
		}
	})
	t.Run("unauthorized-401", func(t *testing.T) {
		m := newCamofoxMock(t)
		m.errStatus = map[string]int{"create": http.StatusUnauthorized}
		p, _ := NewCamofoxProvider(m.url(), "CAMOFOX-ACCESS-KEY-1", time.Second)
		if _, err := p.Search(context.Background(), SearchQuery{Query: "q"}); err == nil {
			t.Fatal("401 must fail")
		} else if failureClassOf(err) != FailureSearchAuth {
			t.Fatalf("class must be search-auth: %v", err)
		}
	})
	t.Run("rate-limited-429", func(t *testing.T) {
		m := newCamofoxMock(t)
		m.errStatus = map[string]int{"create": http.StatusTooManyRequests}
		p, _ := NewCamofoxProvider(m.url(), "", time.Second)
		if _, err := p.Search(context.Background(), SearchQuery{Query: "q"}); err == nil {
			t.Fatal("429 must fail")
		} else if failureClassOf(err) != FailureSearchUnavailable {
			t.Fatalf("class must be search-unavailable: %v", err)
		}
	})
	t.Run("server-error-500", func(t *testing.T) {
		m := newCamofoxMock(t)
		m.errStatus = map[string]int{"links": http.StatusInternalServerError}
		p, _ := NewCamofoxProvider(m.url(), "", time.Second)
		if _, err := p.Search(context.Background(), SearchQuery{Query: "q"}); err == nil {
			t.Fatal("500 must fail")
		} else if failureClassOf(err) != FailureSearchUnavailable {
			t.Fatalf("class must be search-unavailable: %v", err)
		}
	})
	// The search engine's own answer (reported by navigate): a 400+
	// status means no SERP to extract.
	t.Run("search-engine-404", func(t *testing.T) {
		m := newCamofoxMock(t)
		status := 404
		m.navStatus = &status
		p, _ := NewCamofoxProvider(m.url(), "", time.Second)
		if _, err := p.Search(context.Background(), SearchQuery{Query: "q"}); err == nil {
			t.Fatal("a 404 SERP must fail")
		} else if failureClassOf(err) != FailureSearchUnavailable {
			t.Fatalf("class must be search-unavailable: %v", err)
		}
	})
	t.Run("non-json", func(t *testing.T) {
		m := newCamofoxMock(t)
		m.rawBody = map[string]string{"links": "<html>not json</html>"}
		p, _ := NewCamofoxProvider(m.url(), "", time.Second)
		if _, err := p.Search(context.Background(), SearchQuery{Query: "q"}); err == nil {
			t.Fatal("non-JSON must fail")
		} else if failureClassOf(err) != FailureSearchUnavailable {
			t.Fatalf("class must be search-unavailable: %v", err)
		}
	})
	// AC-1/AC-2: a JSON content-type body that fails json.Unmarshal is
	// search-unavailable with a bounded message — no body echo.
	t.Run("malformed-json-no-body-echo", func(t *testing.T) {
		const sentinel = "MALFORMED-CAMOFIX-SENTINEL-0123456789"
		m := newCamofoxMock(t)
		m.rawBody = map[string]string{"links": `{"links": ` + sentinel + `}`}
		m.rawType = map[string]string{"links": "application/json"}
		p, _ := NewCamofoxProvider(m.url(), "", time.Second)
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
	t.Run("response-cap", func(t *testing.T) {
		m := newCamofoxMock(t)
		m.rawBody = map[string]string{"links": strings.Repeat(`{"text":"t","href":"https://x.example","ref":"e"}`, 90000)}
		m.rawType = map[string]string{"links": "application/json"}
		p, _ := NewCamofoxProvider(m.url(), "", 30*time.Second)
		if _, err := p.Search(context.Background(), SearchQuery{Query: "q"}); err == nil {
			t.Fatal("oversized response must fail")
		} else if failureClassOf(err) != FailureSearchUnavailable {
			t.Fatalf("class must be search-unavailable: %v", err)
		}
	})
	// The links endpoint has no result-count parameter: the bound is
	// enforced client-side after normalization.
	t.Run("clamps-max-results", func(t *testing.T) {
		m := newCamofoxMock(t)
		m.links = []camofoxMockLink{
			{text: "1", href: "https://a.example"},
			{text: "2", href: "https://b.example"},
			{text: "3", href: "https://c.example"},
		}
		p, err := NewCamofoxProvider(m.url(), "", time.Second)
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
		m := newCamofoxMock(t)
		m.delay = 300 * time.Millisecond
		p, err := NewCamofoxProvider(m.url(), "", 50*time.Millisecond)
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
	// as Test4getProvider): canceled classifies as search-canceled —
	// distinct, terminal, never conflated with search-timeout — and the
	// opened tab is still closed (AC-5, cancellation path).
	t.Run("context-canceled", func(t *testing.T) {
		m := newCamofoxMock(t)
		m.blockEndpoint = "navigate"
		p, err := NewCamofoxProvider(m.url(), "", 10*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			// Wait until the NAVIGATE request itself has arrived at the
			// server (the tab is already open on the client side), then
			// cancel mid-flight.
			for m.blockedHitEndpoint() != "navigate" {
				time.Sleep(time.Millisecond)
			}
			cancel()
		}()
		_, err = p.Search(ctx, SearchQuery{Query: "q"})
		if err == nil {
			t.Fatal("canceled context must fail the search")
		} else if failureClassOf(err) != FailureSearchCanceled {
			t.Fatalf("class must be search-canceled: %v", err)
		}
		// AC-5: the opened tab is closed even though the context died
		// mid-flight (the close runs on a detached, bounded context).
		if got := m.closedTabs(); len(got) != 1 {
			t.Fatalf("the opened tab must be closed after cancellation: %v", got)
		}
	})
	t.Run("bad-backend-url", func(t *testing.T) {
		if _, err := NewCamofoxProvider("ftp://nope", "", time.Second); err == nil {
			t.Fatal("non-http backend URL must be rejected")
		}
		if _, err := NewCamofoxProvider("", "", time.Second); err == nil {
			t.Fatal("empty backend URL must be rejected")
		}
	})
	// Redirect safety: the access key (and the session identifier, which
	// rides in the userId query parameter) never cross hosts on a redirect.
	t.Run("cross-host-redirect-strips-credentials", func(t *testing.T) {
		var gotAuth, gotQuery string
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAuth = r.Header.Get("Authorization")
			gotQuery = r.URL.RawQuery
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{}`)
		}))
		defer target.Close()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/tabs", http.StatusFound)
		}))
		defer srv.Close()
		const token = "CAMOFOX-ACCESS-KEY-REDIR"
		p, err := NewCamofoxProvider(srv.URL, token, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		// The redirected answer has no tabId, so the search fails — the
		// point of the test is that nothing crossed the host boundary.
		_, _ = p.Search(context.Background(), SearchQuery{Query: "q"})
		if gotAuth != "" {
			t.Fatalf("the access key must not cross hosts: %q", gotAuth)
		}
		if gotQuery != "" {
			t.Fatalf("the session identifier must not cross hosts: %q", gotQuery)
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
		p, err := NewCamofoxProvider(srv.URL, "", time.Second)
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
	// AC-4: two provider instances (two project/stage sessions) own
	// distinct browser-session identities, and — run concurrently — every
	// control call of each instance is answered for its own userId only
	// (the mock enforces per-userId tab ownership; a leak would 404).
	t.Run("concurrent-session-isolation", func(t *testing.T) {
		m := newCamofoxMock(t)
		m.links = []camofoxMockLink{{text: "r", href: "https://r.example"}}
		pa, err := NewCamofoxProvider(m.url(), "", 10*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		pb, err := NewCamofoxProvider(m.url(), "", 10*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if pa.SessionID() == pb.SessionID() {
			t.Fatal("provider instances must own distinct session identities")
		}
		var wg sync.WaitGroup
		for i := 0; i < 4; i++ {
			wg.Add(2)
			go func() {
				defer wg.Done()
				if _, err := pa.Search(context.Background(), SearchQuery{Query: "a"}); err != nil {
					t.Errorf("isolated search A must succeed: %v", err)
				}
			}()
			go func() {
				defer wg.Done()
				if _, err := pb.Search(context.Background(), SearchQuery{Query: "b"}); err != nil {
					t.Errorf("isolated search B must succeed: %v", err)
				}
			}()
		}
		wg.Wait()
		counts := m.userCallCounts()
		if counts[pa.SessionID()] != 16 {
			t.Fatalf("provider A must make only its own 16 session-scoped calls: %+v", counts)
		}
		if counts[pb.SessionID()] != 16 {
			t.Fatalf("provider B must make only its own 16 session-scoped calls: %+v", counts)
		}
		if len(counts) != 2 {
			t.Fatalf("no other session identity may be observed: %+v", counts)
		}
	})
}

func TestCamofoxFetcher(t *testing.T) {
	const sentinelPage = "CAMOFIX-PAGE-SENTINEL"
	t.Run("fetch-success", func(t *testing.T) {
		m := newCamofoxMock(t)
		m.snapshot = sentinelPage
		p, _ := NewCamofoxProvider(m.url(), "", time.Second)
		f := p.NewFetcher(1 << 20)
		u, _ := url.Parse("https://page.example/article")
		doc, err := f.Fetch(context.Background(), u)
		if err != nil {
			t.Fatalf("fetch must succeed: %v", err)
		}
		if doc.URL != "https://page.example/article" {
			t.Fatalf("doc must carry the requested URL: %+v", doc)
		}
		if doc.FinalURL != "https://page.example/article" {
			t.Fatalf("doc must carry the snapshot URL: %+v", doc)
		}
		if doc.StatusCode != 200 || doc.Text != sentinelPage || doc.Bytes != len(sentinelPage) {
			t.Fatalf("doc must normalize the bounded snapshot: %+v", doc)
		}
		if doc.Truncated || doc.ContentType != "text/plain" || doc.MIMEType != "text/plain" {
			t.Fatalf("doc must be untruncated text/plain: %+v", doc)
		}
		if m.snapshotCallCount() != 1 {
			t.Fatalf("exactly one snapshot call per fetch: %d", m.snapshotCallCount())
		}
		if got := m.closedTabs(); len(got) != 1 {
			t.Fatalf("the opened tab must be closed after a successful fetch: %v", got)
		}
	})
	// The target page's own status (reported by the initial navigation):
	// a 400+ answer fails closed — the error page is never snapshot.
	t.Run("fetch-target-404", func(t *testing.T) {
		m := newCamofoxMock(t)
		m.tabStatus = 404
		p, _ := NewCamofoxProvider(m.url(), "", time.Second)
		f := p.NewFetcher(1 << 20)
		u, _ := url.Parse("https://page.example/missing")
		_, err := f.Fetch(context.Background(), u)
		if err == nil {
			t.Fatal("a 404 target must fail")
		}
		if failureClassOf(err) != FailureSearchUnavailable {
			t.Fatalf("class must be search-unavailable: %v", err)
		}
		if !strings.Contains(err.Error(), "HTTP 404") {
			t.Fatalf("failure must name the target status: %v", err)
		}
		if m.snapshotCallCount() != 0 {
			t.Fatal("an error page must never be snapshot")
		}
		if got := m.closedTabs(); len(got) != 1 {
			t.Fatalf("the opened tab must be closed after a failing fetch: %v", got)
		}
	})
	t.Run("fetch-bearer-on-control-calls", func(t *testing.T) {
		const token = "CAMOFOX-ACCESS-KEY-FETCH"
		m := newCamofoxMock(t)
		m.snapshot = "page"
		p, err := NewCamofoxProvider(m.url(), token, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		f := p.NewFetcher(1 << 20)
		u, _ := url.Parse("https://page.example/")
		if _, err := f.Fetch(context.Background(), u); err != nil {
			t.Fatal(err)
		}
		// create + snapshot + close: every control call carries the Bearer.
		auths := m.authHeaders()
		if len(auths) != 3 {
			t.Fatalf("fetch must make exactly 3 control calls: %d", len(auths))
		}
		for _, a := range auths {
			if a != "Bearer "+token {
				t.Fatalf("every fetch control call must carry the Bearer key: %q", a)
			}
		}
	})
	t.Run("fetch-control-403", func(t *testing.T) {
		const token = "CAMOFOX-ACCESS-KEY-403"
		m := newCamofoxMock(t)
		m.errStatus = map[string]int{"snapshot": http.StatusForbidden}
		p, _ := NewCamofoxProvider(m.url(), token, time.Second)
		f := p.NewFetcher(1 << 20)
		u, _ := url.Parse("https://page.example/")
		_, err := f.Fetch(context.Background(), u)
		if err == nil {
			t.Fatal("a 403 snapshot must fail")
		}
		if failureClassOf(err) != FailureSearchAuth {
			t.Fatalf("class must be search-auth: %v", err)
		}
		if strings.Contains(err.Error(), token) {
			t.Fatalf("failure must not carry the token: %v", err)
		}
	})
	// AC-6: snapshots are bounded by the fetch policy's byte bound with a
	// truncation flag (mirrors the secure fetcher's cap semantics).
	t.Run("fetch-snapshot-cap", func(t *testing.T) {
		m := newCamofoxMock(t)
		m.snapshot = strings.Repeat("x", 3<<20) // 3 MiB snapshot
		p, _ := NewCamofoxProvider(m.url(), "", 30*time.Second)
		f := p.NewFetcher(1 << 20) // 1 MiB bound
		u, _ := url.Parse("https://page.example/big")
		doc, err := f.Fetch(context.Background(), u)
		if err != nil {
			t.Fatalf("capped fetch must succeed: %v", err)
		}
		if !doc.Truncated || doc.Bytes != 1<<20 || len(doc.Text) != 1<<20 {
			t.Fatalf("snapshot must be capped with a truncation flag: bytes=%d truncated=%v", doc.Bytes, doc.Truncated)
		}
	})
	// Channel-synced mid-flight cancellation: the snapshot call is
	// canceled (search-canceled) and the opened tab is still closed
	// (AC-5, cancellation path).
	t.Run("fetch-context-canceled", func(t *testing.T) {
		m := newCamofoxMock(t)
		m.blockEndpoint = "snapshot"
		p, err := NewCamofoxProvider(m.url(), "", 10*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		f := p.NewFetcher(1 << 20)
		u, _ := url.Parse("https://page.example/slow")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			// Wait until the SNAPSHOT call has arrived (tab already open
			// on the client side), then cancel mid-flight.
			for m.blockedHitEndpoint() != "snapshot" {
				time.Sleep(time.Millisecond)
			}
			cancel()
		}()
		_, err = f.Fetch(ctx, u)
		if err == nil {
			t.Fatal("canceled context must fail the fetch")
		} else if failureClassOf(err) != FailureSearchCanceled {
			t.Fatalf("class must be search-canceled: %v", err)
		}
		if got := m.closedTabs(); len(got) != 1 {
			t.Fatalf("the opened tab must be closed after a canceled fetch: %v", got)
		}
	})
	t.Run("fetcher-default-maxbytes", func(t *testing.T) {
		p, err := NewCamofoxProvider("http://127.0.0.1:9377", "", time.Second)
		if err != nil {
			t.Fatal(err)
		}
		f := p.NewFetcher(0) // <=0 keeps the documented default
		if f.maxBytes != webResearchDefaultFetchMaxBytes {
			t.Fatalf("zero maxBytes must keep the default bound: %d", f.maxBytes)
		}
	})
}

// Issue #59, AC-2/AC-3/AC-7: router dispatch for the camofox backend —
// exactly one search provider registered, the fetch path is the
// provider's own browser fetcher, credential safety in the child env,
// config validation of the widened three-value allowlist, and the
// searxng/4get dispatches stay unchanged.
func TestCamofoxRouterIntegration(t *testing.T) {
	t.Run("dispatch-camofox", func(t *testing.T) {
		m := newCamofoxMock(t)
		m.snapshot = "router page"
		m.links = []camofoxMockLink{{text: "One", href: "https://one.example"}}
		stateDir := t.TempDir()
		cfg := testConfig(stateDir)
		cfg.WebResearch = WebResearch{
			Enabled:      true,
			AllowedRoles: []string{"investigate"},
			Search: WebResearchSearch{
				Backend:    "camofox",
				BackendURL: m.url(),
			},
			TimeoutSeconds: 60,
		}
		router, err := NewResearchRouter(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if got := router.ProviderOrder(); len(got) != 1 || got[0] != "camofox" {
			t.Fatalf("router must register exactly one camofox provider: %v", got)
		}
		report, err := router.Search(context.Background(), SearchQuery{Query: "q"})
		if err != nil {
			t.Fatalf("router search must succeed: %v", err)
		}
		if report.Provider != "camofox" || len(report.Results) != 1 ||
			report.Results[0].URL != "https://one.example" || report.Results[0].Provider != "camofox" {
			t.Fatalf("router must surface the camofox hits: %+v", report)
		}
		// The fetch path must go through the browser fetcher (the mock
		// sees the tab open for the target URL and answers the snapshot).
		freport, ferr := router.Fetch(context.Background(), "https://page.example/doc")
		if ferr != nil {
			t.Fatalf("router fetch must succeed: %v", ferr)
		}
		if len(freport.Docs) != 1 || freport.Docs[0].Text != "router page" || freport.Docs[0].StatusCode != 200 {
			t.Fatalf("router fetch must surface the bounded snapshot: %+v", freport)
		}
		if m.snapshotCallCount() != 1 {
			t.Fatalf("the fetch must take exactly one snapshot: %d", m.snapshotCallCount())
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
		if router.camofox != nil {
			t.Fatal("searxng must keep the secure fetcher (no camofox fetcher)")
		}
	})
	t.Run("dispatch-4get-unchanged", func(t *testing.T) {
		stateDir := t.TempDir()
		cfg := testConfig(stateDir)
		cfg.WebResearch = WebResearch{
			Enabled:      true,
			AllowedRoles: []string{"investigate"},
			Search: WebResearchSearch{
				Backend:    "4get",
				BackendURL: "https://4get.ca",
			},
			TimeoutSeconds: 60,
		}
		router, err := NewResearchRouter(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if got := router.ProviderOrder(); len(got) != 1 || got[0] != "4get" {
			t.Fatalf("4get dispatch must be unchanged: %v", got)
		}
		if router.camofox != nil {
			t.Fatal("4get must keep the secure fetcher (no camofox fetcher)")
		}
	})
	t.Run("bad-backend-url-fails-closed", func(t *testing.T) {
		stateDir := t.TempDir()
		cfg := testConfig(stateDir)
		cfg.WebResearch = WebResearch{
			Enabled:      true,
			AllowedRoles: []string{"investigate"},
			Search: WebResearchSearch{
				Backend:    "camofox",
				BackendURL: "ftp://nope",
			},
		}
		if _, err := NewResearchRouter(cfg); err == nil {
			t.Fatal("unbuildable backend must fail closed")
		}
	})
	// Credential safety for the camofox backend: a literal key reaches the
	// child env exactly once as PI_AUTOPILOT_WEBRESEARCH_KEY_CAMOFOX;
	// ${VAR} references pass through inherited env only (never injected).
	t.Run("credential-child-env", func(t *testing.T) {
		const secret = "SENTINEL-CAMOFIX-KEY"
		stateDir := t.TempDir()
		cfg := testConfig(stateDir)
		cfg.WebResearch = WebResearch{
			Enabled:      true,
			AllowedRoles: []string{"investigate"},
			Search: WebResearchSearch{
				Backend:    "camofox",
				BackendURL: "http://camofox:9377",
				APIKey:     secret,
			},
		}
		env := webResearchEnv(cfg)
		text := strings.Join(env, "\n")
		if strings.Count(text, secret) != 1 {
			t.Fatalf("secret must appear exactly once in child env: %s", text)
		}
		if !strings.Contains(text, "PI_AUTOPILOT_WEBRESEARCH_KEY_CAMOFOX="+secret) {
			t.Fatalf("literal key must reach child env as PI_AUTOPILOT_WEBRESEARCH_KEY_CAMOFOX: %s", text)
		}
		if !strings.Contains(text, "PI_AUTOPILOT_WEBRESEARCH_BACKEND=camofox") {
			t.Fatalf("backend identity must reach child env: %s", text)
		}
		// Env reference: no PI_AUTOPILOT_WEBRESEARCH_KEY_* injection.
		cfg.WebResearch.Search.rawAPIKey = "${CAMOFOX_ACCESS_KEY}"
		cfg.WebResearch.Search.APIKey = secret
		env = webResearchEnv(cfg)
		text = strings.Join(env, "\n")
		if strings.Contains(text, "PI_AUTOPILOT_WEBRESEARCH_KEY_") || strings.Contains(text, secret) {
			t.Fatalf("env references must not be injected: %s", text)
		}
	})
	// Config validation: the widened three-value allowlist accepts
	// camofox, still rejects unknown backends, and camofox requires
	// backend_url.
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
		if err := validateWebResearch(base("camofox", "http://camofox:9377")); err != nil {
			t.Fatalf("camofox backend must validate: %v", err)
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
		if err := validateWebResearch(base("camofox", "")); err == nil {
			t.Fatal("camofox without backend_url must be rejected")
		}
	})
	// AC-7: terminal-class chain stop — a camofox search-auth failure must
	// stop the chain regardless of the fallback policy.
	t.Run("auth-failure-terminal", func(t *testing.T) {
		m := newCamofoxMock(t)
		m.errStatus = map[string]int{"create": http.StatusForbidden}
		stateDir := t.TempDir()
		cfg := testConfig(stateDir)
		cfg.WebResearch = WebResearch{
			Enabled:      true,
			AllowedRoles: []string{"investigate"},
			Search: WebResearchSearch{
				Backend:    "camofox",
				BackendURL: m.url(),
			},
			TimeoutSeconds: 60,
			Fallback:       []string{"search-unavailable"}, // even an explicit policy never falls through search-auth
		}
		router, err := NewResearchRouter(cfg)
		if err != nil {
			t.Fatal(err)
		}
		_, err = router.Search(context.Background(), SearchQuery{Query: "q"})
		if err == nil {
			t.Fatal("auth failure must fail the search")
		}
		if failureClassOf(err) != FailureSearchAuth {
			t.Fatalf("class must be search-auth: %v", err)
		}
	})
}
