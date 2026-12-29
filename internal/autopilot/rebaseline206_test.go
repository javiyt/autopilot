package autopilot

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Issue #206: an upstream base rewrite (force-push with unrelated roots) must
// produce an early actionable re-baseline instead of an opaque gh GraphQL
// "no history in common" failure, and a fingerprint mismatch caused solely by
// the base SHA move must consume a supported re-verification round.

// rewriteRepo builds an upstream remote, a clone with an issue branch
// touching b.txt, and optionally rewrites upstream main with an unrelated
// root. fork is the origin/main SHA the issue branch was created from.
func rewriteRepo(t *testing.T, rewrite bool) (clone, upstream, fork string) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	upstream = filepath.Join(dir, "upstream")
	clone = filepath.Join(dir, "clone")
	git := func(cwd string, args ...string) string {
		t.Helper()
		out, err := command(ctx, cwd, "git", append([]string{"-c", "user.email=test@example.invalid", "-c", "user.name=Test"}, args...)...)
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return strings.TrimSpace(out)
	}
	if err := os.MkdirAll(upstream, 0755); err != nil {
		t.Fatal(err)
	}
	git(upstream, "init", "-q", "-b", "main", ".")
	if err := os.WriteFile(filepath.Join(upstream, "a.txt"), []byte("one\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git(upstream, "add", "a.txt")
	git(upstream, "commit", "-q", "-m", "base1")
	git(dir, "clone", "-q", upstream, clone)
	git(clone, "switch", "-q", "-c", "autopilot/issue-7", "origin/main")
	if err := os.WriteFile(filepath.Join(clone, "b.txt"), []byte("work\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git(clone, "add", "b.txt")
	git(clone, "commit", "-q", "-m", "Implement #7: work")
	fork = git(clone, "rev-parse", "origin/main")
	if rewrite {
		// Unrelated-root rewrite of upstream main (history rewrite / force-push
		// with an unrelated root): the clone's issue branch then shares no
		// history with origin/main.
		git(upstream, "checkout", "-q", "--orphan", "rw")
		git(upstream, "rm", "-rq", "--cached", ".")
		if err := os.WriteFile(filepath.Join(upstream, "a.txt"), []byte("translated\n"), 0600); err != nil {
			t.Fatal(err)
		}
		git(upstream, "add", "a.txt")
		git(upstream, "commit", "-q", "-m", "unrelated rewritten root")
		git(upstream, "update-ref", "refs/heads/main", git(upstream, "rev-parse", "HEAD"))
		git(upstream, "checkout", "-q", "main")
		git(clone, "fetch", "-q", "origin")
	}
	return clone, upstream, fork
}

func testApp(t *testing.T, clone string) *App {
	t.Helper()
	cfg := testConfig(t.TempDir())
	a := &App{cfg: cfg, checkout: clone, statePath: filepath.Join(cfg.StateDir, "state.json"), state: DefaultState(cfg)}
	a.state.BaseBranch = "main"
	a.state.Issue = Issue{Number: 7, Title: "work"}
	a.state.MergePolicy = "auto"
	return a
}

// TestRebaseIssueBranchReplaysIssueCommitsAcrossRewrite: with the fork point
// recorded, the rebase onto the unrelated rewritten base replays ONLY the
// issue's commits (one commit ahead of the new root, base content preserved).
func TestRebaseIssueBranchReplaysIssueCommitsAcrossRewrite(t *testing.T) {
	clone, _, fork := rewriteRepo(t, true)
	ctx := context.Background()
	a := testApp(t, clone)
	a.state.BranchBaseSHA = fork
	note, err := a.rebaseIssueBranch(ctx)
	if err != nil {
		t.Fatalf("rebase across unrelated histories: %v", err)
	}
	if !strings.Contains(note, "fork") {
		t.Fatalf("note must evidence the fork replay: %s", note)
	}
	if _, err := command(ctx, clone, "git", "merge-base", "HEAD", "origin/main"); err != nil {
		t.Fatalf("branch still shares no history with the rewritten base: %v", err)
	}
	count, _ := command(ctx, clone, "git", "rev-list", "--count", "origin/main..HEAD")
	if strings.TrimSpace(count) != "1" {
		t.Fatalf("expected exactly the issue commit replayed, got %q", count)
	}
	body, _ := os.ReadFile(filepath.Join(clone, "a.txt"))
	if strings.TrimSpace(string(body)) != "translated" {
		t.Fatalf("rewritten base content must survive the re-baseline: %q", body)
	}
}

// TestRebaseIssueBranchUnrelatedWithoutForkRecordsError: without a recorded
// fork point the replay cannot be reconstructed deterministically; the error
// must be early and actionable, and no rebase must have run.
func TestRebaseIssueBranchUnrelatedWithoutForkRecordsError(t *testing.T) {
	clone, _, _ := rewriteRepo(t, true)
	ctx := context.Background()
	a := testApp(t, clone)
	before, _ := command(ctx, clone, "git", "rev-parse", "HEAD")
	_, err := a.rebaseIssueBranch(ctx)
	if err == nil || !strings.Contains(err.Error(), "no history in common") || !strings.Contains(err.Error(), "fork point was not recorded") {
		t.Fatalf("expected an early actionable error, got %v", err)
	}
	if _, mbErr := command(ctx, clone, "git", "merge-base", "HEAD", "origin/main"); mbErr == nil {
		t.Fatal("no rebase must have been attempted without a fork point")
	}
	after, _ := command(ctx, clone, "git", "rev-parse", "HEAD")
	if strings.TrimSpace(before) != strings.TrimSpace(after) {
		t.Fatal("HEAD must be untouched when the fork point is missing")
	}
}

// TestPublishUnrelatedHistoryFailsBeforePush: publish must return the
// re-verification sentinel (never push the unrelated branch, never let gh
// produce the opaque GraphQL failure) after re-baselining from the fork.
func TestPublishUnrelatedHistoryFailsBeforePush(t *testing.T) {
	clone, _, fork := rewriteRepo(t, true)
	ctx := context.Background()
	a := testApp(t, clone)
	a.state.BranchBaseSHA = fork
	_, err := a.publish(ctx, a.state, a.state.Issue)
	var reb *rebaselineError
	if !errors.As(err, &reb) {
		t.Fatalf("expected a rebaseline sentinel, got %v", err)
	}
	if !strings.Contains(reb.Reason, "no history in common") {
		t.Fatalf("unexpected sentinel reason: %s", reb.Reason)
	}
	// The branch was never pushed: the remote holds no issue branch.
	ls, _ := command(ctx, clone, "git", "ls-remote", "origin", "refs/heads/"+branchFor(7))
	if strings.TrimSpace(ls) != "" {
		t.Fatalf("unrelated branch must never be pushed, remote holds %q", ls)
	}
	// The re-baseline already happened inside publish.
	if _, mbErr := command(ctx, clone, "git", "merge-base", "HEAD", "origin/main"); mbErr != nil {
		t.Fatalf("publish must have re-baselined before signalling: %v", mbErr)
	}
}

// TestPublishBaseOnlyMoveTriggersReverificationRound: same reviewed content,
// moved origin/<base> SHA -> sentinel (not the opaque gate error).
func TestPublishBaseOnlyMoveTriggersReverificationRound(t *testing.T) {
	clone, upstream, _ := rewriteRepo(t, false)
	ctx := context.Background()
	a := testApp(t, clone)
	fingerprint, err := a.diffFingerprint(ctx)
	if err != nil {
		t.Fatal(err)
	}
	baseSHA, content, paths, err := a.fingerprintParts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	a.state.ReviewedFingerprint = fingerprint
	a.state.ReviewedBaseSHA = baseSHA
	a.state.ReviewedContentFingerprint = content
	a.state.ReviewedPaths = paths
	// The base moves forward upstream (ordinary commit, related history).
	if err := os.WriteFile(filepath.Join(upstream, "c.txt"), []byte("upstream\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git := func(cwd string, args ...string) {
		t.Helper()
		if _, err := command(ctx, cwd, "git", append([]string{"-c", "user.email=test@example.invalid", "-c", "user.name=Test"}, args...)...); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	git(upstream, "add", "c.txt")
	git(upstream, "commit", "-q", "-m", "base moved")
	_, err = a.publish(ctx, a.state, a.state.Issue)
	var reb *rebaselineError
	if !errors.As(err, &reb) {
		t.Fatalf("base-only move must yield the re-verification sentinel, got %v", err)
	}
	if !strings.Contains(reb.Reason, "moved while the reviewed content was unchanged") {
		t.Fatalf("unexpected sentinel reason: %s", reb.Reason)
	}
}

// TestPublishContentDriftKeepsBlockingGate: real content drift after review
// must keep the pre-#206 blocking gate error.
func TestPublishContentDriftKeepsBlockingGate(t *testing.T) {
	clone, upstream, _ := rewriteRepo(t, false)
	ctx := context.Background()
	a := testApp(t, clone)
	fingerprint, err := a.diffFingerprint(ctx)
	if err != nil {
		t.Fatal(err)
	}
	baseSHA, content, paths, err := a.fingerprintParts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	a.state.ReviewedFingerprint = fingerprint
	a.state.ReviewedBaseSHA = baseSHA
	a.state.ReviewedContentFingerprint = content
	a.state.ReviewedPaths = paths
	if err := os.WriteFile(filepath.Join(clone, "b.txt"), []byte("drifted work\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git := func(cwd string, args ...string) {
		t.Helper()
		if _, err := command(ctx, cwd, "git", append([]string{"-c", "user.email=test@example.invalid", "-c", "user.name=Test"}, args...)...); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	git(upstream, "commit", "-q", "--allow-empty", "-m", "base moved")
	_, err = a.publish(ctx, a.state, a.state.Issue)
	if err == nil || !strings.Contains(err.Error(), "source differs from independently reviewed content") {
		t.Fatalf("content drift must keep the blocking gate, got %v", err)
	}
}

// TestStepPublishRebaselineConsumesRound: the publish step consumes one
// bounded re-verification round and returns to local_verify with the review
// evidence invalidated — no manual state.json surgery required.
func TestStepPublishRebaselineConsumesRound(t *testing.T) {
	clone, _, fork := rewriteRepo(t, true)
	ctx := context.Background()
	a := testApp(t, clone)
	a.state.BranchBaseSHA = fork
	a.state.Phase = "publish"
	if err := a.step(ctx, a.state); err != nil {
		t.Fatalf("publish step with a base rewrite: %v", err)
	}
	s := a.snapshot()
	if s.Phase != "local_verify" {
		t.Fatalf("expected a re-verification round, phase is %q", s.Phase)
	}
	if s.BaseSyncRounds != 1 {
		t.Fatalf("expected exactly one round consumed, got %d", s.BaseSyncRounds)
	}
	if s.ReviewedFingerprint != "" {
		t.Fatal("review evidence must be invalidated for the re-verification round")
	}
}