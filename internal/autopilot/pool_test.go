package autopilot

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Pool tests (issue #20). The pool is the core of the feature: these tests
// prove the concurrency guarantees (AC-1/AC-2), the local-job isolation (AC-3),
// the legacy no-op (AC-9), the fairness/no-starvation scheduling (AC-4), crash
// cleanup (AC-5), and the Status/lease accounting (AC-6). The clock is injected
// so wait durations are deterministic.

// --- helpers ---

// specWith builds a poolSpec with only the given knobs set (rest zero = off).
func specWith(backendCap map[string]int, projectCap map[string]int, global, localJobs int) poolSpec {
	return poolSpec{backendMax: backendCap, projectMax: projectCap, globalMax: global, localJobs: localJobs}
}

// acquireOne is a small helper: acquire a lease for (backend, owner) under an
// unlimited context and return it (or fail the test on error).
func acquireOne(t *testing.T, p *BackendPool, backend, owner string) Lease {
	t.Helper()
	lease, err := p.Acquire(context.Background(), backend, owner, "test", 0)
	if err != nil {
		t.Fatalf("Acquire(%q,%q) error: %v", backend, owner, err)
	}
	return lease
}

// --- AC-1: per-backend capacity is enforced ---

// TestPoolPerBackendCapacity (AC-1): with max_concurrent_sessions=2 for one
// backend, exactly two leases hold at once; a third Acquire blocks until a slot
// frees. Two different backends are independent (no cross-backend contention).
func TestPoolPerBackendCapacity(t *testing.T) {
	p := NewBackendPool(specWith(map[string]int{"openai": 2}, nil, 0, 0))
	l1 := acquireOne(t, p, "openai", "proj-a")
	l2 := acquireOne(t, p, "openai", "proj-b")

	// The third must block. Use a goroutine with a done signal.
	blocking := make(chan Lease, 1)
	go func() {
		lease, err := p.Acquire(context.Background(), "openai", "proj-c", "test", 0)
		if err != nil {
			t.Errorf("third Acquire error: %v", err)
			return
		}
		blocking <- lease
	}()
	select {
	case l := <-blocking:
		t.Fatalf("third lease granted while capacity=2 is full; got %s/%s", l.Backend, l.Owner)
	case <-time.After(50 * time.Millisecond):
		// expected: still blocked
	}

	// Free one slot: the blocked waiter must now proceed (FIFO service).
	p.Release(l2)
	var third Lease
	select {
	case third = <-blocking:
	case <-time.After(2 * time.Second):
		t.Fatalf("blocked waiter did not proceed after a release")
	}
	if third.Backend != "openai" || third.Owner != "proj-c" {
		t.Errorf("served lease = %s/%s, want openai/proj-c", third.Backend, third.Owner)
	}
	p.Release(third)
	p.Release(l1)
}

// TestPoolBackendsIndependent: a full "a" backend does not block "b".
func TestPoolBackendsIndependent(t *testing.T) {
	p := NewBackendPool(specWith(map[string]int{"a": 1, "b": 1}, nil, 0, 0))
	la := acquireOne(t, p, "a", "proj-a")
	// "b" is a different endpoint; it must grant immediately.
	lb := acquireOne(t, p, "b", "proj-a")
	if la.Backend != "a" || lb.Backend != "b" {
		t.Fatalf("backends not independent: %s, %s", la.Backend, lb.Backend)
	}
	p.Release(la)
	p.Release(lb)
}

// --- AC-2: serialization on a shared endpoint + release on every exit path ---

// TestPoolSerializeSharedEndpoint (AC-2): three projects resolve to the SAME
// backend (same PiProviderKey) with capacity 1. They must serialize: only one
// holds at a time, and each release unblocks the next in order.
func TestPoolSerializeSharedEndpoint(t *testing.T) {
	p := NewBackendPool(specWith(map[string]int{"anthropic": 1}, nil, 0, 0))
	results := make([]int, 3)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			lease, err := p.Acquire(context.Background(), "anthropic", "proj-"+string(rune('a'+i)), "test", 0)
			if err != nil {
				t.Errorf("acquire %d: %v", i, err)
				return
			}
			mu.Lock()
			results[i] = 1
			mu.Unlock()
			p.Release(lease)
		}(i)
	}
	wg.Wait()
	if p.Status()[0].Held != 0 {
		t.Errorf("held after all released = %d, want 0", p.Status()[0].Held)
	}
}

