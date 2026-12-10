package autopilot

// Priority-drain scheduling (issue #117): deterministic ordering, opt-in
// enforcement, contradictory-limit rejection and legacy preservation.

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// --- validation matrix ---

func TestSchedulerValidationMatrix(t *testing.T) {
	base := func() Config {
		return Config{
			Projects: []Project{{ID: "alpha", Repo: "owner/alpha"}},
		}
	}
	// Absent scheduler is valid legacy.
	if err := validateScheduler(Config{}); err != nil {
		t.Fatalf("absent scheduler must be valid: %v", err)
	}
	// Unknown strategy.
	cfg := base()
	cfg.Scheduler.Strategy = "round-robin"
	if err := validateScheduler(cfg); err == nil {
		t.Fatal("unknown strategy must be rejected")
	}
	// Drain OK (defaults).
	cfg = base()
	cfg.Scheduler.Strategy = SchedulerPriorityDrain
	if err := validateScheduler(cfg); err != nil {
		t.Fatalf("drain with defaults must be valid: %v", err)
	}
	// max_active_projects 2 rejected; explicit 1 accepted.
	cfg.Scheduler.MaxActiveProjects = 2
	if err := validateScheduler(cfg); err == nil {
		t.Fatal("max_active_projects=2 must be rejected")
	}
	cfg.Scheduler.MaxActiveProjects = 1
	if err := validateScheduler(cfg); err != nil {
		t.Fatalf("max_active_projects=1 must be accepted: %v", err)
	}
	// max_parallel > 1 contradicts drain.
	cfg.Workers.MaxParallel = 2
	if err := validateScheduler(cfg); err == nil {
		t.Fatal("max_parallel=2 must contradict drain")
	}
	cfg.Workers.MaxParallel = 0
	// Preemption requires drain.
	cfg2 := Config{Projects: []Project{{ID: "alpha", Repo: "owner/alpha"}}}
	cfg2.Scheduler.Preemption.Enabled = true
	if err := validateScheduler(cfg2); err == nil {
		t.Fatal("preemption without drain must be rejected")
	}
	// max_active_projects outside drain rejected.
	cfg3 := Config{}
	cfg3.Scheduler.MaxActiveProjects = 1
	if err := validateScheduler(cfg3); err == nil {
		t.Fatal("max_active_projects without drain must be rejected")
	}
	// Drain without projects rejected.
	cfg4 := Config{}
	cfg4.Scheduler.Strategy = SchedulerPriorityDrain
	if err := validateScheduler(cfg4); err == nil {
		t.Fatal("drain without a registry must be rejected")
	}
	// Invalid durations.
	cfg5 := base()
	cfg5.Scheduler.Strategy = SchedulerPriorityDrain
	cfg5.Scheduler.Poll.IdleIntervalSeconds = -1
	if err := validateScheduler(cfg5); err == nil {
		t.Fatal("negative poll duration must be rejected")
	}
	cfg5.Scheduler.Poll.IntervalSeconds = maxSchedulerPollSeconds + 1
	if err := validateScheduler(cfg5); err == nil {
		t.Fatal("oversized poll duration must be rejected")
	}
}

// TestSchedulerYAMLOptIn loads a full config through ReadConfig: absent
// section = legacy, present section = validated, contradictory YAML fails.
func TestSchedulerYAMLOptIn(t *testing.T) {
	dir := t.TempDir()
	write := func(body string) (Config, error) {
		path := filepath.Join(dir, "config.yaml")
		content := "state_dir: " + dir + "/state\nmodels:\n  investigate:\n    provider: ollama\n    id: qwen2.5:7b\n  plan:\n    provider: ollama\n    id: qwen2.5:7b\n  implement:\n    provider: ollama\n    id: qwen2.5:7b\n  review:\n    provider: ollama\n    id: qwen2.5:1.5b\n  chat:\n    provider: ollama\n    id: qwen2.5:7b\nallowed_models:\n  - qwen2.5:7b\n  - qwen2.5:1.5b\ntelegram_chat_id: 1\nversion: 1\nprojects:\n  - id: alpha\n    repo: owner/alpha\n  - id: beta\n    repo: owner/beta\n    priority: 5\n" + body
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		return ReadConfig(path)
	}
	cfg, err := write("")
	if err != nil {
		t.Fatalf("legacy fixture must load: %v", err)
	}
	if cfg.Scheduler.Strategy != "" || cfg.Scheduler.drainEnabled() {
		t.Fatalf("absent scheduler must stay legacy: %+v", cfg.Scheduler)
	}
	cfg, err = write("scheduler:\n  strategy: priority_drain\n  max_active_projects: 1\n  preemption:\n    enabled: false\n  poll:\n    interval_seconds: 30\n    idle_interval_seconds: 300\n    failure_backoff_seconds: 60\n  skip_blocked: true\n")
	if err != nil {
		t.Fatalf("drain config must load: %v", err)
	}
	if !cfg.Scheduler.drainEnabled() || !cfg.Scheduler.drainSkipBlocked() {
		t.Fatalf("drain config not honored: %+v", cfg.Scheduler)
	}
	if _, err := write("scheduler:\n  strategy: priority_drain\n  max_active_projects: 3\n"); err == nil {
		t.Fatal("YAML max_active_projects=3 must fail load")
	}
	if _, err := write("scheduler:\n  strategy: priority_drain\nworkers:\n  max_parallel: 4\n"); err == nil {
		t.Fatal("contradictory YAML limits must fail load")
	}
}

