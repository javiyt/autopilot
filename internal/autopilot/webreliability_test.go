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
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Issue #60 tests: bounded retries (transient-only, backoff + full jitter),
// bounded Retry-After, per-provider rate limiting, per-provider circuit
// breaker (closed/open/half-open), per-provider concurrency cap, durable
// content-free state, and cancellation classification. They follow the
// repository httptest/deterministic-temp-dir convention and drive ALL waits
// through the fake clock (fakeClock) — the only wall-clock use is bounded
// polling to synchronize goroutines, never correctness.

// --- fake clock (test seam for Clock) ---

// fakeTimer implements the timer seam on a fake clock.
type fakeTimer struct {
	mu       *sync.Mutex // shared with the owning fakeClock
	deadline time.Time
	ch       chan time.Time
	fired    bool
	stopped  bool
}

func (ft *fakeTimer) C() <-chan time.Time { return ft.ch }

func (ft *fakeTimer) Stop() {
	ft.mu.Lock()
	if !ft.fired {
		ft.stopped = true
	}
	ft.mu.Unlock()
}

// fakeClock is a deterministic Clock: timers fire only when the test
// advances the clock.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeTimer
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{now: start}
}

func (fc *fakeClock) Now() time.Time {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	return fc.now
}

func (fc *fakeClock) Timer(d time.Duration) timer {
	ft := &fakeTimer{mu: &fc.mu, ch: make(chan time.Time, 1), deadline: fc.now.Add(d)}
	fc.mu.Lock()
	if d <= 0 {
		ft.fired = true
		ft.ch <- fc.now
	}
	fc.timers = append(fc.timers, ft)
	fc.mu.Unlock()
	return ft
}

// Advance moves the fake clock by d, firing any pending timers whose
// deadline has been reached (in deadline order).
func (fc *fakeClock) Advance(d time.Duration) {
	fc.mu.Lock()
	fc.now = fc.now.Add(d)
	var fired []*fakeTimer
	var keep []*fakeTimer
	for _, ft := range fc.timers {
		if ft.fired || ft.stopped {
			continue
		}
		if !ft.deadline.After(fc.now) {
			ft.fired = true
			fired = append(fired, ft)
		} else {
			keep = append(keep, ft)
		}
	}
	fc.timers = keep
	fc.mu.Unlock()
	for _, ft := range fired {
		ft.ch <- ft.deadline
	}
}

// pendingTimers reports the count of live (not fired/stopped) timers — a
// synchronization observation only.
func (fc *fakeClock) pendingTimers() int {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	n := 0
	for _, ft := range fc.timers {
		if !ft.fired && !ft.stopped {
			n++
		}
	}
	return n
}

// waitForTimers blocks (bounded real time) until the fake clock has at
// least n live timers. Synchronization only — every wait under test is
// fake-clock driven, so correctness never depends on this poll.
func waitForTimers(t *testing.T, fc *fakeClock, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for fc.pendingTimers() < n {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d pending timer(s); got %d", n, fc.pendingTimers())
		}
		time.Sleep(time.Millisecond)
	}
}

// --- fake providers ---

// seqProvider is a SearchProvider whose outcome is a per-call function
// (call number 1-based).
type seqProvider struct {
	name   string
	calls  atomic.Int32
	failFn func(n int) error
}

func (p *seqProvider) Name() string { return p.name }

func (p *seqProvider) Search(ctx context.Context, q SearchQuery) ([]SearchHit, error) {
	n := int(p.calls.Add(1))
	if p.failFn != nil {
		if err := p.failFn(n); err != nil {
			return nil, err
		}
	}
	return []SearchHit{{Title: "t", URL: "https://example.com/x", Provider: p.name}}, nil
}

// search adapts seqProvider to the guarded action shape.
func (p *seqProvider) search(ctx context.Context) error {
	_, err := p.Search(ctx, SearchQuery{Query: "q"})
	return err
}

// fakeFetcher is a Fetcher whose outcome is a per-call function.
type fakeFetcher struct {
	calls  atomic.Int32
	failFn func(n int) error
	text   string
}

func (f *fakeFetcher) Fetch(ctx context.Context, u *url.URL) (*FetchedDocument, error) {
	n := int(f.calls.Add(1))
	if f.failFn != nil {
		if err := f.failFn(n); err != nil {
			return nil, err
		}
	}
	return &FetchedDocument{URL: u.String(), StatusCode: 200, Text: f.text, Bytes: len(f.text)}, nil
}

// guardTest returns a guard with the documented defaults (max_attempts 3,
// backoff 500ms, Retry-After max 30s, concurrency 8, breaker 5/30s/1) and a
// deterministic jitter draw of 0.5.
func guardTest(t *testing.T, clock *fakeClock) *ProviderGuard {
	t.Helper()
	g := NewProviderGuard(WebResearch{Enabled: true}, "", clock)
	g.policy.randFn = func() float64 { return 0.5 }
	return g
}

// --- config + activation ---

