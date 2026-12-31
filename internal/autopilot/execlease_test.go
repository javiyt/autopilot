package autopilot

// Issue #119: exclusive repository execution lease and safe suspension
// checkpoints. Unit tests cover the durable record (fencing, busy refusal,
// documented checkpoints/waits, reconcile, concurrency); supervisor tests
// cover the drain-slot integration (claim before start, handoff release from
// the documented checkpoint, restart reconcile, shutdown release).

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func testExecLease(t *testing.T) *ExecLease {
	t.Helper()
	return NewExecLease(t.TempDir(), "test-host")
}

func mustExecAcquire(t *testing.T, l *ExecLease, project, reason string) uint64 {
	t.Helper()
	ep, err := l.Acquire(context.Background(), project, reason)
	if err != nil {
		t.Fatalf("acquire %s: %v", project, err)
	}
	return ep
}

func TestExecLeaseAcquireFenceRelease(t *testing.T) {
	l := testExecLease(t)
	ctx := context.Background()

	// Free registry: first acquisition starts the fence at 1.
	ep1 := mustExecAcquire(t, l, "alpha", "drain start")
	if ep1 != 1 {
		t.Fatalf("first epoch must be 1, got %d", ep1)
	}
	if err := l.Verify(ctx, "alpha", ep1); err != nil {
		t.Fatalf("holder verify: %v", err)
	}
	// A different project or a stale epoch never passes the fence.
	if err := l.Verify(ctx, "beta", ep1); !errors.Is(err, ErrExecLeaseLost) {
		t.Fatalf("foreign verify must fail: %v", err)
	}
	if err := l.Verify(ctx, "alpha", ep1+1); !errors.Is(err, ErrExecLeaseLost) {
		t.Fatalf("future-epoch verify must fail: %v", err)
	}

	// Update marks the active issue/run/stage and pending work.
	if err := l.Update(ctx, "alpha", ep1, 42, "run-1", "ci_fix", []string{"43", "44"}); err != nil {
		t.Fatalf("update: %v", err)
	}
	rec, err := l.Current()
	if err != nil || rec.Issue != 42 || rec.RunID != "run-1" || rec.Stage != "ci_fix" || len(rec.Pending) != 2 {
		t.Fatalf("record after update: %+v err=%v", rec, err)
	}
	// A stale epoch cannot write.
	if err := l.Update(ctx, "alpha", ep1+7, 1, "", "", nil); !errors.Is(err, ErrExecLeaseLost) {
		t.Fatalf("stale update must fail: %v", err)
	}

	// Release from a documented checkpoint frees the lease; verify fences.
	if err := l.Release(ctx, "alpha", ep1, "idle release", ExecCheckpointDrained, ""); err != nil {
		t.Fatalf("release: %v", err)
	}
	if err := l.Verify(ctx, "alpha", ep1); !errors.Is(err, ErrExecLeaseLost) {
		t.Fatalf("verify after release must fail: %v", err)
	}
	held, _, err := l.Held()
	if err != nil || held {
		t.Fatalf("lease must be free after release: held=%t err=%v", held, err)
	}

	// Re-acquisition strictly increases the fence (never resets).
	ep2 := mustExecAcquire(t, l, "alpha", "drain resume")
	if ep2 <= ep1 {
		t.Fatalf("epoch must increase across acquisitions: %d then %d", ep1, ep2)
	}
}

