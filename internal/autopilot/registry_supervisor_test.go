package autopilot

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeNewApp builds a Supervisor-test runner that needs no git/gh/pi (the
// production NewApp requires all three on PATH). The fake starts paused, so
// its Work loop only waits on timers until its context is cancelled — drains
// and stops can be exercised end-to-end without network access. Tests that
// need a different state flip it after the fact via app.update.
func fakeNewApp(t *testing.T) func(Config) (*App, error) {
	t.Helper()
	return func(eff Config) (*App, error) {
		st := DefaultState(eff)
		st.Paused = true
		return &App{
			cfg:          eff,
			statePath:    filepath.Join(eff.StateDir, "state.json"),
			state:        st,
			ctx:          BuildProjectCtx(eff),
			multiMode:    true,
			pollTelegram: false,
		}, nil
	}
}

// TestSupervisor helpers over the dynamic live set (issue #23).
func (s *Supervisor) runnerAppPtr(id string) *App {
	s.mu.Lock()
	defer s.mu.Unlock()
	if h := s.runnerHandles[id]; h != nil {
		return h.app
	}
	return nil
}

func (s *Supervisor) startedCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, h := range s.runnerHandles {
		if h.started {
			n++
		}
	}
	return n
}

// returnedCount counts live-set handles whose Work goroutine has exited
// (its done channel closed) without draining them.
func (s *Supervisor) returnedCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, h := range s.runnerHandles {
		if h.done == nil {
			continue
		}
		select {
		case <-h.done:
			n++
		default:
		}
	}
	return n
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("timed out waiting for condition")
}