func TestReliabilityConfigValidation(t *testing.T) {
	const base = baseResearchYAML + `
web_research:
  enabled: true
  allowed_roles: [investigate]
  search:
    backend: searxng
    backend_url: http://127.0.0.1:8080
`
	dir := t.TempDir()
	t.Run("valid-full", func(t *testing.T) {
		cfg, err := writeResearchCfg(t, dir, base+`
  max_attempts: 5
  retry_backoff_ms: 100
  retry_max_backoff_ms: 2000
  retry_after_max_seconds: 10
  concurrency_limit: 4
  rate_limit_rps: 100
  circuit_breaker:
    failure_threshold: 3
    cooldown_seconds: 10
    half_open_max: 2
`)
		if err != nil {
			t.Fatalf("full reliability config must load: %v", err)
		}
		wr := cfg.WebResearch
		if wr.MaxAttempts != 5 || wr.RetryBackoffMS != 100 || wr.RetryMaxBackoffMS != 2000 ||
			wr.RetryAfterMaxSeconds != 10 || wr.ConcurrencyLimit != 4 || wr.RateLimitRPS != 100 {
			t.Fatalf("reliability fields must load: %+v", wr)
		}
		cb := wr.CircuitBreaker
		if cb.FailureThreshold != 3 || cb.CooldownSeconds != 10 || cb.HalfOpenMax != 2 {
			t.Fatalf("circuit breaker fields must load: %+v", cb)
		}
		if !webResearchReliabilityEnabled(wr) {
			t.Fatal("set reliability fields must enable the guard")
		}
	})
	t.Run("valid-partial-defaults", func(t *testing.T) {
		cfg, err := writeResearchCfg(t, dir, base+`
  max_attempts: 5
`)
		if err != nil {
			t.Fatalf("partial reliability config must load: %v", err)
		}
		res := resolveWebResearchReliability(cfg.WebResearch)
		if res.MaxAttempts != 5 {
			t.Fatalf("max_attempts must load: %+v", res)
		}
		if res.BaseDelay != 500*time.Millisecond || res.MaxDelay != 15*time.Second ||
			res.RetryAfterMax != 30*time.Second || res.ConcurrencyLimit != 8 || res.RateLimitRPS != 0 ||
			res.CBThreshold != 5 || res.CBCooldown != 30*time.Second || res.CBHalfOpenMax != 1 {
			t.Fatalf("zero sub-fields must take documented defaults: %+v", res)
		}
	})
	t.Run("valid-zero-disabled", func(t *testing.T) {
		cfg, err := writeResearchCfg(t, dir, base)
		if err != nil {
			t.Fatalf("zero reliability config must load: %v", err)
		}
		if webResearchReliabilityEnabled(cfg.WebResearch) {
			t.Fatal("all-zero reliability fields must keep the guard disabled")
		}
	})
	invalid := []struct{ name, yaml, want string }{
		{"max_attempts-high", "max_attempts: 11", "max_attempts"},
		{"backoff-high", "retry_backoff_ms: 60001", "retry_backoff_ms"},
		{"backoff-max-inversion", "retry_backoff_ms: 1000\n  retry_max_backoff_ms: 500", "retry_max_backoff_ms"},
		{"retry-after-high", "retry_after_max_seconds: 301", "retry_after_max_seconds"},
		{"concurrency-high", "concurrency_limit: 65", "concurrency_limit"},
		{"rps-high", "rate_limit_rps: 10001", "rate_limit_rps"},
		{"cb-threshold-high", "circuit_breaker:\n    failure_threshold: 101", "failure_threshold"},
		{"cb-cooldown-high", "circuit_breaker:\n    cooldown_seconds: 601", "cooldown_seconds"},
		{"cb-halfopen-high", "circuit_breaker:\n    half_open_max: 65", "half_open_max"},
		{"cb-halfopen-exceeds-concurrency", "concurrency_limit: 2\n  circuit_breaker:\n    half_open_max: 3", "half_open_max"},
	}
	for _, c := range invalid {
		t.Run("reject-"+c.name, func(t *testing.T) {
			_, err := writeResearchCfg(t, dir, base+"\n  "+c.yaml)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("config must be rejected with %q, got: %v", c.want, err)
			}
		})
	}
}

func TestReliabilityGuardActivation(t *testing.T) {
	t.Run("zero-reliability-nil-guard", func(t *testing.T) {
		cfg := webResearchEnabledCfg(t.TempDir())
		router, err := NewResearchRouter(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if router.guard != nil {
			t.Fatal("all-zero reliability config must build a nil guard (pre-#60 behavior)")
		}
		if router.clock == nil {
			t.Fatal("router clock must be set")
		}
	})
	t.Run("any-field-enables-guard", func(t *testing.T) {
		cfg := webResearchEnabledCfg(t.TempDir())
		cfg.WebResearch.MaxAttempts = 3
		router, err := NewResearchRouter(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if router.guard == nil {
			t.Fatal("a set reliability field must enable the guard")
		}
	})
	t.Run("disabled-feature-never-guards", func(t *testing.T) {
		cfg := testConfig(t.TempDir())
		cfg.WebResearch.MaxAttempts = 3 // feature disabled (Enabled=false)
		router, err := NewResearchRouter(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if router.guard != nil {
			t.Fatal("a disabled feature must never engage the guard")
		}
	})
}

// --- retry classification ---

func TestRetryClassification(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"fetch-timeout", newFailure(FailureFetchTimeout, "fetch timed out"), true},
		{"search-timeout", newFailure(FailureSearchTimeout, "search timed out"), true},
		{"search-unavailable", newFailure(FailureSearchUnavailable, "searxng HTTP 500"), true},
		{"provider-error", newFailure(FailureProviderError, "dns error"), true},
		{"fetch-status-429", newRateLimitedFailure(FailureFetchStatus, time.Second, "HTTP 429"), true},
		{"fetch-status-429-no-hint", newRateLimitedFailure(FailureFetchStatus, 0, "HTTP 429"), true},
		{"fetch-status-404", newFailure(FailureFetchStatus, "HTTP 404"), false},
		{"search-auth", newFailure(FailureSearchAuth, "credential rejected"), false},
		{"fetch-canceled", newFailure(FailureFetchCanceled, "fetch canceled"), false},
		{"search-canceled", newFailure(FailureSearchCanceled, "search canceled"), false},
		{"fetch-blocked", newFailure(FailureFetchBlocked, "ssrf blocked"), false},
		{"fetch-tls", newFailure(FailureFetchTLS, "tls failed"), false},
		{"budget", newFailure(FailureBudget, "budget exhausted"), false},
		{"untyped-transient", context.DeadlineExceeded, true},
		{"nil", nil, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := retryableError(c.err); got != c.want {
				t.Fatalf("retryableError(%v) = %v, want %v", c.err, got, c.want)
			}
		})
	}
}

// --- backoff / Retry-After math ---

