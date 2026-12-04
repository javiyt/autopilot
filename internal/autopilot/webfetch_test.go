package autopilot

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// Issue #52 tests: SSRF gate, DNS-rebinding policy, loopback exceptions,
// cancellation classification, and MIME-aware extraction. They follow the
// repository httptest loopback convention: deterministic, no live network,
// CI-safe (no reserved-IP dial ever reaches the wire — the gate blocks
// before connect).

// allowLoopbackPolicy returns a policy that allows the httptest listener's
// loopback host over http.
func allowLoopbackPolicy(host string) FetchPolicy {
	p := defaultFetchPolicy()
	p.HTTPAllowlist = map[string]struct{}{host: {}}
	return p
}

// AC-3: the single IP block table (v4, v6, mapped, and deprecated
// v4-compatible forms).
func TestIsBlockedIP(t *testing.T) {
	blocked := []struct {
		ip   string
		want string
	}{
		{"0.0.0.0", "unspecified"},
		{"0.255.255.255", "unspecified"},
		{"127.0.0.1", "loopback"},
		{"127.8.8.8", "loopback"},
		{"10.1.2.3", "private"},
		{"172.16.0.1", "private"},
		{"172.31.255.255", "private"},
		{"192.168.1.1", "private"},
		{"169.254.1.1", "link-local"},
		{"169.254.169.254", "metadata"},
		{"100.64.0.1", "cgnat"},
		{"100.127.255.255", "cgnat"},
		{"::", "unspecified"},
		{"::1", "loopback"},
		{"fe80::1", "link-local"},
		{"febf:ffff:ffff:ffff:ffff:ffff:ffff:ffff", "link-local"},
		{"fc00::1", "unique-local"},
		{"fdff:ffff:ffff:ffff:ffff:ffff:ffff:ffff", "unique-local"},
		// IPv4-mapped and deprecated v4-compatible forms must not evade
		// the IPv4 table.
		{"::ffff:10.0.0.1", "private"},
		{"::ffff:169.254.169.254", "metadata"},
		{"::ffff:127.0.0.1", "loopback"},
		{"::10.0.0.1", "private"},
	}
	for _, tc := range blocked {
		got, cat := isBlockedIP(net.ParseIP(tc.ip))
		if !got {
			t.Errorf("%s must be blocked", tc.ip)
		}
		if tc.want != "" && cat != tc.want {
			t.Errorf("%s: category = %q, want %q", tc.ip, cat, tc.want)
		}
	}
	allowed := []string{
		"1.1.1.1", "8.8.8.8", "93.184.216.34",
		"172.15.255.255", "172.32.0.1", // outside 172.16.0.0/12
		"100.63.255.255", "100.128.0.1", // outside 100.64.0.0/10
		"192.167.255.255", "192.169.0.1",
		"2606:4700:4700::1111", "2001:4860:4860::8888",
	}
	for _, s := range allowed {
		if got, cat := isBlockedIP(net.ParseIP(s)); got {
			t.Errorf("%s must not be blocked (category %q)", s, cat)
		}
	}
}

