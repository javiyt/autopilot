package autopilot

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// Backend resource pool (issue #20).
//
// The Supervisor owns ONE pool shared by every project runner. Every Pi
// session a runner launches acquires a cancellable lease on the backend
// endpoint (identified by its PiProviderKey) before the child process starts;
// the lease is released when the session ends (completion, failure, timeout,
// or interruption). Deterministic work (local check processes) is bounded
// separately by LocalJob so a saturated inference backend never stalls Go/Git/
// GitHub/local verification steps (AC-3).
//
// Feature-off by construction: every capacity defaults to 0 = unenforced. A
// pool built from a config with none of the new keys set grants every lease
// immediately (legacy no-op), and a nil *BackendPool (a standalone legacy App)
// is a complete no-op at every call site. The pool is in-memory only: a
// supervisor crash destroys all leases and queues, which is the crash-cleanup
// story — child Pi processes are already killed via CommandContext, so a dead
// supervisor holds nothing durable.
//
// Scheduling is FIFO per backend, tie-broken by project priority (higher
// first) then config-order project id (the enqueue order). Because each runner
// issues at most ONE outstanding request at a time (its work loop runs one
// stage at a time), FIFO plus guaranteed release implies no starvation by
// construction. The only unbounded case is a leaked lease (a missed defer or a
// wedged child); the lease TTL documents the bound a live reaper would use.

// WaiterInfo is one queue position as reported by Status (AC-6): position,
// owner (project id), how long it has waited, and the reason. It carries no
// credential or endpoint host — only the provider key and an owner id.
type WaiterInfo struct {
	Position int
	Owner    string
	Waited   time.Duration
	Reason   string
}

// BackendStatus is the per-backend view Status() reports (AC-6): the provider
// key, its capacity (0 = unlimited), the sessions currently held, and the
// waiters queued for it with their position and wait reason. Host/key values
// never appear here — only the provider key and counts.
type BackendStatus struct {
	Backend string
	Max     int
	Held    int
	Waiters []WaiterInfo
}

// Lease is a held slot on one backend. It is returned by Acquire and released
// by Release. The release field is pool-private: callers must not release a
// lease twice — Release is idempotent and safe to call from a defer.
type Lease struct {
	Backend    string
	Owner      string
	AcquiredAt time.Time
	release    func()
}

// queueEntry is one outstanding Acquire waiting for a slot. It carries the
// owner's identity, the human-facing role (wait reason), the priority tie-break,
// and a channel closed when the entry is served (so the blocked Acquire
// proceeds). A served entry is removed from the queue and its grant is counted
// in the held counters; the waiter then adopts a symmetric release (idempotent).
type queueEntry struct {
	backend  string
	owner    string
	role     string
	priority int
	since    time.Time
	ch       chan struct{}
}

// poolSpec is the declarative input to NewBackendPool: the per-backend
// capacities (provider key -> max_concurrent_sessions), the per-project caps
// (project id -> max_inference_sessions), the global cap across all backends
// (workers.max_inference), and the local-jobs cap (workers.max_local_jobs).
// Every field defaulting to 0/absent is unenforced (legacy no-op).
type poolSpec struct {
	backendMax map[string]int // provider key -> capacity; absent/0 = unlimited
	projectMax map[string]int // project id -> session cap; absent = unlimited
	globalMax  int            // across ALL backends; 0 = unlimited
	localJobs  int            // max local check processes; 0 = unlimited
}

// BackendPool bounds concurrent Pi sessions per inference backend endpoint and
// concurrent local (deterministic) jobs across the whole registry. It is owned
// by the Supervisor and shared by every runner; every method is safe for
// concurrent use.
type BackendPool struct {
	mu sync.Mutex

	// max: provider key -> capacity. A key absent from max, or present with
	// value 0, means unlimited on that backend (legacy no-op).
	max map[string]int
	// held: provider key -> live session count.
	held map[string]int
	// queue: provider key -> outstanding Acquire requests in service order
	// (FIFO, priority-tie-broken at enqueue). A nil/empty slice means no waiters.
	queue map[string][]queueEntry

	// globalMax/globalHeld bound the total sessions across ALL backends
	// (workers.max_inference; 0 = unlimited). They compose with the per-backend
	// caps: a lease is granted only when BOTH the specific backend and the
	// global cap have room.
	globalMax  int
	globalHeld int

	// projMax: project id -> session cap (0/absent = unlimited). projectHeld:
	// project id -> live session count. A runner can only be blocked here by
	// its own other sessions, so it never deadlocks against another project.
	projMax     map[string]int
	projectHeld map[string]int

	// localSem bounds deterministic local jobs (max_local_jobs); nil = unlimited
	// (legacy no-op). A buffered channel of size N is a counting semaphore of N
	// slots.
	localSem chan struct{}

	// clock is injectable (outage.go convention) so waits and Status can be
	// table-tested deterministically.
	clock func() time.Time
}

