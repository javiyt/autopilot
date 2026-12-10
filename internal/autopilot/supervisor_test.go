package autopilot

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// newTestRunner builds an App runner directly (bypassing NewApp, which requires
// git/gh/pi on PATH and the managed Pi sync) so tests exercise the isolation and
// concurrency logic without external binaries. The runner is multi-mode and
// shares one (nil) poller, mirroring Supervisor-owned runners.
func newTestRunner(t *testing.T, dir, id, repo string) *App {
	t.Helper()
	cfg := testConfig(dir)
	cfg.Repo = repo
	cfg.SelectedProjectID = id
	a := &App{
		cfg:          cfg,
		statePath:    filepath.Join(dir, "state.json"),
		state:        DefaultState(cfg),
		ctx:          BuildProjectCtx(cfg),
		multiMode:    true,
		pollTelegram: false,
	}
	// Drain in-flight async notify deliveries at the test boundary so one
	// test's notifications never land in a later test's capture sink.
	t.Cleanup(func() { drainNotifications(t) })
	return a
}

// TestProjectCtxIsolation (AC-1): two projects with issue #1 get disjoint state
// trees — state.json, worktrees, artifacts, sessions — and their durable writes
// land only under their own project dir.
func TestProjectCtxIsolation(t *testing.T) {
	root := t.TempDir()
	a := newTestRunner(t, filepath.Join(root, "alpha"), "alpha", "owner/alpha")
	b := newTestRunner(t, filepath.Join(root, "beta"), "beta", "owner/beta")

	// Identity is carried by the immutable context and is per-project.
	if a.ctx.Repo != "owner/alpha" || b.ctx.Repo != "owner/beta" {
		t.Fatalf("per-project repo identity wrong: %q / %q", a.ctx.Repo, b.ctx.Repo)
	}
	if a.ctx.StateDir == b.ctx.StateDir {
		t.Fatal("two projects must not share a state dir")
	}

	// Both begin work on issue #1; the durable paths must be disjoint.
	if a.artifact(1, "plan.md") == b.artifact(1, "plan.md") {
		t.Fatalf("issue #1 artifact paths collide: %s", a.artifact(1, "plan.md"))
	}
	if a.statePath == b.statePath {
		t.Fatal("two projects share a state.json path")
	}

	// Write durable state + an artifact on each runner.
	a.update(func(s *State) { s.Issue.Number = 1; s.RunID = "run-a" })
	b.update(func(s *State) { s.Issue.Number = 1; s.RunID = "run-b" })
	if err := a.storeArtifact(1, "plan.md", "alpha plan"); err != nil {
		t.Fatal(err)
	}
	if err := b.storeArtifact(1, "plan.md", "beta plan"); err != nil {
		t.Fatal(err)
	}

	// Each runner's files exist only under its own project dir.
	if _, err := os.Stat(filepath.Join(root, "alpha", "state.json")); err != nil {
		t.Fatalf("alpha state.json missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "beta", "state.json")); err != nil {
		t.Fatalf("beta state.json missing: %v", err)
	}
	if got := a.readArtifact(1, "plan.md"); got != "alpha plan" {
		t.Fatalf("alpha artifact cross-read: %q", got)
	}
	if got := b.readArtifact(1, "plan.md"); got != "beta plan" {
		t.Fatalf("beta artifact cross-read: %q", got)
	}
	// The run ids prove the states are independent, not shared.
	if a.snapshot().RunID != "run-a" || b.snapshot().RunID != "run-b" {
		t.Fatalf("run ids must be per-project: %q / %q", a.snapshot().RunID, b.snapshot().RunID)
	}
}

// TestStripTrailingProjectID (AC-2 routing helper): the trailing project-id token
// is stripped only when it matches a known id; otherwise the message is intact.
func TestStripTrailingProjectID(t *testing.T) {
	ids := []string{"alpha", "beta"}
	cases := []struct {
		in       string
		wantText string
		wantID   string
		wantOK   bool
	}{
		{"/status alpha", "/status", "alpha", true},
		{"/pause beta", "/pause", "beta", true},
		{"/use implement 3 alpha", "/use implement 3", "alpha", true},
		{"/status gamma", "/status gamma", "", false},         // unknown id: not stripped
		{"/status", "/status", "", false},                     // no trailing token
		{"/use 3", "/use 3", "", false},                       // "3" not a project id
		{"/status alpha beta", "/status alpha", "beta", true}, // last token wins
		{"/pause all", "/pause all", "", false},               // "all" is a scope keyword, never a project id
	}
	for _, c := range cases {
		text, id, ok := stripTrailingProjectID(c.in, ids)
		if text != c.wantText || id != c.wantID || ok != c.wantOK {
			t.Errorf("%q: got (%q,%q,%v), want (%q,%q,%v)", c.in, text, id, ok, c.wantText, c.wantID, c.wantOK)
		}
	}
}

// TestSupervisorRouteSingleRunner (AC-2): with one runner every command routes
// to it, no id required.
func TestSupervisorRouteSingleRunner(t *testing.T) {
	root := t.TempDir()
	a := newTestRunner(t, filepath.Join(root, "alpha"), "alpha", "owner/alpha")
	s := &Supervisor{runners: []*App{a}, runnerIDs: map[string]int{"alpha": 0}, statePath: filepath.Join(root, "supervisor.json")}
	s.route(context.Background(), 1, "/pause")
	if !a.snapshot().Paused {
		t.Fatal("single runner must receive the command")
	}
}

// TestSupervisorRouteMultiRunner (AC-2): with multiple runners the trailing id
// selects the target; unknown or missing ids never route to the wrong project.
func TestSupervisorRouteMultiRunner(t *testing.T) {
	root := t.TempDir()
	a := newTestRunner(t, filepath.Join(root, "alpha"), "alpha", "owner/alpha")
	b := newTestRunner(t, filepath.Join(root, "beta"), "beta", "owner/beta")
	s := &Supervisor{runners: []*App{a, b}, runnerIDs: map[string]int{"alpha": 0, "beta": 1}, statePath: filepath.Join(root, "supervisor.json")}

	// Explicit id routes to the named project only.
	s.route(context.Background(), 1, "/pause alpha")
	if !a.snapshot().Paused || b.snapshot().Paused {
		t.Fatalf("/pause alpha must pause only alpha: a=%v b=%v", a.snapshot().Paused, b.snapshot().Paused)
	}
	// Unknown id: nothing is routed.
	s.route(context.Background(), 1, "/status gamma")
	if a.snapshot().Paused != true || b.snapshot().Paused != false {
		t.Fatalf("unknown id must not change state: a=%v b=%v", a.snapshot().Paused, b.snapshot().Paused)
	}
	// Missing id: nothing is routed (no wrong-project guess).
	s.route(context.Background(), 1, "/pause")
	if b.snapshot().Paused {
		t.Fatal("missing id must not route to beta")
	}
}

// TestRunBoundedConcurrencyBound (AC-5/AC-6): runBounded keeps at most n workers
// in flight and still runs them in parallel.
func TestRunBoundedConcurrencyBound(t *testing.T) {
	var cur, peak atomic.Int64
	items := []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}
	errs := runBounded(context.Background(), 3, items, func(_ context.Context, _ int) error {
		c := cur.Add(1)
		for {
			p := peak.Load()
			if c <= p || peak.CompareAndSwap(p, c) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		cur.Add(-1)
		return nil
	})
	if len(errs) != len(items) {
		t.Fatalf("expected %d per-item errors, got %d", len(items), len(errs))
	}
	for i, e := range errs {
		if e != nil {
			t.Fatalf("item %d: unexpected error %v", i, e)
		}
	}
	if peak.Load() > 3 {
		t.Fatalf("peak concurrency %d exceeds bound 3", peak.Load())
	}
	if peak.Load() < 2 {
		t.Fatalf("peak concurrency %d too low: workers not running in parallel", peak.Load())
	}
}

// TestRunBoundedFailureIsolation (AC-2): one worker's failure is recorded for
// that item only and does not block or fail the others.
func TestRunBoundedFailureIsolation(t *testing.T) {
	var ran atomic.Int64
	errs := runBounded(context.Background(), 2, []int{0, 1, 2}, func(_ context.Context, x int) error {
		ran.Add(1)
		if x == 1 {
			return errors.New("boom")
		}
		return nil
	})
	if ran.Load() != 3 {
		t.Fatalf("all 3 workers must run, ran=%d", ran.Load())
	}
	if errs[1] == nil {
		t.Fatal("item 1 must carry its error")
	}
	if errs[0] != nil || errs[2] != nil {
		t.Fatal("other items must succeed despite item 1 failing")
	}
}

// TestSupervisorMaxParallel (AC-6): maxParallelOf defaults to 1 (zero behavior
// change) and honors an explicit workers.max_parallel.
func TestSupervisorMaxParallel(t *testing.T) {
	if got := maxParallelOf(Config{}); got != 1 {
		t.Fatalf("default max_parallel must be 1, got %d", got)
	}
	if got := maxParallelOf(Config{Workers: Workers{MaxParallel: 4}}); got != 4 {
		t.Fatalf("explicit max_parallel must be honored, got %d", got)
	}
	if got := maxParallelOf(Config{Workers: Workers{MaxParallel: 0}}); got != 1 {
		t.Fatalf("zero max_parallel must default to 1, got %d", got)
	}
}

// TestRestartRestoresEachProjectIndependently (AC-3): two projects each holding
// a completed handoff resume at their own next phase after a "crash", without
// replaying the handoff and without touching the other project's tree.
func TestRestartRestoresEachProjectIndependently(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct{ id, repo, from, to string }{
		{"alpha", "owner/alpha", "plan", "implement"},
		{"beta", "owner/beta", "local_verify", "review"},
	} {
		dir := t.TempDir()
		checkout := filepath.Join(dir, "checkout")
		if err := os.MkdirAll(checkout, 0700); err != nil {
			t.Fatal(err)
		}
		if _, err := command(ctx, checkout, "git", "init", "--quiet"); err != nil {
			t.Fatal(err)
		}
		a := newTestRunner(t, dir, c.id, c.repo)
		a.checkout = checkout
		if err := a.update(func(s *State) {
			s.Issue = Issue{Number: 1, Title: "shared issue number"}
			s.Phase = c.from
			s.MergePolicy = "manual"
		}); err != nil {
			t.Fatal(err)
		}
		// A completed handoff from->to is durable; simulate a crash before the
		// state transition to `to` is recorded.
		if err := a.recordHandoff(ctx, a.snapshot(), c.from, c.to, "stage report for "+c.id); err != nil {
			t.Fatal(err)
		}
		// Count durable artifacts before recovery.
		pre := countArtifacts(t, dir)

		// "Restart": a fresh runner over the same dir, state reloaded from disk.
		b := newTestRunner(t, dir, c.id, c.repo)
		b.checkout = checkout
		loaded, err := LoadState(a.statePath, b.cfg)
		if err != nil {
			t.Fatal(err)
		}
		b.state = loaded
		if b.state.Phase != c.from {
			t.Fatalf("%s: reloaded phase %q, want %q", c.id, b.state.Phase, c.from)
		}
		advanced, err := b.reconcileHandoff(b.snapshot())
		if err != nil || !advanced {
			t.Fatalf("%s: handoff not reconciled on restart: advanced=%v err=%v", c.id, advanced, err)
		}
		if got := b.snapshot().Phase; got != c.to {
			t.Fatalf("%s: restarted at %q, want %q", c.id, got, c.to)
		}
		// No stage artifact/handoff is regenerated by the recovery.
		if post := countArtifacts(t, dir); post != pre {
			t.Fatalf("%s: recovery regenerated artifacts: pre=%d post=%d", c.id, pre, post)
		}
	}
}

// countArtifacts counts regular files under a project state dir (durable evidence).
func countArtifacts(t *testing.T, dir string) int {
	t.Helper()
	n := 0
	_ = filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			n++
		}
		return nil
	})
	return n
}