func TestRetryPolicyDelay(t *testing.T) {
	p := RetryPolicy{
		MaxAttempts:   10,
		BaseDelay:     500 * time.Millisecond,
		MaxDelay:      15 * time.Second,
		Jitter:        1,
		RetryAfterMax: 30 * time.Second,
		randFn:        func() float64 { return 0.5 },
	}
	cases := []struct {
		attempt    int
		retryAfter time.Duration
		want       time.Duration
	}{
		{1, 0, 250 * time.Millisecond},          // 0.5 * 500ms
		{2, 0, 500 * time.Millisecond},          // 0.5 * 1s
		{3, 0, 1 * time.Second},                 // 0.5 * 2s
		{10, 0, 7500 * time.Millisecond},        // capped: 0.5 * min(15s, 500ms*2^9)
		{1, 7 * time.Second, 7 * time.Second},   // Retry-After replaces backoff
		{1, 99 * time.Second, 30 * time.Second}, // clamped to RetryAfterMax
	}
	for i, c := range cases {
		if got := p.Delay(c.attempt, c.retryAfter); got != c.want {
			t.Fatalf("case %d: Delay(%d, %v) = %v, want %v", i, c.attempt, c.retryAfter, got, c.want)
		}
	}
	// No-jitter policy waits zero.
	nj := p
	nj.Jitter = 0
	if got := nj.Delay(3, 0); got != 0 {
		t.Fatalf("jitter=0 must wait 0, got %v", got)
	}
	// Retry-AfterMax = 0 clamps every hint to zero wait.
	cm := p
	cm.RetryAfterMax = 0
	if got := cm.Delay(1, 5*time.Second); got != 0 {
		t.Fatalf("RetryAfterMax=0 must clamp the hint to 0, got %v", got)
	}
	// Distribution: every draw stays within [0, MaxDelay] (attempt 1) and
	// the retryAfter branch is always within [0, RetryAfterMax].
	for i := 0; i < 200; i++ {
		p.randFn = func() float64 { return float64(i%100) / 100 }
		if d := p.Delay(1, 0); d < 0 || d > p.MaxDelay {
			t.Fatalf("backoff out of bounds: %v", d)
		}
		if d := p.Delay(1, 120*time.Second); d < 0 || d > p.RetryAfterMax {
			t.Fatalf("retry-after out of bounds: %v", d)
		}
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name  string
		value string
		want  time.Duration
	}{
		{"absent", "", 0},
		{"zero", "0", 0},
		{"negative", "-3", 0},
		{"seconds", "5", 5 * time.Second},
		{"huge-capped", "999999999", time.Hour},
		{"garbage", "soon", 0},
		{"http-date-future", "2025-06-01T12:00:10Z", 10 * time.Second},
		{"http-date-past", "2025-06-01T11:00:00Z", 0},
		{"http-date-huge-capped", "2030-06-01T12:00:00Z", time.Hour},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := parseRetryAfter(c.value, now); got != c.want {
				t.Fatalf("parseRetryAfter(%q) = %v, want %v", c.value, got, c.want)
			}
		})
	}
	// The http-date (RFC 1123) form is parsed relative to the reference time.
	if got := parseRetryAfter("Mon, 01 Jun 2025 12:00:15 GMT", now); got != 15*time.Second {
		t.Fatalf("rfc1123 parse = %v, want 15s", got)
	}
	// An http-date far in the future is capped at the parse bound.
	if got := parseRetryAfter("Mon, 02 Jun 2025 12:00:05 GMT", now); got != time.Hour {
		t.Fatalf("far-future rfc1123 parse = %v, want 1h cap", got)
	}
}

// --- guarded retries (fake clock) ---

func TestGuardRetriesTransient(t *testing.T) {
	base := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	clock := newFakeClock(base)
	g := guardTest(t, clock) // backoff 500ms base, jitter draw 0.5
	p := &seqProvider{name: "flaky", failFn: func(n int) error {
		if n <= 2 {
			return newFailure(FailureSearchUnavailable, "searxng HTTP 500")
		}
		return nil
	}}

	ctx := context.Background()
	done := make(chan error, 1)
	go func() {
		done <- g.Run(ctx, guardActionSearch, "flaky", func(ctx context.Context) error {
			_, err := p.Search(ctx, SearchQuery{Query: "q"})
			return err
		})
	}()
	// Attempt 1 fails -> backoff 0.5*500ms = 250ms; attempt 2 fails ->
	// backoff 0.5*1s = 500ms; attempt 3 succeeds.
	waitForTimers(t, clock, 1)
	clock.Advance(250 * time.Millisecond)
	waitForTimers(t, clock, 1)
	clock.Advance(500 * time.Millisecond)
	if err := <-done; err != nil {
		t.Fatalf("guarded search must succeed on attempt 3: %v", err)
	}
	if p.calls.Load() != 3 {
		t.Fatalf("exactly 3 attempts expected, got %d", p.calls.Load())
	}
	if got := clock.Now().Sub(base); got != 750*time.Millisecond {
		t.Fatalf("fake clock must advance exactly the backoff waits (750ms), got %v", got)
	}
	if clock.pendingTimers() != 0 {
		t.Fatalf("no timer may remain pending, got %d", clock.pendingTimers())
	}
}

func TestGuardNoRetryOnTerminal(t *testing.T) {
	cases := []struct {
		name    string
		action  guardAction
		err     error
		wantCls ResearchFailureClass
	}{
		{"search-auth", guardActionSearch, newFailure(FailureSearchAuth, "searxng HTTP 401 (credential rejected)"), FailureSearchAuth},
		{"fetch-status-404", guardActionFetch, newFailure(FailureFetchStatus, "HTTP 404 from example.com"), FailureFetchStatus},
		{"search-canceled", guardActionSearch, newFailure(FailureSearchCanceled, "searxng request canceled"), FailureSearchCanceled},
		{"fetch-canceled", guardActionFetch, newFailure(FailureFetchCanceled, "fetch canceled"), FailureFetchCanceled},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			base := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
			clock := newFakeClock(base)
			g := guardTest(t, clock)
			p := &seqProvider{name: "term", failFn: func(int) error { return c.err }}
			err := g.Run(context.Background(), c.action, "term", func(ctx context.Context) error {
				_, e := p.Search(ctx, SearchQuery{Query: "q"})
				return e
			})
			if err == nil || failureClassOf(err) != c.wantCls {
				t.Fatalf("terminal error must pass through unmodified (class %s), got: %v", c.wantCls, err)
			}
			if p.calls.Load() != 1 {
				t.Fatalf("terminal failure must never retry, got %d calls", p.calls.Load())
			}
			if clock.Now().Sub(base) != 0 {
				t.Fatalf("terminal failure must not wait, clock moved %v", clock.Now().Sub(base))
			}
			if clock.pendingTimers() != 0 {
				t.Fatalf("terminal failure must not arm a timer, got %d", clock.pendingTimers())
			}
		})
	}
}