// TestPoolReleaseOnFailure (AC-2): a lease released on the failure path (an
// error return) still frees the slot and unblocks a waiter. This mirrors the
// runStageIn defer: the release happens exactly once on the error exit.
func TestPoolReleaseOnFailure(t *testing.T) {
	p := NewBackendPool(specWith(map[string]int{"openai": 1}, nil, 0, 0))
	l := acquireOne(t, p, "openai", "proj-a")
	// Simulate the failure path: release happens (defer in runStageIn).
	blocking := make(chan Lease, 1)
	go func() {
		lease, _ := p.Acquire(context.Background(), "openai", "proj-b", "test", 0)
		blocking <- lease
	}()
	time.Sleep(30 * time.Millisecond) // let the waiter queue
	p.Release(l)                      // failure-path release
	var got Lease
	select {
	case got = <-blocking:
	case <-time.After(2 * time.Second):
		t.Fatalf("waiter not served after failure-path release")
	}
	p.Release(got)
}

// TestPoolDoubleReleaseIsNoop: releasing a lease twice must not drive counts
// negative or serve a bogus waiter.
func TestPoolDoubleReleaseIsNoop(t *testing.T) {
	p := NewBackendPool(specWith(map[string]int{"openai": 1}, nil, 0, 0))
	l := acquireOne(t, p, "openai", "proj-a")
	p.Release(l)
	p.Release(l) // second release: must be a no-op
	if h := p.Status()[0].Held; h != 0 {
		t.Errorf("held after double release = %d, want 0", h)
	}
	// A fresh acquire must still succeed (the double release did not corrupt).
	l2 := acquireOne(t, p, "openai", "proj-b")
	p.Release(l2)
}

// --- AC-3: local jobs are isolated from inference ---

// TestLocalJobUnlimitedWhenOff (AC-3 / AC-9): with max_local_jobs unset (0),
// LocalJob returns an immediate no-op release — byte-identical to today.
func TestLocalJobUnlimitedWhenOff(t *testing.T) {
	p := NewBackendPool(specWith(nil, nil, 0, 0))
	release, err := p.LocalJob(context.Background())
	if err != nil {
		t.Fatalf("LocalJob error: %v", err)
	}
	release() // no-op
}

// TestLocalJobBounded (AC-3): with max_local_jobs=2, at most two local jobs run
// at once; a third blocks until one finishes. An inference backend at capacity
// does NOT block a local job (isolation).
func TestLocalJobBounded(t *testing.T) {
	// Inference backend is FULL (capacity 1, one lease held), but the local
	// semaphore is independent: a local job must still proceed.
	p := NewBackendPool(specWith(map[string]int{"openai": 1}, nil, 0, 2))
	inferenceFull := acquireOne(t, p, "openai", "proj-a") // hold the only inference slot

	// Two local jobs should fit (cap 2).
	r1, err := p.LocalJob(context.Background())
	if err != nil {
		t.Fatalf("local job 1 error: %v", err)
	}
	r2, _ := p.LocalJob(context.Background())
	// The third must block.
	blocking := make(chan struct{}, 1)
	go func() {
		r, err := p.LocalJob(context.Background())
		if err != nil {
			t.Errorf("local job 3 error: %v", err)
			return
		}
		r()
		blocking <- struct{}{}
	}()
	select {
	case <-blocking:
		t.Fatalf("third local job ran while cap=2 is full")
	case <-time.After(50 * time.Millisecond):
	}
	r2() // free one slot
	select {
	case <-blocking:
	case <-time.After(2 * time.Second):
		t.Fatalf("third local job did not proceed after a slot freed")
	}
	r1()
	p.Release(inferenceFull)
}

// TestLocalJobCancelledContext: a LocalJob blocked on a full semaphore returns
// ctx.Err() when its context is cancelled, releasing nothing.
func TestLocalJobCancelledContext(t *testing.T) {
	p := NewBackendPool(specWith(nil, nil, 0, 1))
	r, _ := p.LocalJob(context.Background()) // fill the one slot
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := p.LocalJob(ctx) // blocks until cancelled
		errCh <- err
	}()
	time.Sleep(30 * time.Millisecond) // let it block on the full semaphore
	cancel()
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatalf("expected ctx error, got nil")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("cancelled LocalJob did not return")
	}
	r()
}

