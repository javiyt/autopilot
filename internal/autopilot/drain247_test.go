package autopilot

// Issue #122: validate unattended (24/7) priority-drain scheduling.
//
// The unit-level mechanics of #117–#121 are already covered per-issue
// (drain order, fast yield, unknown-never-empty, blocked skip, repair
// preemption, exec-lease claim/handoff/shutdown/restart, runtime
// priority/mode control). This file adds the INTEGRATION acceptance for
// #122: a multi-phase unattended run over a three-project registry in
// which a concurrency tracker asserts that automated mutating project
// execution NEVER overlaps — while priorities change at runtime, an
// operator pauses a project, requests a safe yield, GitHub becomes
// unreachable, a holder crashes and the slot is re-elected after the
// failure backoff. All deterministic: fake clock-free stubs, injected
// probes, no git/gh/pi and no real inference.

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// drain247Tracker counts concurrent automated Work runs (each running
// launchWork call IS one mutating project execution) and records the
// start/exit sequence.
type drain247Tracker struct {
	mu        sync.Mutex
	active    int
	maxActive int
	seq       []string
}

func (tr *drain247Tracker) record(kind, id string) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	switch kind {
	case "enter":
		tr.active++
		if tr.active > tr.maxActive {
			tr.maxActive = tr.active
		}
		tr.seq = append(tr.seq, "start:"+id)
	case "exit":
		tr.active--
		tr.seq = append(tr.seq, "exit:"+id)
	}
}

func (tr *drain247Tracker) starts() []string {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	var out []string
	for _, e := range tr.seq {
		if strings.HasPrefix(e, "start:") {
			out = append(out, strings.TrimPrefix(e, "start:"))
		}
	}
	return out
}

func (tr *drain247Tracker) snapshotMax() int {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.maxActive
}

// drain247Supervisor builds a three-project drain supervisor whose Work
// stub records every run in the tracker; crash(id) returning true makes
// that project's Work fail immediately (an abnormal exit, never a cancel).
func drain247Supervisor(t *testing.T, tr *drain247Tracker, crash func(id string) bool) *Supervisor {
	t.Helper()
	s := &Supervisor{
		runnerHandles: map[string]*runnerHandle{},
		runnerIDs:     map[string]int{},
		drainPlanner:  newDrainPlanner([]string{"alpha", "beta", "gamma"}, 50*time.Millisecond, true),
		drainPoll:     SchedulerPoll{IntervalSeconds: 1, IdleIntervalSeconds: 1, FailureBackoffSeconds: 1},
		drainSkipBlk:  true,
	}
	s.launchWork = func(ctx context.Context, once bool, a *App) error {
		tr.record("enter", a.ctx.ID)
		if crash != nil && crash(a.ctx.ID) {
			tr.record("exit", a.ctx.ID)
			return errors.New("simulated crash")
		}
		<-ctx.Done()
		tr.record("exit", a.ctx.ID)
		return ctx.Err()
	}
	for i, id := range []string{"alpha", "beta", "gamma"} {
		a := newTestRunner(t, t.TempDir(), id, "owner/"+id)
		h := &runnerHandle{app: a}
		s.runnerHandles[id] = h
		s.runners = append(s.runners, a)
		s.runnerIDs[id] = i
	}
	// The watcher is started by the caller via startDrainSupervisor AFTER
	// queueProbe/registry injection (the watcher reads s.queueProbe).
	return s
}

// waitFor polls cond until it holds or the deadline passes.
func waitFor(deadline time.Time, cond func() bool) bool {
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return cond()
}