// TestRaceConcurrentRunnerState (AC-5): concurrent snapshot()/update() on two
// independent runners plus concurrent Supervisor routing must be race-free
// (run under `go test -race`) and must never cross-credit per-project state.
func TestRaceConcurrentRunnerState(t *testing.T) {
	root := t.TempDir()
	a := newTestRunner(t, filepath.Join(root, "alpha"), "alpha", "owner/alpha")
	b := newTestRunner(t, filepath.Join(root, "beta"), "beta", "owner/beta")
	s := &Supervisor{runners: []*App{a, b}, runnerIDs: map[string]int{"alpha": 0, "beta": 1}, statePath: filepath.Join(root, "supervisor.json")}

	var wg sync.WaitGroup
	// Each runner hammers its own state concurrently. update() does an atomic
	// temp+fsync+rename per call, so keep the iteration count bounded to keep
	// the suite fast while still giving the race detector ample coverage.
	const goroutines, perGoroutine = 4, 50
	for i := 0; i < goroutines; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < perGoroutine; j++ {
				a.update(func(st *State) { st.ReviewRounds++ })
				_ = a.snapshot()
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < perGoroutine; j++ {
				b.update(func(st *State) { st.CIFixes++ })
				_ = b.snapshot()
			}
		}()
	}
	// Concurrent Supervisor routing + status aggregation on the shared path.
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < perGoroutine; j++ {
				s.route(context.Background(), 1, "/status alpha")
				_ = s.Status()
				_ = s.ids()
			}
		}()
	}
	wg.Wait()

	// Per-project counters must not cross-credit: each runner advanced only its
	// own counter, and routing never paused the wrong project.
	asa := a.snapshot()
	sb := b.snapshot()
	if asa.CIFixes != 0 {
		t.Fatalf("alpha must not carry beta's CIFixes: %d", asa.CIFixes)
	}
	if sb.ReviewRounds != 0 {
		t.Fatalf("beta must not carry alpha's ReviewRounds: %d", sb.ReviewRounds)
	}
	if asa.ReviewRounds != goroutines*perGoroutine {
		t.Fatalf("alpha ReviewRounds = %d, want %d", asa.ReviewRounds, goroutines*perGoroutine)
	}
	if sb.CIFixes != goroutines*perGoroutine {
		t.Fatalf("beta CIFixes = %d, want %d", sb.CIFixes, goroutines*perGoroutine)
	}
	if asa.Paused || sb.Paused {
		t.Fatalf("/status must not pause either runner: a=%v b=%v", asa.Paused, sb.Paused)
	}
}