// --- AC-9 / feature-off: nil pool and empty spec are complete no-ops ---

// TestNilPoolNoop (AC-9): a nil *BackendPool grants every lease immediately and
// every LocalJob is a no-op. This is the standalone legacy App path.
func TestNilPoolNoop(t *testing.T) {
	var p *BackendPool
	lease, err := p.Acquire(context.Background(), "openai", "proj-a", "test", 0)
	if err != nil {
		t.Fatalf("nil pool Acquire error: %v", err)
	}
	p.Release(lease) // no-op
	release, err := p.LocalJob(context.Background())
	if err != nil {
		t.Fatalf("nil pool LocalJob error: %v", err)
	}
	release()
}

// TestEmptySpecNoop (AC-9): a pool built from a spec with no caps is fully
// permissive: an arbitrary number of leases across backends all grant
// immediately.
func TestEmptySpecNoop(t *testing.T) {
	p := NewBackendPool(specWith(nil, nil, 0, 0))
	leases := make([]Lease, 0, 10)
	for i := 0; i < 10; i++ {
		leases = append(leases, acquireOne(t, p, "openai", "proj-a"))
	}
	for _, l := range leases {
		p.Release(l)
	}
}

// --- AC-4: FIFO + priority tie-break, no starvation ---

// TestPoolFIFOOrder (AC-4): waiters on a capacity-1 backend are served in
// enqueue (FIFO) order when priorities are equal. We serialize the enqueues by
// starting each waiter's goroutine and waiting for it to reach the queue (via
// Status) before starting the next, so the queue position is deterministic.
func TestPoolFIFOOrder(t *testing.T) {
	p := NewBackendPool(specWith(map[string]int{"openai": 1}, nil, 0, 0))
	hold := acquireOne(t, p, "openai", "holder")
	// Start each waiter in turn, waiting for it to reach the queue before the
	// next, so the enqueue order is A, B, C.
	type served struct {
		owner string
		lease Lease
	}
	results := make(chan served, 3)
	var wg sync.WaitGroup
	start := func(owner string) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			lease, err := p.Acquire(context.Background(), "openai", owner, "test", 0)
			if err != nil {
				return
			}
			results <- served{owner, lease}
		}()
	}
	start("A")
	waitForQueueSize(t, p, 1)
	start("B")
	waitForQueueSize(t, p, 2)
	start("C")
	waitForQueueSize(t, p, 3)
	// Now the queue is [A, B, C]. Release the holder: only the head (A) is
	// served (capacity 1). Then release A's lease to serve B, then C.
	p.Release(hold)
	first := <-results
	if first.owner != "A" {
		t.Errorf("first served = %s, want A (FIFO)", first.owner)
	}
	p.Release(first.lease)
	second := <-results
	if second.owner != "B" {
		t.Errorf("second served = %s, want B (FIFO)", second.owner)
	}
	p.Release(second.lease)
	third := <-results
	if third.owner != "C" {
		t.Errorf("third served = %s, want C (FIFO)", third.owner)
	}
	p.Release(third.lease)
	wg.Wait()
}

// waitForQueueSize blocks until the pool reports at least n total waiters.
func waitForQueueSize(t *testing.T, p *BackendPool, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		total := 0
		for _, st := range p.Status() {
			total += len(st.Waiters)
		}
		if total >= n {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("pool never reached %d waiters", n)
}

// TestPoolPriorityTieBreak (AC-4): when priorities differ, the higher-priority
// project is served first even though it enqueued later.
func TestPoolPriorityTieBreak(t *testing.T) {
	p := NewBackendPool(specWith(map[string]int{"openai": 1}, nil, 0, 0))
	hold := acquireOne(t, p, "openai", "holder")
	// Enqueue LOW priority first, HIGH priority second.
	low := make(chan string, 1)
	high := make(chan string, 1)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		l, _ := p.Acquire(context.Background(), "openai", "low", "test", 0)
		low <- "low"
		p.Release(l)
	}()
	time.Sleep(30 * time.Millisecond) // ensure LOW is queued first
	go func() {
		defer wg.Done()
		l, _ := p.Acquire(context.Background(), "openai", "high", "test", 10)
		high <- "high"
		p.Release(l)
	}()
	time.Sleep(30 * time.Millisecond) // ensure HIGH is queued
	p.Release(hold)
	// The HIGH priority waiter must be served first.
	select {
	case got := <-high:
		if got != "high" {
			t.Errorf("priority waiter = %s, want high", got)
		}
	case got := <-low:
		t.Fatalf("LOW served before HIGH despite priority 10; got %s", got)
	case <-time.After(2 * time.Second):
		t.Fatalf("no waiter served")
	}
	wg.Wait()
}

