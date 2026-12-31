package autopilot

// Issue #120: priority-order queue drain with automatic revisit.
//
// The planner/watcher mechanics under test:
//   - a CONFIRMED empty queue (bounded probe) releases the drain slot
//     immediately — no idle-grace wait — while runnable work keeps the
//     holder active (the idle clock restarts);
//   - an unreachable probe (unknown) never proves exhaustion: the idle
//     policy governs;
//   - opt-in emergency repair preemption hands the slot to the owning
//     project of an open main-health incident at a safe boundary, and an
//     explicitly paused project is never granted;
//   - the end-to-end acceptance order: with A(10) holding two issues,
//     B(20) and C(30) one each, completion is A1, A2, B1, C1.

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

// drain120Supervisor builds a Supervisor over stub runners with a tunable
// idle grace and injectable queue/repair probes. launchWork blocks until
// cancelled (or drives a simulated pipeline via pipeline).
func drain120Supervisor(t *testing.T, ids []string, order []string, idle time.Duration, pipeline func(a *App, ctx context.Context, done func(string))) (*Supervisor, func() []string, *sync.Mutex) {
	t.Helper()
	s := &Supervisor{
		runnerHandles: map[string]*runnerHandle{},
		runnerIDs:     map[string]int{},
		drainPlanner:  newDrainPlanner(order, idle, true),
		drainPoll:     SchedulerPoll{IntervalSeconds: 1, IdleIntervalSeconds: 1, FailureBackoffSeconds: 1},
		drainSkipBlk:  true,
	}
	var mu sync.Mutex
	var seq []string
	s.launchWork = func(ctx context.Context, once bool, a *App) error {
		mu.Lock()
		seq = append(seq, a.ctx.ID)
		mu.Unlock()
		if pipeline != nil {
			pipeline(a, ctx, func(label string) {
				mu.Lock()
				seq = append(seq, label)
				mu.Unlock()
			})
			<-ctx.Done()
			return ctx.Err()
		}
		<-ctx.Done()
		return ctx.Err()
	}
	for i, id := range ids {
		a := newTestRunner(t, t.TempDir(), id, "owner/"+id)
		h := &runnerHandle{app: a}
		s.runnerHandles[id] = h
		s.runners = append(s.runners, a)
		s.runnerIDs[id] = i
	}
	orderFn := func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := make([]string, len(seq))
		copy(out, seq)
		return out
	}
	return s, orderFn, &mu
}

func drain120Start(t *testing.T, s *Supervisor, first string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	s.launchMu.Lock()
	s.workCtx = ctx
	s.workWG = new(sync.WaitGroup)
	s.sem = make(chan struct{}, 1)
	s.runnerErrs = make(chan error, 8)
	s.mu.Lock()
	if first != "" {
		if h, ok := s.runnerHandles[first]; ok {
			s.startRunnerLocked(first, h)
		}
	}
	s.mu.Unlock()
	s.launchMu.Unlock()
	go s.drainMonitorTick(ctx, 5*time.Millisecond)
	t.Cleanup(func() {
		cancel()
		time.Sleep(30 * time.Millisecond)
	})
}

func idleState(a *App) {
	if err := a.update(func(st *State) { st.Phase = "no_work"; st.Issue = Issue{} }); err != nil {
		panic(err)
	}
}

// TestDrainPlannerHoldRestartIdleClock: Hold clears the idle bookkeeping so
// a holder with confirmed runnable work is never rotated out mid-pass.
func TestDrainPlannerHoldRestartIdleClock(t *testing.T) {
	p := newDrainPlanner([]string{"alpha", "beta"}, time.Hour, true)
	now := time.Now()
	if p.Observe("alpha", DrainIdle, now) {
		t.Fatal("first idle observation must not release")
	}
	p.Hold("alpha") // work re-confirmed before the grace expires
	if p.Observe("alpha", DrainIdle, now.Add(30*time.Minute)) {
		t.Fatal("Hold must restart the idle clock")
	}
	if !p.Observe("alpha", DrainIdle, now.Add(90*time.Minute)) {
		t.Fatal("the restarted grace must eventually release")
	}
}

// TestDrainFastYieldOnConfirmedEmpty: an idle holder whose queue is
// CONFIRMED empty releases the slot at once (idle grace irrelevant) when the
// next project in drain order has confirmed runnable work. An all-empty
// fleet must NOT churn: the plain idle policy governs.
func TestDrainFastYieldOnConfirmedEmpty(t *testing.T) {
	s, order, _ := drain120Supervisor(t, []string{"alpha", "beta"}, []string{"alpha", "beta"}, 24*time.Hour, nil)
	idleState(s.runnerHandles["alpha"].app)
	idleState(s.runnerHandles["beta"].app)
	s.queueProbe = func(_ context.Context, id string) (ProbeResult, bool) {
		if id == "alpha" {
			return ProbeResult{ProjectID: id, State: QueueEmpty}, true
		}
		return ProbeResult{ProjectID: id, State: QueueRunnable, Runnable: []int{1}}, true
	}
	drain120Start(t, s, "alpha")
	time.Sleep(150 * time.Millisecond)
	s.mu.Lock()
	betaStarted := s.runnerHandles["beta"].started
	s.mu.Unlock()
	if !betaStarted {
		t.Fatalf("confirmed-empty holder must yield immediately: %v", order())
	}
	if betaStarted && s.queueProbe != nil {
		// beta is runnable, so the slot stays with beta (no churn back).
		if got := order(); len(got) != 2 || got[0] != "alpha" || got[1] != "beta" {
			t.Fatalf("the handoff must happen exactly once: %v", got)
		}
	}
}

