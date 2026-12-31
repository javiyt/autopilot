package autopilot

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

func (a *App) ghArgs(args ...string) ([]string, error) {
	if strings.TrimSpace(a.cfg.Repo) == "" {
		return nil, errors.New("no repository configured; send /begin <repo> first")
	}
	// `repo view` and `repo clone` take the repository as a positional argument
	// and reject the --repo flag; every other subcommand accepts the flag.
	if len(args) >= 2 && args[0] == "repo" && (args[1] == "view" || args[1] == "clone") {
		return append([]string{args[0], args[1], a.cfg.Repo}, args[2:]...), nil
	}
	// `gh api` is the one exception among flag-accepting subcommands: it has
	// NO --repo flag at all (the endpoint path carries owner/repo) and exits 1
	// with "unknown flag: --repo". Appending it made every a.gh(ctx, "api", ...)
	// call fail — hasPRTriggeredCI then fell into its conservative "repo has
	// CI" path and ci_policy=skip_if_none never proceeded. Every api caller
	// passes a fully-qualified repos/<owner>/<repo>/... endpoint.
	if len(args) >= 1 && args[0] == "api" {
		return args, nil
	}
	return append(args, "--repo", a.cfg.Repo), nil
}

func (a *App) gh(ctx context.Context, args ...string) (string, error) {
	full, err := a.ghArgs(args...)
	if err != nil {
		return "", err
	}
	return command(ctx, "", "gh", full...)
}

// headIssue returns the first queue entry that is neither skipped nor
// completed. Skipped and completed issues are never silently re-executed.
func (a *App) headIssue(issues []QueueIssue, queue []int) (Issue, bool) {
	byNumber := map[int]QueueIssue{}
	for _, issue := range issues {
		byNumber[issue.Number] = issue
	}
	for _, n := range queue {
		if a.isSkipped(n) || a.isCompleted(n) {
			continue
		}
		q, ok := byNumber[n]
		if !ok {
			continue
		}
		return Issue{Number: q.Number, Title: q.Title, Body: q.Body, URL: q.URL, Milestone: q.Milestone}, true
	}
	return Issue{}, false
}

func (a *App) isSkipped(number int) bool {
	return a.hasRecord("skipped.json", number)
}

func (a *App) isCompleted(number int) bool {
	return a.hasRecord("completed.json", number)
}

func (a *App) hasRecord(filename string, number int) bool {
	data, err := os.ReadFile(filepath.Join(a.cfg.StateDir, filename))
	if err != nil {
		return false
	}
	var skipped map[int]bool
	return json.Unmarshal(data, &skipped) == nil && skipped[number]
}

func (a *App) skipIssue(number int) error {
	return a.recordIssue("skipped.json", number)
}

func (a *App) recordIssue(filename string, number int) error {
	path := filepath.Join(a.cfg.StateDir, filename)
	var skipped map[int]bool
	data, _ := os.ReadFile(path)
	_ = json.Unmarshal(data, &skipped)
	if skipped == nil {
		skipped = make(map[int]bool)
	}
	skipped[number] = true
	return atomicJSON(path, skipped)
}