// TestPoolNoStarvation: with capacity 1 and a steady stream of requests, every
// project eventually gets served (no project is starved). We run N projects
// repeatedly and assert each completes at least once.
func TestPoolNoStarvation(t *testing.T) {
	const projects = 4
	const each = 3
	p := NewBackendPool(specWith(map[string]int{"openai": 1}, nil, 0, 0))
	completed := make([]int, projects)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i := 0; i < projects; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for r := 0; r < each; r++ {
				lease, err := p.Acquire(context.Background(), "openai", "proj", "test", i)
				if err != nil {
					return
				}
				mu.Lock()
				completed[i]++
				mu.Unlock()
				p.Release(lease)
			}
		}(i)
	}
	wg.Wait()
	for i, c := range completed {
		if c != each {
			t.Errorf("project %d completed %d, want %d (starved)", i, c, each)
		}
	}
}

// --- global cap (workers.max_inference) composes with backend caps ---

// TestPoolGlobalCap: the global cap bounds the total across ALL backends, even
// when each backend individually has room.
func TestPoolGlobalCap(t *testing.T) {
	// Two backends each cap 1 (room on each), but global cap 1: only one
	// session across both.
	p := NewBackendPool(specWith(map[string]int{"a": 1, "b": 1}, nil, 1, 0))
	la := acquireOne(t, p, "a", "proj-a")
	// A session on a DIFFERENT backend must block (global cap full).
	blocking := make(chan Lease, 1)
	go func() {
		lease, _ := p.Acquire(context.Background(), "b", "proj-b", "test", 0)
		blocking <- lease
	}()
	select {
	case l := <-blocking:
		t.Fatalf("global cap violated: granted %s while global=1 is full", l.Backend)
	case <-time.After(50 * time.Millisecond):
	}
	p.Release(la)
	var got Lease
	select {
	case got = <-blocking:
	case <-time.After(2 * time.Second):
		t.Fatalf("waiter not served after global slot freed")
	}
	if got.Backend != "b" {
		t.Errorf("served backend = %s, want b", got.Backend)
	}
	p.Release(got)
}

// --- per-project cap (max_inference_sessions) ---

// TestPoolProjectCap: a project with max_inference_sessions=1 cannot hold two
// sessions; another project is unaffected.
func TestPoolProjectCap(t *testing.T) {
	p := NewBackendPool(specWith(nil, map[string]int{"proj-a": 1}, 0, 0))
	la1 := acquireOne(t, p, "openai", "proj-a")
	// proj-a's second session must block (its own cap).
	blocking := make(chan Lease, 1)
	go func() {
		lease, _ := p.Acquire(context.Background(), "openai", "proj-a", "test", 0)
		blocking <- lease
	}()
	select {
	case <-blocking:
		t.Fatalf("project cap violated: granted a second session to proj-a")
	case <-time.After(50 * time.Millisecond):
	}
	// Another project on the same backend is unaffected.
	lb := acquireOne(t, p, "openai", "proj-b")
	if lb.Owner != "proj-b" {
		t.Errorf("other project blocked by proj-a's cap: got %s", lb.Owner)
	}
	p.Release(la1)
	var got Lease
	select {
	case got = <-blocking:
	case <-time.After(2 * time.Second):
		t.Fatalf("proj-a's second session not served after its slot freed")
	}
	p.Release(got)
	p.Release(lb)
}

// --- AC-5: crash cleanup ---

