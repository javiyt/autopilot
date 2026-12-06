package autopilot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Provider reliability guard (issue #60 — phase 2: providers/reliability).
//
// The guard wraps ONE provider action (a search backend call or a fetcher
// call) at the ResearchRouter boundary (webrouting.go), so every backend
// (searxng, 4get, camofox) and the secure fetcher inherit it uniformly
// without touching their HTTP code, status mapping or credential handling:
//
//   - bounded retries: exponential backoff + full jitter, TRANSIENT CLASSES
//     ONLY (search-timeout, search-unavailable, fetch-timeout, provider-
//     error, fetch-status 429). search-auth (rejected credential) and the
//     *_canceled classes are terminal and never retried (reinforcing the
//     router's chain rule);
//   - bounded Retry-After: on a 429 the server's Retry-After hint (delta-
//     seconds or HTTP-date, parsed by the backend) replaces the backoff
//     delay, clamped to retry_after_max_seconds;
//   - per-provider rate limit: token bucket (rate_limit_rps; 0 = disabled);
//   - per-provider circuit breaker: closed/open/half-open, tripped by
//     consecutive TRANSIENT failures (search-auth and canceled outcomes
//     never trip it), cooldown-bounded, with concurrency-bounded half-open
//     probes (half_open_max);
//   - per-provider concurrency cap: a semaphore gate bounds all in-flight
//     calls (concurrency_limit), half-open probes included.
//
// Opt-in: the guard exists only when web_research is enabled AND at least
// one reliability field is set (webResearchReliabilityEnabled). An all-zero
// config keeps pre-#60 behavior byte-identical (AC-2). Every wait is bounded
// and cancellation-aware — context cancellation always wins and classifies
// fetch-canceled/search-canceled (existing terminal classes).
//
// Durable state: the guard persists per-provider breaker/rate state to
// <state_dir>/webresearch/providers.json (atomicBytes) so retry/breaker
// state survives across CLI/sidecar invocations. The ledger is CONTENT-
// FREE: breaker/rate counters + RFC3339 timestamps only — never URLs,
// queries or credentials. A missing or corrupt file loads as fresh zero
// state (fail-safe: retries simply start cold, never a crash).

// Clock is the time seam for the reliability guard: production is realClock
// (time.Now / time.NewTimer); tests inject a fake clock whose timers fire
// only when the test advances it, so no guard wait ever touches wall-clock
// time (AC-1: deterministic fake-clock tests).
type Clock interface {
	// Now returns the current time.
	Now() time.Time
	// Timer returns a one-shot timer that fires when d has elapsed on this
	// clock. Stop prevents a pending fire; it is safe after a fire.
	Timer(d time.Duration) timer
}

// timer is a clock-abstracted one-shot timer (*time.Timer seam).
type timer interface {
	// C returns the firing channel (the guard selects on it; the value is
	// the fire time on this clock).
	C() <-chan time.Time
	// Stop prevents a pending fire.
	Stop()
}

// realTimer adapts *time.Timer to the timer seam.
type realTimer struct{ t *time.Timer }

func (rt realTimer) C() <-chan time.Time { return rt.t.C }
func (rt realTimer) Stop()               { rt.t.Stop() }

// realClock is the production Clock (wall clock).
type realClock struct{}

func (realClock) Now() time.Time              { return time.Now() }
func (realClock) Timer(d time.Duration) timer { return realTimer{t: time.NewTimer(d)} }

// waitCtx blocks until d elapses on clock or ctx is done (returns ctx.Err()).
// d <= 0 checks ctx only.
func waitCtx(ctx context.Context, clock Clock, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := clock.Timer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C():
		return nil
	}
}

// RetryPolicy is the bounded retry policy (transient-only).
type RetryPolicy struct {
	MaxAttempts   int            // 1..10
	BaseDelay     time.Duration  // backoff base
	MaxDelay      time.Duration  // backoff cap
	Jitter        float64        // full-jitter factor 0..1 (1 = full jitter)
	RetryAfterMax time.Duration  // bounded Retry-After clamp
	randFn        func() float64 // test seam (nil = math/rand)
}