// --- drain order semantics ---

func TestDrainOrderSemantics(t *testing.T) {
	prio := map[string]int{"alpha": 0, "beta": 5, "gamma": 0}
	pr := func(id string) int { return prio[id] }
	// Equal priorities keep registry order (stable); lower integer wins.
	got := DrainOrder([]string{"alpha", "beta", "gamma"}, pr)
	want := []string{"alpha", "gamma", "beta"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("order %v want %v", got, want)
		}
	}
	// Reordered registry: equal priorities follow the NEW registry order —
	// deterministic and persisted as registry order (documented choice).
	got = DrainOrder([]string{"gamma", "alpha", "beta"}, pr)
	if got[0] != "gamma" || got[1] != "alpha" || got[2] != "beta" {
		t.Fatalf("reordered registry tie-break wrong: %v", got)
	}
	// Absent priorities default to 0 (backward-compatible baseline).
	cfg := Config{Projects: []Project{{ID: "zeta", Repo: "owner/zeta"}}}
	if got := drainPriorities(cfg)("ghost"); got != 0 {
		t.Fatalf("absent priority must default to 0, got %d", got)
	}
	if got := drainPriorities(cfg)("zeta"); got != 0 {
		t.Fatalf("unset priority field must be 0, got %d", got)
	}
}

// --- planner semantics ---

func TestDrainPlannerIdleReleaseAndBlockedSkip(t *testing.T) {
	now := time.Now()
	// A LONE project never releases (no churn on single-project registries).
	p := newDrainPlanner([]string{"alpha"}, 10*time.Millisecond, true)
	if c := p.Candidate(); c != "alpha" {
		t.Fatalf("first candidate must be highest priority: %q", c)
	}
	if p.Observe("alpha", DrainIdle, now) {
		t.Fatal("lone idle project must keep the slot")
	}
	// With a second project, idle past the threshold releases.
	p2 := newDrainPlanner([]string{"alpha", "beta"}, 10*time.Millisecond, true)
	if p2.Observe("alpha", DrainIdle, now) {
		t.Fatal("first idle observation must not release immediately")
	}
	if !p2.Observe("alpha", DrainIdle, now.Add(20*time.Millisecond)) {
		t.Fatal("idle past the threshold must release when another project exists")
	}
	// Active clears the idle clock.
	p3 := newDrainPlanner([]string{"alpha", "beta"}, 10*time.Millisecond, true)
	p3.Observe("alpha", DrainIdle, now)
	p3.Observe("alpha", DrainActive, now.Add(5*time.Millisecond))
	if p3.Observe("alpha", DrainIdle, now.Add(12*time.Millisecond)) {
		t.Fatal("a resumed project must reset the idle clock")
	}
	// Blocked + skipBlocked releases immediately; skipBlocked=false holds.
	pb := newDrainPlanner([]string{"alpha", "beta"}, time.Hour, true)
	if !pb.Observe("alpha", DrainBlocked, now) {
		t.Fatal("blocked project must yield under the skip policy")
	}
	pb2 := newDrainPlanner([]string{"alpha", "beta"}, time.Hour, false)
	if pb2.Observe("alpha", DrainBlocked, now) {
		t.Fatal("blocked project must hold with the skip policy off")
	}
}

