# Implementation — Issue #44: implementation-LLM fallback for deterministic base-sync content conflicts

STATUS: COMPLETE

## Summary

When the merge-phase base sync (`git rebase origin/<base>`) stops at a content
conflict, the supervisor previously aborted the rebase and failed the round
with a generic error. This implementation keeps the conflicted rebase state
in place and dispatches the implementation LLM (the existing `implement`
stage profile and tool set — no new permissions, no new config keys) with a
constrained prompt over that exact state. Go remains the authority: after the
session it inspects the checkout (rebase finished? tree clean? branch no
longer behind the base?) and treats an aborted, still-in-progress, or still
behind rebase as a failed round that burns one base-sync round. A successful
resolution re-enters `local_verify → review → publish → ci → merge` with the
reviewed fingerprint cleared, so the resolved head is independently
re-reviewed before publication. The same fallback is available in the
implement phase: `prepareIssueBranch` resolves a conflicting rebase before
the model starts (without consuming base-sync budget, since this is a
one-shot preparation step bounded by the stage-retry budget).

## Files changed

- `internal/autopilot/github.go`
  - New `RebaseConflictError` (typed sentinel carrying `BaseBranch`,
    `Conflicted []string`, `BeforeSHA`) returned by `rebaseIssueBranch` when
    `git rebase origin/<base>` stops with unmerged paths
    (`git diff --name-only --diff-filter=U`). The conflicted rebase state is
    deliberately left in place; any other rebase failure still aborts and
    returns the prior generic error.
  - New `rebaseConflictPrompt`: names the conflicted files and the target
    base; allows editing conflicts, `git add`, `git rebase --continue`
    (repeatedly, for multi-commit sequences); forbids `git reset --hard`,
    `git clean -fd`, `git checkout -f`, `git commit`, `git push`, and all
    GitHub CLI; the only sanctioned failure exit is `git rebase --abort`.
  - New `rebaseInProgress`: detects `rebase-merge`/`rebase-apply` state via
    `git rev-parse --absolute-git-dir` + filesystem stat (robust for both
    `rebase` and `cherry-pick`-style apply state, including worktrees).
  - New `resolveRebaseConflict`: dispatches one `implement`-role Pi session
    (writable tool set, regular implement profile) over the conflicted state,
    then validates the checkout as authoritative: rebase not in progress,
    clean tree, and `HEAD` no longer behind `origin/<base>` — otherwise it
    aborts any leftover rebase state and fails the round. Never trusts the
    model's self-report.
  - `prepareIssueBranch` (implement phase): a conflicting rebase of a clean,
    behind branch is now resolved via `resolveRebaseConflict` before the
    implement stage starts; non-content failures and clean rebases keep the
    existing behavior. No base-sync round is consumed here.

- `internal/autopilot/steps.go`
  - Merge-phase base sync (`stepMerge`): `rebaseIssueBranch` errors are now
    discriminated with `errors.As`:
    - non-content failure → `recoverInterruptedRebase` + return the error
      (unchanged behavior);
    - content conflict → `resolveRebaseConflict`. The attempt consumes one
      base-sync round whether it succeeds or fails (a failed attempt must
      burn budget or the budget would only cap successful syncs). On
      failure: round incremented, error `base sync conflict resolution
      failed (round N/Max): ...`, phase stays `merge` (existing retry/block
      semantics apply, including the exhaustion block with the manual-
      resolution guidance). On success: `BaseSyncRounds` incremented,
      `ReviewedFingerprint` cleared, handoff recorded as kind
      `LLM conflict resolution`, `local_verify` transition, operator
      notification.
    - clean rebase → unchanged deterministic path (handoff kind
      `deterministic`).
  - The budget guard (`BaseSyncRounds >= MaxBaseSyncRounds`) is evaluated
    before any dispatch, so an exhausted budget blocks without launching the
    LLM.