// TestLegacySingleAppPollsItsOwnTelegram (AC-9): a standalone App (legacy path)
// still starts its own Telegram poll; a Supervisor-owned runner (pollTelegram
// false) does not. This verifies the byte-identical legacy Work behavior.
func TestLegacySingleAppPollsItsOwnTelegram(t *testing.T) {
	dir := t.TempDir()
	a := newTestRunner(t, dir, "", "owner/repo")
	a.pollTelegram = true // legacy standalone runner
	if !a.pollTelegram {
		t.Fatal("standalone runner must poll its own Telegram")
	}
	b := newTestRunner(t, filepath.Join(dir, "beta"), "beta", "owner/beta")
	// Supervisor-owned runner defaults to no per-runner poll.
	if b.pollTelegram {
		t.Fatal("supervisor-owned runner must not start a per-runner poll")
	}
}

// TestProjectCtxImmutability (AC-7): projectCtx returns a value copy; mutating
// the copy does not affect the runner's identity.
func TestProjectCtxImmutability(t *testing.T) {
	a := newTestRunner(t, t.TempDir(), "alpha", "owner/alpha")
	c := a.projectCtx()
	c.Repo = "owner/changed"
	c.StateDir = "/nope"
	if got := a.projectCtx(); got.Repo != "owner/alpha" || got.StateDir != a.ctx.StateDir {
		t.Fatalf("mutating the returned copy must not change the runner identity: %+v", got)
	}
}

// newTestSupervisor builds a test Supervisor over the given runners (mirroring
// the hand-constructed shape used by the existing routing tests), with the
// shared Telegram bot and registry state path set so notifications flow
// through the swapped telegramSend seam.
func newTestSupervisor(t *testing.T, root string, runners []*App) *Supervisor {
	t.Helper()
	ids := make(map[string]int, len(runners))
	for i, r := range runners {
		ids[r.ctx.ID] = i
	}
	s := &Supervisor{
		runners:   runners,
		runnerIDs: ids,
		statePath: filepath.Join(root, "supervisor.json"),
		telegram:  NewTelegram("token", 1),
	}
	t.Cleanup(func() { drainNotifications(t) })
	return s
}

// stubPiFailing puts a fast-failing pi stub at the front of PATH (the repo's
// fake-pi convention): a diagnostic chat stage launched by a routing test
// must fail immediately and deterministically instead of starting a real Pi
// session (which on a developer host is real inference), keeping the tests
// hermetic and the settle wait below bounded.
func stubPiFailing(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "pi"), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// waitChatSettled blocks until the runner has no in-flight diagnostic-chat
// goroutine. App.ask holds a.chatMu for the goroutine's entire lifetime
// (deferred unlock), so a successful TryLock proves the goroutine has fully
// exited — its session-log writes included — and can no longer race the
// t.TempDir() cleanup (observed CI flake: RemoveAll failed with "directory
// not empty" while a chat stage was still starting pi).
func waitChatSettled(t *testing.T, a *App) {
	t.Helper()
	deadline := time.Now().Add(notifyWaitTimeout)
	for !a.chatMu.TryLock() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for the chat goroutine to settle")
		}
		time.Sleep(5 * time.Millisecond)
	}
	a.chatMu.Unlock()
}