// AC-2/AC-3: the connection-time gate — blocked literals fail before dial,
// loopback dials, and seam-resolved addresses are validated (the exact
// validated address is what gets dialed).
func TestSSRFGuardDialContext(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "ok")
	}))
	defer srv.Close()
	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	// Non-literal host whose seam resolves to a private range: blocked
	// before any dial.
	g := &ssrfGuard{
		policy: &FetchPolicy{ResolveIP: func(context.Context, string, string) ([]net.IP, error) {
			return []net.IP{net.ParseIP("10.0.0.1")}, nil
		}},
		dialer: &net.Dialer{},
	}
	if _, err := g.DialContext(context.Background(), "tcp", "internal.example:"+port); err == nil || !strings.Contains(err.Error(), "ssrf") {
		t.Fatalf("seam-resolved private IP must be blocked with ssrf: %v", err)
	}
	// Literal metadata endpoint: blocked before any dial.
	if _, err := g.DialContext(context.Background(), "tcp", "169.254.169.254:80"); err == nil || !strings.Contains(err.Error(), "ssrf") {
		t.Fatalf("literal metadata IP must be blocked with ssrf: %v", err)
	}
	// Literal loopback: allowed at the connection layer (URL-layer rules
	// are enforced separately).
	conn, err := g.DialContext(context.Background(), "tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("loopback dial must pass the connection gate: %v", err)
	}
	conn.Close()
	// Non-literal host whose seam resolves to the live loopback listener:
	// the exact validated address is dialed.
	lh, lport, perr := net.SplitHostPort(srv.Listener.Addr().String())
	if perr != nil {
		t.Fatal(perr)
	}
	loop := &ssrfGuard{
		policy: &FetchPolicy{ResolveIP: func(context.Context, string, string) ([]net.IP, error) {
			return []net.IP{net.ParseIP(lh)}, nil
		}},
		dialer: &net.Dialer{},
	}
	conn, err = loop.DialContext(context.Background(), "tcp", "loopbackname.example:"+lport)
	if err != nil {
		t.Fatalf("seam-resolved loopback must dial the live listener (resolved %q): %v", lh, err)
	}
	conn.Close()
}

// AC-2: DNS rebinding policy — resolved IPs are validated and the request
// is blocked before a single byte is written to the network (zero bytes
// reach the decoy handler).
func TestSecureFetcherDNSRebinding(t *testing.T) {
	t.Helper()
	got := 0
	decoy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got++
	}))
	defer decoy.Close()
	_, port, err := net.SplitHostPort(decoy.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	t.Run("literal-metadata-allowlisted-still-blocked", func(t *testing.T) {
		p := allowLoopbackPolicy("169.254.169.254:" + port)
		// The metadata endpoint is in http_exceptions — still blocked:
		// metadata is never exceptionable (AC-3).
		f := newSecureFetcher(p)
		u, _ := url.Parse("http://169.254.169.254:" + port + "/")
		_, err := f.Fetch(context.Background(), u)
		if err == nil {
			t.Fatal("metadata endpoint must be blocked even when allowlisted")
		}
		if failureClassOf(err) != FailureFetchBlocked {
			t.Fatalf("class must be fetch-blocked: %v", err)
		}
		if !strings.Contains(err.Error(), "ssrf") || !strings.Contains(err.Error(), "metadata") {
			t.Fatalf("failure must name the ssrf metadata block: %v", err)
		}
		if got != 0 {
			t.Fatalf("zero bytes may be written before a block: decoy saw %d request(s)", got)
		}
	})

	t.Run("resolved-to-blocked-range", func(t *testing.T) {
		p := allowLoopbackPolicy("rebind.example")
		p.ResolveIP = func(context.Context, string, string) ([]net.IP, error) {
			return []net.IP{net.ParseIP("169.254.169.254")}, nil
		}
		f := newSecureFetcher(p)
		u, _ := url.Parse("http://rebind.example/")
		_, err := f.Fetch(context.Background(), u)
		if err == nil {
			t.Fatal("host resolving to a blocked range must be blocked")
		}
		if failureClassOf(err) != FailureFetchBlocked {
			t.Fatalf("class must be fetch-blocked: %v", err)
		}
		if !strings.Contains(err.Error(), "ssrf") || !strings.Contains(err.Error(), "resolves to blocked") {
			t.Fatalf("failure must name the resolved blocked address: %v", err)
		}
		if got != 0 {
			t.Fatalf("zero bytes may be written before a block: decoy saw %d request(s)", got)
		}
	})

	t.Run("resolved-mixed-answer-rejected", func(t *testing.T) {
		p := allowLoopbackPolicy("mixed.example")
		p.ResolveIP = func(context.Context, string, string) ([]net.IP, error) {
			return []net.IP{net.ParseIP("93.184.216.34"), net.ParseIP("10.0.0.1")}, nil
		}
		f := newSecureFetcher(p)
		u, _ := url.Parse("http://mixed.example/")
		_, err := f.Fetch(context.Background(), u)
		if err == nil {
			t.Fatal("a mixed resolved answer containing a blocked range must be blocked")
		}
		if failureClassOf(err) != FailureFetchBlocked {
			t.Fatalf("class must be fetch-blocked: %v", err)
		}
		if got != 0 {
			t.Fatalf("zero bytes may be written before a block: decoy saw %d request(s)", got)
		}
	})
}

