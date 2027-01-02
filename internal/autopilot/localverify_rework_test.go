package autopilot

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// localVerifyFixture builds an App whose checkout exposes exactly one
// discoverable entrypoint — a Makefile `check` target — so the local_verify
// step resolves its check list deterministically (no verify model) and the
// test controls the outcome: failing makes the recipe exit non-zero, passing
// makes it succeed. The origin/main ref exists so the diff fingerprint can be
// computed, and the state carries the issue, base branch and merge policy the
// phase requires.
func localVerifyFixture(t *testing.T, dir string, localFixes int, checkFailing bool) *App {
	t.Helper()
	ctx := context.Background()
	work := filepath.Join(dir, "work")
	if err := os.MkdirAll(work, 0700); err != nil {
		t.Fatal(err)
	}
	gitIn(t, ctx, work, "init", "--quiet", "-b", "main")
	recipe := "check:\n\t@echo running local checks\n\t@exit 1\n"
	if !checkFailing {
		recipe = "check:\n\t@echo local checks pass\n"
	}
	commitIn(t, ctx, work, "initial", "Makefile", recipe)
	head, err := command(ctx, work, "git", "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	gitIn(t, ctx, work, "update-ref", "refs/remotes/origin/main", strings.TrimSpace(head))

	a := newTestRunner(t, dir, "", "owner/repo")
	a.checkout = work
	if err := a.update(func(s *State) {
		s.BaseBranch = "main"
		s.Issue = Issue{Number: 72, Title: "local check rework", URL: "https://github.com/owner/repo/issues/72"}
		s.Phase = "local_verify"
		s.MergePolicy = "manual"
		s.LocalFixes = localFixes
	}); err != nil {
		t.Fatal(err)
	}
	return a
}

// TestLocalVerifyFailureRoutesBackToImplementWithEvidence: a failing local
// check with budget left must return the pipeline to a fresh implementation
// session carrying the check evidence — the handoff report is the local
// verification report and the canonical local-checks.md records the failure.
func TestLocalVerifyFailureRoutesBackToImplementWithEvidence(t *testing.T) {
	a := localVerifyFixture(t, t.TempDir(), 0, true)

	if err := a.step(context.Background(), a.snapshot()); err != nil {
		t.Fatalf("a failing check with budget left must route to implementation, not fail the stage: %v", err)
	}
	s := a.snapshot()
	if s.Phase != "implement" {
		t.Fatalf("a failing local check must return to implement, got phase %q", s.Phase)
	}
	if s.LocalFixes != 1 {
		t.Fatalf("the rework round must consume one fix budget: LocalFixes=%d", s.LocalFixes)
	}
	h, err := a.latestHandoff(72)
	if err != nil {
		t.Fatal(err)
	}
	if h.FromPhase != "local_verify" || h.ToPhase != "implement" {
		t.Fatalf("handoff must record local_verify->implement: %+v", h)
	}
	report := a.readArtifact(72, h.ReportFile)
	if !strings.Contains(report, "FAIL") || !strings.Contains(report, "make check") {
		t.Fatalf("the implementation session must receive the failing-check evidence: %q", report)
	}
	canonical := a.readArtifact(72, "local-checks.md")
	if !strings.Contains(canonical, "FAIL") || !strings.Contains(canonical, "make check") {
		t.Fatalf("local-checks.md must record the failure: %q", canonical)
	}
}

// TestLocalVerifyCorrectionLimitErrorNamesFailingChecks: once the fix budget
// is exhausted the stage must block with an actionable error — the limit, the
// unsatisfied check commands and the evidence file — instead of an opaque
// one-liner, and must not transition anywhere.
func TestLocalVerifyCorrectionLimitErrorNamesFailingChecks(t *testing.T) {
	a := localVerifyFixture(t, t.TempDir(), 0, true)
	if err := a.update(func(s *State) { s.LocalFixes = a.cfg.MaxLocalFixes }); err != nil {
		t.Fatal(err)
	}

	err := a.step(context.Background(), a.snapshot())
	if err == nil {
		t.Fatal("an exhausted fix budget must block the phase")
	}
	msg := err.Error()
	for _, want := range []string{"correction limit", "make check", "local-checks.md"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("block error must name %q to stay actionable: %q", want, msg)
		}
	}
	s := a.snapshot()
	if s.Phase != "local_verify" {
		t.Fatalf("a limit block must stay in the phase, got %q", s.Phase)
	}
	if s.LocalFixes != a.cfg.MaxLocalFixes {
		t.Fatalf("a limit block must not touch the fix budget: %d", s.LocalFixes)
	}
	if a.readArtifact(72, "local-checks.md") == "" {
		t.Fatal("the evidence report must be persisted before the block")
	}
}