- `internal/autopilot/autopilot_test.go`
  - Replaced `TestBaseSyncDetectsBehindHeadRebasesAndAbortsConflicts` with
    `TestBaseSyncDetectsBehindHeadRebasesAndLeavesConflictsForLLM` (conflict
    path now asserts the typed error + conflicted state left in place; clean
    path assertions preserved).
  - New unit tests (stub `pi`/`gh` shell scripts on `PATH`; real `git` over a
    temporary bare origin):
    - `TestRebaseConflictPromptNamesFilesAndForbidsDestructiveCommands`
    - `TestResolveRebaseConflictSuccess` (resolved file keeps both sides;
      rebase finished; branch ahead)
    - `TestResolveRebaseConflictAbortIsFailedRound` (LLM aborts → failed
      round, branch restored to pre-rebase SHA)
    - `TestResolveRebaseConflictLeftInProgressIsFailedRound` (LLM leaves
      rebase in progress → Go aborts it, round fails)
    - `TestResolveRebaseConflictUsesImplementProfileAndWritableTools`
      (invocation evidence: implement provider/model, writable `--tools`)
    - `TestPrepareIssueBranchResolvesConflictBeforeImplement`
    - `TestMergePhaseConflictResolutionTransitionsToLocalVerify` (full
      merge step: stub gh PR OPEN at pre-rebase SHA, stub pi resolves;
      asserts `local_verify` transition, one round consumed, reviewed
      fingerprint cleared, durable handoff `merge → local_verify` with the
      conflict report)
    - `TestMergePhaseConflictBudgetExhaustedBlocks` (exhausted budget blocks
      with the manual-resolution guidance and never dispatches the LLM)
    - `TestMergePhaseFailedConflictResolutionBurnsBudget` (failed attempt
      still consumes the round; phase stays `merge`; branch restored)

- `internal/autopilot/coordination_test.go` (rework fix — see below)
  - `TestTelegramPollExcludesSecondInstance`: joined the two `telegram.Poll`
    goroutines (done channels, waited after `cancel()`) before the test
    returns. Test-only teardown fix for a pre-existing race; no production
    code or test assertions changed.

- `test/endtoend/e2e_test.go`
  - Shared stubs extended (opt-in, existing fixtures unaffected):
    - stub `pi`: when `PI_STUB_RESOLVE_CONFLICT` is set and the session
      prompt (the argument after `--`) asks to resolve the rebase conflict,
      the stub plays the implementation LLM (writes the merged file,
      `git add`, `GIT_EDITOR=true git rebase --continue`).
    - stub `gh`: `pr view` answered from `PI_STUB_PR_HEAD` /
      `PI_STUB_PR_CLOSES` env (OPEN, non-draft, base `main`, standalone
      `Closes #N` body).
  - New `TestE2EConflictResolution` (plan §4.5): full supervisor run from a
    seeded `merge` phase (auto policy, OPEN PR at the pre-rebase SHA, feature
    branch one commit behind a conflicting main move). Asserts: the pipeline
    settles on the deterministic `review` block; exactly one base-sync round
    consumed; terminal handoff `local_verify → review` (auto); a merge-phase
    attempt report records `LLM conflict resolution`; an `implement-`
    session was recorded; the local branch now contains `origin/main`, HEAD
    moved, and the resolved file keeps both sides. (The remote branch is
    updated by the publication stage, which this deterministic fixture never
    reaches — review blocks without a DECISION line.)

## Acceptance criteria mapping (plan.md)

- AC-1 (distinguish clean rebase vs content conflict): `rebaseIssueBranch`
  returns `*RebaseConflictError` with the unmerged file list only when
  `--diff-filter=U` is non-empty; conflicted state left in place; any other
  failure aborts as before. Covered by
  `TestBaseSyncDetectsBehindHeadRebasesAndLeavesConflictsForLLM`.
- AC-2 (implementation-LLM dispatch with constrained prompt):
  `resolveRebaseConflict` runs one `implement`-role session with
  `rebaseConflictPrompt` (names files; forbids reset/clean/checkout -f,
  commit, push, gh). Covered by `TestRebaseConflictPromptNamesFilesAndForbidsDestructiveCommands`
  and `TestResolveRebaseConflictUsesImplementProfileAndWritableTools`.