// ensureCheckout creates a dedicated clone once, without selecting an issue
// branch or discarding pre-existing local work. Repository setup owns that gate.
func (a *App) ensureCheckout(ctx context.Context) error {
	if _, err := os.Stat(filepath.Join(a.checkout, ".git")); errors.Is(err, os.ErrNotExist) {
		if err = os.MkdirAll(filepath.Dir(a.checkout), 0700); err != nil {
			return err
		}
		if _, err = command(ctx, "", "gh", "repo", "clone", a.cfg.Repo, a.checkout, "--", "--quiet"); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	return nil
}

// prepareIssueBranch is called at implementation, never during investigation
// or planning. A rework round reuses the same branch and its uncommitted files.
func (a *App) prepareIssueBranch(ctx context.Context, issue Issue) error {
	branch := branchFor(issue.Number)
	if _, err := os.Stat(filepath.Join(a.checkout, ".git")); err != nil {
		return err
	}
	a.recoverInterruptedRebase(ctx)
	current, err := command(ctx, a.checkout, "git", "branch", "--show-current")
	if err != nil {
		return err
	}
	if strings.TrimSpace(current) != branch {
		status, err := command(ctx, a.checkout, "git", "status", "--porcelain")
		if err != nil {
			return err
		}
		if strings.TrimSpace(status) != "" {
			return errors.New("checkout contains uncommitted changes; refusing to switch branches")
		}
		if _, err = command(ctx, a.checkout, "git", "show-ref", "--verify", "--quiet", "refs/heads/"+branch); err == nil {
			_, err = command(ctx, a.checkout, "git", "switch", branch)
			return err
		}
		if _, err = command(ctx, a.checkout, "git", "show-ref", "--verify", "--quiet", "refs/remotes/origin/"+branch); err == nil {
			_, err = command(ctx, a.checkout, "git", "switch", "-c", branch, "--track", "origin/"+branch)
			return err
		}
		base := a.snapshot().BaseBranch
		if base == "" {
			return errors.New("default branch not recorded by repository_setup")
		}
		_, err = command(ctx, a.checkout, "git", "switch", "-c", branch, "origin/"+base)
		if err != nil {
			return err
		}
		// Record the fork point (issue #206): after an upstream history rewrite
		// this SHA is the only deterministic way to replay the issue's own
		// commits onto the rewritten base (git rebase --onto). Best effort:
		// a missing record degrades to the early actionable error, never to a
		// wrong rebase.
		if fork, forkErr := command(ctx, a.checkout, "git", "rev-parse", "origin/"+base); forkErr == nil {
			if fork = strings.TrimSpace(fork); fork != "" {
				if err := a.update(func(st *State) {
					if st.BranchBaseSHA == "" {
						st.BranchBaseSHA = fork
					}
				}); err != nil {
					return err
				}
			}
		}
	}
	// The base can move while this issue's earlier rounds ran, and publishing
	// against a stale base produces a merge-ineligible PR head. Keep the
	// working tree on the current base so the model implements against what
	// CI will actually test. Only a clean tree is rebased: an uncommitted
	// rework round picks the moved base up at the merge stage instead.
	if base := a.snapshot().BaseBranch; base != "" {
		dirty, err := command(ctx, a.checkout, "git", "status", "--porcelain")
		if err != nil {
			return err
		}
		if strings.TrimSpace(dirty) != "" {
			return nil
		}
		if behind, err := a.baseAheadCount(ctx, "HEAD"); err != nil {
			return err
		} else if behind > 0 {
			if _, err := a.rebaseIssueBranch(ctx); err != nil {
				var conflict *RebaseConflictError
				if !errors.As(err, &conflict) {
					return err
				}
				// Content conflict (issue #44): the implement stage runs in this
				// same checkout, so resolve the conflict before the model starts
				// instead of after. No base-sync round is consumed here: this is
				// a one-shot preparation step bounded by the stage-retry budget.
				if _, err := a.resolveRebaseConflict(ctx, a.snapshot(), conflict); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// recoverInterruptedRebase aborts a rebase left in progress by a crash. The
// only rebase this checkout ever runs is one this supervisor started, so an
// in-progress rebase is always stale state to clear, not user work.
func (a *App) recoverInterruptedRebase(ctx context.Context) {
	if _, err := command(ctx, a.checkout, "git", "rebase", "--abort"); err == nil {
		log.Printf("aborted an interrupted rebase before continuing")
	}
}

// baseAheadCount fetches the remote and reports how many commits of
// origin/<base> the given ref lacks. A count above zero means the ref is
// behind the moved base: GitHub holds the merge gate until the PR head
// contains the new base commits.
func (a *App) baseAheadCount(ctx context.Context, ref string) (int, error) {
	base := a.snapshot().BaseBranch
	if base == "" {
		return 0, errors.New("base branch not recorded by repository_setup")
	}
	if _, err := command(ctx, a.checkout, "git", "fetch", "origin"); err != nil {
		return 0, err
	}
	out, err := command(ctx, a.checkout, "git", "rev-list", "--count", ref+"..origin/"+base)
	if err != nil {
		return 0, err
	}
	n, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil {
		return 0, fmt.Errorf("unparseable rev-list count %q: %w", out, err)
	}
	return n, nil
}

// RebaseConflictError is returned by rebaseIssueBranch when the rebase onto
// the moved base stops at a content conflict (as opposed to a dirty-tree or
// git infrastructure failure). Unlike a plain rebase failure, the conflicted
// rebase state is left in place: the implementation LLM is dispatched over it
// to resolve the conflict (issue #44), and the caller aborts it when the
// fallback is declined or exceeds the round budget.
type RebaseConflictError struct {
	BaseBranch string   // base branch the rebase targeted (without origin/)
	Conflicted []string // files with unmerged content
	BeforeSHA  string   // HEAD before the rebase started
}

func (e *RebaseConflictError) Error() string {
	return fmt.Sprintf("rebase onto origin/%s hit a content conflict in: %s; dispatching the implementation LLM to resolve it", e.BaseBranch, strings.Join(e.Conflicted, ", "))
}

// rebaseIssueBranch rewrites the dedicated issue branch on top of the moved
// base. Go owns this mutation: this supervisor created and pushes the branch
// exclusively. A content conflict is returned as *RebaseConflictError with the
// conflicted rebase state LEFT IN PLACE for the implementation LLM (issue
// #44); any other failure aborts the rebase and names the evidence.
func (a *App) rebaseIssueBranch(ctx context.Context) (string, error) {
	base := a.snapshot().BaseBranch
	if base == "" {
		return "", errors.New("base branch not recorded by repository_setup")
	}
	dirty, err := command(ctx, a.checkout, "git", "status", "--porcelain")
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(dirty) != "" {
		return "", errors.New("refusing to rebase a checkout with uncommitted changes")
	}
	before, err := command(ctx, a.checkout, "git", "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	before = strings.TrimSpace(before)
	// Unrelated histories (issue #206): after an upstream history rewrite the
	// branch shares no commits with origin/<base>. A plain rebase would replay
	// the ENTIRE stale base history on top of the new base; the fork point
	// recorded at branch creation replays only the issue's own commits.
	rebaseArgs := []string{"rebase", "origin/" + base}
	ontoUsed := false
	fork := strings.TrimSpace(a.snapshot().BranchBaseSHA)
	if _, err := command(ctx, a.checkout, "git", "merge-base", "HEAD", "origin/"+base); err != nil {
		if fork == "" {
			return "", fmt.Errorf("branch has no history in common with origin/%s after an upstream history rewrite and the fork point was not recorded; re-create the issue branch from origin/%s", base, base)
		}
		rebaseArgs = []string{"rebase", "--onto", "origin/" + base, fork}
		ontoUsed = true
	}
	if _, err = command(ctx, a.checkout, "git", append(gitServiceIdentity, rebaseArgs...)...); err != nil {
		conflicted, _ := command(ctx, a.checkout, "git", "diff", "--name-only", "--diff-filter=U")
		if files := strings.Fields(conflicted); len(files) > 0 {
			// Content conflict: leave the conflicted rebase state in place so
			// the implementation LLM can resolve it (issue #44). The caller owns
			// the abort when the fallback is unavailable or fails.
			return "", &RebaseConflictError{BaseBranch: base, Conflicted: files, BeforeSHA: before}
		}
		command(ctx, a.checkout, "git", "rebase", "--abort")
		return "", fmt.Errorf("rebase onto origin/%s failed and was aborted; resolve the base move with /fix or manually", base)
	}
	after, err := command(ctx, a.checkout, "git", "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	if ontoUsed {
		return fmt.Sprintf("replayed the issue commits %s -> %s onto origin/%s from fork %s (unrelated histories)", before, strings.TrimSpace(after), base, fork), nil
	}
	return fmt.Sprintf("rebased %s -> %s onto origin/%s", before, strings.TrimSpace(after), base), nil
}

// rebaseConflictPrompt composes the fixed prompt for the implementation LLM
// that resolves the content conflict left in the rebase state by
// rebaseIssueBranch (issue #44, AC-2). It names the conflicted files, forbids
// the destructive git commands, and allows exactly the resolving tool set. Go
// owns the outcome: it inspects the rebase state after the session, never the
// model's self-report.
func rebaseConflictPrompt(base string, conflicted []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "You are in a Git repository with a rebase in progress. The rebase of the\ncurrent branch onto origin/%s has stopped at a content conflict.\n\nConflicted files:\n", base)
	for _, f := range conflicted {
		fmt.Fprintf(&b, "  %s\n", f)
	}
	b.WriteString(`
Your task: resolve the rebase conflict.

Rules:
- Read each conflicted file. The conflict markers (<<<<<<< / ======= / >>>>>>>)
  show "ours" (the issue branch's version) and "theirs" (the base branch's
  version). Preserve BOTH sides' behavior: merge the changes so that no
  functionality from either side is silently dropped.
- You may edit the conflicted files to produce a correct resolution.
- After editing, stage each resolved file with: git add <file>
- Then complete the rebase with: git rebase --continue
  (Git may stop at additional commits; resolve each one the same way until
  the rebase finishes.)
- FORBIDDEN: git reset --hard, git clean -fd, git checkout -f. These destroy
  work. If you cannot produce a correct resolution, the ONLY acceptable exit
  is: git rebase --abort
- Do NOT create or delete files outside the conflicted set.
- Do NOT run git commit, git push, or any GitHub CLI command.

If you successfully complete the rebase (git rebase --continue finishes
without error), respond with a brief summary of what you resolved in each
file. If you abort, state that the rebase was aborted and why.
`)
	return b.String()
}

// rebaseInProgress reports whether a rebase is currently in progress in the
// checkout: git keeps a rebase-merge or rebase-apply state directory in the
// git dir until the rebase completes or is aborted.
func (a *App) rebaseInProgress(ctx context.Context) (bool, error) {
	gitDir, err := command(ctx, a.checkout, "git", "rev-parse", "--absolute-git-dir")
	if err != nil {
		return false, err
	}
	gitDir = strings.TrimSpace(gitDir)
	for _, marker := range []string{"rebase-merge", "rebase-apply"} {
		if _, err := os.Stat(filepath.Join(gitDir, marker)); err == nil {
			return true, nil
		}
	}
	return false, nil
}

// resolveRebaseConflict dispatches one implement-role Pi session over the
// conflicted rebase state left by rebaseIssueBranch (issue #44, AC-2/AC-5).
// The model resolves the conflict and continues the rebase; Go then inspects
// the checkout as the authoritative outcome: a completed rebase with a clean,
// up-to-date branch is success; an aborted, still-in-progress, or behind
// rebase is a failed round (the caller applies the existing retry/block
// budget semantics). No elevated permissions: the same implement profile and
// tool set as the regular implement stage.
func (a *App) resolveRebaseConflict(ctx context.Context, s State, conflict *RebaseConflictError) (string, error) {
	if _, err := a.runStage(ctx, s, "implement", rebaseConflictPrompt(conflict.BaseBranch, conflict.Conflicted), false); err != nil {
		a.recoverInterruptedRebase(ctx)
		return "", fmt.Errorf("implementation LLM session failed during conflict resolution: %w", err)
	}
	inProgress, err := a.rebaseInProgress(ctx)
	if err != nil {
		return "", err
	}
	if inProgress {
		// The LLM left the rebase in progress (crash or unfinished):
		// aborting restores the pre-rebase branch so the round can retry.
		a.recoverInterruptedRebase(ctx)
		return "", fmt.Errorf("implementation LLM left the rebase in progress; aborted it and the round failed")
	}
	status, err := command(ctx, a.checkout, "git", "status", "--porcelain")
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(status) != "" {
		// Uncommitted leftovers from the LLM session are not a completed
		// rebase; clear any rebase state and fail the round.
		a.recoverInterruptedRebase(ctx)
		return "", fmt.Errorf("implementation LLM ended with uncommitted changes; the round failed")
	}
	behind, err := a.baseAheadCount(ctx, "HEAD")
	if err != nil {
		return "", err
	}
	if behind > 0 {
		// The LLM aborted the rebase or resolved it incompletely: the branch
		// is still behind the moved base, so the round failed.
		return "", fmt.Errorf("implementation LLM did not complete the rebase (branch still %d commit(s) behind origin/%s); the round failed", behind, conflict.BaseBranch)
	}
	after, err := command(ctx, a.checkout, "git", "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("conflict resolved by implementation LLM: rebased %s -> %s onto origin/%s", conflict.BeforeSHA, strings.TrimSpace(after), conflict.BaseBranch), nil
}

func branchFor(number int) string { return "autopilot/issue-" + strconv.Itoa(number) }

// ghIssueState returns the GitHub issue state (OPEN/CLOSED) for number.
func (a *App) ghIssueState(ctx context.Context, number int) (string, error) {
	out, err := a.gh(ctx, "issue", "view", strconv.Itoa(number), "--json", "state")
	if err != nil {
		return "", err
	}
	var st struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		return "", err
	}
	return st.State, nil
}

// closeCompletedIssue executes the /close decision for an issue whose
// investigation reported STATUS: ALREADY_DONE: it closes the issue on GitHub
// with the investigation report as the comment (or posts the comment when the
// issue is already closed), records it as completed, releases the lease and
// cleans up the per-issue disk, so the work loop moves to the next eligible
// issue. Closing is a GitHub mutation: the coordination fence is re-verified
// immediately before it. The state reset mirrors complete() exactly.
func (a *App) closeCompletedIssue(ctx context.Context, s State) error {
	issue := s.Issue
	if err := a.fenceGate(ctx); err != nil {
		return err
	}
	comment := a.closeComment(s)
	state, err := a.ghIssueState(ctx, issue.Number)
	if err != nil {
		return err
	}
	switch state {
	case "OPEN":
		if _, err := a.gh(ctx, "issue", "close", strconv.Itoa(issue.Number), "--comment", comment); err != nil {
			// The network can fail after GitHub closed the issue; reconcile
			// before reporting instead of leaving the decision half-done.
			if cur, e := a.ghIssueState(ctx, issue.Number); e == nil && cur == "CLOSED" {
				// closed: proceed
			} else {
				return err
			}
		}
	default:
		// Already CLOSED: document the conclusion on the issue. If the
		// comment fails the issue state already matches the operator's
		// decision, so it is recorded with a warning, never blocked.
		if _, err := a.gh(ctx, "issue", "comment", strconv.Itoa(issue.Number), "--body", comment); err != nil {
			log.Printf("issue %d: already closed; documenting comment failed: %v", issue.Number, err)
		}
	}
	if err := a.recordIssue("completed.json", issue.Number); err != nil {
		return err
	}
	repo := s.Repo
	if repo == "" {
		repo = a.cfg.Repo
	}
	a.releaseIssueLease(repo, issue.Number)
	a.cleanupIssue(issue.Number)
	a.notify(fmt.Sprintf("🔒 Issue #%d closed on GitHub with an investigation comment: the work is already complete. Moving to the next eligible issue.", issue.Number))
	return a.update(func(st *State) {
		previousModels, offset, paused := st.RoleModels, st.TelegramOffset, st.Paused
		// The triage baseline outlives the closed issue, mirroring complete().
		triagedRepo, triagedSeen, triagedOrder := st.TriagedRepo, st.TriagedSeen, st.TriagedOrder
		*st = DefaultState(a.cfg)
		st.RoleModels, st.TelegramOffset, st.Paused = previousModels, offset, paused
		st.TriagedRepo, st.TriagedSeen, st.TriagedOrder = triagedRepo, triagedSeen, triagedOrder
	})
}

// closeComment builds the comment posted when an already-complete issue is
// closed: the conclusion, then the investigation report persisted as
// evidence (context.md) truncated to a bounded comment size. LastError is the
// fallback when the artifact is missing.
func (a *App) closeComment(s State) string {
	report := a.readArtifact(s.Issue.Number, "context.md")
	if strings.TrimSpace(report) == "" {
		report = s.LastError
	}
	return "pi-autopilot investigation: the work for this issue is already complete (already closed, implemented or delivered by other accepted work). Closing with the investigation evidence below.\n\n---\n\n" + truncate(report, 5000)
}

// gitServiceIdentity gives Go-owned commits a deterministic committer
// identity. Hosted runners and service containers ship no global git
// identity, and rebases and work-in-progress commits must not depend on
// whatever the host happens to configure: they must read as autopilot work.
var gitServiceIdentity = []string{"-c", "user.name=pi-autopilot", "-c", "user.email=pi-autopilot@localhost"}

// rebaselineError is the publish-side signal (issue #206) that origin/<base>
// moved in a way publication cannot paper over: an upstream history rewrite
// that left the issue branch without shared history, or a base-only
// fingerprint move. The publish step consumes one bounded re-verification
// round and returns to local_verify, mirroring the merge-step base sync; no
// manual state.json surgery is ever required.
type rebaselineError struct {
	Reason string // short human-readable cause
	Note   string // evidence of the re-baseline already performed
}

func (e *rebaselineError) Error() string { return e.Reason }

// rebaselineUnrelatedHistory replays the issue's own commits onto the
// rewritten origin/<base> after publish discovered the issue branch shares no
// history with it (issue #206). rebaseIssueBranch dispatches to the
// fork-point rebase --onto variant; a content conflict goes through the same
// implementation-LLM resolution as the merge-step base sync (#44). The caller
// turns success into a bounded re-verification round.
func (a *App) rebaselineUnrelatedHistory(ctx context.Context, s State, base string) (string, error) {
	note, err := a.rebaseIssueBranch(ctx)
	var conflict *RebaseConflictError
	if err != nil && !errors.As(err, &conflict) {
		a.recoverInterruptedRebase(ctx)
		return "", err
	}
	if err != nil {
		if _, err := a.resolveRebaseConflict(ctx, s, conflict); err != nil {
			return "", fmt.Errorf("re-baseline conflict resolution failed after an upstream history rewrite: %w", err)
		}
		note = "the rebase conflict was resolved by the implementation LLM"
	}
	return note, nil
}

func (a *App) publish(ctx context.Context, s State, issue Issue) (int, error) {
	// Coordination fence (issue #24 AC-3): publish commits, pushes and
	// creates/edits the PR — every one is a GitHub mutation. The lease must be
	// verified IMMEDIATELY before them; a stale owner aborts before touching
	// GitHub.
	if err := a.fenceGate(ctx); err != nil {
		return 0, err
	}
	branch := branchFor(issue.Number)
	current, err := command(ctx, a.checkout, "git", "branch", "--show-current")
	if err != nil || strings.TrimSpace(current) != branch {
		return 0, errors.New("not on the expected issue branch")
	}
	base := a.snapshot().BaseBranch
	if base == "" {
		return 0, errors.New("base branch was not established")
	}
	// Stale-base pre-check (issue #206): fetch so origin/<base> is current,
	// then require the issue branch to share history with it. After an
	// upstream history rewrite the branch shares no commits; pushing it anyway
	// makes gh pr create fail opaquely with a GraphQL "no history in common"
	// error. Re-baseline from the recorded fork point instead and consume a
	// bounded re-verification round.
	if _, err := command(ctx, a.checkout, "git", "fetch", "origin"); err != nil {
		return 0, err
	}
	if _, err := command(ctx, a.checkout, "git", "merge-base", "HEAD", "origin/"+base); err != nil {
		note, rebErr := a.rebaselineUnrelatedHistory(ctx, s, base)
		if rebErr != nil {
			return 0, rebErr
		}
		return 0, &rebaselineError{Reason: "issue branch has no history in common with origin/" + base + " after an upstream history rewrite", Note: note}
	}
	fingerprint, err := a.diffFingerprint(ctx)
	if err != nil {
		return 0, err
	}
	snap := a.snapshot()
	if fingerprint != snap.ReviewedFingerprint || fingerprint == "" {
		// Base-only move (issue #206): the reviewed content is unchanged but
		// origin/<base> moved, so the stored fingerprint can never match
		// again. Consume a re-verification round instead of blocking
		// publication forever; real content drift keeps the blocking gate.
		if snap.ReviewedFingerprint != "" && snap.ReviewedBaseSHA != "" && len(snap.ReviewedPaths) > 0 {
			if curBase, err := command(ctx, a.checkout, "git", "rev-parse", "origin/"+base); err != nil {
				return 0, err
			} else if content, err := a.contentFingerprintFor(ctx, snap.ReviewedPaths); err != nil {
				return 0, err
			} else if strings.TrimSpace(curBase) != snap.ReviewedBaseSHA && content == snap.ReviewedContentFingerprint {
				return 0, &rebaselineError{
					Reason: "origin/" + base + " moved while the reviewed content was unchanged",
					Note:   fmt.Sprintf("reviewed against base %s; origin/%s is now %s; content fingerprint unchanged", truncate(snap.ReviewedBaseSHA, 12), base, truncate(curBase, 12)),
				}
			}
		}
		return 0, errors.New("source differs from independently reviewed content; return to local verification and review")
	}
	status, err := command(ctx, a.checkout, "git", "status", "--porcelain")
	if err != nil {
		return 0, err
	}
	if strings.TrimSpace(status) != "" {
		// All source files in this dedicated clean clone belong to this issue.
		// External evidence is deliberately kept outside the repository.
		if _, err = command(ctx, a.checkout, "git", "add", "--all"); err != nil {
			return 0, err
		}
		if _, err = command(ctx, a.checkout, "git", append(gitServiceIdentity, "commit", "-m", fmt.Sprintf("Implement #%d: %s", issue.Number, truncate(issue.Title, 60)))...); err != nil {
			return 0, err
		}
	}
	// An empty issue is not a successful implementation.
	changes, err := command(ctx, a.checkout, "git", "rev-list", "--count", "origin/"+base+"..HEAD")
	if err != nil || strings.TrimSpace(changes) == "0" {
		return 0, errors.New("no commits found for issue; PR creation refused")
	}
	existingPR, err := a.prForBranch(ctx, branch)
	if err != nil {
		return 0, err
	}
	if err := a.pushIssueBranch(ctx, branch); err != nil {
		return 0, err
	}
	after, err := a.diffFingerprint(ctx)
	if err != nil || after != fingerprint {
		return 0, errors.New("content changed during publication")
	}
	if existingPR > 0 {
		// Reuse the PR, but refresh its description to keep the closing keyword
		// and the local evidence correct after an additional repair commit.
		body := a.prBody(ctx, s, issue)
		if _, err := a.gh(ctx, "pr", "edit", strconv.Itoa(existingPR), "--body", body); err != nil {
			return 0, err
		}
		return existingPR, nil
	}
	prBody := a.prBody(ctx, s, issue)
	_, err = a.gh(ctx, "pr", "create", "--base", base, "--head", branch, "--title", issue.Title, "--body", prBody)
	if err != nil {
		// The network can fail after GitHub created the PR; reconcile before retrying.
		if existing, _ := a.prForBranch(ctx, branch); existing > 0 {
			return existing, nil
		}
		return 0, err
	}
	return a.prForBranch(ctx, branch)
}

// pushIssueBranch publishes the issue branch. A deterministic base sync
// rewrites branch commits, so the local head and the remote branch diverge;
// this supervisor owns the branch exclusively, so a lease-protected force
// push then updates the remote without ever clobbering an intervening push.
// Any other push failure stands.
func (a *App) pushIssueBranch(ctx context.Context, branch string) error {
	_, err := command(ctx, a.checkout, "git", "push", "--set-upstream", "origin", branch)
	if err == nil {
		return nil
	}
	remote := "origin/" + branch
	ancestor := func(from, to string) bool {
		_, e := command(ctx, a.checkout, "git", "merge-base", "--is-ancestor", from, to)
		return e == nil
	}
	if !ancestor(remote, "HEAD") && !ancestor("HEAD", remote) {
		if _, forceErr := command(ctx, a.checkout, "git", "push", "--force-with-lease", "origin", branch); forceErr == nil {
			return nil
		} else {
			return forceErr
		}
	}
	return err
}

func (a *App) prForBranch(ctx context.Context, branch string) (int, error) {
	out, err := a.gh(ctx, "pr", "list", "--state", "all", "--head", branch, "--json", "number,state", "--limit", "20")
	if err != nil {
		return 0, err
	}
	var prs []struct {
		Number int    `json:"number"`
		State  string `json:"state"`
	}
	if err = json.Unmarshal([]byte(out), &prs); err != nil {
		return 0, err
	}
	for _, pr := range prs {
		if pr.State == "OPEN" || pr.State == "MERGED" {
			return pr.Number, nil
		}
	}
	return 0, nil
}

type CheckSummary struct {
	Pending      bool
	Failed       bool
	Success      bool
	// None marks "zero checks ever reported" (issue #207): distinct from
	// pending (checks expected but not finished yet) and from a reported
	// state. The ci gate treats the three differently per ci_policy.
	None         bool
	Details      string
	FailedLinks  []string
	PendingLinks []string
}

func ParseChecks(data []byte) (CheckSummary, error) {
	var checks []struct {
		Name   string `json:"name"`
		Bucket string `json:"bucket"`
		State  string `json:"state"`
		Link   string `json:"link"`
	}
	if err := json.Unmarshal(data, &checks); err != nil {
		return CheckSummary{}, err
	}
	status := CheckSummary{}
	for _, c := range checks {
		switch c.Bucket {
		case "pass":
			status.Success = true
		case "fail", "cancel":
			status.Failed, status.Success = true, false
			status.Details += c.Name + ": " + c.State + "; "
			if c.Link != "" {
				status.FailedLinks = append(status.FailedLinks, c.Link)
			}
		case "skipping", "neutral":
			// GitHub explicitly decided this check does not apply (conditional
			// workflow, e.g. dependabot-only jobs): it must not hold the PR open,
			// but skipped checks alone must not grant green either; at least one
			// executed pass is required for success.
			status.Details += c.Name + ": " + c.State + " (skipped, non-blocking); "
		default:
			status.Pending, status.Success = true, false
			status.Details += c.Name + ": " + c.Bucket + "/" + c.State + "; "
			if c.Link != "" {
				status.PendingLinks = append(status.PendingLinks, c.Link)
			}
		}
	}
	return status, nil
}

func (a *App) ciStatus(ctx context.Context, pr int) (CheckSummary, error) {
	// gh pr checks returns code 8 while pending, so interpret stdout even on error.
	cmd := []string{"pr", "checks", strconv.Itoa(pr), "--json", "name,bucket,state,link"}
	args := append(cmd, "--repo", a.cfg.Repo)
	out, err := command(ctx, a.checkout, "gh", args...)
	if strings.HasPrefix(strings.TrimSpace(out), "[") {
		return ParseChecks([]byte(out))
	}
	if err != nil && (strings.Contains(strings.ToLower(err.Error()), "no checks reported") ||
		strings.Contains(strings.ToLower(err.Error()), "no checks found")) {
		// Zero checks ever reported (issue #207): NOT pending. Pending means
		// GitHub still runs checks; None means nothing ever reported and the
		// ci gate decides via ci_policy.
		return CheckSummary{None: true}, nil
	}
	return CheckSummary{}, err
}

// prTriggerBlockRe matches block-style and list-style pull_request triggers
// in workflow YAML (issue #207).
var prTriggerBlockRe = regexp.MustCompile(`(?m)^\s*(-\s*)?pull_request(_target)?\b`)

// prTriggerFlowRe matches flow-style triggers, e.g. `on: [pull_request, pushed]`.
var prTriggerFlowRe = regexp.MustCompile(`on:\s*\[[^\]]*\bpull_request(_target)?\b[^\]]*\]`)

// hasPRTriggeredCI reports whether the repo defines any active workflow with
// a pull_request-family trigger (issue #207). Active workflows are scanned
// (bounded) by fetching their YAML; any API failure or unreadable workflow is
// conservative (true) so the zero-checks strict path stays strict.
func (a *App) hasPRTriggeredCI(ctx context.Context) (bool, error) {
	out, err := a.gh(ctx, "api", "repos/"+a.cfg.Repo+"/actions/workflows")
	if err != nil {
		return true, nil
	}
	var list struct {
		Workflows []struct {
			Path  string `json:"path"`
			State string `json:"state"`
		} `json:"workflows"`
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return true, nil
	}
	scanned := 0
	for _, w := range list.Workflows {
		if w.State != "active" || scanned >= 8 || strings.TrimSpace(w.Path) == "" {
			continue
		}
		scanned++
		doc, err := a.gh(ctx, "api", "repos/"+a.cfg.Repo+"/contents/"+w.Path)
		if err != nil {
			return true, nil
		}
		var f struct {
			Content  string `json:"content"`
			Encoding string `json:"encoding"`
		}
		if err := json.Unmarshal([]byte(doc), &f); err != nil {
			return true, nil
		}
		body, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(f.Content, "\n", ""))
		if err != nil {
			return true, nil
		}
		if prTriggerBlockRe.Match(body) || prTriggerFlowRe.Match(body) {
			return true, nil
		}
	}
	return false, nil
}

// zeroChecksAllowed reports whether a PR with zero reported checks may
// proceed (issue #207): only ci_policy=skip_if_none proceeds, and only when
// the repo defines no PR-triggered workflow — zero checks there is a repo
// property, not a per-PR trigger/hang bug.
func (a *App) zeroChecksAllowed(ctx context.Context) (bool, error) {
	if a.cfg.CIPolicy != "skip_if_none" {
		return false, nil
	}
	has, err := a.hasPRTriggeredCI(ctx)
	if err != nil {
		return false, err
	}
	return !has, nil
}

// reconcileMergedPR advances the queue when GitHub already holds the squash
// merge (e.g. a manual merge while the stage was blocked, issue #207): the
// same identity/commit evidence check and main-health registration as the
// merge-step reconciliation, then a handoff to report instead of failing the
// stage with "PR must be open and non-draft".
func (a *App) reconcileMergedPR(ctx context.Context, s State, from string) (bool, error) {
	gate, err := a.getPRGate(ctx, s.PRNumber)
	if err != nil {
		return false, err
	}
	if gate.State != "MERGED" {
		return false, nil
	}
	if gate.MergedAt == nil || gate.MergeCommit == nil || gate.MergeCommit.OID == "" ||
		gate.HeadRefOid != s.PublishedSHA || gate.BaseRefName != s.BaseBranch {
		return false, errors.New("a merged PR was found but identity/commit evidence differs")
	}
	if err := a.registerMainHealthMerge(ctx, s, gate.MergeCommit.OID); err != nil {
		return false, err
	}
	report := fmt.Sprintf("# %s (reconciled: PR already merged)\n\nPR #%d\nPublished head: %s\nMerged at: %s\nMerge commit: %s\n", from, s.PRNumber, gate.HeadRefOid, gate.MergedAt.Format(time.RFC3339), gate.MergeCommit.OID)
	if err := a.recordHandoff(ctx, s, from, "report", report); err != nil {
		return false, err
	}
	a.notify(fmt.Sprintf("Issue #%d: PR #%d was already merged on GitHub; reconciled to report.", s.Issue.Number, s.PRNumber))
	return true, nil
}

func (a *App) prState(ctx context.Context, pr int) (string, error) {
	out, err := a.gh(ctx, "pr", "view", strconv.Itoa(pr), "--json", "state")
	if err != nil {
		return "", err
	}
	var state struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal([]byte(out), &state); err != nil {
		return "", err
	}
	return state.State, nil
}

func (a *App) merge(ctx context.Context, pr int) error {
	if a.snapshot().MergePolicy != "auto" {
		return errors.New("merge_policy=manual forbids merge")
	}
	// Coordination fence (issue #24 AC-3): merge is the highest-impact GitHub
	// mutation — the lease is re-verified immediately before it.
	if err := a.fenceGate(ctx); err != nil {
		return err
	}
	_, err := a.gh(ctx, "pr", "merge", strconv.Itoa(pr), "--squash")
	return err
}