func TestGuardRetryAfterBounded(t *testing.T) {
	t.Run("hint-replaces-backoff", func(t *testing.T) {
		base := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
		clock := newFakeClock(base)
		g := guardTest(t, clock) // backoff base 500ms (would wait 250ms)
		p := &seqProvider{name: "ratelimited", failFn: func(n int) error {
			if n == 1 {
				return newRateLimitedFailure(FailureFetchStatus, 7*time.Second, "HTTP 429 from example.com")
			}
			return nil
		}}
		done := make(chan error, 1)
		go func() {
			done <- g.Run(context.Background(), guardActionFetch, "ratelimited", func(ctx context.Context) error {
				_, err := p.Search(ctx, SearchQuery{Query: "q"})
				return err
			})
		}()
		waitForTimers(t, clock, 1)
		clock.Advance(7 * time.Second)
		if err := <-done; err != nil {
			t.Fatalf("must succeed after Retry-After wait: %v", err)
		}
		if got := clock.Now().Sub(base); got != 7*time.Second {
			t.Fatalf("wait must be the Retry-After hint (7s), got %v", got)
		}
	})
	t.Run("hint-clamped-to-retry-after-max", func(t *testing.T) {
		base := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
		clock := newFakeClock(base)
		g := NewProviderGuard(WebResearch{Enabled: true, RetryAfterMaxSeconds: 30}, "", clock)
		g.policy.randFn = func() float64 { return 0.5 }
		p := &seqProvider{name: "clamped", failFn: func(n int) error {
			if n == 1 {
				return newRateLimitedFailure(FailureFetchStatus, time.Hour, "HTTP 429 from example.com")
			}
			return nil
		}}
		done := make(chan error, 1)
		go func() {
			done <- g.Run(context.Background(), guardActionFetch, "clamped", func(ctx context.Context) error {
				_, err := p.Search(ctx, SearchQuery{Query: "q"})
				return err
			})
		}()
		waitForTimers(t, clock, 1)
		clock.Advance(30 * time.Second)
		if err := <-done; err != nil {
			t.Fatalf("must succeed after clamped Retry-After wait: %v", err)
		}
		if got := clock.Now().Sub(base); got != 30*time.Second {
			t.Fatalf("wait must clamp to retry_after_max (30s), got %v", got)
		}
	})
	t.Run("no-hint-uses-backoff", func(t *testing.T) {
		base := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
		clock := newFakeClock(base)
		g := guardTest(t, clock)
		p := &seqProvider{name: "nohint", failFn: func(n int) error {
			if n == 1 {
				return newRateLimitedFailure(FailureFetchStatus, 0, "HTTP 429 from example.com")
			}
			return nil
		}}
		done := make(chan error, 1)
		go func() {
			done <- g.Run(context.Background(), guardActionFetch, "nohint", func(ctx context.Context) error {
				_, err := p.Search(ctx, SearchQuery{Query: "q"})
				return err
			})
		}()
		waitForTimers(t, clock, 1)
		clock.Advance(250 * time.Millisecond) // 0.5 * 500ms backoff, NOT a Retry-After
		if err := <-done; err != nil {
			t.Fatalf("must succeed after backoff wait: %v", err)
		}
		if got := clock.Now().Sub(base); got != 250*time.Millisecond {
			t.Fatalf("429 without Retry-After must use backoff (250ms), got %v", got)
		}
	})
}

func TestGuardRetryAfterFetchWiring(t *testing.T) {
	// The secure fetcher must attach the server's Retry-After hint to a
	// 429 (retryable fetch-status), and the guard must honor it.
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, "hello")
	}))
	defer srv.Close()

	base := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	clock := newFakeClock(base)
	g := NewProviderGuard(WebResearch{Enabled: true, MaxAttempts: 2, RetryBackoffMS: 1000}, "", clock)
	g.policy.randFn = func() float64 { return 0.5 } // backoff would be 500ms
	f := newSecureFetcher(allowLoopbackPolicy(srv.Listener.Addr().String()))
	r := &ResearchRouter{
		fetcher:    f,
		maxResults: webResearchDefaultMaxResults,
		budget:     webResearchDefaultProviderBudget,
		fallback:   map[ResearchFailureClass]struct{}{},
		guard:      g,
		clock:      clock,
	}

	done := make(chan struct{}, 1)
	var report *ResearchReport
	var rerr error
	go func() {
		report, rerr = r.Fetch(context.Background(), srv.URL+"/page")
		done <- struct{}{}
	}()
	waitForTimers(t, clock, 1)
	clock.Advance(time.Second)
	<-done
	if rerr != nil {
		t.Fatalf("fetch must succeed after Retry-After retry: %v", rerr)
	}
	if len(report.Docs) != 1 || report.Docs[0].Text != "hello" {
		t.Fatalf("fetch must return the 200 document: %+v", report.Docs)
	}
	if calls.Load() != 2 {
		t.Fatalf("exactly 2 fetches expected, got %d", calls.Load())
	}
	if got := clock.Now().Sub(base); got != time.Second {
		t.Fatalf("wait must be the parsed Retry-After (1s), not backoff: %v", got)
	}
}

// --- rate limiting ---

func TestGuardRateLimit(t *testing.T) {
	base := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	clock := newFakeClock(base)
	g := NewProviderGuard(WebResearch{Enabled: true, MaxAttempts: 1, RateLimitRPS: 2}, "", clock)
	p := &seqProvider{name: "bucket"}

	// Tokens 2 -> 1 -> 0: the first two calls are immediate.
	if err := g.Run(context.Background(), guardActionSearch, "bucket", p.search); err != nil {
		t.Fatal(err)
	}
	if err := g.Run(context.Background(), guardActionSearch, "bucket", p.search); err != nil {
		t.Fatal(err)
	}
	if clock.Now().Sub(base) != 0 {
		t.Fatalf("token bucket must not delay the burst, clock moved %v", clock.Now().Sub(base))
	}
	// Third call: empty bucket -> wait (1-0)/2 = 500ms on the fake clock.
	done := make(chan error, 1)
	go func() {
		done <- g.Run(context.Background(), guardActionSearch, "bucket", p.search)
	}()
	waitForTimers(t, clock, 1)
	clock.Advance(500 * time.Millisecond)
	if err := <-done; err != nil {
		t.Fatalf("third call must succeed after refill: %v", err)
	}
	if p.calls.Load() != 3 {
		t.Fatalf("exactly 3 calls expected, got %d", p.calls.Load())
	}
	if got := clock.Now().Sub(base); got != 500*time.Millisecond {
		t.Fatalf("refill wait must be exactly 500ms, got %v", got)
	}
}