- AC-3 (round budget): the merge-phase attempt consumes `BaseSyncRounds` on
  success or failure; exhaustion blocks before any dispatch with the
  existing manual-resolution guidance. Covered by
  `TestMergePhaseConflictResolutionTransitionsToLocalVerify`,
  `TestMergePhaseFailedConflictResolutionBurnsBudget`,
  `TestMergePhaseConflictBudgetExhaustedBlocks`.
- AC-4 (successful resolution re-enters verification): transition to
  `local_verify` with `ReviewedFingerprint` cleared; handoff kind
  `LLM conflict resolution`; operator notification. Covered by the merge
  phase test and the E2E fixture (terminal `local_verify → review` handoff).
- AC-5 (Go is authoritative): post-session inspection — rebase in progress
  → abort + fail; dirty tree → fail; still behind base → fail. Covered by
  `TestResolveRebaseConflictAbortIsFailedRound`,
  `TestResolveRebaseConflictLeftInProgressIsFailedRound`.
- AC-6 (no elevated permissions / no new config): reuses the `implement`
  profile and writable tool set; no config key added. Covered by
  `TestResolveRebaseConflictUsesImplementProfileAndWritableTools` (asserts
  the exact `--tools` list and the configured implement provider/model).

## Design decisions

- **State-based conflict detection** (`git diff --name-only --diff-filter=U`
  after a failed `git rebase`) rather than parsing stderr: deterministic,
  locale-independent, and exact about which files are conflicted.
- **`rebaseInProgress` via absolute git dir + stat**: `git rev-parse
  --verify .git/rebase-merge` is unreliable for directory state and for
  worktrees; stat on `rebase-merge`/`rebase-apply` under the resolved git
  dir covers both rebase modes.
- **Failed attempts burn the round budget**: without this, a poison conflict
  could be retried forever (the budget would only cap successful syncs).
- **Implement-phase conflicts resolve without round budget**:
  `prepareIssueBranch` is a one-shot preparation step bounded by
  `MaxStageRetries`, and consuming base-sync rounds there would double-count
  work that the merge phase may redo.
- **No push in the merge-phase conflict path**: matches the existing clean
  base-sync behavior — the publication stage owns the force push of the
  rebased head after re-verification.

## Rework evidence: `go test ./...` failure in the prior local_verify run

The previous local_verify run failed ONLY `go test ./...` (`FAIL
github.com/javimartin/pi-autopilot/internal/autopilot`) while `go test -race
./...` passed moments later. The verify log pinpoints a single
non-assertion failure:

```
--- FAIL: TestTelegramPollExcludesSecondInstance (0.72s)
    testing.go:1619: TempDir RemoveAll cleanup: unlinkat ...
    /TestTelegramPollExcludesSecondInstance2322435206/003: directory not empty
```

Root cause: a pre-existing latent test race, unrelated to the issue-#44 code
paths. The test starts two `telegram.Poll` goroutines and ends by cancelling
the context without joining them. The holder poller runs a tight
`pollLeaseOK → PollLease` loop that writes the `newFSStore` temp dir (tempdir
`003` in the test's numbering, after `ghLogFixture`'s two); a lease write
landing inside the `t.TempDir` RemoveAll window fails cleanup with
ENOTEMPTY. The new issue-#44 tests add real-git/stub-pi load to the package
run, shifting timing so the race manifested in that run.

Fix: join both pollers after `cancel()` (done channels) before any assertion
or test return — deterministic teardown. Verified with
`go test -count=25 -run TestTelegramPollExcludesSecondInstance` (all green)
plus repeated full-suite runs below.

## Verification

All commands run from the repository root of the issue worktree (branch
`autopilot/issue-44`), before any commit/push (Go owns those):

- `go vet ./...` — PASS
- `go build ./...` — PASS
- `go test ./...` — PASS, run twice with `-count=1` after the rework fix
  (cmd/pi-autopilot, internal/autopilot, internal/semver, test/endtoend)
- `go test -race ./...` — PASS
- `go test -race ./test/endtoend/ -count=1` — PASS
- `make build` / `make test` — PASS (the Makefile entrypoints the verify
  phase resolves to)

No listed command was skipped. No unrelated work was touched; the stale
issue-#25 `implementation.md` was replaced with this report.