// TestDrainNoChurnWhenAllEmpty: with every project confirmed empty, an idle
// holder does NOT fast-yield — the fleet must not rotate at watcher rate.
func TestDrainNoChurnWhenAllEmpty(t *testing.T) {
	s, order, _ := drain120Supervisor(t, []string{"alpha", "beta"}, []string{"alpha", "beta"}, time.Hour, nil)
	idleState(s.runnerHandles["alpha"].app)
	idleState(s.runnerHandles["beta"].app)
	s.queueProbe = func(_ context.Context, id string) (ProbeResult, bool) {
		return ProbeResult{ProjectID: id, State: QueueEmpty}, true
	}
	drain120Start(t, s, "alpha")
	time.Sleep(150 * time.Millisecond)
	if got := order(); len(got) != 1 || got[0] != "alpha" {
		t.Fatalf("an all-empty fleet must keep the idle policy, got %v", got)
	}
}

// TestDrainHeldOnRunnableProbe: runnable work re-confirmed on an idle holder
// keeps the slot even past the idle grace — the project is not rotated out
// while it can advance (issue #120: keep active while there is runnable work).
func TestDrainHeldOnRunnableProbe(t *testing.T) {
	s, order, _ := drain120Supervisor(t, []string{"alpha", "beta"}, []string{"alpha", "beta"}, 50*time.Millisecond, nil)
	idleState(s.runnerHandles["alpha"].app)
	idleState(s.runnerHandles["beta"].app)
	s.queueProbe = func(_ context.Context, id string) (ProbeResult, bool) {
		return ProbeResult{ProjectID: id, State: QueueRunnable, Runnable: []int{1}}, true
	}
	drain120Start(t, s, "alpha")
	time.Sleep(250 * time.Millisecond) // 5x the idle grace
	s.mu.Lock()
	betaStarted := s.runnerHandles["beta"].started
	s.mu.Unlock()
	if betaStarted {
		t.Fatalf("runnable holder must keep the slot: %v", order())
	}
}

// TestDrainUnknownProbeKeepsIdlePolicy: an unreachable probe (QueueUnknown)
// never proves exhaustion — the idle grace alone governs the holder's yield.
// The successor project must be reachable to take the slot (issue #118:
// unreachable projects never consume the slot), so beta answers runnable.
func TestDrainUnknownProbeKeepsIdlePolicy(t *testing.T) {
	s, _, _ := drain120Supervisor(t, []string{"alpha", "beta"}, []string{"alpha", "beta"}, 40*time.Millisecond, nil)
	idleState(s.runnerHandles["alpha"].app)
	idleState(s.runnerHandles["beta"].app)
	s.queueProbe = func(_ context.Context, id string) (ProbeResult, bool) {
		if id == "alpha" {
			return ProbeResult{ProjectID: id, State: QueueUnknown}, true
		}
		return ProbeResult{ProjectID: id, State: QueueRunnable, Runnable: []int{1}}, true
	}
	drain120Start(t, s, "alpha")
	time.Sleep(10 * time.Millisecond) // well inside the idle grace
	s.mu.Lock()
	early := s.runnerHandles["beta"].started
	s.mu.Unlock()
	if early {
		t.Fatal("unknown must not fast-yield inside the idle grace")
	}
	time.Sleep(150 * time.Millisecond) // grace expires: idle policy yields
	s.mu.Lock()
	later := s.runnerHandles["beta"].started
	s.mu.Unlock()
	if !later {
		t.Fatal("idle policy must still hand off after the grace")
	}
}

// --- emergency repair preemption (opt-in) ---

func TestRepairPreemptionHandsOffAtSafeBoundary(t *testing.T) {
	s, order, _ := drain120Supervisor(t, []string{"alpha", "beta"}, []string{"alpha", "beta"}, time.Hour, nil)
	s.repairPreempt = true
	incidents := map[string]bool{"alpha": true}
	s.repairProbe = func(id string) bool { return incidents[id] }
	// beta holds the slot (stub blocks => DrainActive); alpha has the open
	// incident, so the slot must hand off to alpha.
	drain120Start(t, s, "beta")
	time.Sleep(150 * time.Millisecond)
	s.mu.Lock()
	alphaStarted := s.runnerHandles["alpha"].started
	s.mu.Unlock()
	if !alphaStarted {
		t.Fatalf("repair incident on alpha must take the slot: %v", order())
	}
}

