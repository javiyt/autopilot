package autopilot

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// captureSink records every message that passes through the swapped
// telegramSend seam, so tests can assert on exact Telegram notification text
// (issue #22, AC-3/AC-6) without touching the network. notify() delivers from
// a goroutine, so the sink is concurrency-safe.
type captureSink struct {
	mu   sync.Mutex
	msgs []string
}

// notifyWaitTimeout bounds capture polls over async notify deliveries. It
// matches the 15s delivery context in App.notify/Supervisor.notify with head
// room for scheduler latency on loaded CI runners (3s expired in CI).
const notifyWaitTimeout = 15 * time.Second

func newCaptureSink() *captureSink { return &captureSink{} }

func (c *captureSink) send(_ *Telegram, _ context.Context, msg string) error {
	c.mu.Lock()
	c.msgs = append(c.msgs, msg)
	c.mu.Unlock()
	return nil
}

func (c *captureSink) sendKeyboard(_ *Telegram, _ context.Context, msg string, _ [][]InlineButton) error {
	return c.send(nil, context.Background(), msg)
}

// capture returns a copy of the recorded messages.
func (c *captureSink) capture() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, len(c.msgs))
	copy(out, c.msgs)
	return out
}

// waitForExact polls until exactly n messages have been recorded (or the
// timeout expires) and returns a copy of the recorded messages. Every capture
// test triggers a known number of notifications and joins on this count before
// returning, so no test leaks an in-flight notify goroutine into the next
// test's sink.
func (c *captureSink) waitForExact(n int, timeout time.Duration) []string {
	deadline := time.Now().Add(timeout)
	for {
		msgs := c.capture()
		if len(msgs) == n {
			return msgs
		}
		if time.Now().After(deadline) {
			return msgs
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// drainNotifications waits until no in-flight notify goroutine remains
// (pendingNotifies covers spawn-to-completion), so a delivery started by this
// test — or by an earlier one that has not been scheduled yet — never lands in
// a later test's swapped-in seam. Bounded: a stuck delivery is a real bug.
func drainNotifications(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for pendingNotifies.Load() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("timed out draining %d in-flight notification(s)", pendingNotifies.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// withCapturedTelegram swaps the package-level telegramSend seam (atomic) for
// the sink and restores the previous implementation when the test (or
// subtest) finishes. The cleanup drains in-flight deliveries FIRST so late
// notifications land in this test's sink, never the next test's.
func withCapturedTelegram(t *testing.T, sink *captureSink) {
	t.Helper()
	prev := swapTelegramSend(sink.send)
	prevK := swapTelegramSendKeyboard(sink.sendKeyboard)
	t.Cleanup(func() {
		drainNotifications(t)
		_ = swapTelegramSend(prev)
		_ = swapTelegramSendKeyboard(prevK)
	})
}

// legacyHelpText is the single-project /help reply (byte-identical contract,
// issue #22 AC-9): multi-project mode may append to it, never rewrite it.
const legacyHelpText = "Commands:\n/begin <repo> [milestone]: start manual work on specific repo/milestone\n/status: current issue\n/mainhealth: post-merge CI watchdog status (issue #75); /mainhealth resume overrides an incident (recorded)\n/models: available models\n/use <investigate|plan|verify|implement|review|chat|triage> <number>: change model\n/chat: pause and enter read-only diagnostic chat (subsequent text is a question)\n/ask <question>: one read-only answer\n/exit: exit chat mode\n/fix <prompt>: send recovery instruction and retry blocked issue\n/retry: retry blocked phase\n/close: close the current issue with an investigation comment (only after an investigation reports the work is ALREADY DONE)\n/reinvestigate [model number]: investigate an already-done issue again (bare: same model; <number>: a different model)\n/pause, /resume: pause/resume between stages\n/skip: skip current blocked issue\n/reset: clear manual repo/milestone config and resume auto-discover mode\n/usage, /budget, /providers: usage, cloud budget and inference health reports (issue #114)\n/metrics [issue number|all]: read-only complexity/risk outcome metrics per issue (issue #127)\n/cloud on|off: allow/deny cloud inference for this project (privacy override; never widens configured scope)"

// TestUnauthorizedCannotEnumerate (issue #22, AC-3): with an authorized-user
// gate set, an unauthorized caller gets exactly one access-denied reply per
// message — for registry-level commands AND plain commands alike — and no
// state changes. An authorized caller reaching a runner directly with a
// registry-wide command is refused with a redirect (fail-close), while plain
// project commands still work on the runner.
func TestUnauthorizedCannotEnumerate(t *testing.T) {
	a := newTestRunner(t, t.TempDir(), "alpha", "owner/alpha")
	a.cfg.AuthorizedUserID = 42
	a.telegram = NewTelegram("token", 123)
	sink := newCaptureSink()
	withCapturedTelegram(t, sink)
	ctx := context.Background()

	// Unauthorized user: every command is denied, nothing runs.
	unauthorized := []string{"/projects", "/status all", "/select alpha", "/pause all", "/resume all", "/pause"}
	for _, msg := range unauthorized {
		a.HandleTelegram(ctx, 43, msg)
	}
	// The access-denied reply is sent synchronously (no notify goroutine).
	msgs := sink.capture()
	if len(msgs) != len(unauthorized) {
		t.Fatalf("expected exactly one reply per unauthorized message, got %d: %v", len(msgs), msgs)
	}
	for _, m := range msgs {
		if !strings.Contains(m, "Access denied") {
			t.Fatalf("unauthorized reply must be access denied, got %q", m)
		}
	}
	if a.snapshot().Paused {
		t.Fatal("unauthorized commands must not change state")
	}

	// Authorized user calling the runner directly: registry-wide commands are
	// refused with a redirect (the Supervisor route owns them), no guessing.
	a.HandleTelegram(ctx, 42, "/projects")
	msgs = sink.waitForExact(len(unauthorized)+1, notifyWaitTimeout)
	if !strings.Contains(msgs[len(unauthorized)], "registry-wide") {
		t.Fatalf("direct /projects on a runner must redirect to the supervisor: %q", msgs[len(unauthorized)])
	}
	a.HandleTelegram(ctx, 42, "/pause all")
	msgs = sink.waitForExact(len(unauthorized)+2, notifyWaitTimeout)
	if !strings.Contains(msgs[len(unauthorized)+1], "registry-wide") {
		t.Fatalf("direct /pause all on a runner must redirect, not pause: %q", msgs[len(unauthorized)+1])
	}
	if a.snapshot().Paused {
		t.Fatal("direct /pause all on a runner must refuse, not pause")
	}
	// Plain project commands still work on the authorized runner.
	a.HandleTelegram(ctx, 42, "/pause")
	if !a.snapshot().Paused {
		t.Fatal("plain /pause must still work on a runner")
	}
}

// TestHelpLegacyByteIdentical (issue #22, AC-9): a legacy single-project app
// (/begin available, ctx.ID == "", multiMode off) keeps the exact /help text.
func TestHelpLegacyByteIdentical(t *testing.T) {
	a := newTestRunner(t, t.TempDir(), "", "owner/repo")
	a.multiMode = false
	a.telegram = NewTelegram("token", 1)
	sink := newCaptureSink()
	withCapturedTelegram(t, sink)
	a.HandleTelegram(context.Background(), 1, "/help")
	msgs := sink.waitForExact(1, notifyWaitTimeout)
	if len(msgs) != 1 || msgs[0] != legacyHelpText {
		t.Fatalf("legacy /help must be byte-identical:\n got: %q\nwant: %q", safeIndex(msgs, 0), legacyHelpText)
	}
}

// TestHelpMultiListsRegistryCommands (issue #22, AC-1/AC-2): the multi-project
// /help keeps the legacy command list and adds the registry commands with the
// trailing-id routing syntax. Like every multi-mode notification (AC-6), the
// reply carries the runner's scope prefix (no active issue: alias + repo).
func TestHelpMultiListsRegistryCommands(t *testing.T) {
	a := newTestRunner(t, t.TempDir(), "alpha", "owner/alpha") // multiMode=true by default
	a.telegram = NewTelegram("token", 1)
	sink := newCaptureSink()
	withCapturedTelegram(t, sink)
	a.HandleTelegram(context.Background(), 1, "/help")
	msgs := sink.waitForExact(1, notifyWaitTimeout)
	h := safeIndex(msgs, 0)
	if !strings.HasPrefix(h, "alpha | owner/alpha | "+legacyHelpText) {
		t.Fatalf("multi /help must keep the legacy command list behind the scope prefix:\n%q", h)
	}
	for _, want := range []string{"/projects", "/status all", "/select <id>", "/pause all", "/resume all", "last word"} {
		if !strings.Contains(h, want) {
			t.Errorf("multi /help missing %q:\n%q", want, h)
		}
	}
}

// TestSupervisorHelpMulti (issue #22): the Supervisor-level /help (routed in a
// multi-project registry) lists every registry command with id syntax.
func TestSupervisorHelpMulti(t *testing.T) {
	root := t.TempDir()
	a := newTestRunner(t, filepath.Join(root, "alpha"), "alpha", "owner/alpha")
	b := newTestRunner(t, filepath.Join(root, "beta"), "beta", "owner/beta")
	s := &Supervisor{runners: []*App{a, b}, runnerIDs: map[string]int{"alpha": 0, "beta": 1}, statePath: filepath.Join(root, "supervisor.json")}
	s.telegram = NewTelegram("token", 1)
	sink := newCaptureSink()
	withCapturedTelegram(t, sink)
	s.route(context.Background(), 1, "/help")
	msgs := sink.waitForExact(1, notifyWaitTimeout)
	h := safeIndex(msgs, 0)
	for _, want := range []string{
		"supervisor |", "/projects", "/status all", "/select <id>", "/pause all", "/resume all",
		"/status, /models, /use, /pause, /resume, /retry, /skip, /fix, /chat, /ask, /close, /reinvestigate, /exit", "LAST",
	} {
		if !strings.Contains(h, want) {
			t.Errorf("supervisor /help missing %q:\n%q", want, h)
		}
	}
}

// safeIndex returns s[i] or "" (test-failure messages stay printable).
func safeIndex(s []string, i int) string {
	if i < 0 || i >= len(s) {
		return ""
	}
	return s[i]
}

// TestAlreadyDoneDecisionCommands: when the investigation reports the work is
// ALREADY DONE (PendingClose parked on blocked/investigate), /close and
// /reinvestigate are the operator's choices. /reinvestigate bare re-runs with
// the same model; /reinvestigate <number> uses a one-shot override; an
// invalid number leaves the pending decision intact; /retry hints at the
// decision commands; before any pending decision both commands are refused
// without touching state.
func TestAlreadyDoneDecisionCommands(t *testing.T) {
	a := newTestRunner(t, t.TempDir(), "alpha", "owner/alpha")
	a.cfg.AllowedModels = []string{"model-a", "model-b"}
	a.telegram = NewTelegram("token", 1)
	sink := newCaptureSink()
	withCapturedTelegram(t, sink)
	ctx := context.Background()

	// No pending decision: both commands are refused, state untouched.
	a.HandleTelegram(ctx, 1, "/close")
	msgs := sink.waitForExact(1, notifyWaitTimeout)
	if !strings.Contains(safeIndex(msgs, 0), "Nothing to close") {
		t.Fatalf("/close without a pending decision must be refused: %q", safeIndex(msgs, 0))
	}
	a.HandleTelegram(ctx, 1, "/reinvestigate")
	msgs = sink.waitForExact(2, notifyWaitTimeout)
	if !strings.Contains(safeIndex(msgs, 1), "Nothing to re-investigate") {
		t.Fatalf("/reinvestigate without a pending decision must be refused: %q", safeIndex(msgs, 1))
	}

	// Park the decision as enterCloseDecision does.
	park := func() {
		if err := a.update(func(st *State) {
			st.Issue = Issue{Number: 50, Title: "already done", URL: "https://github.com/owner/alpha/issues/50"}
			st.Phase, st.BlockedPhase = "blocked", "investigate"
			st.PendingClose = true
			st.RecoveryPrompt = ""
		}); err != nil {
			t.Fatal(err)
		}
	}
	park()

	// Bare /reinvestigate: same model, fresh run, recovery prompt set.
	a.HandleTelegram(ctx, 1, "/reinvestigate")
	msgs = sink.waitForExact(3, notifyWaitTimeout)
	s := a.snapshot()
	if s.Phase != "investigate" || s.PendingClose || s.BlockedPhase != "" || s.RecoveryPrompt == "" {
		t.Fatalf("bare /reinvestigate must restart investigate with the recovery prompt: phase=%s pending=%v blocked=%q prompt=%q",
			s.Phase, s.PendingClose, s.BlockedPhase, s.RecoveryPrompt)
	}
	if s.Attempts["investigate"] != 0 {
		t.Fatalf("/reinvestigate must not carry over retry attempts: %d", s.Attempts["investigate"])
	}
	if s.RoleModels["investigate"] != "" {
		t.Fatalf("bare /reinvestigate must keep the same model: %q", s.RoleModels["investigate"])
	}
	if !strings.Contains(safeIndex(msgs, 2), "same model") {
		t.Fatalf("bare /reinvestigate reply must say same model: %q", safeIndex(msgs, 2))
	}

	// /reinvestigate 2: one-shot override for a different model.
	park()
	a.HandleTelegram(ctx, 1, "/reinvestigate 2")
	msgs = sink.waitForExact(4, notifyWaitTimeout)
	s = a.snapshot()
	if s.Phase != "investigate" || s.PendingClose || s.RoleModels["investigate"] != "model-b" {
		t.Fatalf("/reinvestigate 2 must set the one-shot model override: phase=%s pending=%v role=%q",
			s.Phase, s.PendingClose, s.RoleModels["investigate"])
	}
	if !strings.Contains(safeIndex(msgs, 3), "model-b") {
		t.Fatalf("/reinvestigate 2 reply must name the model: %q", safeIndex(msgs, 3))
	}

	// Invalid model number: pending decision stays intact, no phase change.
	park()
	a.HandleTelegram(ctx, 1, "/reinvestigate xyz")
	msgs = sink.waitForExact(5, notifyWaitTimeout)
	s = a.snapshot()
	if s.Phase != "blocked" || s.BlockedPhase != "investigate" || !s.PendingClose {
		t.Fatalf("invalid model number must leave the pending decision intact: phase=%s blocked=%q pending=%v",
			s.Phase, s.BlockedPhase, s.PendingClose)
	}
	if !strings.Contains(safeIndex(msgs, 4), "Invalid model number") {
		t.Fatalf("invalid model number reply must be usage guidance: %q", safeIndex(msgs, 4))
	}

	// /retry on the pending decision restarts the phase and hints at the
	// decision commands.
	a.HandleTelegram(ctx, 1, "/retry")
	msgs = sink.waitForExact(6, notifyWaitTimeout)
	s = a.snapshot()
	if s.Phase != "investigate" {
		t.Fatalf("/retry must restart the blocked phase: phase=%s", s.Phase)
	}
	if !strings.Contains(safeIndex(msgs, 5), "/close") || !strings.Contains(safeIndex(msgs, 5), "/reinvestigate") {
		t.Fatalf("/retry reply must hint at the decision commands: %q", safeIndex(msgs, 5))
	}
}

// TestHandleTelegramCallback: inline-keyboard buttons (ALREADY_DONE decision)
// dispatch through the same shared handlers as /close and /reinvestigate.
func TestHandleTelegramCallback(t *testing.T) {
	ctx := context.Background()

	t.Run("unauthorized callback is answered but never executed", func(t *testing.T) {
		a := newTestRunner(t, t.TempDir(), "alpha", "owner/alpha")
		a.cfg.AuthorizedUserID = 2
		a.telegram = NewTelegram("token", 1)
		sink := newCaptureSink()
		withCapturedTelegram(t, sink)
		if err := a.update(func(st *State) {
			st.Issue = Issue{Number: 50, URL: "https://github.com/owner/alpha/issues/50"}
			st.Phase, st.BlockedPhase = "blocked", "investigate"
			st.PendingClose = true
		}); err != nil {
			t.Fatal(err)
		}
		a.HandleTelegramCallback(ctx, 1, "ri:same")
		msgs := sink.waitForExact(1, notifyWaitTimeout)
		if !strings.Contains(safeIndex(msgs, 0), "Access denied") {
			t.Fatalf("unauthorized callback must be refused: %q", safeIndex(msgs, 0))
		}
		if s := a.snapshot(); s.Phase != "blocked" || !s.PendingClose {
			t.Fatalf("unauthorized callback must not touch state: phase=%s pending=%v", s.Phase, s.PendingClose)
		}
	})

	t.Run("ri:same re-investigates with the same model", func(t *testing.T) {
		a := newTestRunner(t, t.TempDir(), "alpha", "owner/alpha")
		a.telegram = NewTelegram("token", 1)
		sink := newCaptureSink()
		withCapturedTelegram(t, sink)
		if err := a.update(func(st *State) {
			st.Issue = Issue{Number: 50, URL: "https://github.com/owner/alpha/issues/50"}
			st.Phase, st.BlockedPhase = "blocked", "investigate"
			st.PendingClose = true
		}); err != nil {
			t.Fatal(err)
		}
		a.HandleTelegramCallback(ctx, 1, "ri:same")
		msgs := sink.waitForExact(1, notifyWaitTimeout)
		s := a.snapshot()
		if s.Phase != "investigate" || s.PendingClose || s.RecoveryPrompt == "" || s.RoleModels["investigate"] != "" {
			t.Fatalf("ri:same must restart investigate same-model with the recovery prompt: phase=%s pending=%v role=%q prompt=%q",
				s.Phase, s.PendingClose, s.RoleModels["investigate"], s.RecoveryPrompt)
		}
		if !strings.Contains(safeIndex(msgs, 0), "same model") {
			t.Fatalf("reply must say same model: %q", safeIndex(msgs, 0))
		}
	})

	t.Run("ri:<number> uses a one-shot model override", func(t *testing.T) {
		a := newTestRunner(t, t.TempDir(), "alpha", "owner/alpha")
		a.telegram = NewTelegram("token", 1)
		sink := newCaptureSink()
		withCapturedTelegram(t, sink)
		if err := a.update(func(st *State) {
			st.Issue = Issue{Number: 50, URL: "https://github.com/owner/alpha/issues/50"}
			st.Phase, st.BlockedPhase = "blocked", "investigate"
			st.PendingClose = true
		}); err != nil {
			t.Fatal(err)
		}
		a.HandleTelegramCallback(ctx, 1, "ri:2")
		msgs := sink.waitForExact(1, notifyWaitTimeout)
		s := a.snapshot()
		if s.Phase != "investigate" || s.RoleModels["investigate"] != "coder" {
			t.Fatalf("ri:2 must set the one-shot override: phase=%s role=%q", s.Phase, s.RoleModels["investigate"])
		}
		if !strings.Contains(safeIndex(msgs, 0), "coder") {
			t.Fatalf("reply must name the model: %q", safeIndex(msgs, 0))
		}
	})

	t.Run("stale pending (issue zeroed) is cleared, never acted on", func(t *testing.T) {
		a := newTestRunner(t, t.TempDir(), "alpha", "owner/alpha")
		a.telegram = NewTelegram("token", 1)
		sink := newCaptureSink()
		withCapturedTelegram(t, sink)
		if err := a.update(func(st *State) {
			// The exact shape observed live on 2026-12-04: /reset raced the
			// stage, then enterCloseDecision (old code) parked on the reset state.
			st.Phase, st.BlockedPhase = "blocked", "investigate"
			st.PendingClose = true
			st.LastError = "investigation reported STATUS: ALREADY_DONE..."
		}); err != nil {
			t.Fatal(err)
		}
		a.HandleTelegramCallback(ctx, 1, "close")
		msgs := sink.waitForExact(1, notifyWaitTimeout)
		s := a.snapshot()
		if s.PendingClose {
			t.Fatalf("stale close decision must clear PendingClose")
		}
		if !strings.Contains(safeIndex(msgs, 0), "stale") {
			t.Fatalf("reply must explain the stale decision: %q", safeIndex(msgs, 0))
		}
		// The command path gets the same recovery.
		if err := a.update(func(st *State) { st.PendingClose = true }); err != nil {
			t.Fatal(err)
		}
		a.HandleTelegram(ctx, 1, "/reinvestigate")
		msgs = sink.waitForExact(2, notifyWaitTimeout)
		s = a.snapshot()
		if s.PendingClose || !strings.Contains(safeIndex(msgs, 1), "stale") {
			t.Fatalf("/reinvestigate must also clear the stale decision: pending=%v msg=%q", s.PendingClose, safeIndex(msgs, 1))
		}
	})

	t.Run("unknown action is usage guidance", func(t *testing.T) {
		a := newTestRunner(t, t.TempDir(), "alpha", "owner/alpha")
		a.telegram = NewTelegram("token", 1)
		sink := newCaptureSink()
		withCapturedTelegram(t, sink)
		a.HandleTelegramCallback(ctx, 1, "bogus:1")
		msgs := sink.waitForExact(1, notifyWaitTimeout)
		if !strings.Contains(safeIndex(msgs, 0), "Unknown button") {
			t.Fatalf("unknown action must be usage guidance: %q", safeIndex(msgs, 0))
		}
	})
}

// TestSupervisorRouteCallback: inline-keyboard callbacks route by the project
// id embedded in the button's callback_data; unresolvable targets fail closed.
func TestSupervisorRouteCallback(t *testing.T) {
	ctx := context.Background()

	park := func(a *App) {
		if err := a.update(func(st *State) {
			st.Issue = Issue{Number: 50, URL: "https://github.com/owner/alpha/issues/50"}
			st.Phase, st.BlockedPhase = "blocked", "investigate"
			st.PendingClose = true
		}); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("project-prefixed callback routes to the owning runner", func(t *testing.T) {
		app := newTestRunner(t, t.TempDir(), "alpha", "owner/alpha")
		app.telegram = NewTelegram("token", 1)
		sink := newCaptureSink()
		withCapturedTelegram(t, sink)
		park(app)
		s := &Supervisor{cfg: app.cfg, runners: []*App{app}, runnerIDs: map[string]int{"alpha": 0}}
		s.routeCallback(ctx, 1, "alpha|ri:same")
		msgs := sink.waitForExact(1, notifyWaitTimeout)
		if got := app.snapshot(); got.Phase != "investigate" {
			t.Fatalf("callback must reach the owning runner: phase=%s", got.Phase)
		}
		if !strings.Contains(safeIndex(msgs, 0), "same model") {
			t.Fatalf("reply must come from the runner: %q", safeIndex(msgs, 0))
		}
	})

	t.Run("bare callback routes on a single-runner registry", func(t *testing.T) {
		app := newTestRunner(t, t.TempDir(), "alpha", "owner/alpha")
		app.telegram = NewTelegram("token", 1)
		sink := newCaptureSink()
		withCapturedTelegram(t, sink)
		// No pending decision: the runner answers with the refusal — proof
		// the bare action reached it.
		s := &Supervisor{cfg: app.cfg, runners: []*App{app}, runnerIDs: map[string]int{"alpha": 0}}
		s.routeCallback(ctx, 1, "close")
		msgs := sink.waitForExact(1, notifyWaitTimeout)
		if !strings.Contains(safeIndex(msgs, 0), "Nothing to close") {
			t.Fatalf("bare callback must reach the single runner: %q", safeIndex(msgs, 0))
		}
	})

	t.Run("unknown project id is refused, never guessed", func(t *testing.T) {
		app := newTestRunner(t, t.TempDir(), "alpha", "owner/alpha")
		app.telegram = NewTelegram("token", 1)
		sup := &Supervisor{cfg: app.cfg, runners: []*App{app}, runnerIDs: map[string]int{"alpha": 0}, telegram: NewTelegram("token", 1)}
		sink := newCaptureSink()
		withCapturedTelegram(t, sink)
		park(app)
		sup.routeCallback(ctx, 1, "beta|ri:same")
		msgs := sink.waitForExact(1, notifyWaitTimeout)
		if !strings.Contains(safeIndex(msgs, 0), "Cannot route") {
			t.Fatalf("unknown project must be refused: %q", safeIndex(msgs, 0))
		}
		if got := app.snapshot(); got.Phase != "blocked" {
			t.Fatalf("unknown project callback must not touch the runner: phase=%s", got.Phase)
		}
	})

	t.Run("no runners is answered", func(t *testing.T) {
		sup := &Supervisor{cfg: testConfig(t.TempDir()), telegram: NewTelegram("token", 1)}
		sink := newCaptureSink()
		withCapturedTelegram(t, sink)
		sup.routeCallback(ctx, 1, "alpha|close")
		msgs := sink.waitForExact(1, notifyWaitTimeout)
		if !strings.Contains(safeIndex(msgs, 0), "No projects") {
			t.Fatalf("no-runner callback must be answered: %q", safeIndex(msgs, 0))
		}
	})

	t.Run("unauthorized callback is answered but never routed", func(t *testing.T) {
		app := newTestRunner(t, t.TempDir(), "alpha", "owner/alpha")
		app.cfg.AuthorizedUserID = 2
		app.telegram = NewTelegram("token", 1)
		sup := &Supervisor{cfg: app.cfg, runners: []*App{app}, runnerIDs: map[string]int{"alpha": 0}, telegram: NewTelegram("token", 1)}
		sink := newCaptureSink()
		withCapturedTelegram(t, sink)
		park(app)
		sup.routeCallback(ctx, 1, "alpha|ri:same")
		msgs := sink.waitForExact(1, notifyWaitTimeout)
		if !strings.Contains(safeIndex(msgs, 0), "Access denied") {
			t.Fatalf("unauthorized callback must be refused: %q", safeIndex(msgs, 0))
		}
		if got := app.snapshot(); got.Phase != "blocked" {
			t.Fatalf("unauthorized callback must not reach the runner: phase=%s", got.Phase)
		}
	})
}

// TestCallbackDataEncoding: multi-mode runners embed the project id so the
// Supervisor can route callbacks; legacy runners emit the bare action.
func TestCallbackDataEncoding(t *testing.T) {
	a := newTestRunner(t, t.TempDir(), "alpha", "owner/alpha")
	if got := a.callbackData("close"); got != "alpha|close" {
		t.Fatalf("multi-mode callback data must embed the project id: %q", got)
	}
	if got := a.callbackData("ri:2"); got != "alpha|ri:2" {
		t.Fatalf("multi-mode ri callback data wrong: %q", got)
	}
	a.multiMode = false // legacy single-project runner
	if got := a.callbackData("close"); got != "close" {
		t.Fatalf("legacy callback data must be the bare action: %q", got)
	}
}