// AC-3: loopback exceptions — http loopback needs the exact allowlist
// entry; https loopback is reachable without one (TLS still verifies);
// non-loopback blocked ranges are never exceptionable.
func TestSSRFLoopbackExceptions(t *testing.T) {
	t.Run("http-loopback-blocked-without-allowlist", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "loopback page")
		}))
		defer srv.Close()
		f := newSecureFetcher(defaultFetchPolicy())
		u, _ := url.Parse(srv.URL)
		_, err := f.Fetch(context.Background(), u)
		if err == nil {
			t.Fatal("plain http loopback must be blocked without an allowlist entry")
		}
		if failureClassOf(err) != FailureFetchBlocked {
			t.Fatalf("class must be fetch-blocked: %v", err)
		}
	})
	t.Run("http-loopback-allowlisted-allowed", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "loopback page")
		}))
		defer srv.Close()
		f := newSecureFetcher(allowLoopbackPolicy(srv.Listener.Addr().String()))
		u, _ := url.Parse(srv.URL)
		doc, err := f.Fetch(context.Background(), u)
		if err != nil || doc.Text != "loopback page" {
			t.Fatalf("allowlisted http loopback must fetch: %v %+v", err, doc)
		}
	})
	t.Run("https-loopback-allowed-without-allowlist", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "tls loopback page")
		}))
		defer srv.Close()
		pool := x509.NewCertPool()
		pool.AddCert(srv.Certificate())
		p := defaultFetchPolicy()
		p.RootCAs = pool
		f := newSecureFetcher(p)
		u, _ := url.Parse(srv.URL)
		doc, err := f.Fetch(context.Background(), u)
		if err != nil || doc.Text != "tls loopback page" {
			t.Fatalf("https loopback must fetch without an http allowlist entry: %v %+v", err, doc)
		}
	})
	t.Run("non-loopback-blocked-never-exceptionable", func(t *testing.T) {
		// Even an exact allowlist entry for a RFC1918 literal cannot
		// authorize it.
		p := allowLoopbackPolicy("10.0.0.1")
		f := newSecureFetcher(p)
		u, _ := url.Parse("http://10.0.0.1/")
		_, err := f.Fetch(context.Background(), u)
		if err == nil {
			t.Fatal("RFC1918 literal must be blocked even when allowlisted")
		}
		if failureClassOf(err) != FailureFetchBlocked || !strings.Contains(err.Error(), "ssrf") {
			t.Fatalf("failure must be the ssrf block: %v", err)
		}
	})
}

// AC-4: cancellation produces a bounded, classified failure — distinct
// from fetch-timeout.
func TestSecureFetcherCancellation(t *testing.T) {
	t.Run("canceled-before-request", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "page")
		}))
		defer srv.Close()
		f := newSecureFetcher(allowLoopbackPolicy(srv.Listener.Addr().String()))
		u, _ := url.Parse(srv.URL)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := f.Fetch(ctx, u)
		if err == nil {
			t.Fatal("canceled context must fail the fetch")
		}
		if failureClassOf(err) != FailureFetchCanceled {
			t.Fatalf("class must be fetch-canceled: %v", err)
		}
		if !strings.Contains(err.Error(), "fetch canceled") {
			t.Fatalf("message must name the cancellation: %v", err)
		}
	})
	t.Run("canceled-mid-body", func(t *testing.T) {
		started := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			fmt.Fprint(w, "partial")
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			close(started)
			// Hold the body open until the client gives up.
			<-r.Context().Done()
		}))
		defer srv.Close()
		p := allowLoopbackPolicy(srv.Listener.Addr().String())
		p.Timeout = 10 * time.Second // the cancellation, not the deadline, wins
		f := newSecureFetcher(p)
		u, _ := url.Parse(srv.URL)
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			<-started // cancel exactly once the partial body is in flight
			cancel()
		}()
		_, err := f.Fetch(ctx, u)
		if err == nil {
			t.Fatal("mid-body cancellation must fail the fetch")
		}
		if failureClassOf(err) != FailureFetchCanceled {
			t.Fatalf("class must be fetch-canceled (not fetch-timeout): %v", err)
		}
	})
}

