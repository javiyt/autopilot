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
	t.Cleanup(func() {
		drainNotifications(t)
		_ = swapTelegramSend(prev)
	})
}

// legacyHelpText is the single-project /help reply (byte-identical contract,
// issue #22 AC-9): multi-project mode may append to it, never rewrite it.
const legacyHelpText = "Commands:\n/begin <repo> [milestone]: start manual work on specific repo/milestone\n/status: current issue\n/models: available models\n/use <investigate|plan|verify|implement|review|chat|triage> <number>: change model\n/chat: pause and enter read-only diagnostic chat (subsequent text is a question)\n/ask <question>: one read-only answer\n/exit: exit chat mode\n/fix <prompt>: send recovery instruction and retry blocked issue\n/retry: retry blocked phase\n/pause, /resume: pause/resume between stages\n/skip: skip current blocked issue"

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
		"/status, /models, /use, /pause, /resume, /retry, /skip, /fix, /chat, /ask, /exit", "LAST",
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