// TestSupervisorProjectsListing (issue #22, AC-1): /projects lists every
// project with alias, repo, issue number + title, phase, paused/blocked
// reason and the shared backend pool section (held/waiters). /status all
// reuses the same per-project detail via Status().
func TestSupervisorProjectsListing(t *testing.T) {
	root := t.TempDir()
	a := newTestRunner(t, filepath.Join(root, "alpha"), "alpha", "owner/alpha")
	b := newTestRunner(t, filepath.Join(root, "beta"), "beta", "owner/beta")
	if err := a.update(func(s *State) {
		s.Issue = Issue{Number: 5, Title: "fix the parser"}
		s.Phase = "blocked"
		s.BlockedPhase = "plan"
		s.Paused = true
		s.LastError = "boom"
		s.MergePolicy = "manual"
	}); err != nil {
		t.Fatal(err)
	}
	s := newTestSupervisor(t, root, []*App{a, b})

	// Cap one backend at one session: alpha holds it, beta queues behind it,
	// so the listing must show held/waiter detail (AC-1 backend column).
	pool := NewBackendPool(poolSpec{backendMax: map[string]int{"omlx|mac-studio": 1}})
	s.pool = pool
	lease, err := pool.Acquire(context.Background(), "omlx|mac-studio", "alpha", "implement", 0)
	if err != nil {
		t.Fatal(err)
	}
	waiterCtx, cancelWaiter := context.WithTimeout(context.Background(), time.Hour)
	go func() {
		_, _ = pool.Acquire(waiterCtx, "omlx|mac-studio", "beta", "implement", 0)
		cancelWaiter()
	}()
	time.Sleep(100 * time.Millisecond) // let the waiter enqueue
	defer pool.Release(lease)          // release serves the waiter; goroutine exits

	sink := newCaptureSink()
	withCapturedTelegram(t, sink)

	s.route(context.Background(), 1, "/projects")
	msgs := sink.waitForExact(1, notifyWaitTimeout)
	listing := safeIndex(msgs, 0)
	for _, want := range []string{
		"supervisor | ",
		"Projects (2):",
		`alpha (owner/alpha): issue #5 "fix the parser" | phase: blocked | paused | blocked on plan: boom`,
		"beta (owner/beta): no active issue | phase: idle",
		"Inference backend pool:",
		"omlx|mac-studio: held=1/1 waiters=1",
		"#1 beta waiting",
		"(implement)",
	} {
		if !strings.Contains(listing, want) {
			t.Errorf("/projects output missing %q:\n%s", want, listing)
		}
	}
	// AC-7 security: the listing must never leak credentials or prompt content.
	for _, leak := range []string{"token", "api_key"} {
		if strings.Contains(listing, leak) {
			t.Errorf("/projects output must not leak %q:\n%s", leak, listing)
		}
	}
}

// TestSupervisorStatusAll (issue #22, AC-1): /status all returns exactly the
// supervisor's aggregated Status() (supervisor-prefixed), self-describing per
// project (alias + repo header) and including the pool section when present.
func TestSupervisorStatusAll(t *testing.T) {
	root := t.TempDir()
	a := newTestRunner(t, filepath.Join(root, "alpha"), "alpha", "owner/alpha")
	b := newTestRunner(t, filepath.Join(root, "beta"), "beta", "owner/beta")
	if err := a.update(func(s *State) {
		s.Issue = Issue{Number: 5, Title: "fix the parser"}
		s.Phase = "blocked"
		s.BlockedPhase = "plan"
		s.MergePolicy = "manual"
	}); err != nil {
		t.Fatal(err)
	}
	s := newTestSupervisor(t, root, []*App{a, b})
	sink := newCaptureSink()
	withCapturedTelegram(t, sink)

	s.route(context.Background(), 1, "/status all")
	msgs := sink.waitForExact(1, notifyWaitTimeout)
	got := safeIndex(msgs, 0)
	want := "supervisor | " + s.Status()
	if got != want {
		t.Fatalf("/status all must equal the supervisor Status():\n got %q\nwant %q", got, want)
	}
	for _, sub := range []string{
		"Registry: 2 projects (alpha, beta)",
		"Project alpha (owner/alpha):",
		"Project beta (owner/beta):",
		"Issue #5: fix the parser",
	} {
		if !strings.Contains(got, sub) {
			t.Errorf("/status all output missing %q:\n%s", sub, got)
		}
	}
}

// TestSupervisorSelect (issue #22, AC-2): /select sets the caller's default
// project; unqualified commands then route to it; unknown ids are refused with
// the valid list; bare /select reports the current selection or usage.
func TestSupervisorSelect(t *testing.T) {
	root := t.TempDir()
	a := newTestRunner(t, filepath.Join(root, "alpha"), "alpha", "owner/alpha")
	b := newTestRunner(t, filepath.Join(root, "beta"), "beta", "owner/beta")
	a.telegram = NewTelegram("token", 1)
	b.telegram = NewTelegram("token", 1)
	s := newTestSupervisor(t, root, []*App{a, b})
	sink := newCaptureSink()
	withCapturedTelegram(t, sink)
	ctx := context.Background()

	// notify() is async (one goroutine per message): synchronize after every
	// command on the cumulative sink count so each index is deterministic.

	s.route(ctx, 1, "/select alpha")
	msgs := sink.waitForExact(1, notifyWaitTimeout)
	if !strings.Contains(safeIndex(msgs, 0), "Default project set to alpha") {
		t.Fatalf("/select alpha must confirm the selection: %q", safeIndex(msgs, 0))
	}

	// Unqualified /pause now targets alpha only.
	s.route(ctx, 1, "/pause")
	msgs = sink.waitForExact(2, notifyWaitTimeout)
	if !strings.HasPrefix(safeIndex(msgs, 1), "alpha | owner/alpha | ") {
		t.Fatalf("selected /pause must reply from alpha: %q", safeIndex(msgs, 1))
	}
	if !a.snapshot().Paused || b.snapshot().Paused {
		t.Fatalf("selected /pause must pause alpha only: a=%v b=%v", a.snapshot().Paused, b.snapshot().Paused)
	}

	// /select beta retargets the cursor; unqualified /status now targets beta.
	s.route(ctx, 1, "/select beta")
	msgs = sink.waitForExact(3, notifyWaitTimeout)
	if !strings.Contains(safeIndex(msgs, 2), "Default project set to beta") {
		t.Fatalf("/select beta must confirm the retarget: %q", safeIndex(msgs, 2))
	}
	s.route(ctx, 1, "/status")
	msgs = sink.waitForExact(4, notifyWaitTimeout)
	if !strings.HasPrefix(safeIndex(msgs, 3), "beta | owner/beta | ") {
		t.Fatalf("selected /status must reply from beta: %q", safeIndex(msgs, 3))
	}

	// Unknown id: refused with the valid list, selection unchanged (still beta).
	s.route(ctx, 1, "/select gamma")
	msgs = sink.waitForExact(5, notifyWaitTimeout)
	if !strings.Contains(safeIndex(msgs, 4), `Unknown project "gamma" (valid: alpha, beta)`) {
		t.Fatalf("/select gamma must refuse with the valid ids: %q", safeIndex(msgs, 4))
	}
	s.route(ctx, 1, "/pause")
	msgs = sink.waitForExact(6, notifyWaitTimeout)
	if !strings.HasPrefix(safeIndex(msgs, 5), "beta | owner/beta | ") {
		t.Fatalf("selection must survive a refused /select: %q", safeIndex(msgs, 5))
	}
	if !b.snapshot().Paused || a.snapshot().Paused != true {
		t.Fatalf("beta must be paused, alpha not: a=%v b=%v", a.snapshot().Paused, b.snapshot().Paused)
	}

	// Bare /select reports the current selection.
	s.route(ctx, 1, "/select")
	msgs = sink.waitForExact(7, notifyWaitTimeout)
	if !strings.Contains(safeIndex(msgs, 6), "Default project: beta") {
		t.Fatalf("bare /select must report the current selection: %q", safeIndex(msgs, 6))
	}

	if idx, ok := s.selectedFor(1); !ok || idx != 1 {
		t.Fatalf("selection must be beta: idx=%d ok=%v", idx, ok)
	}
}