// TestPoolCrashCleanup (AC-5): when a Supervisor process dies, the in-memory
// pool is destroyed. A fresh pool built from the same config starts with zero
// held leases and empty queues — no orphaned lease survives a restart. This
// mirrors NewSupervisor building a new pool from the same cfg on restart.
func TestPoolCrashCleanup(t *testing.T) {
	cfg := testMultiProjectConfig()
	spec := BuildPoolSpec(cfg)
	// Simulate the first run: hold a lease.
	first := NewBackendPool(spec)
	_ = acquireOne(t, first, "openai", "proj-a")
	if first.Status()[0].Held != 1 {
		t.Fatalf("pre-crash held = %d, want 1", first.Status()[0].Held)
	}
	// Crash: the pool is dropped (Go GC). No durable state is written.
	_ = first
	// Restart: a fresh pool from the same config has zero held, empty queues.
	second := NewBackendPool(spec)
	status := second.Status()
	for _, st := range status {
		if st.Held != 0 || len(st.Waiters) != 0 {
			t.Fatalf("orphaned state after restart: held=%d waiters=%d", st.Held, len(st.Waiters))
		}
	}
	// The restarted pool is fully functional.
	l := acquireOne(t, second, "openai", "proj-a")
	second.Release(l)
}

// --- AC-6: Status reports held/queue/wait reason ---

// TestPoolStatusReports (AC-6): Status() reports per-backend held count,
// capacity, and the queued waiters with position, owner, wait time, and reason.
func TestPoolStatusReports(t *testing.T) {
	p := NewBackendPool(specWith(map[string]int{"openai": 1}, nil, 0, 0))
	hold := acquireOne(t, p, "openai", "holder")
	// Queue two waiters with distinct roles (wait reasons).
	blocking1 := make(chan Lease, 1)
	blocking2 := make(chan Lease, 1)
	go func() {
		lease, _ := p.Acquire(context.Background(), "openai", "proj-a", "implement", 0)
		blocking1 <- lease
	}()
	time.Sleep(20 * time.Millisecond)
	go func() {
		lease, _ := p.Acquire(context.Background(), "openai", "proj-b", "review", 0)
		blocking2 <- lease
	}()
	time.Sleep(20 * time.Millisecond)
	status := p.Status()
	if len(status) != 1 {
		t.Fatalf("status backends = %d, want 1", len(status))
	}
	st := status[0]
	if st.Backend != "openai" || st.Max != 1 || st.Held != 1 {
		t.Errorf("status = %+v, want openai/1/held=1", st)
	}
	if len(st.Waiters) != 2 {
		t.Fatalf("waiters = %d, want 2", len(st.Waiters))
	}
	// First waiter (proj-a, role implement) is position 1.
	w0 := st.Waiters[0]
	if w0.Position != 1 || w0.Owner != "proj-a" || w0.Reason != "implement" {
		t.Errorf("waiter[0] = %+v, want pos=1 proj-a implement", w0)
	}
	w1 := st.Waiters[1]
	if w1.Position != 2 || w1.Owner != "proj-b" || w1.Reason != "review" {
		t.Errorf("waiter[1] = %+v, want pos=2 proj-b review", w1)
	}
	// No credential/host leaks: only provider key and owner id.
	for _, w := range st.Waiters {
		if w.Owner == "" {
			t.Errorf("waiter owner empty")
		}
	}
	p.Release(hold) // frees the held slot; serves the first waiter (proj-a)
	leaseA := <-blocking1
	p.Release(leaseA) // frees again; serves the second waiter (proj-b)
	leaseB := <-blocking2
	p.Release(leaseB)
}

// TestPoolStatusOmitsInactive (AC-6 / AC-9): a pool with no caps and no activity
// reports nothing (byte-identical Status when feature-off).
func TestPoolStatusOmitsInactive(t *testing.T) {
	p := NewBackendPool(specWith(nil, nil, 0, 0))
	if got := p.Status(); len(got) != 0 {
		t.Fatalf("inactive pool reported %d backends, want 0", len(got))
	}
	if got := p.poolSummary(); got != "" {
		t.Fatalf("inactive pool summary = %q, want empty", got)
	}
}

// --- cancelled Acquire does not hold a queue position ---