func TestDrainPlannerSkipAndFailurePass(t *testing.T) {
	p := newDrainPlanner([]string{"alpha", "beta", "gamma"}, time.Hour, true)
	p.MarkFailed("alpha")
	if c := p.Candidate(); c != "beta" {
		t.Fatalf("failed project must be skipped: %q", c)
	}
	if h := p.HigherPriority("beta"); h != "" {
		t.Fatalf("skipped project must not preempt: %q", h)
	}
	// Exhausted pass resets (idle polling retries everyone).
	p.MarkFailed("beta")
	p.MarkFailed("gamma")
	if !p.ResetSkipsIfExhausted() {
		t.Fatal("exhausted pass must reset")
	}
	if c := p.Candidate(); c != "alpha" {
		t.Fatalf("fresh pass must restart at the top: %q", c)
	}
	// Partial skips do not reset.
	p.MarkFailed("alpha")
	if p.ResetSkipsIfExhausted() {
		t.Fatal("partial skips must not reset the pass")
	}
}

func TestDrainPlannerPreemption(t *testing.T) {
	p := newDrainPlanner([]string{"alpha", "beta"}, time.Hour, true)
	if h := p.HigherPriority("beta"); h != "alpha" {
		t.Fatalf("beta must be preemptible by alpha: %q", h)
	}
	if h := p.HigherPriority("alpha"); h != "" {
		t.Fatalf("alpha is top priority: %q", h)
	}
	if o := p.Other("alpha"); o != "beta" {
		t.Fatalf("other must be beta: %q", o)
	}
}

// --- supervisor enforcement ---

// drainTestSupervisor builds a Supervisor over stub runners with a stubbed
// Work that blocks until cancelled, recording the start sequence and the
// live-overlap count.
func drainTestSupervisor(t *testing.T, ids []string, order []string, preempt bool) (*Supervisor, func() []string) {
	t.Helper()
	s := &Supervisor{
		runnerHandles: map[string]*runnerHandle{},
		runnerIDs:     map[string]int{},
		drainPlanner:  newDrainPlanner(order, 10*time.Millisecond, true),
		drainPoll:     SchedulerPoll{IntervalSeconds: 1, IdleIntervalSeconds: 1, FailureBackoffSeconds: 1},
		drainPreempt:  preempt,
		drainSkipBlk:  true,
	}
	var mu sync.Mutex
	var seq []string
	s.launchWork = func(ctx context.Context, once bool, a *App) error {
		mu.Lock()
		seq = append(seq, a.ctx.ID)
		mu.Unlock()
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
	return s, orderFn
}

// startDrainSupervisor wires the Work state and launches the watcher.
func startDrainSupervisor(t *testing.T, s *Supervisor, first string) context.CancelFunc {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	s.launchMu.Lock()
	s.workCtx = ctx
	s.workWG = new(sync.WaitGroup)
	s.sem = make(chan struct{}, 1)
	s.runnerErrs = make(chan error, 4)
	s.mu.Lock()
	if first != "" {
		if h, ok := s.runnerHandles[first]; ok {
			s.startRunnerLocked(first, h)
		}
	}
	s.mu.Unlock()
	watch := s.drainPlanner != nil
	s.launchMu.Unlock()
	if watch {
		go s.drainMonitorTick(ctx, 5*time.Millisecond)
	}
	t.Cleanup(func() {
		cancel()
		time.Sleep(30 * time.Millisecond)
	})
	return cancel
}

func TestDrainMonitorSingleActiveInPriorityOrder(t *testing.T) {
	// alpha (priority 0) and beta (priority 5): only alpha runs while it
	// holds work (the stub blocks => DrainActive is never consulted for
	// release; the point is beta never starts concurrently).
	s, order := drainTestSupervisor(t, []string{"beta", "alpha"}, []string{"alpha", "beta"}, false)
	startDrainSupervisor(t, s, "alpha")
	time.Sleep(80 * time.Millisecond)
	s.mu.Lock()
	betaStarted := s.runnerHandles["beta"].started
	s.mu.Unlock()
	if betaStarted {
		t.Fatal("beta must not start while alpha holds the slot")
	}
	if got := order(); len(got) != 1 || got[0] != "alpha" {
		t.Fatalf("only alpha must run, in priority order: %v", got)
	}
}

func TestDrainMonitorIdleHandoff(t *testing.T) {
	// Both projects idle (no assigned issue): after the idle threshold the
	// slot moves alpha -> beta exactly once.
	s, order := drainTestSupervisor(t, []string{"alpha", "beta"}, []string{"alpha", "beta"}, false)
	for _, id := range []string{"alpha", "beta"} {
		if err := s.runnerHandles[id].app.update(func(st *State) { st.Phase = "no_work" }); err != nil {
			t.Fatal(err)
		}
	}
	startDrainSupervisor(t, s, "alpha")
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
		if len(order()) >= 2 {
			break
		}
	}
	got := order()
	if len(got) < 2 || got[0] != "alpha" || got[1] != "beta" {
		t.Fatalf("idle handoff must move alpha -> beta: %v", got)
	}
	// Further rotations are BY DESIGN (bounded idle polling: with the
	// registry idle every project gets the slot in turn); the contract is
	// only that the first handoff follows drain order.
}