func TestExecLeaseBusyBlocksOtherProject(t *testing.T) {
	l := testExecLease(t)
	ctx := context.Background()
	mustExecAcquire(t, l, "alpha", "drain start")

	_, err := l.Acquire(ctx, "beta", "drain switch")
	var busy *ExecLeaseBusyError
	if !errors.As(err, &busy) || busy.Project != "alpha" {
		t.Fatalf("foreign acquire must be refused as busy: %v", err)
	}
	// Re-acquire by the SAME project succeeds (keep the epoch: a renew).
	same := mustExecAcquire(t, l, "alpha", "renew")
	if err := l.Verify(ctx, "alpha", same); err != nil {
		t.Fatalf("verify after re-acquire: %v", err)
	}
	// After release the other project can claim the slot.
	rec, _ := l.Current()
	if err := l.Release(ctx, "alpha", rec.Epoch, "blocked yield", ExecCheckpointBlocked, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Acquire(ctx, "beta", "drain switch"); err != nil {
		t.Fatalf("beta must claim after alpha released: %v", err)
	}
}

func TestExecLeaseReleaseRequiresDocumentedCheckpoint(t *testing.T) {
	l := testExecLease(t)
	ctx := context.Background()
	ep := mustExecAcquire(t, l, "alpha", "drain start")

	// An arbitrary checkpoint/wait is a programming error: rejected, and the
	// lease stays held.
	err := l.Release(ctx, "alpha", ep, "whatever", "mid_commit", "soon")
	if err == nil {
		t.Fatal("release from an undocumented checkpoint must fail")
	}
	held, _, _ := l.Held()
	if !held {
		t.Fatal("rejected release must not free the lease")
	}
	// Durable external waits are documented release sources.
	if err := l.SetWait(ctx, "alpha", ep, ExecWaitCI); err != nil {
		t.Fatalf("set wait: %v", err)
	}
	if err := l.Release(ctx, "alpha", ep, "waiting on CI", "", ExecWaitCI); err != nil {
		t.Fatalf("release with documented wait: %v", err)
	}
	// Undocumented waits are rejected by SetWait too.
	if err := l.SetWait(ctx, "alpha", ep+1, "vibes"); err == nil {
		t.Fatal("undocumented wait must be rejected")
	}
}

func TestExecLeaseReconcileStaleHold(t *testing.T) {
	l := testExecLease(t)
	ctx := context.Background()
	ep := mustExecAcquire(t, l, "alpha", "drain start")
	_ = l.Update(ctx, "alpha", ep, 9, "run-x", "merge", []string{"10"})

	// A crashed process left the hold: reconcile frees it and returns the
	// abandoned record so the restart can reconcile external effects.
	prev, held, err := l.Reconcile(ctx, ExecCheckpointRestartReconcile)
	if err != nil || !held {
		t.Fatalf("reconcile: held=%t err=%v", held, err)
	}
	if prev.Project != "alpha" || prev.Issue != 9 || prev.Stage != "merge" {
		t.Fatalf("reconciled record must name the holder state: %+v", prev)
	}
	rec, _ := l.Current()
	if rec.Active || rec.Checkpoint != ExecCheckpointRestartReconcile {
		t.Fatalf("record must be freed with the reconcile checkpoint: %+v", rec)
	}
	// The stale holder can never resume mutations.
	if err := l.Verify(ctx, "alpha", ep); !errors.Is(err, ErrExecLeaseLost) {
		t.Fatalf("stale holder must be fenced after reconcile: %v", err)
	}
	// Reconciling a free lease is a no-op.
	if _, held, err := l.Reconcile(ctx, "again"); err != nil || held {
		t.Fatalf("free reconcile must be a no-op: held=%t err=%v", held, err)
	}
}

func TestExecLeaseConcurrentAcquireSingleWinner(t *testing.T) {
	// Competing workers: concurrent acquisitions of DIFFERENT projects over
	// one record yield exactly one holder; the loser gets a busy refusal.
	l := testExecLease(t)
	var wg sync.WaitGroup
	var wins, refusals int
	var mu sync.Mutex
	for _, id := range []string{"alpha", "beta", "gamma"} {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			_, err := l.Acquire(context.Background(), id, "race")
			mu.Lock()
			if err == nil {
				wins++
			} else {
				var busy *ExecLeaseBusyError
				if errors.As(err, &busy) {
					refusals++
				}
			}
			mu.Unlock()
		}(id)
	}
	wg.Wait()
	if wins != 1 || refusals != 2 {
		t.Fatalf("exactly one winner expected: wins=%d refusals=%d", wins, refusals)
	}
}