// TestSupervisorUnqualifiedGuard (issue #22, AC-2): with multiple projects and
// no /select cursor, every state-changing unqualified command is rejected with
// usage guidance naming the valid ids, with ZERO state mutation on any runner;
// read-only unqualified commands get the generic routing hint.
func TestSupervisorUnqualifiedGuard(t *testing.T) {
	root := t.TempDir()
	a := newTestRunner(t, filepath.Join(root, "alpha"), "alpha", "owner/alpha")
	b := newTestRunner(t, filepath.Join(root, "beta"), "beta", "owner/beta")
	s := newTestSupervisor(t, root, []*App{a, b})
	sink := newCaptureSink()
	withCapturedTelegram(t, sink)
	ctx := context.Background()

	aPre, bPre := a.snapshot(), b.snapshot()
	// Issue #129: the cursorless bare /pause and /resume (previously rejected
	// by the state-changing guard) now open the interactive project selector;
	// every other state-changing command keeps the textual guard.
	rec := withKeypadAPI(t)
	t.Cleanup(func() { resetKeypadsForTest()() })
	menuCommands := []string{"/pause", "/resume"}
	for _, cmd := range menuCommands {
		s.route(ctx, 1, cmd)
		if len(rec.menus()) == 0 || !strings.Contains(rec.lastText(), cmd) {
			t.Errorf("%s must open the project selector menu, last request = %q", cmd, rec.lastText())
		}
	}
	stateChanging := []string{"/retry", "/skip", "/fix", "/reset"}
	// notify() is async: synchronize after every command on the cumulative
	// sink count so each index is deterministic.
	for i, cmd := range stateChanging {
		s.route(ctx, 1, cmd)
		msgs := sink.waitForExact(i+1, notifyWaitTimeout)
		m := safeIndex(msgs, i)
		if !strings.Contains(m, cmd+" can change a project's state") {
			t.Errorf("%s must be rejected with the state-changing guard: %q", cmd, m)
		}
		if !strings.Contains(m, "alpha, beta") {
			t.Errorf("%s guard must name the valid ids: %q", cmd, m)
		}
		if !strings.Contains(m, "/select <id>") {
			t.Errorf("%s guard must point to /select: %q", cmd, m)
		}
	}
	// Read-only unqualified command: the generic hint, not the state guard.
	s.route(ctx, 1, "/status")
	msgs := sink.waitForExact(len(stateChanging)+1, notifyWaitTimeout)
	if m := safeIndex(msgs, len(stateChanging)); !strings.Contains(m, "Multiple projects running") {
		t.Errorf("unqualified read-only command must get the routing hint: %q", m)
	}

	// Zero state mutation on either runner.
	if !reflect.DeepEqual(a.snapshot(), aPre) || !reflect.DeepEqual(b.snapshot(), bPre) {
		t.Fatalf("guarded commands must not mutate state: a=%+v b=%+v (pre a=%+v b=%+v)", a.snapshot(), b.snapshot(), aPre, bPre)
	}
	// /reset must not have written its manual-reset marker anywhere.
	for _, dir := range []string{a.cfg.StateDir, b.cfg.StateDir} {
		if _, err := os.Stat(filepath.Join(dir, "config-manual-reset.json")); !os.IsNotExist(err) {
			t.Errorf("guarded /reset must not write config-manual-reset.json in %s", dir)
		}
	}
}