// NewBackendPool builds a pool from a spec. A spec with no backend caps, no
// global cap, and no local-jobs cap yields a fully permissive pool (every
// Acquire/LocalJob immediate) — the legacy no-op. The clock defaults to
// time.Now.
func NewBackendPool(spec poolSpec) *BackendPool {
	p := &BackendPool{
		max:         map[string]int{},
		held:        map[string]int{},
		queue:       map[string][]queueEntry{},
		globalMax:   spec.globalMax,
		projMax:     map[string]int{},
		projectHeld: map[string]int{},
		clock:       time.Now,
	}
	for k, v := range spec.backendMax {
		if v > 0 {
			p.max[k] = v
		}
	}
	for k, v := range spec.projectMax {
		if v > 0 {
			p.projMax[k] = v
		}
	}
	if spec.localJobs > 0 {
		p.localSem = make(chan struct{}, spec.localJobs)
	}
	return p
}

// now returns the pool's current time (injected clock for tests).
func (p *BackendPool) now() time.Time {
	if p.clock == nil {
		return time.Now()
	}
	return p.clock()
}

// grantable reports whether a lease for (backend, owner) could be granted right
// now, WITHOUT mutating any state: the specific backend has room, the global
// cap has room, and the owner's per-project cap has room. This is the pure
// feasibility check the acquisition loop polls; the actual slot mutation
// happens in grantLocked under the lock. A cap of 0 (or an absent key) is
// unlimited and never blocks.
func (p *BackendPool) grantable(backend, owner string) bool {
	if cap := p.max[backend]; cap > 0 && p.held[backend] >= cap {
		return false
	}
	if p.globalMax > 0 && p.globalHeld >= p.globalMax {
		return false
	}
	if cap := p.projMax[owner]; cap > 0 && p.projectHeld[owner] >= cap {
		return false
	}
	return true
}

// grantLocked increments the held counters for one granted lease. The caller
// must hold p.mu and have already confirmed grantable. It returns a release
// func that reverses exactly this grant and then drains the queues (a freed
// slot may serve a waiter). The release is idempotent.
func (p *BackendPool) grantLocked(backend, owner string) func() {
	p.held[backend]++
	p.globalHeld++
	p.projectHeld[owner]++
	var once sync.Once
	return func() {
		once.Do(func() {
			p.mu.Lock()
			defer p.mu.Unlock()
			p.releaseLocked(backend, owner)
		})
	}
}

// releaseLocked, holding p.mu, reverses one grant for (backend, owner) and then
// drains the queues (a freed slot may serve a waiter). Counts are clamped at
// zero so a double-release can never drive them negative.
func (p *BackendPool) releaseLocked(backend, owner string) {
	if p.held[backend] > 0 {
		p.held[backend]--
	}
	if p.globalHeld > 0 {
		p.globalHeld--
	}
	if p.projectHeld[owner] > 0 {
		p.projectHeld[owner]--
	}
	p.drainLocked()
}

// drainLocked, holding p.mu, serves every queue in a stable (sorted) order,
// granting each entry that is now grantable and waking its waiter. A single
// release frees one unit, but a global-cap release can unblock a waiter on a
// different backend, so we scan every queue. Queues are short (bounded by
// max_parallel runners, one outstanding request each), so this is cheap.
func (p *BackendPool) drainLocked() {
	var keys []string
	for k := range p.queue {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		p.drainQueueLocked(k)
	}
}

// drainQueueLocked, holding p.mu, serves grantable entries from one backend
// queue in order, re-checking feasibility at grant time (the held counters may
// have changed since enqueue). Served entries are dropped; the rest are kept in
// order.
func (p *BackendPool) drainQueueLocked(backend string) {
	q := p.queue[backend]
	if len(q) == 0 {
		return
	}
	remaining := make([]queueEntry, 0, len(q))
	for _, e := range q {
		if p.grantable(e.backend, e.owner) {
			p.grantLocked(e.backend, e.owner)
			close(e.ch) // wake the waiter; the grant is already counted
			continue
		}
		remaining = append(remaining, e)
	}
	if len(remaining) == 0 {
		delete(p.queue, backend)
	} else {
		p.queue[backend] = remaining
	}
}

