package autopilot

// Circuit breaker tests (issue #111): deterministic fake-clock driven state
// transitions for Mac shutdown/startup, temporary model loading, network
// partition, auth surfacing, cancellation and jitter bounds — all offline.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// breakerClock is the deterministic time source driving the state machine.
type breakerClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *breakerClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *breakerClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func breakerTestBreakers() (*CircuitBreakers, *breakerClock) {
	clock := &breakerClock{t: time.Date(2026, 12, 9, 22, 0, 0, 0, time.UTC)}
	return NewCircuitBreakers(clock.now), clock
}

func TestBreakerClassification(t *testing.T) {
	cases := []struct {
		status int
		err    error
		body   string
		want   ProbeFailureClass
	}{
		{200, nil, "ok", ClassOK},
		{0, context.Canceled, "", ClassCanceled},
		{0, context.DeadlineExceeded, "", ClassDeadline},
		{401, errors.New("x"), "", ClassAuth},
		{403, errors.New("x"), "", ClassAuth},
		{429, errors.New("x"), "", ClassRateLimit},
		{503, errors.New("x"), "model is loading", ClassModelLoading},
		{503, errors.New("x"), "server is busy, try again", ClassSaturated},
		{503, errors.New("x"), "capacity exceeded", ClassSaturated},
		{503, errors.New("x"), "unauthorized upstream", ClassAuth},
		{503, errors.New("x"), "internal error", ClassServer5xx},
		{404, errors.New("x"), "no such model", ClassInvalidConfig},
		{0, errors.New("dial tcp: connection refused"), "", ClassHostUnavailable},
		{0, errors.New("dial tcp: no route to host"), "", ClassHostUnavailable},
	}
	for _, c := range cases {
		if got := ClassifyProbeFailure(c.status, c.err, c.body); got != c.want {
			t.Errorf("ClassifyProbeFailure(%d, %v, %q) = %q, want %q", c.status, c.err, c.body, got, c.want)
		}
	}
}

// AC-1: Mac shutdown — repeated unreachable failures trip the breaker.
func TestBreakerShutdownOpensAfterThreshold(t *testing.T) {
	b, clock := breakerTestBreakers()
	b.SetPolicy("mac:8000", BreakerPolicy{MaxFailures: 3, Cooldown: 60 * time.Second})
	for i := 0; i < 2; i++ {
		if allowed, _, _ := b.Allow("mac:8000"); !allowed {
			t.Fatal("closed circuit must admit probes")
		}
		b.RecordFailure("mac:8000", ClassHostUnavailable, nil)
		clock.advance(5 * time.Second)
	}
	// Third trip opens the circuit.
	b.RecordFailure("mac:8000", ClassHostUnavailable, nil)
	allowed, state, reason := b.Allow("mac:8000")
	if allowed || state != BreakerOpen {
		t.Fatalf("breaker must be open: allowed=%v state=%v", allowed, state)
	}
	if !strings.Contains(reason, "host-unavailable") || !strings.Contains(reason, "3 consecutive") {
		t.Errorf("reason must name class+count: %q", reason)
	}
	// Bounded frequency: further probes are denied WITHOUT probing until the
	// cooldown elapses.
	for i := 0; i < 10; i++ {
		clock.advance(1 * time.Second)
		if allowed, _, _ := b.Allow("mac:8000"); allowed {
			t.Fatal("open circuit must deny probes within the cooldown")
		}
	}
}

// AC-1: Mac startup — after cooldown the breaker half-opens; ONE probe
// recovers it; a failed probe re-opens with a fresh cooldown.
func TestBreakerStartupRecoveryHalfOpen(t *testing.T) {
	b, clock := breakerTestBreakers()
	b.SetPolicy("mac:8000", BreakerPolicy{MaxFailures: 2, Cooldown: 60 * time.Second})
	b.RecordFailure("mac:8000", ClassHostUnavailable, nil)
	b.RecordFailure("mac:8000", ClassHostUnavailable, nil)
	clock.advance(30 * time.Second)
	// Cooldown (60s ±10% jitter) has not elapsed yet.
	if allowed, _, _ := b.Allow("mac:8000"); allowed {
		t.Fatal("probe must stay denied before the jittered cooldown")
	}
	clock.advance(40 * time.Second) // 70s >= 60s+10% max jitter (66s)
	allowed, state, _ := b.Allow("mac:8000")
	if !allowed || state != BreakerHalfOpen {
		t.Fatalf("cooldown elapsed must half-open: allowed=%v state=%v", allowed, state)
	}
	// Single flight: a second concurrent probe is denied (no thundering herd).
	if allowed, _, _ := b.Allow("mac:8000"); allowed {
		t.Fatal("half-open must admit exactly ONE in-flight probe")
	}
	// Probe FAILED: re-open, and the probe slot is released for later.
	b.RecordFailure("mac:8000", ClassHostUnavailable, nil)
	if allowed, _, _ := b.Allow("mac:8000"); allowed {
		t.Fatal("failed half-open probe must re-open the circuit")
	}
	// Wait out the cooldown again, then a SUCCESSFUL probe closes it.
	clock.advance(90 * time.Second)
	if allowed, state, _ := b.Allow("mac:8000"); !allowed || state != BreakerHalfOpen {
		t.Fatalf("expected half-open again, got allowed=%v state=%v", allowed, state)
	}
	b.RecordSuccess("mac:8000")
	allowed, state, _ = b.Allow("mac:8000")
	if !allowed || state != BreakerClosed {
		t.Fatalf("successful probe must close: allowed=%v state=%v", allowed, state)
	}
}