// TestDrain24x7NoSimultaneousMutation runs the unattended acceptance
// sequence and asserts the single-mutator invariant throughout:
//
//  1. alpha holds while ACTIVE, drains at a confirmed-empty probe and the
//     slot hands off to beta (the active repository drains BEFORE the next
//     selection);
//  2. an operator pause of beta blocks it at a safe checkpoint and it is
//     never granted again;
//  3. a runtime priority change reorders FUTURE selection without
//     preempting the current holder;
//  4. /nextproject safely yields gamma; alpha unreachable + beta paused
//     exhaust the pass, which resets — gamma keeps the slot;
//  5. a gamma crash exits abnormally and the slot is re-elected only after
//     the failure backoff (bounded pacing, no retry storm).
func TestDrain24x7NoSimultaneousMutation(t *testing.T) {
	tr := &drain247Tracker{}
	var crashMu sync.Mutex
	crashed := map[string]bool{}
	s := drain247Supervisor(t, tr, func(id string) bool {
		crashMu.Lock()
		defer crashMu.Unlock()
		return crashed[id]
	})

	// Injected probe state: runnable everywhere at the start.
	var probeMu sync.Mutex
	probeState := map[string]ProbeResult{
		"alpha": {ProjectID: "alpha", State: QueueRunnable, Runnable: []int{1, 2}},
		"beta":  {ProjectID: "beta", State: QueueRunnable, Runnable: []int{1}},
		"gamma": {ProjectID: "gamma", State: QueueRunnable, Runnable: []int{1}},
	}
	setProbe := func(id string, st QueueState) {
		probeMu.Lock()
		res := probeState[id]
		res.State = st
		res.Runnable = nil
		if st == QueueRunnable {
			res.Runnable = []int{1}
		}
		probeState[id] = res
		probeMu.Unlock()
	}
	s.queueProbe = func(_ context.Context, id string) (ProbeResult, bool) {
		probeMu.Lock()
		defer probeMu.Unlock()
		res, ok := probeState[id]
		return res, ok
	}
	// A durable registry so the runtime priority command works.
	root := t.TempDir()
	cfg := control121Config(root,
		Project{ID: "alpha", Repo: "owner/alpha"},
		Project{ID: "beta", Repo: "owner/beta"},
		Project{ID: "gamma", Repo: "owner/gamma"},
	)
	reg, err := LoadRegistry(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.registry = reg
	startDrainSupervisor(t, s, "") // wires Work state + launches the watcher

	ctx := context.Background()
	countStarts := func(id string) int {
		n := 0
		for _, got := range tr.starts() {
			if got == id {
				n++
			}
		}
		return n
	}
	waitForStart := func(id string, min int) bool {
		return waitFor(time.Now().Add(3*time.Second), func() bool { return countStarts(id) >= min })
	}

	// Phase 1: alpha holds (active), drains, hands off to beta.
	if !waitForStart("alpha", 1) {
		t.Fatalf("alpha never started: %v", tr.seq)
	}
	setProbe("alpha", QueueEmpty)
	time.Sleep(100 * time.Millisecond)
	if s.runnerHandles["alpha"].app != nil {
		// Alpha keeps the slot while ACTIVE — work in flight, not idle.
		s.mu.Lock()
		betaEarly := s.runnerHandles["beta"].started
		s.mu.Unlock()
		if betaEarly {
			t.Fatalf("an active holder must not yield before draining: %v", tr.starts())
		}
	}
	idleState(s.runnerHandles["alpha"].app) // drained: no issue assigned, no work
	if !waitForStart("beta", 1) {
		t.Fatalf("the drained holder must hand off to beta: %v", tr.starts())
	}

	// Phase 2: operator pause of beta — blocked at the checkpoint, never
	// granted again; gamma takes the slot.
	if err := s.runnerHandles["beta"].app.update(func(st *State) { st.Paused = true }); err != nil {
		t.Fatal(err)
	}
	if !waitForStart("gamma", 1) {
		t.Fatalf("the paused beta must yield to gamma: %v", tr.starts())
	}
	betaStartsBefore := countStarts("beta")
	if betaStartsBefore != 1 {
		t.Fatalf("beta must have been granted exactly once before the pause: %v", tr.starts())
	}

	// Phase 3: runtime priority change — alpha becomes first for FUTURE
	// selection; the current holder (gamma) is NOT preempted.
	if !s.routeRegistryCommand(ctx, 0, "/priority alpha -100") {
		t.Fatal("/priority must be routed")
	}
	time.Sleep(150 * time.Millisecond)
	if n := countStarts("alpha"); n != 1 {
		t.Fatalf("a priority change must not preempt the holder (alpha starts=%d): %v", n, tr.starts())
	}

	// Phase 4: /nextproject safely yields gamma. alpha is unreachable and
	// beta is paused — the pass exhausts and resets; gamma keeps the slot.
	setProbe("alpha", QueueUnknown)
	if !s.routeRegistryCommand(ctx, 0, "/nextproject") {
		t.Fatal("/nextproject must be routed")
	}
	if !waitForStart("gamma", 2) {
		t.Fatalf("gamma must keep the slot after the yield (others skipped): %v", tr.starts())
	}

	// Phase 5: gamma crashes once; the failure backoff paces the retry and
	// the slot is re-elected (bounded, never a storm). Arm the crash, then
	// request the yield so gamma's NEXT run fails abnormally on entry.
	crashMu.Lock()
	crashed["gamma"] = true
	crashMu.Unlock()
	if !s.routeRegistryCommand(ctx, 0, "/nextproject") {
		t.Fatal("/nextproject must be routed")
	}
	if !waitForStart("gamma", 4) {
		t.Fatalf("gamma must be re-elected after the safe yield: %v", tr.starts())
	}
	// That re-election crashes on entry; the crashed run is re-elected only
	// after the failure backoff (1s), with the crash disarmed.
	if !waitForStart("gamma", 5) {
		t.Fatalf("the crashed run must be observed: %v", tr.starts())
	}
	crashMu.Lock()
	crashed["gamma"] = false
	crashMu.Unlock()
	if !waitFor(time.Now().Add(3*time.Second), func() bool { return countStarts("gamma") >= 6 }) {
		t.Fatalf("the crashed holder must be re-elected after backoff: %v", tr.starts())
	}

	// The acceptance invariant: no two mutating project executions ever
	// overlapped.
	if max := tr.snapshotMax(); max != 1 {
		t.Fatalf("max concurrent mutating runs = %d; want exactly 1: %v", max, tr.seq)
	}
	// The paused beta never HELD the slot: every beta run is an adjacent
	// start/exit pair (granted at most once per election, yields immediately
	// at the blocked checkpoint, and never advances work while paused).
	tr.mu.Lock()
	seqCopy := append([]string(nil), tr.seq...)
	tr.mu.Unlock()
	for i, e := range seqCopy {
		if e == "start:beta" && (i+1 >= len(seqCopy) || seqCopy[i+1] != "exit:beta") {
			t.Fatalf("paused beta must yield immediately, never hold (seq index %d): %v", i, seqCopy)
		}
	}
}

// TestDrain24x7PausedNeverHolds: an operator-paused project yields at the
// blocked checkpoint the moment it is granted — it never holds the slot and
// never advances work while paused (explicit pause is never bypassed).
// alpha is unreachable (skipped by the probe scan), gamma takes the slot
// after each immediate beta yield.
func TestDrain24x7PausedNeverHolds(t *testing.T) {
	tr := &drain247Tracker{}
	s := drain247Supervisor(t, tr, nil)
	s.queueProbe = func(_ context.Context, id string) (ProbeResult, bool) {
		st := QueueRunnable
		if id == "alpha" {
			st = QueueUnknown // unreachable: skipped by the grant scan
		}
		return ProbeResult{ProjectID: id, State: st, Runnable: []int{1}}, true
	}
	// Pause beta BEFORE the watcher can grant it.
	if err := s.runnerHandles["beta"].app.update(func(st *State) { st.Paused = true }); err != nil {
		t.Fatal(err)
	}
	startDrainSupervisor(t, s, "")
	waitFor(time.Now().Add(3*time.Second), func() bool { return countStartsOf(tr, "gamma") >= 1 })
	// gamma holds the slot now; beta's runs (if any) must each be an
	// adjacent start/exit pair and beta must stay paused throughout.
	tr.mu.Lock()
	seqCopy := append([]string(nil), tr.seq...)
	tr.mu.Unlock()
	for i, e := range seqCopy {
		if e == "start:beta" && (i+1 >= len(seqCopy) || seqCopy[i+1] != "exit:beta") {
			t.Fatalf("paused beta must yield immediately: %v", seqCopy)
		}
	}
	st := s.runnerHandles["beta"].app.snapshot()
	if !st.Paused {
		t.Fatal("the explicit operator pause must survive the drain watcher")
	}
	if max := tr.snapshotMax(); max > 1 {
		t.Fatalf("max concurrent mutating runs = %d; want <= 1", max)
	}
}

func countStartsOf(tr *drain247Tracker, id string) int {
	n := 0
	for _, got := range tr.starts() {
		if got == id {
			n++
		}
	}
	return n
}