// rand draws the jitter random in [0,1).
func (r RetryPolicy) rand() float64 {
	if r.randFn != nil {
		return r.randFn()
	}
	return rand.Float64()
}

// Delay computes the pre-retry wait after attempt (1-based). With a positive
// retryAfter hint (a 429 Retry-After) the wait is the hint clamped to
// RetryAfterMax; otherwise full-jitter exponential backoff:
// delay = jitter * rand * min(MaxDelay, BaseDelay * 2^(attempt-1)) — always
// within [0, MaxDelay].
func (r RetryPolicy) Delay(attempt int, retryAfter time.Duration) time.Duration {
	if retryAfter > 0 {
		if retryAfter > r.RetryAfterMax {
			return r.RetryAfterMax
		}
		return retryAfter
	}
	exp := r.BaseDelay
	for i := 1; i < attempt && exp <= r.MaxDelay; i++ {
		exp *= 2
		if exp > r.MaxDelay {
			exp = r.MaxDelay
			break
		}
	}
	if exp > r.MaxDelay {
		exp = r.MaxDelay
	}
	if r.Jitter <= 0 {
		return 0
	}
	return time.Duration(float64(exp) * r.Jitter * r.rand())
}

// retryableError reports whether err is transient (guarded retries apply).
// Terminal: search-auth (a rejected credential is never retried), the
// *_canceled classes (the caller gave up), fetch-blocked (the security
// envelope decided), fetch-tls-validation (deterministic), fetch-status
// WITHOUT the 429 mark (404 etc. — a single answer, not instability),
// budget-exhausted. Non-typed errors classify provider-error (transient).
func retryableError(err error) bool {
	var fe *failureError
	if err == nil {
		return false
	}
	if !errors.As(err, &fe) {
		return true // untyped -> provider-error (transient)
	}
	switch fe.Class {
	case FailureFetchTimeout, FailureSearchTimeout, FailureSearchUnavailable, FailureProviderError:
		return true
	case FailureFetchStatus:
		return fe.rateLimited // only 429 among statuses is transient
	}
	return false
}

// rateLimiter is a mutex-guarded token bucket (rate_limit_rps tokens/sec,
// burst capacity = max(1, rps)).
type rateLimiter struct {
	mu       sync.Mutex
	rps      float64
	capacity float64
	tokens   float64
	last     time.Time
	clock    Clock
}

func newRateLimiter(rps float64, clock Clock) *rateLimiter {
	capacity := rps
	if capacity < 1 {
		capacity = 1
	}
	return &rateLimiter{rps: rps, capacity: capacity, tokens: capacity, last: clock.Now(), clock: clock}
}

// Wait blocks until one token is available or ctx is done (returns
// ctx.Err()).
func (rl *rateLimiter) Wait(ctx context.Context) error {
	for {
		rl.mu.Lock()
		now := rl.clock.Now()
		rl.tokens = min(rl.capacity, rl.tokens+now.Sub(rl.last).Seconds()*rl.rps)
		rl.last = now
		if rl.tokens >= 1 {
			rl.tokens--
			rl.mu.Unlock()
			return nil
		}
		need := 1 - rl.tokens
		wait := time.Duration(need / rl.rps * float64(time.Second))
		rl.mu.Unlock()
		if err := waitCtx(ctx, rl.clock, wait); err != nil {
			return ctx.Err()
		}
	}
}

// restore rehydrates the bucket from the durable ledger (refill included).
func (rl *rateLimiter) restore(pe providerStateEntry) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	t, err := time.Parse(time.RFC3339, pe.RateUpdatedAt)
	if err != nil {
		return
	}
	rl.last = t
	rl.tokens = pe.RateTokens
	if rl.tokens < 0 {
		rl.tokens = 0
	}
	if rl.tokens > rl.capacity {
		rl.tokens = rl.capacity
	}
	if now := rl.clock.Now(); now.After(rl.last) {
		rl.tokens = min(rl.capacity, rl.tokens+now.Sub(rl.last).Seconds()*rl.rps)
		rl.last = now
	}
}