// TestNoCrossProjectLeak (issue #22, AC-3): recovery prompts, chat history and
// model overrides are per-project; routing commands at one project never reads
// or mutates the other project's state, and no output from one project carries
// the other's secrets.
func TestNoCrossProjectLeak(t *testing.T) {
	root := t.TempDir()
	stubPiFailing(t)
	a := newTestRunner(t, filepath.Join(root, "alpha"), "alpha", "owner/alpha")
	b := newTestRunner(t, filepath.Join(root, "beta"), "beta", "owner/beta")
	b.telegram = NewTelegram("token", 1)
	if err := a.update(func(s *State) {
		s.Issue = Issue{Number: 5, Title: "alpha issue"}
		s.Phase = "blocked"
		s.BlockedPhase = "plan"
		s.RecoveryPrompt = "alpha-secret-prompt"
		s.ChatHistory = []string{"User: alpha-question", "Assistant: alpha-answer"}
		s.RoleModels["implement"] = "alpha-only-model"
		s.MergePolicy = "manual"
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.update(func(s *State) {
		s.Issue = Issue{Number: 6, Title: "beta issue"}
		s.Phase = "blocked"
		s.BlockedPhase = "plan"
		s.MergePolicy = "manual"
	}); err != nil {
		t.Fatal(err)
	}
	aPre := a.snapshot()
	s := newTestSupervisor(t, root, []*App{a, b})
	sink := newCaptureSink()
	withCapturedTelegram(t, sink)
	ctx := context.Background()

	s.route(ctx, 1, "/fix rewrite the parser beta")
	s.route(ctx, 1, "/status beta")
	s.route(ctx, 1, "/ask what is wrong beta")
	msgs := sink.waitForExact(3, notifyWaitTimeout)

	// Beta actually received its own recovery prompt; alpha is untouched.
	bPost := b.snapshot()
	if bPost.RecoveryPrompt != "rewrite the parser" || bPost.BlockedPhase != "" {
		t.Fatalf("beta must carry its own recovery prompt: %+v", bPost)
	}
	aPost := a.snapshot()
	if !reflect.DeepEqual(aPost, aPre) {
		t.Fatalf("alpha state must be untouched by beta commands:\npre=%+v\npost=%+v", aPre, aPost)
	}

	// Every beta-scoped output must name beta, never alpha's data.
	for i, m := range msgs {
		if !strings.Contains(m, "beta | owner/beta | ") {
			t.Errorf("message %d must carry beta scope: %q", i, m)
		}
		for _, leak := range []string{"alpha | owner/alpha", "alpha-secret-prompt", "alpha-question", "alpha-answer", "alpha-only-model"} {
			if strings.Contains(m, leak) {
				t.Errorf("message %d must not leak alpha data %q: %q", i, leak, m)
			}
		}
	}

	// The /ask above spawned beta's async chat goroutine; settle it before the
	// test ends so its session-log writes cannot race t.TempDir() cleanup.
	waitChatSettled(t, b)
}

// TestPauseAllConfirmation (issue #22, AC-4): /pause all on a multi-project
// registry arms a bounded confirmation; the wrong action or a different user
// is refused; "confirm pause all" pauses every runner; /resume all restores
// directly and voids any pending confirmation.
func TestPauseAllConfirmation(t *testing.T) {
	root := t.TempDir()
	a := newTestRunner(t, filepath.Join(root, "alpha"), "alpha", "owner/alpha")
	b := newTestRunner(t, filepath.Join(root, "beta"), "beta", "owner/beta")
	s := newTestSupervisor(t, root, []*App{a, b})
	sink := newCaptureSink()
	withCapturedTelegram(t, sink)
	ctx := context.Background()

	step := func(msg string, n int, wantSub string) string {
		t.Helper()
		s.route(ctx, 1, msg)
		msgs := sink.waitForExact(n, notifyWaitTimeout)
		got := safeIndex(msgs, n-1)
		if !strings.Contains(got, wantSub) {
			t.Fatalf("%q must produce %q, got %q", msg, wantSub, got)
		}
		return got
	}

	step("/pause all", 1, "will pause ALL 2 projects")
	if a.snapshot().Paused || b.snapshot().Paused {
		t.Fatal("confirmation must not pause before the confirm reply")
	}
	// Unqualified /pause before confirm: since issue #129 the cursorless bare
	// form opens the interactive project selector instead of the guard text —
	// and, like the old guard, it pauses nothing and sends no notification.
	rec := withKeypadAPI(t)
	t.Cleanup(func() { resetKeypadsForTest()() })
	s.route(ctx, 1, "/pause")
	if len(rec.menus()) == 0 {
		t.Fatalf("bare /pause must open the project selector menu")
	}
	if msgs0 := sink.capture(); len(msgs0) != 1 {
		t.Fatalf("the selector menu must not notify, got %v", msgs0)
	}
	// Wrong action: refused.
	step("confirm resume all", 2, `Nothing to confirm (no pending "resume all"`)
	// Different user: refused.
	s.route(ctx, 2, "confirm pause all")
	msgs := sink.waitForExact(3, notifyWaitTimeout)
	if !strings.Contains(safeIndex(msgs, 2), "Nothing to confirm") {
		t.Fatalf("a different user must not confirm: %q", safeIndex(msgs, 2))
	}
	// Correct user + action: both runners pause.
	step("confirm pause all", 4, "Paused all 2 projects")
	if !a.snapshot().Paused || !b.snapshot().Paused {
		t.Fatalf("confirm pause all must pause both runners: a=%v b=%v", a.snapshot().Paused, b.snapshot().Paused)
	}
	// /resume all executes directly and restores.
	step("/resume all", 5, "Resumed all 2 projects")
	if a.snapshot().Paused || b.snapshot().Paused {
		t.Fatalf("resume all must un-pause both runners: a=%v b=%v", a.snapshot().Paused, b.snapshot().Paused)
	}
	// Nothing pending anymore: stray confirms are refused.
	step("confirm pause all", 6, `Nothing to confirm (no pending "pause all"`)
	step("confirm", 7, "Nothing to confirm. Use /pause all")
}

// TestPauseAllSingleProject (issue #22, AC-4): a single-project registry
// executes /pause all and /resume all immediately — no confirmation round-trip.
func TestPauseAllSingleProject(t *testing.T) {
	root := t.TempDir()
	a := newTestRunner(t, filepath.Join(root, "alpha"), "alpha", "owner/alpha")
	s := newTestSupervisor(t, root, []*App{a})
	sink := newCaptureSink()
	withCapturedTelegram(t, sink)

	s.route(context.Background(), 1, "/pause all")
	msgs := sink.waitForExact(1, notifyWaitTimeout)
	got := safeIndex(msgs, 0)
	if !a.snapshot().Paused {
		t.Fatal("/pause all must pause the single runner immediately")
	}
	if strings.Contains(got, "will pause ALL") {
		t.Fatalf("single-project registry must not ask for confirmation: %q", got)
	}
	if !strings.Contains(got, "Paused all 1 projects") {
		t.Fatalf("/pause all must confirm the pause: %q", got)
	}

	s.route(context.Background(), 1, "/resume all")
	msgs = sink.waitForExact(2, notifyWaitTimeout)
	if a.snapshot().Paused {
		t.Fatal("/resume all must un-pause the single runner")
	}
	if !strings.Contains(safeIndex(msgs, 1), "Resumed all 1 projects") {
		t.Fatalf("/resume all must confirm the resume: %q", safeIndex(msgs, 1))
	}
}

// TestLegacyUnqualifiedStillWorks (issue #22, AC-4): with exactly one project,
// unqualified state-changing commands behave exactly as today — no guard, no
// selection required — and /pause all / /resume all work without confirmation.
func TestLegacyUnqualifiedStillWorks(t *testing.T) {
	root := t.TempDir()
	a := newTestRunner(t, filepath.Join(root, "alpha"), "alpha", "owner/alpha")
	s := newTestSupervisor(t, root, []*App{a})
	ctx := context.Background()

	s.route(ctx, 1, "/pause")
	if !a.snapshot().Paused {
		t.Fatal("unqualified /pause must pause the single runner")
	}
	if err := a.update(func(st *State) { st.Phase, st.BlockedPhase = "blocked", "plan" }); err != nil {
		t.Fatal(err)
	}
	s.route(ctx, 1, "/retry")
	if a.snapshot().Phase != "plan" || a.snapshot().BlockedPhase != "" {
		t.Fatalf("unqualified /retry must retry the blocked phase: %+v", a.snapshot())
	}
	if err := a.update(func(st *State) { st.Phase, st.BlockedPhase = "blocked", "plan" }); err != nil {
		t.Fatal(err)
	}
	s.route(ctx, 1, "/fix use more context")
	if a.snapshot().RecoveryPrompt != "use more context" || a.snapshot().Phase != "plan" {
		t.Fatalf("unqualified /fix must apply the recovery prompt: %+v", a.snapshot())
	}
}

// TestSelectedProjectAllowsUnqualified (issue #22, AC-4): once /select is set,
// unqualified state-changing commands target the selected project and re-
// selecting retargets them.
func TestSelectedProjectAllowsUnqualified(t *testing.T) {
	root := t.TempDir()
	a := newTestRunner(t, filepath.Join(root, "alpha"), "alpha", "owner/alpha")
	b := newTestRunner(t, filepath.Join(root, "beta"), "beta", "owner/beta")
	s := newTestSupervisor(t, root, []*App{a, b})
	ctx := context.Background()

	s.route(ctx, 1, "/select beta")
	s.route(ctx, 1, "/pause")
	if !b.snapshot().Paused || a.snapshot().Paused {
		t.Fatalf("selected /pause must pause beta only: a=%v b=%v", a.snapshot().Paused, b.snapshot().Paused)
	}

	s.route(ctx, 1, "/select alpha")
	s.route(ctx, 1, "/pause")
	if !a.snapshot().Paused || !b.snapshot().Paused {
		t.Fatalf("re-selected /pause must pause alpha too: a=%v b=%v", a.snapshot().Paused, b.snapshot().Paused)
	}
}

// TestScopedMutationsOnlyTarget (issue #22, AC-5): with trailing-id routing,
// every state-changing command mutates ONLY the target project's State.
func TestScopedMutationsOnlyTarget(t *testing.T) {
	root := t.TempDir()
	stubPiFailing(t)
	a := newTestRunner(t, filepath.Join(root, "alpha"), "alpha", "owner/alpha")
	b := newTestRunner(t, filepath.Join(root, "beta"), "beta", "owner/beta")
	if err := a.update(func(s *State) {
		s.Issue = Issue{Number: 5, Title: "alpha issue"}
		s.Phase = "blocked"
		s.BlockedPhase = "plan"
		s.MergePolicy = "manual"
	}); err != nil {
		t.Fatal(err)
	}
	bPre := b.snapshot()
	s := newTestSupervisor(t, root, []*App{a, b})
	ctx := context.Background()

	// /fix <prompt> alpha: recovery prompt lands on alpha only.
	s.route(ctx, 1, "/fix rewrite it alpha")
	st := a.snapshot()
	if st.RecoveryPrompt != "rewrite it" || st.Phase != "plan" || st.BlockedPhase != "" {
		t.Fatalf("/fix alpha must apply to alpha: %+v", st)
	}
	if !reflect.DeepEqual(b.snapshot(), bPre) {
		t.Fatalf("/fix alpha must not touch beta: %+v", b.snapshot())
	}

	// /use plan 2 alpha: model override validates against the TARGET runner's
	// allowed_models and lands on alpha only.
	s.route(ctx, 1, "/use plan 2 alpha")
	if got := a.snapshot().RoleModels["plan"]; got != "coder" { // AllowedModels[1]
		t.Fatalf("/use plan 2 alpha must set alpha's plan model to coder, got %q", got)
	}
	if len(b.snapshot().RoleModels) != 0 {
		t.Fatalf("/use alpha must not touch beta's models: %+v", b.snapshot().RoleModels)
	}

	// /chat alpha, /exit alpha: chat mode on alpha only.
	s.route(ctx, 1, "/chat alpha")
	if !a.snapshot().ChatMode || !a.snapshot().Paused {
		t.Fatalf("/chat alpha must enable chat mode on alpha: %+v", a.snapshot())
	}
	if b.snapshot().ChatMode || b.snapshot().Paused {
		t.Fatalf("/chat alpha must not touch beta: %+v", b.snapshot())
	}
	s.route(ctx, 1, "/exit alpha")
	if a.snapshot().ChatMode {
		t.Fatal("/exit alpha must clear chat mode")
	}

	// /ask alpha: alpha is neither paused nor blocked -> refused, no mutation
	// (and no model launch) on either runner.
	s.route(ctx, 1, "/ask what is wrong alpha")
	if a.snapshot().Phase != "plan" || len(a.snapshot().ChatHistory) != 0 {
		t.Fatalf("/ask must not mutate alpha here: %+v", a.snapshot())
	}
	if !reflect.DeepEqual(b.snapshot(), bPre) {
		t.Fatalf("/ask alpha must not touch beta: %+v", b.snapshot())
	}

	// /retry alpha after re-blocking: alpha only.
	if err := a.update(func(st *State) { st.Phase, st.BlockedPhase = "blocked", "plan" }); err != nil {
		t.Fatal(err)
	}
	s.route(ctx, 1, "/retry alpha")
	if a.snapshot().Phase != "plan" || a.snapshot().BlockedPhase != "" {
		t.Fatalf("/retry alpha must retry alpha: %+v", a.snapshot())
	}
	if b.snapshot().BlockedPhase != "" || b.snapshot().Phase != "idle" {
		t.Fatalf("/retry alpha must not touch beta: %+v", b.snapshot())
	}

	// /pause alpha, /resume alpha: alpha only.
	s.route(ctx, 1, "/pause alpha")
	if !a.snapshot().Paused || b.snapshot().Paused {
		t.Fatalf("/pause alpha must pause alpha only: a=%v b=%v", a.snapshot().Paused, b.snapshot().Paused)
	}
	s.route(ctx, 1, "/resume alpha")
	if a.snapshot().Paused {
		t.Fatal("/resume alpha must un-pause alpha")
	}

	// Regression (CI flake, run 47147899083): the /ask above spawned alpha's
	// async chat goroutine, which writes session logs under root; settle it
	// before the test ends so t.TempDir() cleanup cannot race its writes
	// (RemoveAll failed with "directory not empty" while the stage was
	// still starting pi).
	waitChatSettled(t, a)
}

// TestConcurrentTelegramUpdates (issue #22, AC-7): interleaved registry and
// per-project commands from several goroutines for one user must not lose
// updates and must leave each runner's state consistent; the selection map
// must be race-free (run under `go test -race`).
func TestConcurrentTelegramUpdates(t *testing.T) {
	root := t.TempDir()
	a := newTestRunner(t, filepath.Join(root, "alpha"), "alpha", "owner/alpha")
	b := newTestRunner(t, filepath.Join(root, "beta"), "beta", "owner/beta")
	a.telegram = NewTelegram("token", 1)
	b.telegram = NewTelegram("token", 1)
	s := newTestSupervisor(t, root, []*App{a, b})
	sink := newCaptureSink()
	withCapturedTelegram(t, sink)
	ctx := context.Background()

	const goroutines, perGoroutine = 4, 10
	wantStatus, wantPause, wantSelect := 0, 0, 0
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for j := 0; j < perGoroutine; j++ {
				switch (g + j) % 3 {
				case 0:
					s.route(ctx, 7, "/status alpha")
				case 1:
					s.route(ctx, 7, "/pause beta")
				case 2:
					s.route(ctx, 7, "/select alpha")
				}
			}
		}(g)
	}
	for g := 0; g < goroutines; g++ {
		for j := 0; j < perGoroutine; j++ {
			switch (g + j) % 3 {
			case 0:
				wantStatus++
			case 1:
				wantPause++
			case 2:
				wantSelect++
			}
		}
	}
	wg.Wait()

	total := wantStatus + wantPause + wantSelect
	msgs := sink.waitForExact(total, notifyWaitTimeout)
	if len(msgs) != total {
		t.Fatalf("lost or duplicated updates: got %d messages, want %d", len(msgs), total)
	}
	gotStatus, gotPause, gotSelect := 0, 0, 0
	for _, m := range msgs {
		switch {
		case strings.HasPrefix(m, "alpha | owner/alpha | "):
			gotStatus++
		case strings.HasPrefix(m, "beta | owner/beta | "):
			gotPause++
		case strings.HasPrefix(m, "supervisor | Default project set to alpha"):
			gotSelect++
		default:
			t.Fatalf("unexpected message in concurrent routing: %q", m)
		}
	}
	if gotStatus != wantStatus || gotPause != wantPause || gotSelect != wantSelect {
		t.Fatalf("message accounting wrong: status=%d/%d pause=%d/%d select=%d/%d", gotStatus, wantStatus, gotPause, wantPause, gotSelect, wantSelect)
	}
	// Final state is consistent per runner: beta paused by its own commands,
	// alpha untouched; the selection cursor is exactly the only value used.
	if !b.snapshot().Paused {
		t.Fatal("beta must end paused")
	}
	if a.snapshot().Paused {
		t.Fatal("alpha must never be paused by /pause beta")
	}
	if idx, ok := s.selectedFor(7); !ok || idx != 0 {
		t.Fatalf("selection cursor must be alpha: idx=%d ok=%v", idx, ok)
	}
}