// AC-1/AC-2: temporary model loading NEVER trips the breaker — the local
// backend stays the preferred route; no cloud, no circuit.
func TestBreakerModelLoadingDoesNotTrip(t *testing.T) {
	b, _ := breakerTestBreakers()
	b.SetPolicy("mac:8000", BreakerPolicy{MaxFailures: 2, Cooldown: time.Minute})
	for i := 0; i < 10; i++ {
		b.RecordFailure("mac:8000", ClassModelLoading, nil)
		b.RecordFailure("mac:8000", ClassSaturated, nil)
		b.RecordFailure("mac:8000", ClassRateLimit, nil)
		allowed, state, _ := b.Allow("mac:8000")
		if !allowed || state != BreakerClosed {
			t.Fatalf("transient load must keep the circuit closed: allowed=%v state=%v", allowed, state)
		}
	}
}

// AC-3: user cancellation is never a health signal and never triggers
// fallback machinery.
func TestBreakerCancellationNeverTrips(t *testing.T) {
	b, _ := breakerTestBreakers()
	for i := 0; i < 10; i++ {
		b.RecordFailure("mac:8000", ClassCanceled, context.Canceled)
	}
	allowed, state, _ := b.Allow("mac:8000")
	if !allowed || state != BreakerClosed {
		t.Fatalf("cancellation must never open the circuit: %v %v", allowed, state)
	}
}

// AC-2: auth failures surface immediately (open with a sticky reason) —
// they never silently turn into paid requests.
func TestBreakerAuthOpensImmediately(t *testing.T) {
	b, _ := breakerTestBreakers()
	b.RecordFailure("mac:8000", ClassAuth, nil) // ONE auth failure is enough
	allowed, state, reason := b.Allow("mac:8000")
	if allowed || state != BreakerOpen {
		t.Fatalf("auth failure must open the circuit: %v %v", allowed, state)
	}
	if !strings.Contains(reason, "auth") {
		t.Errorf("reason must surface the auth class: %q", reason)
	}
	if strings.Contains(reason, "sk-") {
		t.Error("reason must never contain credential material")
	}
}

func TestBreakerJitterIsBoundedAndDeterministic(t *testing.T) {
	cooldown := 60 * time.Second
	// Same key -> same jitter across calls (deterministic, no rand source).
	for i := 0; i < 5; i++ {
		if jitterFor("mac:8000", cooldown) != jitterFor("mac:8000", cooldown) {
			t.Fatal("jitter must be deterministic per key")
		}
	}
	for _, key := range []string{"mac:8000", "other:9000", "x", "studio.local:8000"} {
		j := jitterFor(key, cooldown)
		if j < -6*time.Second || j > 6*time.Second {
			t.Fatalf("jitter for %q out of ±10%% bounds: %v", key, j)
		}
	}
}

func TestBreakerSharedAcrossWorkers(t *testing.T) {
	// One registry, concurrent workers: a tripping endpoint is denied for
	// ALL of them (shared health knowledge, issue #111/#20).
	b, _ := breakerTestBreakers()
	b.SetPolicy("mac:8000", BreakerPolicy{MaxFailures: 1, Cooldown: time.Minute})
	var wg sync.WaitGroup
	var denied int
	var mu sync.Mutex
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			allowed, _, _ := b.Allow("mac:8000")
			mu.Lock()
			if !allowed {
				denied++
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	b.RecordFailure("mac:8000", ClassHostUnavailable, nil)
	wg.Add(8)
	for i := 0; i < 8; i++ {
		go func() {
			defer wg.Done()
			allowed, _, _ := b.Allow("mac:8000")
			mu.Lock()
			if !allowed {
				denied++
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	if denied == 0 {
		t.Fatal("a tripped endpoint must be denied for every worker sharing the registry")
	}
}

func TestSaturationFailoverPolicy(t *testing.T) {
	now := time.Now()
	since := now.Add(-10 * time.Minute)
	// Default: NEVER fail over for a busy backend.
	if SaturationFailoverDecides(since, 0, now) {
		t.Fatal("default policy must never fail over on saturation")
	}
	// Explicit policy: only after the configured duration.
	if SaturationFailoverDecides(now.Add(-30*time.Second), 120, now) {
		t.Fatal("saturation shorter than the policy must stay local")
	}
	if !SaturationFailoverDecides(since, 120, now) {
		t.Fatal("prolonged saturation must honor the explicit policy")
	}
	if SaturationFailoverDecides(time.Time{}, 120, now) {
		t.Fatal("unknown saturation start must stay local (fail closed)")
	}
}

// The pre-flight records session outcomes: a network-partitioned remote
// trips after the threshold; the denial surfaces without probing.
func TestRecordSessionHealthNetworkPartition(t *testing.T) {
	clock := &breakerClock{t: time.Now()}
	b := NewCircuitBreakers(clock.now)
	b.SetPolicy("mac:8000", BreakerPolicy{MaxFailures: 2, Cooldown: time.Minute})
	a := &App{breakers: b}
	profile := ModelProfile{Provider: "omlx-remote", BaseURL: "http://mac:8000/v1"}
	err := fmt.Errorf("stage failed: dial tcp 10.0.0.5:8000: connect: connection refused")
	for i := 0; i < 2; i++ {
		a.recordSessionHealth(profile, err, context.Background())
	}
	allowed, state, _ := b.Allow("mac:8000")
	if allowed || state != BreakerOpen {
		t.Fatalf("network partition must trip the shared breaker: %v %v", allowed, state)
	}
	// Cancellation is not counted.
	b2 := NewCircuitBreakers(nil)
	a2 := &App{breakers: b2}
	a2.recordSessionHealth(profile, context.Canceled, context.Background())
	if snap := b2.Snapshot(); len(snap) != 0 {
		t.Fatalf("cancellation must leave no circuit: %v", snap)
	}
}