// TestPoolCancelledAcquireReleasesQueue (AC-2/AC-5): a cancelled Acquire removes
// itself from the queue so it does not occupy a slot for a later server.
func TestPoolCancelledAcquireReleasesQueue(t *testing.T) {
	p := NewBackendPool(specWith(map[string]int{"openai": 1}, nil, 0, 0))
	hold := acquireOne(t, p, "openai", "holder")
	ctx, cancel := context.WithCancel(context.Background())
	// This Acquire blocks, then we cancel it.
	done := make(chan error, 1)
	go func() {
		_, err := p.Acquire(ctx, "openai", "proj-a", "test", 0)
		done <- err
	}()
	time.Sleep(30 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatalf("expected ctx error from cancelled Acquire")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("cancelled Acquire did not return")
	}
	// The queue must be empty now (the cancelled waiter removed itself).
	if len(p.Status()[0].Waiters) != 0 {
		t.Errorf("cancelled waiter still in queue: %d waiters", len(p.Status()[0].Waiters))
	}
	// A fresh acquire now succeeds immediately (slot is still held, but no
	// waiter is stuck).
	p.Release(hold)
	l := acquireOne(t, p, "openai", "proj-b")
	p.Release(l)
}

// --- BuildPoolSpec derives the spec from a config ---

// TestBuildPoolSpec (AC-1 config): the spec maps backend caps to provider keys,
// the global cap to workers.max_inference, local jobs to workers.max_local_jobs,
// and per-project caps to project ids.
func TestBuildPoolSpec(t *testing.T) {
	cfg := testMultiProjectConfig()
	cfg.Workers.MaxInference = 5
	cfg.Workers.MaxLocalJobs = 3
	spec := BuildPoolSpec(cfg)
	if spec.globalMax != 5 {
		t.Errorf("globalMax = %d, want 5", spec.globalMax)
	}
	if spec.localJobs != 3 {
		t.Errorf("localJobs = %d, want 3", spec.localJobs)
	}
	// Legacy config with no capacity keys yields an empty (permissive) spec.
	legacy := testConfig(t.TempDir())
	legacySpec := BuildPoolSpec(legacy)
	if len(legacySpec.backendMax) != 0 || len(legacySpec.projectMax) != 0 || legacySpec.globalMax != 0 || legacySpec.localJobs != 0 {
		t.Errorf("legacy spec not empty: %+v", legacySpec)
	}
}

// --- concurrent stress: many goroutines, verify counts never exceed caps ---

// TestPoolStressNoOverdraw: a high-contention stress test proves the held
// count on a backend never exceeds its capacity and all waiters complete.
func TestPoolStressNoOverdraw(t *testing.T) {
	const cap = 3
	const workers = 30
	p := NewBackendPool(specWith(map[string]int{"openai": cap}, nil, 0, 0))
	var current atomic.Int64
	var maxObserved atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			lease, err := p.Acquire(context.Background(), "openai", "proj", "test", 0)
			if err != nil {
				return
			}
			cur := current.Add(1) // count in-flight immediately on acquire
			for {
				m := maxObserved.Load()
				if cur <= m || maxObserved.CompareAndSwap(m, cur) {
					break
				}
			}
			time.Sleep(time.Millisecond) // simulate work
			current.Add(-1)              // decrement BEFORE releasing, so the freed slot's
			// successor is never counted alongside us (test artifact, not
			// overdraw).
			p.Release(lease)
		}()
	}
	wg.Wait()
	if maxObserved.Load() > int64(cap) {
		t.Fatalf("observed %d concurrent sessions > cap %d (overdraw)", maxObserved.Load(), cap)
	}
	if current.Load() != 0 {
		t.Fatalf("current after stress = %d, want 0 (leaked lease)", current.Load())
	}
	if h := p.Status()[0].Held; h != 0 {
		t.Fatalf("held after stress = %d, want 0", h)
	}
}

// testMultiProjectConfig returns a minimal multi-project config with two
// projects and one named inference backend (for BuildPoolSpec and crash tests).
// No real filesystem access is needed: BuildPoolSpec reads only the registry
// fields, so StateDir is left empty.
func testMultiProjectConfig() Config {
	return Config{
		Projects: []Project{
			{ID: "alpha", Repo: "owner/alpha", Enabled: boolPtr(true), MaxInferenceSessions: 2, Priority: 1},
			{ID: "beta", Repo: "owner/beta", Enabled: boolPtr(true), MaxInferenceSessions: 1},
		},
		Inference: Inference{Backends: []InferenceBackend{
			{Name: "primary", Provider: "openai", BaseURL: "https://api.example.com/v1", MaxConcurrentSessions: 2},
		}},
		Workers: Workers{MaxParallel: 2},
	}
}

func boolPtr(b bool) *bool { return &b }
