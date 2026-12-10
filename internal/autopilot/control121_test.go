package autopilot

// Issue #121: manage repository priorities and scheduler state through CLI
// and Telegram.
//
// Covered here:
//   - durable priority overrides and the scheduler-mode override survive a
//     restart, and invalid input never changes anything;
//   - /priority shows the effective drain order and reorders future
//     selection; /nextproject requests an explicit safe yield; /queue
//     distinguishes blocked vs empty vs unknown with freshness; /scheduler
//     reports and switches the mode at runtime;
//   - a live parallel → priority_drain switch keeps the single-active
//     invariant (extra workers drain at their checkpoints) and switching
//     back restarts them;
//   - switch notifications fire only on an actual slot movement.

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

func control121Config(dir string, projects ...Project) Config {
	cfg := testConfig(dir)
	cfg.Projects = projects
	return cfg
}

// TestControl121RegistryPriorityPersistence: overrides are validated,
// persisted atomically and survive a reload; failures change nothing.
func TestControl121RegistryPriorityPersistence(t *testing.T) {
	cfg := control121Config(t.TempDir(),
		Project{ID: "alpha", Repo: "owner/alpha"},
		Project{ID: "beta", Repo: "owner/beta", Priority: 7},
	)
	reg, err := LoadRegistry(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if p, ok := reg.Priority("alpha"); ok || p != 0 {
		t.Fatal("fresh registry must have no override")
	}
	// Failures: out of range, unknown alias — nothing changes.
	if err := reg.SetPriority("alpha", 1001, false); err == nil {
		t.Fatal("priority 1001 must be refused")
	}
	if err := reg.SetPriority("alpha", -1001, false); err == nil {
		t.Fatal("priority -1001 must be refused")
	}
	if err := reg.SetPriority("ghost", 5, false); err == nil {
		t.Fatal("unknown alias must be refused")
	}
	if _, ok := reg.Priority("alpha"); ok {
		t.Fatal("refused writes must not change anything")
	}
	// Valid write + merged view + reload.
	if err := reg.SetPriority("alpha", 50, false); err != nil {
		t.Fatal(err)
	}
	if p, ok := reg.Priority("alpha"); !ok || p != 50 {
		t.Fatalf("Priority = %d,%v; want 50,true", p, ok)
	}
	view := reg.mergedView()
	for _, p := range view.Projects {
		if p.ID == "alpha" && p.Priority != 50 {
			t.Fatalf("merged view alpha priority = %d; want 50 (override wins)", p.Priority)
		}
		if p.ID == "beta" && p.Priority != 7 {
			t.Fatalf("merged view beta priority = %d; want 7 (configured)", p.Priority)
		}
	}
	reg2, err := LoadRegistry(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if p, ok := reg2.Priority("alpha"); !ok || p != 50 {
		t.Fatalf("reloaded override = %d,%v; want 50,true (survives restart)", p, ok)
	}
	// Explicit reset clears the override.
	if err := reg2.SetPriority("alpha", 0, true); err != nil {
		t.Fatal(err)
	}
	if _, ok := reg2.Priority("alpha"); ok {
		t.Fatal("reset must clear the override")
	}
}

// TestControl121SchedulerModePersistence: only the three documented values
// persist; anything else fails without writing; "" resets to config.
func TestControl121SchedulerModePersistence(t *testing.T) {
	cfg := control121Config(t.TempDir(), Project{ID: "alpha", Repo: "owner/alpha"})
	reg, err := LoadRegistry(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if reg.SchedulerMode() != "" {
		t.Fatal("fresh registry must default to the config strategy")
	}
	if err := reg.SetSchedulerMode("bogus"); err == nil {
		t.Fatal("unknown mode must be refused")
	}
	if reg.SchedulerMode() != "" {
		t.Fatal("refused mode must not write")
	}
	if err := reg.SetSchedulerMode(SchedulerPriorityDrain); err != nil {
		t.Fatal(err)
	}
	reg2, err := LoadRegistry(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if reg2.SchedulerMode() != SchedulerPriorityDrain {
		t.Fatalf("reloaded mode = %q; want priority_drain (survives restart)", reg2.SchedulerMode())
	}
	if err := reg2.SetSchedulerMode(""); err != nil {
		t.Fatal(err)
	}
	if reg2.SchedulerMode() != "" {
		t.Fatal("empty mode must reset to the config strategy")
	}
}

// control121Supervisor builds a routed supervisor with a live registry over
// stub runners, ready for the /priority, /queue and /scheduler commands.
func control121Supervisor(t *testing.T, ids ...string) (*Supervisor, *Registry) {
	t.Helper()
	root := t.TempDir()
	var runners []*App
	for _, id := range ids {
		runners = append(runners, newTestRunner(t, t.TempDir(), id, "owner/"+id))
	}
	s := newTestSupervisor(t, root, runners)
	projects := make([]Project, 0, len(ids))
	for _, id := range ids {
		projects = append(projects, Project{ID: id, Repo: "owner/" + id})
	}
	cfg := control121Config(root, projects...)
	reg, err := LoadRegistry(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.registry = reg
	s.baseStrategy = SchedulerParallel
	return s, reg
}

// TestControl121PriorityCommand: /priority reports the effective drain order,
// validates strictly (unknown alias / malformed int change nothing), reorders
// future selection and resets explicitly. The authorization gate denies
// unauthorized callers before any state changes.
func TestControl121PriorityCommand(t *testing.T) {
	sink := newCaptureSink()
	withCapturedTelegram(t, sink)
	s, reg := control121Supervisor(t, "alpha", "beta", "gamma")
	s.drainPlanner = newDrainPlanner(DrainOrder([]string{"alpha", "beta", "gamma"}, s.priorityFor), time.Hour, true)
	ctx := context.Background()

	// Bare /priority: the effective order — since issue #129 the bare form
	// opens the interactive priority selector, whose menu text carries the
	// same drain-order report the textual bare form used to send.
	rec := withKeypadAPI(t)
	t.Cleanup(func() { resetKeypadsForTest()() })
	if !s.routeRegistryCommand(ctx, 0, "/priority") {
		t.Fatal("/priority must be routed")
	}
	if len(rec.menus()) == 0 || !strings.Contains(rec.lastText(), "Drain order: alpha(prio 0)") || !strings.Contains(rec.lastText(), "beta(prio 0)") {
		t.Fatalf("menu report = %q", rec.lastText())
	}

	// priority-drain order is ASCENDING (lower integer = higher priority), so a
	// negative override moves a project ahead of the zero-priority fleet.
	// Valid override: persisted and reordered for future selection.
	if !s.routeRegistryCommand(ctx, 0, "/priority gamma -40") {
		t.Fatal("/priority <id> <int> must be routed")
	}
	if p, ok := reg.Priority("gamma"); !ok || p != -40 {
		t.Fatalf("gamma override = %d,%v; want -40,true", p, ok)
	}
	s.mu.Lock()
	order := make([]string, len(s.drainPlanner.order))
	copy(order, s.drainPlanner.order)
	s.mu.Unlock()
	if len(order) != 3 || order[0] != "gamma" {
		t.Fatalf("reordered drain order = %v; want gamma first", order)
	}

	// Failures: unknown alias and malformed integers change nothing.
	if !s.routeRegistryCommand(ctx, 0, "/priority ghost 10") {
		t.Fatal("/priority must be routed")
	}
	if _, ok := reg.Priority("ghost"); ok {
		t.Fatal("unknown alias must not create an override")
	}
	if !s.routeRegistryCommand(ctx, 0, "/priority gamma 12abc") {
		t.Fatal("/priority must be routed")
	}
	if p, _ := reg.Priority("gamma"); p != -40 {
		t.Fatalf("malformed priority must not write (got %d)", p)
	}

	// Explicit reset clears the override.
	if !s.routeRegistryCommand(ctx, 0, "/priority gamma reset") {
		t.Fatal("/priority <id> reset must be routed")
	}
	if _, ok := reg.Priority("gamma"); ok {
		t.Fatal("reset must clear the override")
	}

	// Unauthorized caller: the registry-wide gate (route) denies BEFORE any
	// registry command runs — nothing changes.
	s.cfg.AuthorizedUserID = 42
	s.route(ctx, 0, "/priority beta 9")
	if _, ok := reg.Priority("beta"); ok {
		t.Fatal("unauthorized /priority must not change anything")
	}
}

// TestControl121NextProjectYield: /nextproject cancels the current holder
// at a safe checkpoint (documented exec-lease release) and the watcher then
// rotates the slot to the next drain candidate.
func TestControl121NextProjectYield(t *testing.T) {
	sink := newCaptureSink()
	withCapturedTelegram(t, sink)
	s, _, _ := drain120Supervisor(t, []string{"alpha", "beta"}, []string{"alpha", "beta"}, time.Hour, nil)
	s.telegram = NewTelegram("token", 1)
	drain120Start(t, s, "alpha")
	time.Sleep(30 * time.Millisecond)

	if !s.routeRegistryCommand(context.Background(), 0, "/nextproject") {
		t.Fatal("/nextproject must be routed")
	}
	msgs := sink.waitForExact(1, notifyWaitTimeout)
	if !strings.Contains(msgs[0], "Safe yield requested for alpha") || !strings.Contains(msgs[0], "Next candidate: beta") {
		t.Fatalf("yield notice = %q", msgs[0])
	}
	// The watcher rotates the slot to beta once alpha's worker returns (the
	// documented exec-lease release may already have been consumed by then).
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		beta := s.runnerHandles["beta"].started
		s.mu.Unlock()
		if beta {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	s.mu.Lock()
	betaStarted := s.runnerHandles["beta"].started
	alphaStarted := s.runnerHandles["alpha"].started
	s.mu.Unlock()
	if !betaStarted || alphaStarted {
		t.Fatalf("after the safe yield: betaStarted=%v alphaStarted=%v; want exactly beta", betaStarted, alphaStarted)
	}
}

// TestControl121QueueReport: blocked, empty and unknown are ALWAYS distinct,
// counts are only reported when the probe produced them, and freshness is
// shown. Unprobed projects stay "unknown" — never guessed.
func TestControl121QueueReport(t *testing.T) {
	sink := newCaptureSink()
	withCapturedTelegram(t, sink)
	s, _ := control121Supervisor(t, "alpha", "beta", "gamma", "delta")
	now := time.Now()
	snap := NewProbeSnapshot()
	snap.Put(ProbeResult{ProjectID: "alpha", State: QueueRunnable, Runnable: []int{1, 2}, ProbedAt: now.Add(-time.Minute)})
	snap.Put(ProbeResult{ProjectID: "beta", State: QueueEmpty, ProbedAt: now})
	snap.Put(ProbeResult{ProjectID: "gamma", State: QueueUnknown, Reason: "rate limited", ProbedAt: now})
	s.probeSnap = snap
	// delta: deliberately NOT probed.

	if !s.routeRegistryCommand(context.Background(), 0, "/queue") {
		t.Fatal("/queue must be routed")
	}
	msgs := sink.waitForExact(1, notifyWaitTimeout)
	for _, want := range []string{
		"alpha: runnable (2 eligible)",
		"beta: empty",
		"gamma: unknown (rate limited)",
		"delta: unknown (not probed yet)",
	} {
		if !strings.Contains(msgs[0], want) {
			t.Fatalf("queue report %q missing %q", msgs[0], want)
		}
	}
}

// TestControl121SchedulerReport: /scheduler shows the mode, order, active
// project, next candidate and last switch.
func TestControl121SchedulerReport(t *testing.T) {
	sink := newCaptureSink()
	withCapturedTelegram(t, sink)
	s, _ := control121Supervisor(t, "alpha", "beta")
	s.drainPlanner = newDrainPlanner([]string{"alpha", "beta"}, time.Hour, true)
	s.mu.Lock()
	s.runnerHandles = map[string]*runnerHandle{"alpha": {started: true}}
	s.lastSwitch = schedulerSwitch{At: time.Now().UTC(), From: "beta", To: "alpha", Reason: "drain switch"}
	s.mu.Unlock()

	// Since issue #129 the bare /scheduler opens the interactive mode menu,
	// whose text carries the SAME report the textual form used to send.
	rec := withKeypadAPI(t)
	t.Cleanup(func() { resetKeypadsForTest()() })
	if !s.routeRegistryCommand(context.Background(), 0, "/scheduler") {
		t.Fatal("/scheduler must be routed")
	}
	report := rec.lastText()
	for _, want := range []string{"Scheduler: priority_drain", "order: alpha", "active: alpha", "next candidate: beta", "last switch: drain switch"} {
		if !strings.Contains(report, want) {
			t.Fatalf("scheduler report %q missing %q", report, want)
		}
	}

	// Parallel mode reports plainly.
	s2, _ := control121Supervisor(t, "alpha")
	if !s2.routeRegistryCommand(context.Background(), 0, "/scheduler") {
		t.Fatal("/scheduler must be routed")
	}
	if report2 := rec.lastText(); !strings.Contains(report2, "Scheduler: parallel") {
		t.Fatalf("parallel report = %q", report2)
	}
}

// TestControl121ModeSwitchRuntime: a live parallel → priority_drain switch
// keeps the single-active invariant (the extra worker drains at its
// checkpoint), persists through the registry, and switching back restarts
// every registered runner. An invalid mode or a not-running supervisor
// changes nothing that must not change.
func TestControl121ModeSwitchRuntime(t *testing.T) {
	root := t.TempDir()
	cfg := control121Config(root,
		Project{ID: "alpha", Repo: "owner/alpha"},
		Project{ID: "beta", Repo: "owner/beta"},
	)
	reg, err := LoadRegistry(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var started []string
	s := &Supervisor{
		cfg:           cfg,
		runnerHandles: map[string]*runnerHandle{},
		runnerIDs:     map[string]int{},
		drainPoll:     SchedulerPoll{IntervalSeconds: 1, IdleIntervalSeconds: 1, FailureBackoffSeconds: 1},
		baseStrategy:  SchedulerParallel,
		registry:      reg,
		launchWork: func(ctx context.Context, once bool, a *App) error {
			mu.Lock()
			started = append(started, a.ctx.ID)
			mu.Unlock()
			<-ctx.Done()
			return ctx.Err()
		},
	}
	for i, id := range []string{"alpha", "beta"} {
		a := newTestRunner(t, t.TempDir(), id, "owner/"+id)
		s.runnerHandles[id] = &runnerHandle{app: a}
		s.runners = append(s.runners, a)
		s.runnerIDs[id] = i
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.launchMu.Lock()
	s.workCtx = ctx
	s.workWG = new(sync.WaitGroup)
	s.sem = make(chan struct{}, 1)
	s.runnerErrs = make(chan error, 8)
	s.mu.Lock()
	s.startRunnerLocked("alpha", s.runnerHandles["alpha"])
	s.startRunnerLocked("beta", s.runnerHandles["beta"])
	s.mu.Unlock()
	s.launchMu.Unlock()

	// Invalid mode: refused, nothing persisted.
	if err := s.SetSchedulerMode("bogus"); err == nil {
		t.Fatal("invalid mode must be refused")
	}
	if reg.SchedulerMode() != "" {
		t.Fatal("refused mode must not persist")
	}

	// Live switch to exclusive drain: one active project only.
	if err := s.SetSchedulerMode(SchedulerPriorityDrain); err != nil {
		t.Fatal(err)
	}
	if reg.SchedulerMode() != SchedulerPriorityDrain {
		t.Fatalf("persisted mode = %q; want priority_drain", reg.SchedulerMode())
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		betaDone := closed(s.runnerHandles["beta"].done)
		alphaStarted := s.runnerHandles["alpha"].started
		s.mu.Unlock()
		if betaDone && alphaStarted {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	s.mu.Lock()
	betaDone := closed(s.runnerHandles["beta"].done)
	alphaStarted := s.runnerHandles["alpha"].started
	plannerLive := s.drainPlanner != nil
	watcherLive := s.drainWatch
	s.mu.Unlock()
	if !betaDone || !alphaStarted || !plannerLive || !watcherLive {
		t.Fatalf("after drain switch: betaDone=%v alphaStarted=%v planner=%v watcher=%v", betaDone, alphaStarted, plannerLive, watcherLive)
	}

	// Switch back to parallel: the watcher stops and every runner restarts.
	if err := s.SetSchedulerMode(SchedulerParallel); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	betaRestarted := s.runnerHandles["beta"].started && !closed(s.runnerHandles["beta"].done)
	plannerGone := s.drainPlanner == nil
	watcherGone := !s.drainWatch
	s.mu.Unlock()
	if !betaRestarted || !plannerGone || !watcherGone {
		t.Fatalf("after parallel switch: betaRestarted=%v plannerGone=%v watcherGone=%v", betaRestarted, plannerGone, watcherGone)
	}
}

func closed(ch chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// TestControl121ModeSwitchPersistedAppliesOnStart: with the supervisor not
// running, the mode still persists (the operator's setting survives the
// restart) and the live apply reports it plainly.
func TestControl121ModeSwitchPersistedAppliesOnStart(t *testing.T) {
	cfg := control121Config(t.TempDir(), Project{ID: "alpha", Repo: "owner/alpha"})
	reg, err := LoadRegistry(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	s := &Supervisor{cfg: cfg, registry: reg, baseStrategy: SchedulerParallel}
	err = s.SetSchedulerMode(SchedulerPriorityDrain)
	if err == nil || !strings.Contains(err.Error(), "not running") {
		t.Fatalf("stopped supervisor error = %v; want a not-running report", err)
	}
	if reg.SchedulerMode() != SchedulerPriorityDrain {
		t.Fatal("the mode must persist for the next start")
	}
}

// TestControl121SwitchNotification: the switch notice carries the reason,
// the previous holder, the queue state (probe-known only) and the next
// candidate. Dedup is structural: notifySwitch fires only when the slot
// actually moves to another project (the watcher guards from != to).
func TestControl121SwitchNotification(t *testing.T) {
	sink := newCaptureSink()
	withCapturedTelegram(t, sink)
	s, _ := control121Supervisor(t, "alpha", "beta")
	s.drainPlanner = newDrainPlanner([]string{"alpha", "beta"}, time.Hour, true)
	s.probeSnap = NewProbeSnapshot()
	s.probeSnap.Put(ProbeResult{ProjectID: "beta", State: QueueRunnable, Runnable: []int{7, 8, 9}, ProbedAt: time.Now()})

	s.notifySwitch("beta", "alpha", "queue drained")
	msgs := sink.waitForExact(1, notifyWaitTimeout)
	for _, want := range []string{"Slot → beta (queue drained)", "Previous holder: alpha", "3 eligible", "Next candidate: alpha"} {
		if !strings.Contains(msgs[0], want) {
			t.Fatalf("switch notice %q missing %q", msgs[0], want)
		}
	}
}

// TestControl121HelpListsNewCommands: the multi-project help documents the
// new control surface (append-only; the legacy text is never rewritten).
func TestControl121HelpListsNewCommands(t *testing.T) {
	help := supervisorHelp()
	for _, want := range []string{"/priority", "/scheduler", "/queue", "/nextproject"} {
		if !strings.Contains(help, want) {
			t.Fatalf("help missing %q", want)
		}
	}
	if !strings.HasPrefix(help, "Commands (multi-project registry):\n") {
		t.Fatal("help must keep the documented command list header")
	}
}