// snapshot returns the refilled (tokens, last-refill-time) pair.
func (rl *rateLimiter) snapshot() (float64, time.Time) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	now := rl.clock.Now()
	rl.tokens = min(rl.capacity, rl.tokens+now.Sub(rl.last).Seconds()*rl.rps)
	rl.last = now
	return rl.tokens, rl.last
}

// breakerState is the circuit breaker state.
type breakerState int

const (
	breakerClosed breakerState = iota
	breakerOpen
	breakerHalfOpen
)

// circuitBreaker is the per-provider breaker: closed -> open after
// `threshold` consecutive transient failures -> half-open after `cooldown`
// (admitting at most `halfOpenMax` concurrent probes) -> closed on probe
// success, re-opened on probe failure. Non-transient outcomes (search-auth,
// canceled, 404...) neither trip nor reset the breaker; Abort only releases
// an in-flight half-open probe slot.
type circuitBreaker struct {
	mu          sync.Mutex
	state       breakerState
	consecFails int // consecutive transient failures
	openedAt    time.Time
	probes      int // in-flight half-open probes
	clock       Clock
	threshold   int
	cooldown    time.Duration
	halfOpenMax int
}

func newCircuitBreaker(clock Clock, threshold int, cooldown time.Duration, halfOpenMax int) *circuitBreaker {
	return &circuitBreaker{
		state:       breakerClosed,
		clock:       clock,
		threshold:   threshold,
		cooldown:    cooldown,
		halfOpenMax: halfOpenMax,
	}
}

// Allow reports whether a call may proceed; when denied, reason is a bounded
// diagnostic. A half-open admission increments the in-flight probe count
// (bounded by halfOpenMax).
func (cb *circuitBreaker) Allow() (bool, string) {
	now := cb.clock.Now()
	cb.mu.Lock()
	defer cb.mu.Unlock()
	switch cb.state {
	case breakerClosed:
		return true, ""
	case breakerOpen:
		elapsed := now.Sub(cb.openedAt)
		if elapsed >= cb.cooldown {
			cb.state = breakerHalfOpen
			cb.probes = 1
			return true, ""
		}
		return false, fmt.Sprintf("open: %s until half-open probe", cb.cooldown-elapsed)
	case breakerHalfOpen:
		if cb.probes < cb.halfOpenMax {
			cb.probes++
			return true, ""
		}
		return false, "half-open: probe already in flight"
	}
	return false, "open: circuit breaker in unknown state"
}

// Success closes the breaker (resets consecutive failures and probe slots).
func (cb *circuitBreaker) Success() {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	cb.state = breakerClosed
	cb.consecFails = 0
	cb.probes = 0
}

// Failure records one transient failure: in half-open it re-opens for a
// fresh cooldown; in closed it trips once the threshold of consecutive
// failures is reached.
func (cb *circuitBreaker) Failure() {
	now := cb.clock.Now()
	cb.mu.Lock()
	defer cb.mu.Unlock()
	if cb.state == breakerHalfOpen {
		cb.state = breakerOpen
		cb.openedAt = now
		cb.probes = 0
		return
	}
	cb.consecFails++
	if cb.consecFails >= cb.threshold {
		cb.state = breakerOpen
		cb.openedAt = now
		cb.probes = 0
	}
}

// Abort releases one in-flight half-open probe slot for an outcome that is
// neither success nor a transient failure (terminal class, cancellation).
// In any other state it is a no-op.
func (cb *circuitBreaker) Abort() {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	if cb.state == breakerHalfOpen && cb.probes > 0 {
		cb.probes--
	}
}