func TestRepairPreemptionRespectsPause(t *testing.T) {
	s, order, _ := drain120Supervisor(t, []string{"alpha", "beta"}, []string{"alpha", "beta"}, time.Hour, nil)
	s.repairPreempt = true
	incidents := map[string]bool{"alpha": true}
	s.repairProbe = func(id string) bool { return incidents[id] }
	// alpha is explicitly paused: the incident may never bypass the pause.
	if err := s.runnerHandles["alpha"].app.update(func(st *State) { st.Paused = true }); err != nil {
		t.Fatal(err)
	}
	drain120Start(t, s, "beta")
	time.Sleep(150 * time.Millisecond)
	s.mu.Lock()
	alphaStarted := s.runnerHandles["alpha"].started
	betaStarted := s.runnerHandles["beta"].started
	s.mu.Unlock()
	if alphaStarted {
		t.Fatalf("paused project must never be granted: %v", order())
	}
	if !betaStarted {
		t.Fatal("the paused handoff target must not steal the slot")
	}
}

func TestRepairPreemptionDisabledByDefault(t *testing.T) {
	s, order, _ := drain120Supervisor(t, []string{"alpha", "beta"}, []string{"alpha", "beta"}, time.Hour, nil)
	// No repairPreempt/repairProbe wiring: an incident on alpha changes
	// nothing (default-off, documented).
	drain120Start(t, s, "beta")
	time.Sleep(100 * time.Millisecond)
	s.mu.Lock()
	alphaStarted := s.runnerHandles["alpha"].started
	s.mu.Unlock()
	if alphaStarted {
		t.Fatalf("repair preemption must stay default-off: %v", order())
	}
}

func TestRepairPreemptionValidation(t *testing.T) {
	cfg := Config{Projects: []Project{{ID: "alpha", Repo: "owner/alpha"}}}
	cfg.Scheduler.Strategy = "sequential"
	cfg.Scheduler.RepairPreemption = true
	if err := validateScheduler(cfg); err == nil {
		t.Fatal("repair_preemption must be refused outside priority_drain")
	}
	cfg.Scheduler.Strategy = SchedulerPriorityDrain
	if err := validateScheduler(cfg); err != nil {
		t.Fatalf("repair_preemption must be valid under priority_drain: %v", err)
	}
}

// --- acceptance: sequential priority-drain completion order ---

// TestPriorityDrainSequentialCompletion validates the acceptance order: with
// A(priority 10) holding two runnable issues, B(20) and C(30) one each, the
// completion order is A1, A2, B1, C1 — priority_drain does not rotate after
// each issue and drains A's queue before lower-priority work runs. The idle
// grace is a day: only the confirmed-empty probe path can hand off, proving
// the issue #120 revisit logic.
func TestPriorityDrainSequentialCompletion(t *testing.T) {
	remaining := map[string]int{"alpha": 2, "beta": 1, "gamma": 1}
	var mu sync.Mutex
	s, order, _ := drain120Supervisor(t,
		[]string{"alpha", "beta", "gamma"},
		[]string{"alpha", "beta", "gamma"},
		24*time.Hour,
		func(a *App, ctx context.Context, done func(string)) {
			id := a.ctx.ID
			for {
				mu.Lock()
				n := remaining[id]
				mu.Unlock()
				if n == 0 {
					idleState(a) // drained: park idle, let the probe yield
					return
				}
				// Process one issue (simulated safe pipeline work).
				time.Sleep(5 * time.Millisecond)
				mu.Lock()
				remaining[id]--
				mu.Unlock()
				done(id + "-issue")
			}
		})
	s.queueProbe = func(_ context.Context, id string) (ProbeResult, bool) {
		mu.Lock()
		n := remaining[id]
		mu.Unlock()
		if n > 0 {
			return ProbeResult{ProjectID: id, State: QueueRunnable, Runnable: []int{1}}, true
		}
		// A drained project is empty; the holder is only handed off when the
		// next project still has work (no all-empty churn).
		return ProbeResult{ProjectID: id, State: QueueEmpty}, true
	}
	drain120Start(t, s, "alpha")
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if countLabels(order(), "-issue") == 4 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Filter the start markers: completions are the "*-issue" labels.
	var got []string
	for _, l := range order() {
		if strings.Contains(l, "-issue") {
			got = append(got, l)
		}
	}
	want := []string{"alpha-issue", "alpha-issue", "beta-issue", "gamma-issue"}
	if len(got) < 4 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] || got[3] != want[3] {
		t.Fatalf("completion order = %v, want %v", got, want)
	}
}

func countLabels(seq []string, suffix string) int {
	n := 0
	for _, l := range seq {
		if strings.Contains(l, suffix) {
			n++
		}
	}
	return n
}
