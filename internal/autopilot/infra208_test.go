package autopilot

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Issue #208: a provider memory-guard/OOM rejection arriving through
// stopReason=error must classify as infra (bounded OOM counter, backoff,
// actionable block) and never burn code-fix retries; a failed-then-passed
// stage must record the passing attempt in the handoff and notify recovery.

// observedMemoryGuard is the exact wrapped error the supervisor saw on
// javiyt/blockgrid-rivals #14: RunPi tagged the session-boundary failure
// "(memory/context)" but the deterministic prefix used to route it to the
// code-fix retry path.
const observedMemoryGuard = "Pi final assistant message reported a failure (memory/context): oMLX prefill memory guard rejected this prompt: Prefill would require ~60.75 GB peak (current 60.67 GB + KV+SDPA 75.84 MB) but the prefill limit is 60.62 GB"

func TestClassifyMemoryGuardRejectionIsInfra(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want FailureClass
	}{
		{"observed wrapped guard rejection", errors.New(observedMemoryGuard), FailureOOM},
		{"explicit memory kind beats the marker prefix", errors.New("Pi final assistant message reported a failure (memory/context): kv.cache allocation failed"), FailureOOM},
		{"explicit process-killed kind", errors.New("Pi process failed (process-killed (possible OOM)): signal: killed"), FailureOOM},
		{"explicit execution kind stays execution", errors.New("Pi final assistant message was cut off at the output token limit (stopReason=length) (execution): incomplete"), FailureExecution},
		{"explicit transient kind", errors.New("Pi JSON stream failed (connection/transient): ECONNREFUSED"), FailureRemoteOutage},
		{"untagged loop failure stays execution", errors.New("repetition loop detected: the assistant repeated a fixed sequence"), FailureExecution},
		{"untagged stopReason error stays execution", errors.New("Pi final assistant message reported a failure"), FailureExecution},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyStageError(tc.err, nil); got != tc.want {
				t.Fatalf("ClassifyStageError = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestMemoryErrorsMatchesGuardSignatures: the late-rejection signatures are
// matched by the regex seam, while prose merely mentioning "prefill" is not.
func TestMemoryErrorsMatchesGuardSignatures(t *testing.T) {
	for _, s := range []string{
		"oMLX memory guard rejected this prompt",
		"Prefill would require ~60.75 GB peak but the prefill limit is 60.62 GB",
	} {
		if !memoryErrors.MatchString(s) {
			t.Fatalf("guard signature must match: %q", s)
		}
	}
	if memoryErrors.MatchString("the reviewer discussed prefill optimization ideas") {
		t.Fatal("bare 'prefill' prose must not classify as memory/context")
	}
}

// infraApp returns an App over a throwaway git checkout with a captured
// Telegram seam installed by the caller.
func infraApp(t *testing.T) *App {
	t.Helper()
	dir := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", "-b", "main", dir).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v (%s)", err, out)
	}
	cfg := testConfig(t.TempDir())
	a := &App{cfg: cfg, checkout: dir, statePath: filepath.Join(cfg.StateDir, "state.json"), state: DefaultState(cfg)}
	a.state.BaseBranch = "main"
	a.state.Issue = Issue{Number: 7, Title: "work"}
	a.state.MergePolicy = "auto"
	a.telegram = NewTelegram("token", 123)
	return a
}

// TestOOMFailureUsesSeparateCounterAndNotifies: the memory-guard rejection
// consumes the bounded OOM counter (with backoff and a notification per
// failure), never the code-fix retries, and blocks with the distinct message
// once the budget is exhausted.
func TestOOMFailureUsesSeparateCounterAndNotifies(t *testing.T) {
	a := infraApp(t)
	sink := newCaptureSink()
	withCapturedTelegram(t, sink)
	err := errors.New(observedMemoryGuard)
	if delay := a.handleOOMFailure("review", err); delay <= 0 {
		t.Fatalf("expected a bounded backoff delay, got %s", delay)
	}
	s := a.snapshot()
	if s.OOMCount != 1 {
		t.Fatalf("OOMCount = %d, want 1", s.OOMCount)
	}
	if s.Attempts["review"] != 0 {
		t.Fatalf("infra failure must not consume code-fix retries: %d", s.Attempts["review"])
	}
	if s.Phase == "blocked" {
		t.Fatal("phase must not block on the first OOM failure")
	}
	msgs := sink.waitForExact(1, notifyWaitTimeout)
	if !strings.Contains(safeIndex(msgs, 0), "provider memory/context limit") {
		t.Fatalf("first failure must notify the infra class: %q", safeIndex(msgs, 0))
	}
	for i := 0; i < maxOOMRetries-1; i++ {
		a.handleOOMFailure("review", err)
	}
	s = a.snapshot()
	if s.Phase != "blocked" || s.BlockedPhase != "review" {
		t.Fatalf("expected a blocked phase at the OOM budget, got %q/%q", s.Phase, s.BlockedPhase)
	}
}

// TestRecordHandoffRecordsPassAttemptAndNotifies: a stage that failed before
// passing records the passing verdict attempt in the handoff and notifies the
// recovery; a first-try pass records nothing and notifies nothing.
func TestRecordHandoffRecordsPassAttemptAndNotifies(t *testing.T) {
	ctx := context.Background()
	a := infraApp(t)
	sink := newCaptureSink()
	withCapturedTelegram(t, sink)
	if err := a.update(func(s *State) { s.Attempts["review"] = 1 }); err != nil {
		t.Fatal(err)
	}
	if err := a.recordHandoff(ctx, a.snapshot(), "review", "publish", "# review\n\nVERDICT: PASS\n"); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(a.artifact(7, canonicalReport("review")))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "Recovery audit") || !strings.Contains(string(body), "passing verdict is attempt 2") {
		t.Fatalf("handoff must record the passing attempt:\n%s", body)
	}
	msgs := sink.waitForExact(1, notifyWaitTimeout)
	if !strings.Contains(safeIndex(msgs, 0), "re-ran and passed on attempt 2") {
		t.Fatalf("recovery must be notified: %q", safeIndex(msgs, 0))
	}

	first := infraApp(t)
	sink2 := newCaptureSink()
	withCapturedTelegram(t, sink2)
	if err := first.recordHandoff(ctx, first.snapshot(), "review", "publish", "# review\n\nVERDICT: PASS\n"); err != nil {
		t.Fatal(err)
	}
	body2, err := os.ReadFile(first.artifact(7, canonicalReport("review")))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body2), "Recovery audit") {
		t.Fatal("a first-try pass must not record a recovery audit")
	}
	if msgs := sink2.waitForExact(0, 100*time.Millisecond); len(msgs) != 0 {
		t.Fatalf("a first-try pass must not notify: %v", msgs)
	}
}