// restore rehydrates from the durable ledger (a persisted open state whose
// cooldown already elapsed normalizes to half-open).
func (cb *circuitBreaker) restore(pe providerStateEntry) {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	switch pe.Breaker {
	case "open":
		cb.state = breakerOpen
		cb.consecFails = cb.threshold
		if t, err := time.Parse(time.RFC3339, pe.OpenedAt); err == nil {
			cb.openedAt = t
			if now := cb.clock.Now(); now.Sub(cb.openedAt) >= cb.cooldown {
				cb.state = breakerHalfOpen
				cb.openedAt = time.Time{}
			}
		}
	case "half-open":
		cb.state = breakerHalfOpen
		cb.openedAt = time.Time{}
	default:
		cb.state = breakerClosed
		cb.consecFails = pe.ConsecutiveFails
		if cb.consecFails < 0 {
			cb.consecFails = 0
		}
		if cb.consecFails >= cb.threshold {
			cb.consecFails = cb.threshold - 1 // a tripped breaker persists as open
		}
		cb.openedAt = time.Time{}
	}
	cb.probes = 0 // probes never persist (in-flight only)
}

// snapshot returns (stateName, consecutiveFails, openedAt).
func (cb *circuitBreaker) snapshot() (string, int, time.Time) {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	var s string
	switch cb.state {
	case breakerClosed:
		s = "closed"
	case breakerOpen:
		s = "open"
	case breakerHalfOpen:
		s = "half-open"
	}
	return s, cb.consecFails, cb.openedAt
}

// guardAction names the guarded operation kind (drives the synthesized
// canceled/breaker-fail-fast failure classes).
type guardAction int

const (
	guardActionSearch guardAction = iota
	guardActionFetch
)

// canceledClass is the terminal class synthesized when the guard's own wait
// is interrupted by context cancellation.
func (a guardAction) canceledClass() ResearchFailureClass {
	if a == guardActionFetch {
		return FailureFetchCanceled
	}
	return FailureSearchCanceled
}

// breakClass is the bounded class of a breaker fail-fast (no provider call
// is made): search-unavailable for search backends, provider-error for the
// fetch path.
func (a guardAction) breakClass() ResearchFailureClass {
	if a == guardActionFetch {
		return FailureProviderError
	}
	return FailureSearchUnavailable
}

// guardEntry is the per-provider-key guard state (breaker, rate limiter and
// the concurrency gate — a buffered-channel semaphore).
type guardEntry struct {
	breaker *circuitBreaker
	rate    *rateLimiter  // nil = rate limiting disabled
	sem     chan struct{} // per-provider in-flight cap (concurrency_limit)
}

// ProviderGuard is the reliability guard for one router: RetryPolicy +
// per-provider breaker/rate/gate state + the durable ledger path.
type ProviderGuard struct {
	cfg       resolvedReliability
	policy    RetryPolicy
	clock     Clock
	statePath string // empty = no persistence (in-memory only)
	mu        sync.Mutex
	entries   map[string]*guardEntry
}

// NewProviderGuard builds the guard from the (validated) web_research
// reliability config. statePath is the durable ledger location ("" disables
// persistence). The resolved config carries the documented defaults.
func NewProviderGuard(wr WebResearch, statePath string, clock Clock) *ProviderGuard {
	res := resolveWebResearchReliability(wr)
	g := &ProviderGuard{
		cfg: res,
		policy: RetryPolicy{
			MaxAttempts:   res.MaxAttempts,
			BaseDelay:     res.BaseDelay,
			MaxDelay:      res.MaxDelay,
			Jitter:        1, // full jitter
			RetryAfterMax: res.RetryAfterMax,
		},
		clock:     clock,
		statePath: statePath,
		entries:   map[string]*guardEntry{},
	}
	if statePath != "" {
		g.loadState()
	}
	return g
}

// newEntryLocked builds one per-provider entry (caller holds g.mu).
func (g *ProviderGuard) newEntryLocked() *guardEntry {
	e := &guardEntry{
		breaker: newCircuitBreaker(g.clock, g.cfg.CBThreshold, g.cfg.CBCooldown, g.cfg.CBHalfOpenMax),
		sem:     make(chan struct{}, g.cfg.ConcurrencyLimit),
	}
	if g.cfg.RateLimitRPS > 0 {
		e.rate = newRateLimiter(float64(g.cfg.RateLimitRPS), g.clock)
	}
	return e
}