func TestExecLeaseRecordIsDurableJSON(t *testing.T) {
	l := testExecLease(t)
	ep := mustExecAcquire(t, l, "alpha", "drain start")
	_ = l.Update(context.Background(), "alpha", ep, 7, "run-7", "review", []string{"8"})
	data, err := os.ReadFile(l.Path())
	if err != nil {
		t.Fatal(err)
	}
	var rec ExecLeaseRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		t.Fatalf("record must be plain durable JSON: %v", err)
	}
	if !rec.Active || rec.Project != "alpha" || rec.Owner != "test-host" || rec.Issue != 7 || rec.Stage != "review" {
		t.Fatalf("unexpected durable record: %+v", rec)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(l.Path()), "exec_lease.lock")); err != nil {
		t.Fatalf("record lock file must exist: %v", err)
	}
}

// --- supervisor integration -------------------------------------------------

// execDrainSupervisor is drainTestSupervisor with the exclusive execution
// lease wired over a temp state dir (issue #119).
func execDrainSupervisor(t *testing.T, ids, order []string, preempt bool) (*Supervisor, *ExecLease, func() []string) {
	t.Helper()
	s, orderFn := drainTestSupervisor(t, ids, order, preempt)
	dir := t.TempDir()
	s.execLease = NewExecLease(dir, "test-host")
	for id, h := range s.runnerHandles {
		s.installExecLeaseHooks(h.app, id)
	}
	return s, s.execLease, orderFn
}

func TestDrainExecLeaseClaimedBeforeStart(t *testing.T) {
	s, lease, _ := execDrainSupervisor(t, []string{"alpha", "beta"}, []string{"alpha", "beta"}, false)
	startDrainSupervisor(t, s, "alpha")
	// Work() was bypassed by the helper, so claim explicitly like Work does.
	s.launchMu.Lock()
	s.mu.Lock()
	err := s.acquireDrainSlotLocked(context.Background(), "alpha", "drain start")
	s.mu.Unlock()
	s.launchMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	rec, err := lease.Current()
	if err != nil || !rec.Active || rec.Project != "alpha" {
		t.Fatalf("lease must name alpha while it holds the slot: %+v err=%v", rec, err)
	}
	// The runner's fence gate passes for the holder.
	ctx := context.Background()
	if err := s.runnerHandles["alpha"].app.execLeaseFence(ctx); err != nil {
		t.Fatalf("holder fence must pass: %v", err)
	}
	// A takeover attempt by a foreign project is refused while alpha runs.
	if _, err := lease.Acquire(ctx, "beta", "switch"); err == nil {
		t.Fatal("foreign acquire must be refused while alpha holds the slot")
	}
}

func TestDrainExecLeaseHandoffReleasesFromCheckpoint(t *testing.T) {
	// Both projects idle: the watcher hands the slot alpha -> beta. The
	// record must follow the holder: alpha releases from "drained" once its
	// worker returned, beta claims afterwards (no dual hold, ever).
	s, lease, order := execDrainSupervisor(t, []string{"alpha", "beta"}, []string{"alpha", "beta"}, false)
	for _, id := range []string{"alpha", "beta"} {
		if err := s.runnerHandles[id].app.update(func(st *State) { st.Phase = "no_work" }); err != nil {
			t.Fatal(err)
		}
	}
	// Claim alpha like Work() does before the watcher takes over.
	s.launchMu.Lock()
	s.mu.Lock()
	if err := s.acquireDrainSlotLocked(context.Background(), "alpha", "drain start"); err != nil {
		t.Fatal(err)
	}
	s.mu.Unlock()
	s.launchMu.Unlock()
	startDrainSupervisor(t, s, "")

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
		rec, _ := lease.Current()
		if rec.Active && rec.Project == "beta" {
			break
		}
	}
	rec, err := lease.Current()
	if err != nil {
		t.Fatal(err)
	}
	if !rec.Active || rec.Project != "beta" {
		t.Fatalf("lease must end up held by beta after the handoff: %+v", rec)
	}
	if len(order()) < 2 {
		t.Fatalf("handoff must have occurred: %v", order())
	}
	// The stale alpha epoch is fenced (no overlap of mutating work).
	if err := lease.Verify(context.Background(), "alpha", 1); !errors.Is(err, ErrExecLeaseLost) {
		t.Fatalf("stale alpha epoch must be fenced: %v", err)
	}
}