// --- concurrency gate ---

func TestGuardConcurrencyGate(t *testing.T) {
	base := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	clock := newFakeClock(base)
	g := NewProviderGuard(WebResearch{Enabled: true, MaxAttempts: 1, ConcurrencyLimit: 2}, "", clock)

	var inflight, peak atomic.Int32
	hold := make(chan struct{})
	p := &seqProvider{name: "slow", failFn: func(int) error {
		inflight.Add(1)
		for {
			cur := inflight.Load()
			if cur <= peak.Load() || peak.CompareAndSwap(peak.Load(), cur) {
				break
			}
		}
		<-hold
		inflight.Add(-1)
		return nil
	}}

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := g.Run(context.Background(), guardActionSearch, "slow", p.search); err != nil {
				t.Errorf("guarded call must not error: %v", err)
			}
		}()
	}
	// Wait until two are in flight (bounded poll — synchronization only).
	deadline := time.Now().Add(5 * time.Second)
	for peak.Load() < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for 2 in-flight calls; peak %d", peak.Load())
		}
		time.Sleep(time.Millisecond)
	}
	close(hold)
	wg.Wait()
	if p.calls.Load() != 6 {
		t.Fatalf("all 6 calls must complete, got %d", p.calls.Load())
	}
	if peak.Load() > 2 {
		t.Fatalf("concurrency_limit=2 must bound in-flight calls, peak %d", peak.Load())
	}
}

// --- circuit breaker ---

func TestCircuitBreakerStates(t *testing.T) {
	base := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	clock := newFakeClock(base)
	cb := newCircuitBreaker(clock, 3, 30*time.Second, 1)

	if ok, _ := cb.Allow(); !ok {
		t.Fatal("closed breaker must allow")
	}
	cb.Failure()
	cb.Failure() // 2 < 3: still closed
	if ok, _ := cb.Allow(); !ok {
		t.Fatal("below-threshold failures must keep the breaker closed")
	}
	cb.Failure() // 3rd consecutive transient failure: trips open
	if ok, reason := cb.Allow(); ok {
		t.Fatal("open breaker must deny")
	} else if !strings.Contains(reason, "open") {
		t.Fatalf("denial reason must name the open state: %q", reason)
	}
	clock.Advance(10 * time.Second)
	if ok, _ := cb.Allow(); ok {
		t.Fatal("open breaker must deny before cooldown elapses")
	}
	clock.Advance(20 * time.Second) // cooldown elapsed -> half-open probe admitted
	if ok, _ := cb.Allow(); !ok {
		t.Fatal("open breaker must admit a half-open probe after cooldown")
	}
	cb.Failure() // probe fails -> re-opened for a fresh cooldown
	if ok, _ := cb.Allow(); ok {
		t.Fatal("re-opened breaker must deny immediately")
	}
	clock.Advance(30 * time.Second)
	if ok, _ := cb.Allow(); !ok {
		t.Fatal("half-open probe must be admitted after the fresh cooldown")
	}
	cb.Success() // probe succeeds -> closed
	if ok, _ := cb.Allow(); !ok {
		t.Fatal("closed breaker must allow after probe success")
	}
	cb.Failure()
	cb.Failure() // fails reset on close: 2 < 3
	if ok, _ := cb.Allow(); !ok {
		t.Fatal("consecutive-failure count must reset on close")
	}

	// Abort releases a half-open probe slot (terminal outcome, no state change).
	cb2 := newCircuitBreaker(clock, 1, 30*time.Second, 1)
	cb2.Failure() // open
	clock.Advance(30 * time.Second)
	if ok, _ := cb2.Allow(); !ok {
		t.Fatal("half-open probe must be admitted")
	}
	cb2.Abort() // e.g. canceled context -> slot released, still half-open
	if ok, _ := cb2.Allow(); !ok {
		t.Fatal("aborted probe must release its half-open slot")
	}
	// Terminal outcomes never trip the breaker.
	cb3 := newCircuitBreaker(clock, 1, 30*time.Second, 1)
	cb3.Abort()
	if st, _, _ := cb3.snapshot(); st != "closed" {
		t.Fatalf("Abort in closed state must not change state: %s", st)
	}

	// half_open_max bounds concurrent probes.
	cb4 := newCircuitBreaker(clock, 1, 30*time.Second, 2)
	cb4.Failure() // open
	clock.Advance(30 * time.Second)
	if ok, _ := cb4.Allow(); !ok { // probe 1 (cooldown transition)
		t.Fatal("first half-open probe must be admitted")
	}
	if ok, _ := cb4.Allow(); !ok { // probe 2
		t.Fatal("second half-open probe must be admitted")
	}
	if ok, reason := cb4.Allow(); ok {
		t.Fatal("probe beyond half_open_max must be denied")
	} else if !strings.Contains(reason, "half-open") {
		t.Fatalf("denial reason must name the half-open cap: %q", reason)
	}
}

