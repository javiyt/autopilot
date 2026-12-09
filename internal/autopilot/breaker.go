package autopilot

// Inference health circuit breakers (issue #111, extending #6 remote
// pre-flight and #20 backend capacity).
//
// The Raspberry Pi supervisor probes remote inference endpoints (the Mac
// Studio primarily) and must KNOW when a host is genuinely unavailable
// instead of burning sessions against a dead endpoint — and must recover
// automatically when it returns. The breaker registry is a small, bounded,
// deterministic state machine:
//
//	closed ──(consecutive failures >= MaxFailures)──> open
//	open ──(cooldown elapses, deterministic jitter)──> half-open
//	half-open ──(exactly ONE bounded probe)──> closed (success)
//	                                        └──> open (failure, cooldown again)
//
// Design constraints (from the ticket):
//   - probes are cheap and NON-PAID: the existing GET /models pre-flight —
//     never a generation request;
//   - bounded: probe frequency is capped by the cooldown, half-open admits
//     a single in-flight probe (no thundering herd when the Mac boots),
//     and cooldown carries a deterministic per-key jitter (±10%, derived
//     from the key hash — reproducible under a fake clock, never random
//     noise that flaps state);
//   - classification distinguishes unavailable host, model loading,
//     saturation, auth, invalid config, rate limit, cancellation and
//     context/deadline errors; TRANSIENT classes (model loading,
//     saturation, rate limit, cancellation) never trip the breaker —
//     a temporarily busy backend stays the preferred route by default;
//   - auth/invalid-config failures open the circuit with a sticky reason
//     so the operator sees a surfaced error instead of the failure
//     silently turning into paid requests;
//   - shared state: the registry lives on the App and is shared by every
//     project worker in the process.

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"net"
	"strings"
	"sync"
	"time"
)

// ProbeFailureClass is the classified outcome of one health signal.
type ProbeFailureClass string

const (
	ClassOK              ProbeFailureClass = ""
	ClassHostUnavailable ProbeFailureClass = "host-unavailable"
	ClassModelLoading    ProbeFailureClass = "model-loading"
	ClassSaturated       ProbeFailureClass = "saturated"
	ClassAuth            ProbeFailureClass = "auth"
	ClassInvalidConfig   ProbeFailureClass = "invalid-config"
	ClassRateLimit       ProbeFailureClass = "rate-limit"
	ClassCanceled        ProbeFailureClass = "canceled"
	ClassDeadline        ProbeFailureClass = "deadline"
	ClassServer5xx       ProbeFailureClass = "server-error"
)

// ClassifyProbeFailure maps one probe/session failure signal onto the
// documented classes. HTTP status + error + body hints are all consulted;
// unknown failures are the conservative server-error class (counts toward
// opening — a misdiagnosed dead host must stop the bleeding).
func ClassifyProbeFailure(status int, err error, body string) ProbeFailureClass {
	switch {
	case err == nil && status >= 200 && status < 300:
		return ClassOK
	case err != nil && errors.Is(err, context.Canceled):
		return ClassCanceled
	case errors.Is(err, context.DeadlineExceeded):
		return ClassDeadline
	}
	b := strings.ToLower(body)
	switch status {
	case 401, 403:
		return ClassAuth
	case 429:
		return ClassRateLimit
	case 404:
		if strings.Contains(b, "loading") {
			return ClassModelLoading
		}
		return ClassInvalidConfig // catalog miss / wrong path: config, not health
	}
	if status >= 500 {
		switch {
		case strings.Contains(b, "loading"), strings.Contains(b, "model is not loaded"), strings.Contains(b, "preload"):
			return ClassModelLoading
		case strings.Contains(b, "saturat"), strings.Contains(b, "busy"), strings.Contains(b, "capacity"), strings.Contains(b, "queue"), strings.Contains(b, "overloaded"):
			return ClassSaturated
		case strings.Contains(b, "auth"), strings.Contains(b, "api key"), strings.Contains(b, "unauthorized"):
			return ClassAuth
		}
		return ClassServer5xx
	}
	// Transport-level errors.
	if err != nil {
		var dnsErr *net.DNSError
		var opErr *net.OpError
		if errors.As(err, &dnsErr) || errors.As(err, &opErr) {
			return ClassHostUnavailable
		}
		if errors.Is(err, ErrConnectionRefused) || strings.Contains(strings.ToLower(err.Error()), "connection refused") ||
			strings.Contains(strings.ToLower(err.Error()), "no route to host") || strings.Contains(strings.ToLower(err.Error()), "eof") {
			return ClassHostUnavailable
		}
	}
	return ClassServer5xx
}