func TestDrainExecLeaseShutdownRelease(t *testing.T) {
	// A full Work() run claims the lease; cancellation makes every mutating
	// worker return, and the shutdown path releases from "shutdown".
	s, lease, _ := execDrainSupervisor(t, []string{"alpha"}, []string{"alpha"}, false)
	s.launchWork = func(ctx context.Context, once bool, a *App) error {
		<-ctx.Done()
		return ctx.Err()
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Work(ctx, false) }()
	time.Sleep(60 * time.Millisecond)
	rec, _ := lease.Current()
	if !rec.Active || rec.Project != "alpha" {
		t.Fatalf("Work must claim the lease for alpha: %+v", rec)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Work did not return after cancellation")
	}
	rec, err := lease.Current()
	if err != nil {
		t.Fatal(err)
	}
	if rec.Active {
		t.Fatalf("lease must be released at shutdown: %+v", rec)
	}
	if rec.Checkpoint != ExecCheckpointShutdown {
		t.Fatalf("shutdown release must record the documented checkpoint: %+v", rec)
	}
}

func TestDrainExecLeaseRestartReconcile(t *testing.T) {
	// A crashed process left alpha holding the lease. The next Work()
	// reconciles the stale hold BEFORE claiming, and the abandoned record
	// names alpha's pending state.
	s, lease, _ := execDrainSupervisor(t, []string{"alpha"}, []string{"alpha"}, false)
	staleEpoch := mustExecAcquire(t, lease, "alpha", "drain start")
	_ = lease.Update(context.Background(), "alpha", staleEpoch, 3, "run-old", "ci_fix", []string{"4"})
	s.launchWork = func(ctx context.Context, once bool, a *App) error {
		<-ctx.Done()
		return ctx.Err()
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Work(ctx, false) }()
	time.Sleep(60 * time.Millisecond)
	rec, _ := lease.Current()
	if !rec.Active || rec.Project != "alpha" {
		t.Fatalf("Work must reconcile and re-claim for alpha: %+v", rec)
	}
	if rec.Epoch <= staleEpoch {
		t.Fatalf("reconciled acquisition must bump the fence: stale=%d now=%d", staleEpoch, rec.Epoch)
	}
	// The stale (pre-crash) holder is fenced even though the project is the
	// same: only the fresh epoch may mutate.
	if err := lease.Verify(context.Background(), "alpha", staleEpoch); !errors.Is(err, ErrExecLeaseLost) {
		t.Fatalf("pre-crash epoch must be fenced: %v", err)
	}
	cancel()
	<-done
}

func TestSchedulerValidationRejectsDrainWithDistributed(t *testing.T) {
	// Issue #119: the exclusive execution lease is single-host; a multi-host
	// topology is refused at load instead of guarded by local locks.
	cfg := testConfig(t.TempDir())
	cfg.Projects = []Project{{ID: "alpha", Repo: "owner/alpha"}}
	cfg.Scheduler.Strategy = SchedulerPriorityDrain
	cfg.Coordination.Mode = "distributed"
	cfg.Coordination.Store = CoordinationStoreConfig{Type: "fs", Path: filepath.Join(t.TempDir(), "store")}
	if err := validateScheduler(cfg); err == nil {
		t.Fatal("priority_drain + coordination distributed must fail at load")
	}
	// Standalone (default) stays valid.
	cfg.Coordination.Mode = ""
	if err := validateScheduler(cfg); err != nil {
		t.Fatalf("priority_drain standalone must stay valid: %v", err)
	}
}