func TestCircuitBreakerPersistenceRestore(t *testing.T) {
	base := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	clock := newFakeClock(base)

	t.Run("open-within-cooldown-stays-open", func(t *testing.T) {
		cb := newCircuitBreaker(clock, 5, 60*time.Second, 1)
		cb.restore(providerStateEntry{Breaker: "open", OpenedAt: base.Add(-10 * time.Second).UTC().Format(time.RFC3339)})
		if st, fails, _ := cb.snapshot(); st != "open" || fails != 5 {
			t.Fatalf("restored open state must stay open with tripped fails: %s/%d", st, fails)
		}
		if ok, _ := cb.Allow(); ok {
			t.Fatal("restored open breaker must deny before cooldown")
		}
		clock.Advance(50 * time.Second)
		if ok, _ := cb.Allow(); !ok {
			t.Fatal("restored open breaker must admit a probe after cooldown")
		}
	})
	t.Run("open-past-cooldown-normalizes-half-open", func(t *testing.T) {
		cb := newCircuitBreaker(clock, 5, 60*time.Second, 1)
		cb.restore(providerStateEntry{Breaker: "open", OpenedAt: base.Add(-90 * time.Second).UTC().Format(time.RFC3339)})
		st, _, _ := cb.snapshot()
		if st != "half-open" {
			t.Fatalf("open state past cooldown must normalize to half-open: %s", st)
		}
	})
	t.Run("closed-preserves-fail-below-threshold", func(t *testing.T) {
		cb := newCircuitBreaker(clock, 5, 60*time.Second, 1)
		cb.restore(providerStateEntry{Breaker: "closed", ConsecutiveFails: 4})
		if st, fails, _ := cb.snapshot(); st != "closed" || fails != 4 {
			t.Fatalf("closed restore must keep the fail count: %s/%d", st, fails)
		}
		cb.Failure() // 5th -> trips
		if st, _, _ := cb.snapshot(); st != "open" {
			t.Fatalf("trip count must continue across invocations: %s", st)
		}
	})
	t.Run("corrupt-entry-loads-closed", func(t *testing.T) {
		cb := newCircuitBreaker(clock, 5, 60*time.Second, 1)
		cb.restore(providerStateEntry{Breaker: "garbage", ConsecutiveFails: -3})
		if st, fails, _ := cb.snapshot(); st != "closed" || fails != 0 {
			t.Fatalf("unrecognized state must load closed/zero: %s/%d", st, fails)
		}
	})
	t.Run("rate-restore-refills", func(t *testing.T) {
		rl := newRateLimiter(2, clock)
		rl.restore(providerStateEntry{RateTokens: 0, RateUpdatedAt: base.UTC().Format(time.RFC3339)})
		// 2 tokens/s for 1s refills to capacity -> immediate, no timer.
		clock.Advance(time.Second)
		if err := rl.Wait(context.Background()); err != nil {
			t.Fatalf("refilled bucket must wait nothing: %v", err)
		}
		if clock.pendingTimers() != 0 {
			t.Fatalf("refilled bucket must not arm a timer, got %d", clock.pendingTimers())
		}
	})
}

func TestGuardHalfOpenProbes(t *testing.T) {
	// Guard-level half-open concurrency bound: after a trip, at most
	// half_open_max probes may be IN FLIGHT; a third concurrent call fails
	// fast WITHOUT a provider call; probe success closes the breaker. The
	// probes hold (block) so all three calls compete while the probes are
	// in flight — an instant success would close the breaker first.
	base := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	clock := newFakeClock(base)
	g := NewProviderGuard(WebResearch{
		Enabled: true, MaxAttempts: 1,
		CircuitBreaker: WebResearchCircuitBreaker{FailureThreshold: 1, CooldownSeconds: 60, HalfOpenMax: 2},
	}, "", clock)

	hold := make(chan struct{})
	p := &seqProvider{name: "probes", failFn: func(n int) error {
		if n == 1 {
			return newFailure(FailureSearchUnavailable, "searxng HTTP 500")
		}
		<-hold // in-flight probe
		return nil
	}}
	// Trip the breaker (threshold 1).
	if err := g.Run(context.Background(), guardActionSearch, "probes", p.search); err == nil {
		t.Fatal("trip call must fail")
	}
	clock.Advance(60 * time.Second) // cooldown elapsed

	var wg sync.WaitGroup
	results := make(chan error, 3)
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- g.Run(context.Background(), guardActionSearch, "probes", p.search)
		}()
	}
	// Wait until the two probes are in flight AND the third call was denied
	// (bounded poll — synchronization only).
	var denied int
	deadline := time.Now().Add(5 * time.Second)
Collect:
	for {
		if denied >= 1 && p.calls.Load() >= 3 {
			break
		}
		if time.Now().After(deadline) {
			break Collect
		}
		select {
		case err := <-results:
			if err != nil && strings.Contains(err.Error(), "half-open") {
				denied++
			} else if err != nil {
				t.Fatalf("unexpected probe outcome: %v", err)
			}
		default:
			time.Sleep(time.Millisecond)
		}
	}
	if denied != 1 {
		t.Fatalf("exactly 1 call must be denied at the half-open cap, got %d", denied)
	}
	if p.calls.Load() != 3 { // 1 trip + 2 in-flight probes, never a 3rd
		t.Fatalf("half_open_max=2 must cap in-flight probes (3 total calls), got %d", p.calls.Load())
	}
	if st, _, _ := g.entry("probes").breaker.snapshot(); st != "half-open" {
		t.Fatalf("breaker must be half-open with probes in flight: %s", st)
	}
	close(hold) // probes succeed
	wg.Wait()
	close(results)
	var okCount int
	for err := range results {
		if err == nil {
			okCount++
		} else if !strings.Contains(err.Error(), "half-open") {
			t.Fatalf("unexpected probe outcome: %v", err)
		}
	}
	if okCount != 2 {
		t.Fatalf("want 2 probe successes, got %d", okCount)
	}
	if st, _, _ := g.entry("probes").breaker.snapshot(); st != "closed" {
		t.Fatalf("probe success must close the breaker: %s", st)
	}
}

func TestGuardOpenFailFast(t *testing.T) {
	base := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	clock := newFakeClock(base)
	g := NewProviderGuard(WebResearch{
		Enabled: true, MaxAttempts: 1,
		CircuitBreaker: WebResearchCircuitBreaker{FailureThreshold: 1, CooldownSeconds: 600},
	}, "", clock)
	p := &seqProvider{name: "down", failFn: func(int) error {
		return newFailure(FailureSearchUnavailable, "searxng HTTP 500")
	}}
	if err := g.Run(context.Background(), guardActionSearch, "down", p.search); err == nil {
		t.Fatal("trip call must fail")
	}
	// Open breaker: fail fast WITHOUT a provider call, bounded class.
	err := g.Run(context.Background(), guardActionSearch, "down", p.search)
	if err == nil || failureClassOf(err) != FailureSearchUnavailable {
		t.Fatalf("fail-fast must classify search-unavailable, got: %v", err)
	}
	if !strings.Contains(err.Error(), "circuit breaker") {
		t.Fatalf("fail-fast message must name the breaker: %v", err)
	}
	if p.calls.Load() != 1 {
		t.Fatalf("fail-fast must not call the provider, got %d calls", p.calls.Load())
	}
	// A pre-canceled context fails fast with the canceled class BEFORE any
	// gate/breaker interaction (deterministic), and never calls the provider.
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := g.Run(cctx, guardActionSearch, "down", p.search); err == nil || failureClassOf(err) != FailureSearchCanceled {
		t.Fatalf("canceled ctx must classify search-canceled, got: %v", err)
	}
	if p.calls.Load() != 1 {
		t.Fatalf("canceled fail-fast must not call the provider, got %d calls", p.calls.Load())
	}
}