func TestDrainMonitorBlockedSkip(t *testing.T) {
	// alpha is PAUSED (blocked): under the skip policy it yields immediately
	// and beta runs.
	s, order := drainTestSupervisor(t, []string{"alpha", "beta"}, []string{"alpha", "beta"}, false)
	if err := s.runnerHandles["alpha"].app.update(func(st *State) { st.Paused = true }); err != nil {
		t.Fatal(err)
	}
	startDrainSupervisor(t, s, "alpha")
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
		if len(order()) >= 2 {
			break
		}
	}
	got := order()
	if len(got) < 2 || got[0] != "alpha" || got[1] != "beta" {
		t.Fatalf("blocked alpha must yield to beta: %v", got)
	}
}

func TestDrainMonitorPreemption(t *testing.T) {
	// beta holds the slot; alpha (higher priority) is registered. With
	// preemption ON, beta is released at the next checkpoint and alpha runs.
	s, order := drainTestSupervisor(t, []string{"alpha", "beta"}, []string{"alpha", "beta"}, true)
	startDrainSupervisor(t, s, "beta")
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
		if len(order()) >= 2 {
			break
		}
	}
	got := order()
	if len(got) < 2 || got[0] != "beta" || got[1] != "alpha" {
		t.Fatalf("preemption must hand the slot to alpha: %v", got)
	}
	// Preemption OFF: beta keeps the slot.
	s2, order2 := drainTestSupervisor(t, []string{"alpha", "beta"}, []string{"alpha", "beta"}, false)
	startDrainSupervisor(t, s2, "beta")
	time.Sleep(80 * time.Millisecond)
	s2.mu.Lock()
	betaStarted := s2.runnerHandles["beta"].started
	alphaStarted := s2.runnerHandles["alpha"].started
	s2.mu.Unlock()
	if !betaStarted || alphaStarted || len(order2()) != 1 {
		t.Fatalf("preemption off must keep the holder: beta=%v alpha=%v seq=%v", betaStarted, alphaStarted, order2())
	}
}

// TestDrainAbsentPreservesLegacy: without a drain planner the Supervisor
// keeps the legacy behavior (every registered runner starts).
func TestDrainAbsentPreservesLegacy(t *testing.T) {
	s, order := drainTestSupervisor(t, []string{"alpha", "beta"}, nil, false)
	s.drainPlanner = nil // legacy
	startDrainSupervisor(t, s, "")
	// Legacy mode runs runners in parallel (max_parallel): widen the test
	// semaphore, then emulate Work's sweep directly.
	s.launchMu.Lock()
	s.sem = make(chan struct{}, 2)
	s.mu.Lock()
	for id, h := range s.runnerHandles {
		if !h.started {
			s.startRunnerLocked(id, h)
		}
	}
	s.mu.Unlock()
	s.launchMu.Unlock()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
		if len(order()) >= 2 {
			break
		}
	}
	if len(order()) != 2 {
		t.Fatalf("legacy mode must start every runner: %v", order())
	}
}

func TestDrainMonitorQueueProbeSkipsBlocked(t *testing.T) {
	// alpha (higher priority) has a BLOCKED queue; beta is independent and
	// runnable. With the queue probe wired, the slot goes to beta.
	s, order := drainTestSupervisor(t, []string{"alpha", "beta"}, []string{"alpha", "beta"}, false)
	s.queueProbe = func(ctx context.Context, id string) (ProbeResult, bool) {
		if id == "alpha" {
			return ProbeResult{ProjectID: id, State: QueueBlocked}, true
		}
		return ProbeResult{ProjectID: id, State: QueueRunnable}, true
	}
	startDrainSupervisor(t, s, "")
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
		if len(order()) >= 1 {
			break
		}
	}
	got := order()
	if len(got) != 1 || got[0] != "beta" {
		t.Fatalf("blocked alpha must yield to runnable beta: %v", got)
	}
	// A failing probe (ok=false) never blocks: alpha takes the slot.
	s2, order2 := drainTestSupervisor(t, []string{"alpha", "beta"}, []string{"alpha", "beta"}, false)
	s2.queueProbe = func(ctx context.Context, id string) (ProbeResult, bool) {
		return ProbeResult{}, false
	}
	startDrainSupervisor(t, s2, "")
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
		if len(order2()) >= 1 {
			break
		}
	}
	if got := order2(); len(got) != 1 || got[0] != "alpha" {
		t.Fatalf("no-result probe must not block: %v", got)
	}
}