// AC-7: dependency-free readable HTML extraction — deterministic, bounded,
// and free of script/style/comment content.
func TestExtractReadableHTML(t *testing.T) {
	cases := []struct {
		in      string
		contain []string
		missing []string
	}{
		{
			in:      "<html><head><title>T</title></head><body><h1>Head</h1><p>Para &amp; more</p></body></html>",
			contain: []string{"Head", "Para & more"},
			missing: []string{"<h1>", "<p>"},
		},
		{
			in:      "<p>prose</p><script>script-sentinel</script>",
			contain: []string{"prose"},
			missing: []string{"script-sentinel"},
		},
		{
			in:      "<style>.a{color:red}</style><p>prose</p>",
			contain: []string{"prose"},
			missing: []string{"color:red"},
		},
		{
			in:      "<noscript>noscript-sentinel</noscript><template>tmpl-sentinel</template><p>prose</p>",
			contain: []string{"prose"},
			missing: []string{"noscript-sentinel", "tmpl-sentinel"},
		},
		{
			in:      "<!-- comment-sentinel --><p>prose</p>",
			contain: []string{"prose"},
			missing: []string{"comment-sentinel"},
		},
		{
			in:      "a &#65; &#x42; b",
			contain: []string{"a A B b"},
		},
		{
			in:      "keep &unknown; as-is",
			contain: []string{"&unknown;"},
		},
		{
			in:      "caf&#233; &#x2019; ok",
			contain: []string{"caf\u00e9", "\u2019"},
		},
	}
	for _, tc := range cases {
		out := extractReadableHTML(tc.in)
		for _, want := range tc.contain {
			if !strings.Contains(out, want) {
				t.Errorf("extract(%q) must contain %q, got %q", tc.in, want, out)
			}
		}
		for _, not := range tc.missing {
			if strings.Contains(out, not) {
				t.Errorf("extract(%q) must not contain %q, got %q", tc.in, not, out)
			}
		}
		if len(out) > len(tc.in) {
			t.Errorf("extraction must stay bounded by input size: in=%d out=%d", len(tc.in), len(out))
		}
		if again := extractReadableHTML(tc.in); again != out {
			t.Errorf("extraction must be deterministic: %q vs %q", out, again)
		}
	}
}