// entry returns (creating on first use) the per-provider-key entry.
func (g *ProviderGuard) entry(key string) *guardEntry {
	g.mu.Lock()
	defer g.mu.Unlock()
	e, ok := g.entries[key]
	if !ok {
		e = g.newEntryLocked()
		g.entries[key] = e
	}
	return e
}

// loadState rehydrates the guard from the durable ledger (missing/corrupt
// file => fresh zero state, never an error).
func (g *ProviderGuard) loadState() {
	f := loadProviderState(g.statePath)
	g.mu.Lock()
	defer g.mu.Unlock()
	for key, pe := range f.Providers {
		e := g.newEntryLocked()
		e.breaker.restore(pe)
		if e.rate != nil {
			e.rate.restore(pe)
		}
		g.entries[key] = e
	}
}

// persist snapshots the guard state to the durable ledger. Best-effort: a
// failed persist never fails a research call (the in-memory state stays
// authoritative within this invocation).
func (g *ProviderGuard) persist() {
	if g.statePath == "" {
		return
	}
	f := providerStateFile{Version: providerStateVersion, Providers: map[string]providerStateEntry{}}
	g.mu.Lock()
	for key, e := range g.entries {
		var pe providerStateEntry
		st, fails, openedAt := e.breaker.snapshot()
		pe.Breaker = st
		pe.ConsecutiveFails = fails
		if !openedAt.IsZero() {
			pe.OpenedAt = openedAt.UTC().Format(time.RFC3339)
		}
		if e.rate != nil {
			tokens, last := e.rate.snapshot()
			pe.RateTokens = tokens
			pe.RateUpdatedAt = last.UTC().Format(time.RFC3339)
		}
		pe.LastTransition = g.clock.Now().UTC().Format(time.RFC3339)
		f.Providers[key] = pe
	}
	g.mu.Unlock()
	data, err := json.Marshal(f)
	if err != nil {
		return
	}
	_ = atomicBytes(g.statePath, data)
}

// Run wraps ONE provider action (search or fetch) under the full guard:
// concurrency gate -> circuit breaker -> rate limit -> attempt+retry loop.
// The guard governs RETRIES OF A SINGLE PROVIDER ACTION ONLY — cross-
// provider fallback remains the router's authority (webrouting.go), and a
// guarded consultation counts as ONE budget unit regardless of its internal
// retries. A nil guard is a pass-through (disabled).
func (g *ProviderGuard) Run(ctx context.Context, action guardAction, key string, do func(context.Context) error) error {
	if g == nil {
		return do(ctx)
	}
	// Cancellation always wins: an already-canceled context never reaches
	// the gate, the breaker or the provider (deterministic classification).
	if err := ctx.Err(); err != nil {
		return newFailure(action.canceledClass(), "%s canceled before provider %s", action.canceledClass(), key)
	}
	e := g.entry(key)

	// Per-provider concurrency cap (bounds all in-flight calls, half-open
	// probes included).
	select {
	case e.sem <- struct{}{}:
		defer func() { <-e.sem }()
	case <-ctx.Done():
		return newFailure(action.canceledClass(), "%s canceled while waiting for provider %s concurrency slot", action.canceledClass(), key)
	}

	var lastErr error
	for attempt := 1; attempt <= g.policy.MaxAttempts; attempt++ {
		// Circuit breaker: open (cooldown pending) or half-open with a
		// probe already in flight => fail fast, NO provider call.
		allowed, reason := e.breaker.Allow()
		if !allowed {
			g.persist()
			return newFailure(action.breakClass(), "provider %s circuit breaker: %s", key, reason)
		}
		// Per-provider rate limit (token bucket).
		if e.rate != nil {
			if err := e.rate.Wait(ctx); err != nil {
				e.breaker.Abort()
				g.persist()
				return newFailure(action.canceledClass(), "%s canceled while waiting for provider %s rate limit", action.canceledClass(), key)
			}
		}
		lastErr = do(ctx)
		if lastErr == nil {
			e.breaker.Success()
			g.persist()
			return nil
		}
		// Terminal outcomes (search-auth, *_canceled, 404, TLS, blocked)
		// are returned as-is and never retried; transient outcomes retry
		// within the attempt budget. Only transient failures trip the
		// breaker; terminal outcomes merely release a half-open probe slot.
		if !retryableError(lastErr) || attempt >= g.policy.MaxAttempts {
			if retryableError(lastErr) {
				e.breaker.Failure()
			} else {
				e.breaker.Abort()
			}
			g.persist()
			return lastErr
		}
		e.breaker.Failure()
		// Bounded pre-retry wait: Retry-After (429) or backoff+jitter;
		// cancellation always wins.
		d := g.policy.Delay(attempt, retryAfterOf(lastErr))
		if err := waitCtx(ctx, g.clock, d); err != nil {
			e.breaker.Abort()
			g.persist()
			return newFailure(action.canceledClass(), "%s canceled during backoff before retry %d of provider %s", action.canceledClass(), attempt+1, key)
		}
	}
	// Unreachable: the loop returns on every path (defensive).
	return lastErr
}