// --- cancellation ---

func TestGuardCancellation(t *testing.T) {
	t.Run("during-backoff", func(t *testing.T) {
		base := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
		clock := newFakeClock(base)
		g := guardTest(t, clock)
		p := &seqProvider{name: "cancelbackoff", failFn: func(n int) error {
			if n == 1 {
				return newFailure(FailureSearchUnavailable, "searxng HTTP 500")
			}
			return nil
		}}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- g.Run(ctx, guardActionSearch, "cancelbackoff", p.search)
		}()
		waitForTimers(t, clock, 1) // attempt 1 failed, backoff armed
		cancel()
		err := <-done
		if err == nil || failureClassOf(err) != FailureSearchCanceled {
			t.Fatalf("canceled backoff must classify search-canceled, got: %v", err)
		}
		if p.calls.Load() != 1 {
			t.Fatalf("no retry may run after cancel, got %d calls", p.calls.Load())
		}
		if clock.pendingTimers() != 0 {
			t.Fatalf("canceled wait must stop its timer, got %d pending", clock.pendingTimers())
		}
	})
	t.Run("during-gate-wait", func(t *testing.T) {
		base := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
		clock := newFakeClock(base)
		g := NewProviderGuard(WebResearch{Enabled: true, MaxAttempts: 1, ConcurrencyLimit: 1}, "", clock)
		hold := make(chan struct{})
		entered := make(chan struct{})
		first := &seqProvider{name: "first", failFn: func(int) error {
			close(entered)
			<-hold
			return nil
		}}
		second := &seqProvider{name: "second"}
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := g.Run(context.Background(), guardActionSearch, "shared", first.search); err != nil {
				t.Errorf("first call must not error: %v", err)
			}
		}()
		<-entered
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- g.Run(ctx, guardActionSearch, "shared", second.search)
		}()
		time.Sleep(20 * time.Millisecond) // let the second call reach the gate (synchronization only)
		cancel()
		err := <-done
		if err == nil || failureClassOf(err) != FailureSearchCanceled {
			t.Fatalf("canceled gate wait must classify search-canceled, got: %v", err)
		}
		if second.calls.Load() != 0 {
			t.Fatalf("gate waiters must never reach the provider, got %d calls", second.calls.Load())
		}
		close(hold)
		wg.Wait()
	})
	t.Run("during-rate-wait", func(t *testing.T) {
		base := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
		clock := newFakeClock(base)
		g := NewProviderGuard(WebResearch{Enabled: true, MaxAttempts: 1, RateLimitRPS: 1}, "", clock)
		p := &seqProvider{name: "cancelrate"}
		// Exhaust the single burst token.
		if err := g.Run(context.Background(), guardActionSearch, "cancelrate", p.search); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- g.Run(ctx, guardActionSearch, "cancelrate", p.search)
		}()
		waitForTimers(t, clock, 1) // rate refill armed
		cancel()
		err := <-done
		if err == nil || failureClassOf(err) != FailureSearchCanceled {
			t.Fatalf("canceled rate wait must classify search-canceled, got: %v", err)
		}
		if p.calls.Load() != 1 {
			t.Fatalf("canceled rate wait must not reach the provider, got %d calls", p.calls.Load())
		}
	})
	t.Run("fetch-during-backoff", func(t *testing.T) {
		base := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
		clock := newFakeClock(base)
		g := guardTest(t, clock)
		f := &fakeFetcher{failFn: func(n int) error {
			if n == 1 {
				return newFailure(FailureFetchTimeout, "fetch timed out")
			}
			return nil
		}, text: "ok"}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- g.Run(ctx, guardActionFetch, "fetch", func(ctx context.Context) error {
				_, err := f.Fetch(ctx, mustURL("https://example.com/x"))
				return err
			})
		}()
		waitForTimers(t, clock, 1)
		cancel()
		err := <-done
		if err == nil || failureClassOf(err) != FailureFetchCanceled {
			t.Fatalf("canceled fetch backoff must classify fetch-canceled, got: %v", err)
		}
		if f.calls.Load() != 1 {
			t.Fatalf("no retry may run after cancel, got %d calls", f.calls.Load())
		}
	})
}

// mustURL parses a test URL (panics on error — test-only).
func mustURL(raw string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil {
		panic(err)
	}
	return u
}

// --- durable state across invocations ---