// ErrConnectionRefused mirrors syscall.ECONNREFUSED without a syscall
// import (keeps the classifier portable).
var ErrConnectionRefused = errors.New("connection refused")

// TripClasses are the failure classes that count toward opening the
// circuit. Transient backend states (model loading, saturation), rate
// limits and cancellations NEVER trip: the local Mac Studio stays the
// preferred route through temporary load, and a user cancellation is
// never a health signal (AC-3).
func tripsBreaker(c ProbeFailureClass) bool {
	switch c {
	case ClassHostUnavailable, ClassAuth, ClassInvalidConfig, ClassServer5xx, ClassDeadline:
		return true
	}
	return false
}

// BreakerState is the breaker's current state for one endpoint.
type BreakerState string

const (
	BreakerClosed   BreakerState = "closed"
	BreakerOpen     BreakerState = "open"
	BreakerHalfOpen BreakerState = "half-open"
)

// BreakerPolicy bounds one endpoint's health accounting. Zero values fall
// back to the documented defaults (aligned with the catalog's provider
// health policy defaults).
type BreakerPolicy struct {
	MaxFailures int           // consecutive trips before opening (default 3)
	Cooldown    time.Duration // open duration before a half-open probe (default 60s)
}

func (p BreakerPolicy) normalized() BreakerPolicy {
	if p.MaxFailures <= 0 {
		p.MaxFailures = 3
	}
	if p.Cooldown <= 0 {
		p.Cooldown = 60 * time.Second
	}
	return p
}

type circuit struct {
	state       BreakerState
	consecutive int
	openedAt    time.Time
	cooldown    time.Duration
	lastClass   ProbeFailureClass
	probing     bool // one in-flight half-open probe at a time
}

// CircuitBreakers is the shared registry. Safe for concurrent workers; all
// time reads go through the injectable clock (deterministic fake-clock
// tests drive the full state machine offline).
type CircuitBreakers struct {
	mu       sync.Mutex
	circuits map[string]*circuit
	policies map[string]BreakerPolicy
	now      func() time.Time
}

// NewCircuitBreakers builds a registry; now may be nil (time.Now).
func NewCircuitBreakers(now func() time.Time) *CircuitBreakers {
	if now == nil {
		now = time.Now
	}
	return &CircuitBreakers{circuits: map[string]*circuit{}, policies: map[string]BreakerPolicy{}, now: now}
}

// SetPolicy overrides the policy for one endpoint key (catalog-driven).
func (b *CircuitBreakers) SetPolicy(key string, p BreakerPolicy) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.policies[key] = p.normalized()
}

func (b *CircuitBreakers) policy(key string) BreakerPolicy {
	b.mu.Lock()
	defer b.mu.Unlock()
	if p, ok := b.policies[key]; ok {
		return p
	}
	return BreakerPolicy{}.normalized()
}

// jitterFor derives a deterministic ±10% cooldown adjustment from the key
// hash: thundering-herd protection that is fully reproducible under a fake
// clock (no rand source in the state machine).
func jitterFor(key string, cooldown time.Duration) time.Duration {
	h := fnv.New32a()
	h.Write([]byte(key))
	// Map the hash onto [-10%, +10%].
	frac := (float64(h.Sum32()%2001) - 1000.0) / 10000.0
	return time.Duration(frac * float64(cooldown))
}