// providerStateVersion is the durable ledger schema version (only 1 is
// supported; any other version loads as fresh state).
const providerStateVersion = 1

// providerStateFile is the durable, content-free reliability state ledger
// (issue #60): per-provider breaker/rate state + RFC3339 timestamps ONLY.
// Never URLs, queries or credentials.
type providerStateFile struct {
	Version   int                           `json:"version"`
	Providers map[string]providerStateEntry `json:"providers"`
}

// providerStateEntry is one provider's persisted state.
type providerStateEntry struct {
	Breaker          string  `json:"breaker"` // closed | open | half-open
	ConsecutiveFails int     `json:"consecutive_fails,omitempty"`
	OpenedAt         string  `json:"opened_at,omitempty"` // RFC3339 UTC (open)
	RateTokens       float64 `json:"rate_tokens,omitempty"`
	RateUpdatedAt    string  `json:"rate_updated_at,omitempty"` // RFC3339 UTC
	LastTransition   string  `json:"last_transition,omitempty"` // RFC3339 UTC
}

// loadProviderState reads the durable ledger; a missing, corrupt or
// version-mismatched file yields fresh zero state (fail-safe).
func loadProviderState(path string) providerStateFile {
	fresh := providerStateFile{Version: providerStateVersion, Providers: map[string]providerStateEntry{}}
	data, err := os.ReadFile(path)
	if err != nil {
		return fresh
	}
	var parsed providerStateFile
	if err := json.Unmarshal(data, &parsed); err != nil || parsed.Version != providerStateVersion || parsed.Providers == nil {
		return fresh
	}
	fresh.Providers = parsed.Providers
	return fresh
}

// parseRetryAfterMax is the parse-time cap for Retry-After values; the
// guard additionally clamps to retry_after_max_seconds.
const parseRetryAfterMax = time.Hour

// parseRetryAfter parses an HTTP Retry-After header value (delta-seconds or
// HTTP-date) into a positive duration. 0 = absent / unparseable /
// non-positive (the guard falls back to backoff). now is the reference for
// HTTP-date values.
func parseRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if secs, err := strconv.Atoi(value); err == nil {
		if secs <= 0 {
			return 0
		}
		d := time.Duration(secs) * time.Second
		if d > parseRetryAfterMax {
			return parseRetryAfterMax
		}
		return d
	}
	// RFC 3339 dates are not covered by http.ParseTime but are accepted by
	// many servers; try them explicitly, then the standard HTTP-date forms.
	if t, err := time.Parse(time.RFC3339, value); err == nil {
		d := t.Sub(now)
		if d <= 0 {
			return 0
		}
		if d > parseRetryAfterMax {
			return parseRetryAfterMax
		}
		return d
	}
	if t, err := http.ParseTime(value); err == nil {
		d := t.Sub(now)
		if d <= 0 {
			return 0
		}
		if d > parseRetryAfterMax {
			return parseRetryAfterMax
		}
		return d
	}
	return 0
}