// Acquire blocks until a session slot on the named backend is available for the
// named owner (project id) and role, or ctx is done. It is the ONLY entry point
// a Pi session takes. A nil receiver is a no-op (legacy standalone App): the
// lease is granted immediately. When the pool enforces no cap on this backend,
// owner, or the global cap, the lease is granted immediately (legacy no-op).
// The returned Lease must be released exactly once (Release is idempotent).
//
// priority is the owner's project priority (higher serves first on ties). role
// is the human-facing wait reason (e.g. "implement", "chat", "triage").
func (p *BackendPool) Acquire(ctx context.Context, backend, owner, role string, priority int) (Lease, error) {
	if p == nil {
		return Lease{Backend: backend, Owner: owner, AcquiredAt: time.Now()}, nil
	}
	p.mu.Lock()
	if p.grantable(backend, owner) {
		release := p.grantLocked(backend, owner)
		acquired := p.now()
		p.mu.Unlock()
		return Lease{Backend: backend, Owner: owner, AcquiredAt: acquired, release: release}, nil
	}
	ch := p.enqueueLocked(backend, owner, role, priority)
	p.mu.Unlock()

	select {
	case <-ctx.Done():
		p.dropWaiter(backend, ch)
		return Lease{}, ctx.Err()
	case <-ch:
		// Served: drainQueueLocked already counted the grant and woke us. We
		// adopt a symmetric, idempotent release that reverses exactly one slot
		// for (backend, owner) and drains.
		return Lease{Backend: backend, Owner: owner, AcquiredAt: p.now(), release: p.releaseFunc(backend, owner)}, nil
	}
}

// enqueueLocked, holding p.mu, appends one waiting entry to the backend queue,
// ordered by priority (higher first; ties keep arrival order by inserting
// before the first strictly-lower-priority entry). It returns the waiter's
// channel to block on.
func (p *BackendPool) enqueueLocked(backend, owner, role string, priority int) chan struct{} {
	ch := make(chan struct{})
	e := queueEntry{backend: backend, owner: owner, role: role, priority: priority, since: p.now(), ch: ch}
	q := p.queue[backend]
	idx := len(q)
	for i := range q {
		if q[i].priority < priority {
			idx = i
			break
		}
	}
	nq := make([]queueEntry, 0, len(q)+1)
	nq = append(nq, q[:idx]...)
	nq = append(nq, e)
	nq = append(nq, q[idx:]...)
	p.queue[backend] = nq
	return ch
}

// releaseFunc builds the idempotent release closure for one (backend, owner)
// grant. It is shared by the fast-path grant and the served-waiter path so both
// produce the same symmetric, drain-on-release behavior.
func (p *BackendPool) releaseFunc(backend, owner string) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			p.mu.Lock()
			defer p.mu.Unlock()
			p.releaseLocked(backend, owner)
		})
	}
}

// dropWaiter removes a cancelled waiter's entry from the backend queue so it
// stops occupying a queue position. It is a no-op if the entry was already
// served (its channel closed and it removed from the queue).
func (p *BackendPool) dropWaiter(backend string, ch chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	q := p.queue[backend]
	out := make([]queueEntry, 0, len(q))
	for _, e := range q {
		if e.ch == ch {
			continue
		}
		out = append(out, e)
	}
	if len(out) == 0 {
		delete(p.queue, backend)
	} else {
		p.queue[backend] = out
	}
}

// Release returns a held lease to the pool, freeing its slot and serving any
// waiters that are now grantable. Releasing a nil-release lease (or a legacy
// no-op lease) is a safe no-op. Double-release is a no-op (idempotent).
func (p *BackendPool) Release(l Lease) {
	if p == nil || l.release == nil {
		return
	}
	l.release()
}

// LocalJob acquires a slot for one deterministic (local) job, e.g. an executed
// local check process. It returns a release func (call it when the job
// finishes) and an error when ctx is done while waiting. When the pool is nil
// or max_local_jobs is unset (0 = unlimited), it returns an immediate no-op
// release — byte-identical to today's behavior.
func (p *BackendPool) LocalJob(ctx context.Context) (func(), error) {
	if p == nil || p.localSem == nil {
		return func() {}, nil
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case p.localSem <- struct{}{}:
		var once sync.Once
		return func() {
			once.Do(func() { <-p.localSem })
		}, nil
	}
}

