package autopilot

import (
	"strings"
	"testing"
	"time"
)

// TestNotificationScopePrefixes (issue #22, AC-6): every Telegram notification
// from a multi-project runner carries the project scope — alias, repository,
// active issue number and phase — while the legacy single-project output is
// byte-identical to today. Each subtest uses a fresh sink and joins its
// notify goroutine on the exact expected count before returning.
func TestNotificationScopePrefixes(t *testing.T) {
	t.Run("multi-with-issue", func(t *testing.T) {
		a := newTestRunner(t, t.TempDir(), "alpha", "owner/alpha")
		if err := a.update(func(s *State) {
			s.Issue = Issue{Number: 5, Title: "fix the parser"}
			s.Phase = "implement"
			s.MergePolicy = "manual"
		}); err != nil {
			t.Fatal(err)
		}
		a.telegram = NewTelegram("token", 123)
		sink := newCaptureSink()
		withCapturedTelegram(t, sink)

		a.notify("stage finished")
		msgs := sink.waitForExact(1, notifyWaitTimeout)
		want := "alpha | owner/alpha | issue #5 (implement) | stage finished"
		if got := safeIndex(msgs, 0); got != want {
			t.Fatalf("multi notification must carry alias, repo, issue and phase:\n got %q\nwant %q", got, want)
		}
	})
	t.Run("multi-no-issue", func(t *testing.T) {
		a := newTestRunner(t, t.TempDir(), "alpha", "owner/alpha")
		a.telegram = NewTelegram("token", 123)
		sink := newCaptureSink()
		withCapturedTelegram(t, sink)

		a.notify("hello")
		msgs := sink.waitForExact(1, notifyWaitTimeout)
		want := "alpha | owner/alpha | hello"
		if got := safeIndex(msgs, 0); got != want {
			t.Fatalf("no-issue notification scope must be alias + repo:\n got %q\nwant %q", got, want)
		}
	})
	t.Run("legacy-byte-identical", func(t *testing.T) {
		a := newTestRunner(t, t.TempDir(), "", "owner/repo") // ctx.ID == "" => legacy
		a.multiMode = false
		a.telegram = NewTelegram("token", 123)
		sink := newCaptureSink()
		withCapturedTelegram(t, sink)

		a.notify("hello")
		msgs := sink.waitForExact(1, notifyWaitTimeout)
		if got := safeIndex(msgs, 0); got != "hello" {
			t.Fatalf("legacy notification must be byte-identical, got %q", got)
		}
	})
	t.Run("no-telegram-no-send", func(t *testing.T) {
		a := newTestRunner(t, t.TempDir(), "alpha", "owner/alpha")
		sink := newCaptureSink()
		withCapturedTelegram(t, sink)

		a.notify("hello") // telegram nil: notify must not send
		msgs := sink.waitForExact(0, 100*time.Millisecond)
		if len(msgs) != 0 {
			t.Fatalf("nil-telegram runner must not send: %v", msgs)
		}
	})
}

// TestStatusHeaderMultiVsLegacy (issue #22, AC-2): a multi-project runner's
// /status output is self-describing (alias + repository header) so an
// operator reading /status <id> knows which project it is; the legacy
// single-project output keeps byte-identical body and no header.
func TestStatusHeaderMultiVsLegacy(t *testing.T) {
	a := newTestRunner(t, t.TempDir(), "alpha", "owner/alpha")
	if err := a.update(func(s *State) {
		s.Issue = Issue{Number: 7, Title: "t"}
		s.Phase = "implement"
		s.MergePolicy = "manual"
	}); err != nil {
		t.Fatal(err)
	}
	if got := a.Status(); !strings.HasPrefix(got, "Project alpha (owner/alpha):\nIssue #7: t\n") {
		t.Fatalf("multi /status must be self-describing:\n%q", got)
	}

	legacy := newTestRunner(t, t.TempDir(), "", "owner/repo")
	legacy.multiMode = false
	if err := legacy.update(func(s *State) {
		s.Issue = Issue{Number: 7, Title: "t"}
		s.Phase = "implement"
		s.MergePolicy = "manual"
	}); err != nil {
		t.Fatal(err)
	}
	l := legacy.Status()
	if strings.Contains(l, "Project ") {
		t.Fatalf("legacy /status must not gain a header: %q", l)
	}
	if !strings.HasPrefix(l, "Issue #7: t\n") {
		t.Fatalf("legacy /status body changed: %q", l)
	}
}