// TestSupervisorStopStartIsolation (issue #23, AC-1): /stop drains ONLY the
// target runner and persists state=stopped; /start relaunches it without a
// restart. The sibling's runner object (and its state) is never touched, and
// the durable file always parses.
func TestSupervisorStopStartIsolation(t *testing.T) {
	root := t.TempDir()
	cfg := registryTestConfig(root)
	s, err := newSupervisor(cfg, "", fakeNewApp(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()

	if !s.runnerLive("alpha") || !s.runnerLive("beta") {
		t.Fatal("both static projects must be live at startup")
	}
	betaPtr := s.runnerAppPtr("beta")

	s.route(ctx, 1, "/stop alpha")
	if s.runnerLive("alpha") {
		t.Fatal("/stop alpha must drain the alpha runner")
	}
	if !s.runnerLive("beta") {
		t.Fatal("/stop alpha must not drain the sibling")
	}
	if s.runnerAppPtr("beta") != betaPtr {
		t.Fatal("/stop must never reconstruct the sibling runner")
	}
	f := readRegistryFile(t, root)
	e, ok := fileEntry(t, f, "alpha")
	if !ok || e.State != "stopped" || e.Origin != "config" {
		t.Fatalf("alpha must persist stopped under its own id: %+v (entries=%v)", e, f.Entries)
	}
	// Second stop: idempotent, still no error, still off.
	s.route(ctx, 1, "/stop alpha")
	if s.runnerLive("alpha") {
		t.Fatal("idempotent /stop must keep the project off")
	}
	// Unknown id: refused.
	s.route(ctx, 1, "/stop delta")
	if s.runnerLive("delta") {
		t.Fatal("unknown /stop must not launch anything")
	}

	s.route(ctx, 1, "/start alpha")
	if !s.runnerLive("alpha") {
		t.Fatal("/start alpha must relaunch the runner")
	}
	f = readRegistryFile(t, root)
	e, _ = fileEntry(t, f, "alpha")
	if e.State != "" {
		t.Fatalf("/start must clear the durable state: %+v", e)
	}
	// Starting a live project reports "already running" and does nothing.
	s.route(ctx, 1, "/start alpha")
	if !s.runnerLive("alpha") {
		t.Fatal("/start of a live project must not disturb it")
	}
}

// TestSupervisorWorkStopIsolation (issue #23, AC-1/AC-2): with Work running,
// /stop cancels ONLY the target runner's context; the sibling's Work goroutine
// keeps running on the same runner object, and the supervisor survives until
// its own context ends.
func TestSupervisorWorkStopIsolation(t *testing.T) {
	root := t.TempDir()
	cfg := registryTestConfig(root)
	cfg.Workers.MaxParallel = 2
	s, err := newSupervisor(cfg, "", fakeNewApp(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	ctx, cancel := context.WithCancel(context.Background())
	workDone := make(chan error, 1)
	go func() { workDone <- s.Work(ctx, false) }()
	waitUntil(t, 3*time.Second, func() bool { return s.startedCount() == 2 })
	betaPtr := s.runnerAppPtr("beta")

	// Stop alpha while both runners' Work is running.
	s.route(ctx, 1, "/stop alpha")
	if s.runnerLive("alpha") {
		t.Fatal("/stop must drop the drained runner")
	}
	if s.startedCount() != 1 {
		t.Fatalf("exactly the sibling must keep running, started=%d", s.startedCount())
	}
	if s.runnerAppPtr("beta") != betaPtr {
		t.Fatal("the sibling runner object must survive a stop")
	}

	// Runtime /add while Work is running: the new runner joins the same
	// WaitGroup and starts immediately (no restart).
	s.route(ctx, 1, "/add gamma owner/gamma")
	waitUntil(t, 3*time.Second, func() bool { return s.startedCount() == 2 && s.runnerLive("gamma") })
	if s.startedCount() != 2 {
		t.Fatalf("after add: alpha gone, beta+gamma running, started=%d", s.startedCount())
	}

	// Ending the supervisor's context stops everyone.
	cancel()
	select {
	case err := <-workDone:
		if err == nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("Work must return the cancelled context, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Work must return after its context is cancelled")
	}
	// beta and gamma handles remain in the live set (they were cancelled, not
	// drained) — but every Work goroutine must have returned.
	if n := s.returnedCount(); n != 2 {
		t.Fatalf("all runner goroutines must have returned, returned=%d", n)
	}
}

// TestSupervisorAddRemoveViaCommands (issue #23, AC-2/AC-3/AC-5): /add
// registers + launches without a restart; /remove archives; /remove <id>
// purge arms a bounded confirmation that only the same user's exact reply
// executes; a purged id is tombstoned (tree deleted, id reserved, refused by
// /start until re-added).
func TestSupervisorAddRemoveViaCommands(t *testing.T) {
	root := t.TempDir()
	cfg := registryTestConfig(root)
	s, err := newSupervisor(cfg, "", fakeNewApp(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()

	// /add: registered, persisted, live.
	s.route(ctx, 1, "/add gamma owner/gamma")
	if !s.runnerLive("gamma") {
		t.Fatal("/add must launch the new runner without a restart")
	}
	f := readRegistryFile(t, root)
	e, ok := fileEntry(t, f, "gamma")
	if !ok || e.Origin != "runtime" || e.Repo != "owner/gamma" || e.State != "" {
		t.Fatalf("gamma must persist as an active runtime entry: %+v", e)
	}
	// Usage + validation failures are answered, never launched.
	s.route(ctx, 1, "/add")
	s.route(ctx, 1, "/add gamma")
	if s.runnerLive("delta") {
		t.Fatal("malformed /add must not launch anything")
	}
	s.route(ctx, 1, "/add alpha owner/other")
	if f2 := readRegistryFile(t, root); len(f2.Entries) != 3 {
		t.Fatalf("/add of a config id must not grow the file: %+v", f2.Entries)
	}

	// Seed gamma's tree, then archive it.
	if err := os.MkdirAll(filepath.Join(root, "gamma"), 0700); err != nil {
		t.Fatal(err)
	}
	s.route(ctx, 1, "/remove gamma")
	if s.runnerLive("gamma") {
		t.Fatal("/remove must drain the runner")
	}
	f = readRegistryFile(t, root)
	e, _ = fileEntry(t, f, "gamma")
	if e.State != "stopped" {
		t.Fatalf("/remove without purge must archive (state=stopped): %+v", e)
	}
	if _, err := os.Stat(filepath.Join(root, "gamma")); err != nil {
		t.Fatalf("/remove without purge must keep the tree: %v", err)
	}

	// Purge arms a bounded confirmation.
	s.route(ctx, 1, "/remove gamma purge")
	// A different user cannot confirm.
	s.route(ctx, 2, "confirm remove gamma purge")
	// An unknown confirm scope is refused.
	s.route(ctx, 1, "confirm remove delta purge")
	// Still not deleted.
	if _, err := os.Stat(filepath.Join(root, "gamma")); err != nil {
		t.Fatalf("refused confirms must not delete: %v", err)
	}
	// The exact user + scope executes.
	s.route(ctx, 1, "confirm remove gamma purge")
	f = readRegistryFile(t, root)
	e, _ = fileEntry(t, f, "gamma")
	if e.State != "purged" {
		t.Fatalf("confirmed purge must persist the tombstone: %+v", e)
	}
	if _, err := os.Stat(filepath.Join(root, "gamma")); !os.IsNotExist(err) {
		t.Fatalf("confirmed purge must delete the tree (err=%v)", err)
	}
	// A purged id refuses /start until re-registered.
	s.route(ctx, 1, "/start gamma")
	if s.runnerLive("gamma") {
		t.Fatal("/start of a purged id must be refused")
	}
	// /add re-registers the reserved id.
	s.route(ctx, 1, "/add gamma owner/gamma2")
	if !s.runnerLive("gamma") {
		t.Fatal("/add must re-register a purged id")
	}
	f = readRegistryFile(t, root)
	e, _ = fileEntry(t, f, "gamma")
	if e.State != "" || e.Repo != "owner/gamma2" {
		t.Fatalf("re-add must replace the tombstone: %+v", e)
	}
}

// TestSupervisorInspectCommand (issue #23, plan §5): /inspect reports the
// durable record (state, origin, repo) for one project; unknown ids and bare
// invocations are refused with usage. Notifications are async goroutines, so
// the assertions are set-membership over the collected messages, not index
// order.
func TestSupervisorInspectCommand(t *testing.T) {
	root := t.TempDir()
	cfg := registryTestConfig(root)
	s, err := newSupervisor(cfg, "", fakeNewApp(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.telegram = NewTelegram("token", 1)
	sink := newCaptureSink()
	withCapturedTelegram(t, sink)
	ctx := context.Background()

	s.route(ctx, 1, "/inspect alpha")
	s.route(ctx, 1, "/stop alpha")
	s.route(ctx, 1, "/inspect alpha")
	s.route(ctx, 1, "/add gamma owner/gamma")
	s.route(ctx, 1, "/inspect gamma")
	s.route(ctx, 1, "/inspect delta")
	s.route(ctx, 1, "/inspect")

	// 7 route calls -> 7 messages (one reply each).
	got := sink.waitForExact(7, 5*time.Second)
	for _, want := range []string{
		"Project alpha: state=active origin=config repo=owner/alpha",
		"Project alpha: state=stopped origin=config repo=owner/alpha",
		"Project gamma: state=active origin=runtime repo=owner/gamma",
		`Unknown project "delta"`,
		"Usage: /inspect <project-id>",
	} {
		n := 0
		for _, m := range got {
			if strings.Contains(m, want) {
				n++
			}
		}
		if n != 1 {
			t.Errorf("expected exactly one message containing %q, got %d in %v", want, n, got)
		}
	}
}

// TestSupervisorRestartRespectsLifecycle (issue #23, AC-1): stopped projects
// are NOT relaunched by a new Supervisor over the same registry; /start
// resumes them at runtime. A registry whose projects are all stopped still
// boots (the durable file exists) — the operator /add or /start from there.
func TestSupervisorRestartRespectsLifecycle(t *testing.T) {
	root := t.TempDir()
	cfg := registryTestConfig(root)

	s1, err := newSupervisor(cfg, "", fakeNewApp(t))
	if err != nil {
		t.Fatal(err)
	}
	s1.route(context.Background(), 1, "/stop alpha")
	if err := s1.Close(); err != nil {
		t.Fatal(err)
	}

	s2, err := newSupervisor(cfg, "", fakeNewApp(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if s2.runnerLive("alpha") {
		t.Fatal("a stopped project must not be relaunched by a restart")
	}
	if !s2.runnerLive("beta") {
		t.Fatal("an active project must still launch on restart")
	}
	s2.route(context.Background(), 1, "/start alpha")
	if !s2.runnerLive("alpha") {
		t.Fatal("/start after restart must resume the stopped project")
	}

	// All-stopped registry: boots with no runners, not an error.
	if err := s2.route2StopAll(t); err != nil {
		t.Fatal(err)
	}
	if err := s2.Close(); err != nil {
		t.Fatal(err)
	}
	s3, err := newSupervisor(cfg, "", fakeNewApp(t))
	if err != nil {
		t.Fatalf("an all-stopped registry must still boot: %v", err)
	}
	defer s3.Close()
	if n := len(s3.ids()); n != 0 {
		t.Fatalf("all-stopped registry must boot with no runners, got %d", n)
	}
	s3.route(context.Background(), 1, "/start beta")
	if !s3.runnerLive("beta") {
		t.Fatal("/start must resume from an empty live set")
	}
}

// route2StopAll stops every live project of s (test helper for the
// all-stopped boot scenario).
func (s *Supervisor) route2StopAll(t *testing.T) error {
	t.Helper()
	ids := s.ids()
	for _, id := range ids {
		s.route(context.Background(), 1, "/stop "+id)
	}
	return nil
}

// TestSupervisorBeginAllowedSingleProjectRegistry (issue #23, AC-4): only the
// sole runner of a single-project registry keeps the legacy in-project /begin
// semantics; multi-project runners fail close. Runtime additions/removals
// move the exception with the effective registry size.
func TestSupervisorBeginAllowedSingleProjectRegistry(t *testing.T) {
	ctx := context.Background()

	// Single static project: its runner may /begin.
	solo := registryTestConfig(t.TempDir())
	solo.Projects = solo.Projects[:1]
	s, err := newSupervisor(solo, "", fakeNewApp(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	a := s.runnerAppPtr("alpha")
	if a == nil || !a.beginAllowed.Load() {
		t.Fatal("the sole runner of a single-project registry must have beginAllowed")
	}
	// The App-level gate passes: a bad repo gets the repo error, not the
	// multi-project refusal.
	if err := a.startManualIssue(ctx, "bad-repo", ""); err == nil || !strings.Contains(err.Error(), "repo must be owner/repo") {
		t.Fatalf("sole runner must pass the /begin gate: %v", err)
	}

	// Two projects: neither runner may /begin.
	s2, err := newSupervisor(registryTestConfig(t.TempDir()), "", fakeNewApp(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	for _, id := range s2.ids() {
		app := s2.runnerAppPtr(id)
		if app == nil || app.beginAllowed.Load() {
			t.Fatalf("multi-project runner %s must not have beginAllowed", id)
		}
		if err := app.startManualIssue(ctx, "owner/other", ""); err == nil || !strings.Contains(err.Error(), "/begin is not available in multi-project mode") {
			t.Fatalf("multi-project runner %s must refuse /begin: %v", id, err)
		}
	}

	// A runtime addition revokes the exception immediately. An archived
	// project (/stop) is still an effective registry project — /start can
	// resume it — so the exception stays revoked until a FULL removal
	// (purge) leaves alpha as the sole project again.
	s.route(ctx, 1, "/add gamma owner/gamma")
	if a.beginAllowed.Load() {
		t.Fatal("a runtime addition must revoke the sole-runner /begin exception")
	}
	s.route(ctx, 1, "/stop gamma")
	if a.beginAllowed.Load() {
		t.Fatal("an archived project must still count: the exception cannot be restored by /stop alone")
	}
	s.route(ctx, 1, "/remove gamma purge")
	s.route(ctx, 1, "confirm remove gamma purge")
	if !a.beginAllowed.Load() {
		t.Fatal("a full purge must restore the sole-runner /begin exception")
	}
}

// TestSupervisorProjectsListsArchived (issue #23, plan §5): /projects (and
// /status all) surface archived projects so the operator knows what /start can
// resume; the section is absent when nothing is archived. Notifications are
// async, so post-stop assertions are set-membership over the message tail.
func TestSupervisorProjectsListsArchived(t *testing.T) {
	root := t.TempDir()
	cfg := registryTestConfig(root)
	s, err := newSupervisor(cfg, "", fakeNewApp(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.telegram = NewTelegram("token", 1)
	sink := newCaptureSink()
	withCapturedTelegram(t, sink)
	ctx := context.Background()

	// Nothing archived yet: no archived section (byte-identical to #22 output).
	s.route(ctx, 1, "/projects")
	msgs := sink.waitForExact(1, notifyWaitTimeout)
	if m := safeIndex(msgs, 0); strings.Contains(m, "Archived:") {
		t.Fatalf("no archived section when nothing is archived: %q", m)
	}

	s.route(ctx, 1, "/stop alpha")
	s.route(ctx, 1, "/projects")
	msgs = sink.waitForExact(3, notifyWaitTimeout)
	projectsMsg := findOnce(t, msgs[1:], "Projects (1):")
	for _, want := range []string{"beta (owner/beta):", "Archived: alpha (/start <id> resumes)"} {
		if !strings.Contains(projectsMsg, want) {
			t.Errorf("/projects after /stop alpha must contain %q:\n%s", want, projectsMsg)
		}
	}

	// /status all carries the same section.
	s.route(ctx, 1, "/status all")
	msgs = sink.waitForExact(4, notifyWaitTimeout)
	if m := findOnce(t, msgs[3:], "Archived: alpha"); m == "" {
		t.Fatal("/status all must list archived projects")
	}
}

// findOnce returns the unique message in msgs containing marker (or fails the
// test when the marker matches zero or multiple messages).
func findOnce(t *testing.T, msgs []string, marker string) string {
	t.Helper()
	var hits []string
	for _, m := range msgs {
		if strings.Contains(m, marker) {
			hits = append(hits, m)
		}
	}
	if len(hits) != 1 {
		t.Fatalf("expected exactly one message containing %q, got %d in %v", marker, len(hits), msgs)
	}
	return hits[0]
}

// TestSupervisorPoolUnaffectedByRegistryOps (issue #23, AC-2): registry
// mutations swap runners, never the shared BackendPool — every runner keeps
// the same pool pointer across stop/start/add.
func TestSupervisorPoolUnaffectedByRegistryOps(t *testing.T) {
	root := t.TempDir()
	cfg := registryTestConfig(root)
	s, err := newSupervisor(cfg, "", fakeNewApp(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	pool := s.pool
	if pool == nil {
		t.Fatal("the supervisor must build its shared pool")
	}
	for _, id := range s.ids() {
		if app := s.runnerAppPtr(id); app != nil && app.pool != pool {
			t.Fatalf("runner %s must share the supervisor pool", id)
		}
	}
	ctx := context.Background()
	s.route(ctx, 1, "/stop alpha")
	s.route(ctx, 1, "/start alpha")
	s.route(ctx, 1, "/add gamma owner/gamma")
	if s.pool != pool {
		t.Fatal("registry ops must not replace the shared pool")
	}
	for _, id := range s.ids() {
		if app := s.runnerAppPtr(id); app != nil && app.pool != pool {
			t.Fatalf("runner %s must share the supervisor pool after registry ops", id)
		}
	}
}