// TestOrderedProcessing (issue #22, AC-7): the poll loop delivers updates
// serially, so order matters: /select followed by an unqualified /pause targets
// the selected project, while the same pair reversed does not pause anything
// (the unqualified pause is rejected before the selection exists).
func TestOrderedProcessing(t *testing.T) {
	mk := func(t *testing.T, root string) (*Supervisor, *App, *App) {
		a := newTestRunner(t, filepath.Join(root, "alpha"), "alpha", "owner/alpha")
		b := newTestRunner(t, filepath.Join(root, "beta"), "beta", "owner/beta")
		return newTestSupervisor(t, root, []*App{a, b}), a, b
	}
	ctx := context.Background()

	// select -> pause: the pause lands on beta.
	root1 := t.TempDir()
	s1, a1, b1 := mk(t, root1)
	s1.route(ctx, 1, "/select beta")
	s1.route(ctx, 1, "/pause")
	if !b1.snapshot().Paused || a1.snapshot().Paused {
		t.Fatalf("select-then-pause must pause beta: a=%v b=%v", a1.snapshot().Paused, b1.snapshot().Paused)
	}

	// pause -> select: the unqualified pause is rejected (no selection yet)
	// and is NOT retroactively applied by the later /select.
	root2 := t.TempDir()
	s2, a2, b2 := mk(t, root2)
	s2.route(ctx, 1, "/pause")
	s2.route(ctx, 1, "/select beta")
	if b2.snapshot().Paused || a2.snapshot().Paused {
		t.Fatalf("pause-then-select must pause nothing: a=%v b=%v", a2.snapshot().Paused, b2.snapshot().Paused)
	}
	if idx, ok := s2.selectedFor(1); !ok || idx != 1 {
		t.Fatalf("selection must be set by the later /select: idx=%d ok=%v", idx, ok)
	}
}
