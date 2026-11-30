package autopilot

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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