func TestGuardPersistenceAcrossCalls(t *testing.T) {
	// CLI-equivalent: two separate ResearchSearch calls (fresh router each)
	// must share breaker state through <state_dir>/webresearch/providers.json.
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	stateDir := t.TempDir()
	cfg := testConfig(stateDir)
	cfg.WebResearch = WebResearch{
		Enabled:        true,
		AllowedRoles:   []string{"investigate"},
		Search:         WebResearchSearch{Backend: "searxng", BackendURL: srv.URL, APIKey: "SENTINEL-KEY-60"},
		MaxAttempts:    2,
		RetryBackoffMS: 50,
		TimeoutSeconds: 10,
		CircuitBreaker: WebResearchCircuitBreaker{FailureThreshold: 2, CooldownSeconds: 600},
	}
	stateFile := filepath.Join(stateDir, "webresearch", "providers.json")

	// Call 1: both attempts fail (real backoff <= 50ms), breaker trips open.
	_, err := ResearchSearch(context.Background(), cfg, "SENTINEL-QUERY-60")
	if err == nil || failureClassOf(err) != FailureSearchUnavailable {
		t.Fatalf("first search must fail search-unavailable, got: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("call 1 must make exactly 2 provider attempts, got %d", calls.Load())
	}
	data, rerr := os.ReadFile(stateFile)
	if rerr != nil {
		t.Fatalf("state file must be written after a guarded action: %v", rerr)
	}
	var f providerStateFile
	if jerr := json.Unmarshal(data, &f); jerr != nil {
		t.Fatalf("state file must be valid JSON: %v", jerr)
	}
	if f.Version != 1 {
		t.Fatalf("state file version must be 1: %+v", f)
	}
	entry, ok := f.Providers["searxng"]
	if !ok {
		t.Fatalf("state file must carry the searxng entry: %+v", f)
	}
	if entry.Breaker != "open" {
		t.Fatalf("breaker must persist open: %+v", entry)
	}
	// Content-free: never the query text, never the credential.
	if strings.Contains(string(data), "SENTINEL-QUERY-60") || strings.Contains(string(data), "SENTINEL-KEY-60") {
		t.Fatalf("state file must be content-free: %s", data)
	}

	// Call 2: fresh router (fresh CLI invocation) loads the open breaker and
	// fails fast WITHOUT a provider call.
	before := calls.Load()
	_, err = ResearchSearch(context.Background(), cfg, "SENTINEL-QUERY-60")
	if err == nil || failureClassOf(err) != FailureSearchUnavailable {
		t.Fatalf("second search must fail search-unavailable, got: %v", err)
	}
	if !strings.Contains(err.Error(), "circuit breaker") {
		t.Fatalf("second search must fail fast on the breaker, got: %v", err)
	}
	if calls.Load() != before {
		t.Fatalf("open breaker must not reach the provider, calls %d -> %d", before, calls.Load())
	}

	// Corrupt state: load fresh (fail-safe), keep working, no crash.
	if werr := os.WriteFile(stateFile, []byte("not-json"), 0o600); werr != nil {
		t.Fatal(werr)
	}
	before = calls.Load()
	_, err = ResearchSearch(context.Background(), cfg, "SENTINEL-QUERY-60")
	if err == nil || failureClassOf(err) != FailureSearchUnavailable {
		t.Fatalf("corrupt-state search must still fail bounded, got: %v", err)
	}
	if calls.Load() != before+2 {
		t.Fatalf("corrupt state must load fresh (2 new attempts), calls %d -> %d", before, calls.Load())
	}
}

// --- budget semantics with the guard ---

func TestBudgetWithGuard(t *testing.T) {
	// One guarded consultation = one budget unit regardless of internal
	// retries: budget 2, two always-failing providers, max_attempts 2 each
	// -> 2 provider attempts, 4 internal calls, chain proceeds on the
	// explicit fallback policy.
	base := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	clock := newFakeClock(base)
	g := NewProviderGuard(WebResearch{Enabled: true, MaxAttempts: 2, RetryBackoffMS: 100}, "", clock)
	g.policy.randFn = func() float64 { return 0.5 } // backoff 50ms per wait

	a := &seqProvider{name: "a", failFn: func(int) error { return newFailure(FailureSearchUnavailable, "a down") }}
	b := &seqProvider{name: "b", failFn: func(int) error { return newFailure(FailureSearchUnavailable, "b down") }}
	r := &ResearchRouter{
		providers:  []SearchProvider{a, b},
		fetcher:    &fakeFetcher{},
		maxResults: webResearchDefaultMaxResults,
		budget:     2,
		fallback:   map[ResearchFailureClass]struct{}{FailureSearchUnavailable: {}},
		guard:      g,
		clock:      clock,
	}

	type outcome struct {
		report *ResearchReport
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		rep, err := r.Search(context.Background(), SearchQuery{Query: "q"})
		done <- outcome{rep, err}
	}()
	// Each provider: attempt 1 fails -> 50ms backoff -> attempt 2 fails.
	waitForTimers(t, clock, 1)
	clock.Advance(50 * time.Millisecond)
	waitForTimers(t, clock, 1)
	clock.Advance(50 * time.Millisecond)
	res := <-done
	if res.err == nil {
		t.Fatal("all-failure search must return an error")
	}
	if a.calls.Load() != 2 || b.calls.Load() != 2 {
		t.Fatalf("each provider must be consulted once with 2 internal attempts, got a=%d b=%d", a.calls.Load(), b.calls.Load())
	}
	if len(res.report.Failures) != 2 {
		t.Fatalf("report must record exactly 2 provider failures: %+v", res.report.Failures)
	}
	if len(res.report.Attempts) != 2 {
		t.Fatalf("attempts must record one entry per provider consultation: %+v", res.report.Attempts)
	}
	if res.report.Attempts[0].Provider != "a" || res.report.Attempts[1].Provider != "b" {
		t.Fatalf("attempts must be in chain order: %+v", res.report.Attempts)
	}
	if got := clock.Now().Sub(base); got != 100*time.Millisecond {
		t.Fatalf("total backoff must be 100ms (2 x 50ms), got %v", got)
	}
}

// --- fetch path through the router ---

func TestRouterFetchGuarded(t *testing.T) {
	base := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	clock := newFakeClock(base)
	g := guardTest(t, clock)
	f := &fakeFetcher{
		text: "ok",
		failFn: func(n int) error {
			if n == 1 {
				return newFailure(FailureFetchTimeout, "fetch timed out")
			}
			return nil
		},
	}
	r := &ResearchRouter{
		fetcher:    f,
		maxResults: webResearchDefaultMaxResults,
		budget:     webResearchDefaultProviderBudget,
		fallback:   map[ResearchFailureClass]struct{}{},
		guard:      g,
		clock:      clock,
	}
	done := make(chan struct{}, 1)
	var report *ResearchReport
	var rerr error
	go func() {
		report, rerr = r.Fetch(context.Background(), "https://example.com/page")
		done <- struct{}{}
	}()
	waitForTimers(t, clock, 1)
	clock.Advance(250 * time.Millisecond) // 0.5 * 500ms backoff
	<-done
	if rerr != nil {
		t.Fatalf("fetch must succeed on the retry: %v", rerr)
	}
	if len(report.Docs) != 1 || report.Docs[0].Text != "ok" {
		t.Fatalf("fetch must return the document: %+v", report.Docs)
	}
	if f.calls.Load() != 2 {
		t.Fatalf("exactly 2 fetch attempts expected, got %d", f.calls.Load())
	}
	if got := clock.Now().Sub(base); got != 250*time.Millisecond {
		t.Fatalf("backoff must be 250ms on the fake clock, got %v", got)
	}
}