// Allow reports whether a probe/session may proceed for the endpoint key.
// Open circuits deny WITHOUT probing (bounded frequency); an open circuit
// whose (jittered) cooldown elapsed transitions to half-open and admits
// exactly one in-flight probe. The reason is operator-facing and never
// contains credentials.
func (b *CircuitBreakers) Allow(key string) (allowed bool, state BreakerState, reason string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	p := b.policies[key]
	if p.MaxFailures == 0 {
		p = BreakerPolicy{}.normalized()
	}
	c, ok := b.circuits[key]
	if !ok {
		b.circuits[key] = &circuit{state: BreakerClosed}
		return true, BreakerClosed, ""
	}
	switch c.state {
	case BreakerClosed:
		return true, BreakerClosed, ""
	case BreakerHalfOpen:
		if c.probing {
			return false, BreakerHalfOpen, fmt.Sprintf("endpoint %s is half-open: a recovery probe is already in flight", key)
		}
		c.probing = true
		return true, BreakerHalfOpen, "endpoint " + key + " half-open recovery probe admitted"
	default: // open
		if b.now().Sub(c.openedAt) >= c.cooldown {
			c.state = BreakerHalfOpen
			c.probing = true
			return true, BreakerHalfOpen, fmt.Sprintf("endpoint %s cooldown elapsed: one half-open recovery probe admitted", key)
		}
		return false, BreakerOpen, fmt.Sprintf("endpoint %s circuit open (%s, %d consecutive failures): retries suppressed until %s", key, c.lastClass, c.consecutive, c.openedAt.Add(c.cooldown).Format(time.RFC3339))
	}
}

// RecordSuccess closes the circuit (a half-open probe success is the
// documented recovery signal).
func (b *CircuitBreakers) RecordSuccess(key string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	c, ok := b.circuits[key]
	if !ok {
		return
	}
	c.state = BreakerClosed
	c.consecutive = 0
	c.probing = false
	c.lastClass = ""
}

// RecordFailure feeds one classified failure signal. Transient classes
// (model loading, saturation, rate limit) and cancellations never count —
// they reset nothing and trip nothing. Auth/invalid-config open the circuit
// IMMEDIATELY with a sticky reason (surfaced, never silently paid).
func (b *CircuitBreakers) RecordFailure(key string, class ProbeFailureClass, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !tripsBreaker(class) {
		return // transient/cancellation: the breaker stays untouched
	}
	p := b.policies[key]
	if p.MaxFailures == 0 {
		p = BreakerPolicy{}.normalized()
	}
	c, ok := b.circuits[key]
	if !ok {
		c = &circuit{state: BreakerClosed, cooldown: p.Cooldown}
		b.circuits[key] = c
	}
	c.lastClass = class
	c.consecutive++
	switch {
	case c.state == BreakerHalfOpen:
		// A failed recovery probe re-opens with a FRESH cooldown.
		c.state = BreakerOpen
		c.openedAt = b.now()
		c.cooldown = p.Cooldown + jitterFor(key, p.Cooldown)
		c.probing = false
	case c.consecutive >= p.MaxFailures || class == ClassAuth || class == ClassInvalidConfig:
		if c.state == BreakerClosed {
			c.state = BreakerOpen
			c.openedAt = b.now()
			c.cooldown = p.Cooldown + jitterFor(key, p.Cooldown)
		}
	}
}

// Snapshot exposes the registry state for doctor/status output.
func (b *CircuitBreakers) Snapshot() map[string]BreakerState {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := map[string]BreakerState{}
	for k, c := range b.circuits {
		out[k] = c.state
	}
	return out
}

// SaturationFailoverDecides reports whether a CONTINUOUSLY saturated
// backend may fail over to cloud. Default (policy 0) is NEVER: a transient
// busy local backend keeps the work local. The explicit policy
// (provider health saturation_failover_seconds, issue #111) allows cloud
// only once saturation has persisted that long.
func SaturationFailoverDecides(saturatedSince time.Time, policySeconds int, now time.Time) bool {
	if policySeconds <= 0 || saturatedSince.IsZero() {
		return false
	}
	return now.Sub(saturatedSince) >= time.Duration(policySeconds)*time.Second
}

// BreakerDetail is the report view of one circuit (issue #114).
type BreakerDetail struct {
	Key         string
	State       BreakerState
	LastClass   ProbeFailureClass
	Consecutive int
}

// SnapshotDetail reports every tracked circuit with its health evidence.
func (b *CircuitBreakers) SnapshotDetail() []BreakerDetail {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]BreakerDetail, 0, len(b.circuits))
	for k, c := range b.circuits {
		out = append(out, BreakerDetail{Key: k, State: c.state, LastClass: c.lastClass, Consecutive: c.consecutive})
	}
	return out
}