// AC-7: MIME-aware processing — HTML is extracted; plain/JSON/markdown and
// *+json/*markdown pass through unchanged; MIMEType is normalized.
func TestFetchedContentProcessing(t *testing.T) {
	t.Run("text-html-extracted", func(t *testing.T) {
		doc := &FetchedDocument{ContentType: "text/html; charset=utf-8", Text: "<p>x &amp; y</p><script>nope</script>"}
		processFetchedContent(doc)
		if doc.MIMEType != "text/html" {
			t.Fatalf("MIMEType must be normalized: %q", doc.MIMEType)
		}
		if doc.ExtractedText != "x & y" {
			t.Fatalf("ExtractedText = %q, want %q", doc.ExtractedText, "x & y")
		}
		if doc.Text != "<p>x &amp; y</p><script>nope</script>" {
			t.Fatal("raw Text must be retained unchanged")
		}
	})
	t.Run("text-html-uppercase", func(t *testing.T) {
		doc := &FetchedDocument{ContentType: "TEXT/HTML", Text: "<p>up</p>"}
		processFetchedContent(doc)
		if doc.MIMEType != "text/html" || doc.ExtractedText != "up" {
			t.Fatalf("uppercase content type must normalize and extract: %+v", doc)
		}
	})
	passThrough := []struct {
		name, ct, wantMIME string
	}{
		{"plain", "text/plain", "text/plain"},
		{"json", "application/json", "application/json"},
		{"markdown", "text/markdown", "text/markdown"},
		{"ext-json", "application/vnd.api+json", "application/vnd.api+json"},
	}
	for _, tc := range passThrough {
		t.Run(tc.name, func(t *testing.T) {
			doc := &FetchedDocument{ContentType: tc.ct, Text: `{"raw": "text"}`}
			processFetchedContent(doc)
			if doc.MIMEType != tc.wantMIME {
				t.Fatalf("MIMEType = %q, want %q", doc.MIMEType, tc.wantMIME)
			}
			if doc.ExtractedText != "" {
				t.Fatalf("%s must pass through unchanged (no extraction): %q", tc.name, doc.ExtractedText)
			}
		})
	}
	t.Run("empty-and-garbage-content-type", func(t *testing.T) {
		doc := &FetchedDocument{Text: "body"}
		processFetchedContent(doc)
		if doc.MIMEType != "" || doc.ExtractedText != "" {
			t.Fatalf("empty content type must stay empty: %+v", doc)
		}
		garbage := &FetchedDocument{ContentType: "weird%%type", Text: "body"}
		processFetchedContent(garbage)
		if garbage.MIMEType != "weird%%type" || garbage.ExtractedText != "" {
			t.Fatalf("garbage content type must not crash or extract: %+v", garbage)
		}
	})
	t.Run("end-to-end-via-fetch", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, "<html><body><h1>Page Head</h1><p>Prose here.</p><script>page-script-sentinel</script></body></html>")
		}))
		defer srv.Close()
		f := newSecureFetcher(allowLoopbackPolicy(srv.Listener.Addr().String()))
		u, _ := url.Parse(srv.URL)
		doc, err := f.Fetch(context.Background(), u)
		if err != nil {
			t.Fatalf("fetch must succeed: %v", err)
		}
		if doc.MIMEType != "text/html" {
			t.Fatalf("MIMEType = %q", doc.MIMEType)
		}
		if doc.ExtractedText != "Page Head\nProse here." {
			t.Fatalf("ExtractedText = %q", doc.ExtractedText)
		}
		if strings.Contains(doc.ExtractedText, "page-script-sentinel") {
			t.Fatal("script content must not be extracted")
		}
	})
}

// AC-9: wire contract — additive JSON field names extracted_text /
// mime_type, both omitempty (older shapes unchanged).
func TestFetchedDocumentWireShape(t *testing.T) {
	doc := FetchedDocument{URL: "https://x.example", StatusCode: 200, Text: "raw", ExtractedText: "x", MIMEType: "text/html"}
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if m["extracted_text"] != "x" || m["mime_type"] != "text/html" {
		t.Fatalf("wire fields wrong: %v", m)
	}
	empty := FetchedDocument{URL: "https://x.example", StatusCode: 200, Text: "raw"}
	b2, _ := json.Marshal(empty)
	var m2 map[string]any
	if err := json.Unmarshal(b2, &m2); err != nil {
		t.Fatal(err)
	}
	if _, ok := m2["extracted_text"]; ok {
		t.Fatalf("extracted_text must be omitempty: %v", m2)
	}
	if _, ok := m2["mime_type"]; ok {
		t.Fatalf("mime_type must be omitempty: %v", m2)
	}
	if m2["url"] != "https://x.example" || m2["text"] != "raw" {
		t.Fatalf("existing wire fields must be unchanged: %v", m2)
	}
}