// TestLocalVerifyPassingChecksProceedToReview: the happy path stays intact —
// passing checks hand off to review and consume no fix budget.
func TestLocalVerifyPassingChecksProceedToReview(t *testing.T) {
	a := localVerifyFixture(t, t.TempDir(), 0, false)

	if err := a.step(context.Background(), a.snapshot()); err != nil {
		t.Fatalf("passing checks must complete the phase: %v", err)
	}
	s := a.snapshot()
	if s.Phase != "review" {
		t.Fatalf("passing checks must proceed to review, got phase %q", s.Phase)
	}
	if s.LocalFixes != 0 {
		t.Fatalf("passing checks must consume no fix budget: %d", s.LocalFixes)
	}
}

// TestRetryReplenishesLocalFixBudget: a local_verify blocked on the
// correction limit must be recoverable with /retry — the fix budget is
// replenished so the retried gate can route a still-failing change back to
// implementation (the dead-loop regression: without the reset the retried
// gate re-hits the limit immediately and blocks again without ever reaching
// implementation). The reply must state the rework path.
func TestRetryReplenishesLocalFixBudget(t *testing.T) {
	a := newTestRunner(t, t.TempDir(), "alpha", "owner/alpha")
	a.telegram = NewTelegram("token", 1)
	sink := newCaptureSink()
	withCapturedTelegram(t, sink)
	ctx := context.Background()

	if err := a.update(func(s *State) {
		s.Issue = Issue{Number: 72, Title: "checks", URL: "https://github.com/owner/alpha/issues/72"}
		s.Phase, s.BlockedPhase = "blocked", "local_verify"
		s.LocalFixes = 3
		s.Attempts = map[string]int{"local_verify": 3}
	}); err != nil {
		t.Fatal(err)
	}

	a.HandleTelegram(ctx, 1, "/retry")
	msgs := sink.waitForExact(1, notifyWaitTimeout)
	s := a.snapshot()
	if s.Phase != "local_verify" || s.BlockedPhase != "" {
		t.Fatalf("/retry must restart local_verify: phase=%s blocked=%q", s.Phase, s.BlockedPhase)
	}
	if s.LocalFixes != 0 {
		t.Fatalf("/retry must replenish the local fix budget, got %d", s.LocalFixes)
	}
	if s.Attempts["local_verify"] != 0 {
		t.Fatalf("/retry must reset the stage attempts, got %d", s.Attempts["local_verify"])
	}
	if !strings.Contains(safeIndex(msgs, 0), "implementation") {
		t.Fatalf("/retry reply must explain the rework path: %q", safeIndex(msgs, 0))
	}
}

// TestFixReplenishesReviewRoundBudget: the same dead-loop applies to a review
// blocked on the review-round limit — a guided /fix retry must receive a
// fresh round budget alongside the recovery prompt.
func TestFixReplenishesReviewRoundBudget(t *testing.T) {
	a := newTestRunner(t, t.TempDir(), "alpha", "owner/alpha")
	a.telegram = NewTelegram("token", 1)
	sink := newCaptureSink()
	withCapturedTelegram(t, sink)
	ctx := context.Background()

	if err := a.update(func(s *State) {
		s.Issue = Issue{Number: 72, Title: "review loop", URL: "https://github.com/owner/alpha/issues/72"}
		s.Phase, s.BlockedPhase = "blocked", "review"
		s.ReviewRounds = 3
	}); err != nil {
		t.Fatal(err)
	}

	a.HandleTelegram(ctx, 1, "/fix address the reviewer findings")
	sink.waitForExact(1, notifyWaitTimeout)
	s := a.snapshot()
	if s.Phase != "review" || s.BlockedPhase != "" {
		t.Fatalf("/fix must restart review: phase=%s blocked=%q", s.Phase, s.BlockedPhase)
	}
	if s.ReviewRounds != 0 {
		t.Fatalf("/fix must replenish the review round budget, got %d", s.ReviewRounds)
	}
	if s.RecoveryPrompt == "" {
		t.Fatal("/fix must carry the operator instruction")
	}
}