// Status reports the per-backend view (AC-6): for every backend that has a cap
// set or has held/waiting sessions, the provider key, capacity, held count, and
// the queued waiters with their position and wait reason. Backends with no cap
// and no activity are omitted to keep the output terse. Provider keys and
// project ids only — never a credential or endpoint host.
func (p *BackendPool) Status() []BackendStatus {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	keys := map[string]bool{}
	for k := range p.max {
		keys[k] = true
	}
	for k := range p.held {
		keys[k] = true
	}
	for k := range p.queue {
		keys[k] = true
	}
	var ordered []string
	for k := range keys {
		ordered = append(ordered, k)
	}
	sort.Strings(ordered)
	out := make([]BackendStatus, 0, len(ordered))
	for _, k := range ordered {
		maxCap := p.max[k]
		held := p.held[k]
		q := p.queue[k]
		if maxCap == 0 && held == 0 && len(q) == 0 {
			continue // no cap, no activity: omit
		}
		st := BackendStatus{Backend: k, Max: maxCap, Held: held}
		waiters := make([]WaiterInfo, 0, len(q))
		for i, e := range q {
			waiters = append(waiters, WaiterInfo{
				Position: i + 1,
				Owner:    e.owner,
				Waited:   now.Sub(e.since),
				Reason:   waitReason(e),
			})
		}
		st.Waiters = waiters
		out = append(out, st)
	}
	return out
}

// waitReason returns the human-facing wait reason for a queue entry: its role
// when set, else a generic label.
func waitReason(e queueEntry) string {
	if e.role != "" {
		return e.role
	}
	return "waiting for a session slot"
}

// poolSummary renders a compact multi-line Status() block for Supervisor.Status
// (AC-6). Empty pool or no capped/active backend yields "" (no section).
func (p *BackendPool) poolSummary() string {
	if p == nil {
		return ""
	}
	status := p.Status()
	if len(status) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Inference backend pool:\n")
	for _, st := range status {
		maxTxt := "unlimited"
		if st.Max > 0 {
			maxTxt = fmt.Sprintf("%d", st.Max)
		}
		fmt.Fprintf(&b, "  %s: held=%d/%s", st.Backend, st.Held, maxTxt)
		if len(st.Waiters) > 0 {
			fmt.Fprintf(&b, " waiters=%d", len(st.Waiters))
		}
		b.WriteString("\n")
		for _, w := range st.Waiters {
			fmt.Fprintf(&b, "    #%d %s waiting %s (%s)\n", w.Position, w.Owner, truncate(w.Waited.String(), 20), w.Reason)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// BuildPoolSpec derives the pool spec from a config: per-backend capacities from
// the named inference backends (their max_concurrent_sessions, resolved to their
// PiProviderKey via the profile shape they would produce), the global cap from
// workers.max_inference, the local-jobs cap from workers.max_local_jobs, and
// per-project caps from each project's max_inference_sessions.
//
// Backend identity: a named backend's PiProviderKey is the key of the profile
// shape it produces (provider + base_url). We resolve the key from the backend
// entry's own provider/base_url (the same normalization PiProviderKey applies),
// so two backends behind the same protocol never collide.
//
// A legacy config (no projects, no inference backends) yields an empty spec (all
// zero => fully permissive pool), so a standalone legacy App is unchanged.
func BuildPoolSpec(cfg Config) poolSpec {
	spec := poolSpec{
		backendMax: map[string]int{},
		projectMax: map[string]int{},
		globalMax:  cfg.Workers.MaxInference,
		localJobs:  cfg.Workers.MaxLocalJobs,
	}
	for _, b := range cfg.Inference.Backends {
		if b.MaxConcurrentSessions <= 0 {
			continue
		}
		key := PiProviderKey(ModelProfile{Provider: b.Provider, BaseURL: b.BaseURL})
		if key == "" {
			continue
		}
		if prev, ok := spec.backendMax[key]; !ok || b.MaxConcurrentSessions > prev {
			spec.backendMax[key] = b.MaxConcurrentSessions
		}
	}
	for _, pr := range cfg.Projects {
		if pr.MaxInferenceSessions > 0 {
			spec.projectMax[pr.ID] = pr.MaxInferenceSessions
		}
	}
	return spec
}
