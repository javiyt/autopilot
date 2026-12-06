# Smoke-Test Checklist — End-to-End: Issue → PR → CI → Merge

A complete validation workflow for a fresh deployment. Run this after a
deployment (native or container) to verify the full delivery pipeline. The
10-stage table and merge-policy semantics below match the README
*Stages and operation* section.

## 1. Prerequisites (before starting)

- [ ] `./pi-autopilot version` reports the expected version, commit, and
  `GOOS=linux GOARCH=arm64` (or the host target).
- [ ] `./pi-autopilot doctor --brief` reports `git`, `gh`, `pi` present (or
  `not-found` lines you have fixed).
- [ ] `./pi-autopilot doctor -config config.yaml` exits 0:
  - `git`, `gh`, `pi` present
  - `GitHub: authenticated`
  - Managed agent dir + session dir reported
  - Every role model `(registered)`
  - Every provider key source reported (env var name or child-env)
  - Every remote endpoint `OK` (or a WARNING you have accepted)
- [ ] `./pi-autopilot status -config config.yaml` reports the repository and
  (optionally) a prior issue.
- [ ] Telegram bot reachable: send `/start` to the bot, run
  `./pi-autopilot discover-chat`, and confirm your chat ID is listed.
- [ ] `config.yaml` `telegram_chat_id` is set to your chat ID.
- [ ] `PI_AUTOPILOT_TELEGRAM_TOKEN` is set in the service environment.

## 2. Stage 1: `triage`

**What happens**: Go + `gh` list every eligible open issue; one Pi call returns
the ordered queue as strict JSON; any unusable answer falls back to the
deterministic topological order. The queue persists in `state.json`.

**Check**:
```bash
# In Telegram:
/begin OWNER/REPO
# Expected: "Starting manual work on repo=OWNER/REPO … The next issue(s) with
# label=… will be processed."
```
- [ ] The bot confirms the repository and milestone.
- [ ] `state.json` now contains a non-empty triage queue.

## 3. Stage 2: `repository_setup`

**What happens**: Go + Git + `gh`: clone if missing, validate origin/default,
fetch, FF-only, confirm orphaned local branches.

**Check**:
```bash
ls state_dir/worktrees/
# Expected: issue-<N> directories
git -C state_dir/worktrees/issue-<N> remote -v
# Expected: origin pointing at the correct repository
```
- [ ] Worktree exists for the first issue in the queue.
- [ ] `git remote -v` shows the correct origin.

## 4. Stage 3: `investigate`

**What happens**: Go collects issue, comments, timeline, PRs, tree, conventions
and runs baseline checks; Pi analyzes relationships, requirements and code.

**Check**:
```bash
ls state_dir/artifacts/<N>/attempts/investigate/
# Expected: context.md, plan.md, or similar reports
```
- [ ] The investigate report exists in `attempts/investigate/`.

## 5. Stage 4: `plan`

**What happens**: New Pi with YAML planning model; must emit a fenced `checks`
block with the local verification commands that reproduce CI.

**Check**:
```bash
cat state_dir/artifacts/<N>/attempts/plan/plan.md
# Look for: a fenced checks block with local verification commands
```
- [ ] The plan document exists and contains a `checks` block.
- [ ] The checks in the block match the repository's actual CI (`.github/workflows/test.yml`).

## 6. Stage 5: `implement`

**What happens**: Go creates/reuses branch; new Pi writes code and tests.

**Check**:
```bash
git -C state_dir/worktrees/issue-<N> log --oneline -5
# Expected: new commit(s) on the issue branch
```
- [ ] New commits exist on the `autopilot/issue-<N>` branch.
- [ ] The implementation report exists in `attempts/implement/`.

## 7. Stage 6: `local_verify`

**What happens**: Go resolves the check list deterministically from the
repository's discoverable entrypoints. The verify Pi (read-only) is consulted
only when nothing is discoverable. Go + shell executes the merged list, each
under a bounded timeout with recorded exit code. Logs are stored redacted for
known secrets.

**Check**:
```bash
cat state_dir/artifacts/<N>/attempts/local_verify/local-checks.md
# Expected: each check command with its exit code
```
- [ ] All checks passed (exit code 0) or are BLOCKED with a bounded cause.
- [ ] No secret values appear in the logs (redaction is working).

## 8. Stage 7: `review`

**What happens**: New Pi read-only, YAML reviewer model, decision
`APPROVE` / `REQUEST_CHANGES`.

**Check**:
```bash
cat state_dir/artifacts/<N>/attempts/review/review.md
# Expected: APPROVE or REQUEST_CHANGES with justification
```
- [ ] The review decision is `APPROVE`. If `REQUEST_CHANGES`, the stage routes
  back to `implement` (up to `max_review_rounds`).

## 9. Stage 8: `publish`

**What happens**: Go + Git + `gh` commit, push, and create/update exactly one
PR.

**Check**:
```bash
gh pr list --state open --limit 5
# Expected: one PR for issue <N>
gh pr view <pr-number> --json headRefOid,title
# Expected: head SHA matches the worktree HEAD
```
- [ ] Exactly one PR exists for the issue.
- [ ] The PR title references the issue number.
- [ ] Publication is rejected if content no longer matches the reviewed
  fingerprint.

## 10. Stage 9: `ci`

**What happens**: Go + `gh` inspect CI for the current SHA; retrieve logs and
re-run only demonstrated infrastructure failures (once per run).

**Check**:
```bash
gh pr checks <pr-number>
# Expected: all checks green (or pending)
```
- [ ] All required CI checks are green.
- [ ] If a check failed with a known infrastructure pattern
  (`ci_rerun_patterns`), the supervisor executed `gh run rerun --failed` at
  most once.

## 11. Stage 10: `merge`

**Behavior depends on the merge policy saved at issue start** (immutable once
started):

### 11a. Manual merge policy (`auto_merge: false`)

- [ ] The PR remains **open** after green CI.
- [ ] The bot notifies in Telegram that the PR is ready for manual merge.
- [ ] No automatic merge is executed.
- [ ] The stage transitions to `report`.

### 11b. Auto merge policy (`auto_merge: true`)

- [ ] The supervisor executes `gh pr merge --squash` automatically.
- [ ] The PR is closed (merged).
- [ ] The bot notifies in Telegram of the merge.
- [ ] The stage transitions to `report`.

## 12. Stage 11: `report`

**What happens**: Go + `gh` verify real status and draft a factual report. In
manual mode the PR remains open.

**Check**:
```bash
# In Telegram: the report message
```
- [ ] The report references the PR URL, the merge status, and the CI result.
- [ ] In manual mode: the PR is still open.
- [ ] In auto mode: the PR is merged.

## 13. Post-merge verification

- [ ] `./pi-autopilot status -config config.yaml` shows the next issue in the
  queue (or "no work" if the queue is empty).
- [ ] `state.json` reflects the completed issue (phase, merge policy, CI
  counters).
- [ ] The worktree for the merged issue is cleaned up (or marked for cleanup).
- [ ] The triage queue advances to the next issue.

## 14. Failure-path smoke tests (optional)

To verify the error paths work as documented:

### 14.1 Remote endpoint outage
1. Stop the Mac inference process while a stage is running.
2. Expected: Telegram notification `⚠️ Inference endpoint <host> unreachable…`.
3. Restart the Mac process.
4. Expected: the stage resumes automatically in a fresh Pi session; Telegram
   notification `✅ <host> back online; resuming <phase>…`.

### 14.2 Check failure
1. Introduce a failing check in the repository (e.g. a broken test).
2. Expected: `local_verify` records the failure; the stage routes back to
   `implement`.
3. Fix the check.
4. Expected: the pipeline resumes from `local_verify`.

### 14.3 Review rejection
1. (Hard to trigger artificially; verify by reading the review report.)
2. Expected: `REQUEST_CHANGES` routes back to `implement` with the review
   feedback.

### 14.4 Blocked stage
1. Reach a `max_*` limit (e.g. `max_stage_retries`).
2. Expected: the stage blocks with a message naming the limit.
3. `/retry` — resets the counter and retries in a fresh Pi session.

## 15. camofox backend smoke (issue #59)

Verify the authenticated camofox search + browser-fetch path against a
version-pinned camofox-browser container (contract pinned to the upstream
`v1.19.0` tag, OpenAPI document `camofox-browser 1.19.0`). Full runbook:
[docs/camofox-smoke-test.md](camofox-smoke-test.md).

- [ ] Pinned container is up: built from tag `v1.19.0`, loopback-bound
  (`127.0.0.1:9377`), access-key gate ENABLED — `GET /tabs` without a
  bearer answers 403; `GET /health` is exempt.
- [ ] `search.backend: camofox`, `api_key: "${CAMOFOX_ACCESS_KEY}"` (env
  reference); `http_exceptions: ["127.0.0.1:9377"]`; doctor exits 0 and
  reports the key source without ever printing the key value.
- [ ] `./pi-autopilot research search <q>`: bounded report, `provider:
  "camofox"`, absolute http(s) URLs only, clamped to `max_results`; one tab
  opened and closed per call.
- [ ] `./pi-autopilot research fetch <url>`: `text/plain` bounded snapshot,
  `status_code: 200`, `fetch_max_bytes` respected; 400+ targets fail closed
  without snapshotting the error page.
- [ ] Tab closed after a mid-flight `Ctrl-C` (cancellation path); distinct
  browser sessions (`userId`) for concurrent projects.
- [ ] Wrong/absent key → bounded `search-auth` (server 403), terminal,
  never a fallback; key value appears nowhere in errors, logs, `state.json`
  or artifacts.
- [ ] Teardown (`podman rm -f camofox-smoke`) + `enabled: false` reverts to
  the pre-#59 byte-identity.

## 16. Multi-project smoke (issue #25) — Raspberry controller + Mac Studio oMLX

Run this on the documented deployment topology (controller: Raspberry Pi
linux/arm64; inference: Mac Studio remote oMLX; optional coordinated second
server). Full topology and safe pilot config: `docs/multi-project-deploy.md`.

### 15.1 Controller pre-flight

- [ ] `./pi-autopilot version` reports `GOOS=linux GOARCH=arm64`.
- [ ] `./pi-autopilot doctor -config config.yaml` exits 0: `git`/`gh`/`pi`
  present, `GitHub: authenticated`, every role model `(registered)`, and every
  remote endpoint `OK` (doctor probes `GET {base}/models` on the Mac Studio
  endpoint; an unreachable endpoint or rejected credential fails with an
  actionable message — a down Mac blocks the stage, never a silent local
  fallback).
- [ ] `auto_merge: false` for every pilot project (PRs land open for manual
  review); the Mac key is an env reference (`${OMLX_API_KEY}`), never a
  literal in `config.yaml`.

### 15.2 Registry and isolation

- [ ] `/projects` lists every enabled project (alias, repo, issue, phase) and
  the shared backend pool section.
- [ ] Two projects with the SAME issue number process independently: each
  project's `state.json`, artifacts, sessions and worktree live only under its
  own tree (`<state_dir>/<id>/`); no sibling path ever appears in the other
  project's artifacts.
- [ ] Telegram notifications are project-scoped
  (`<alias> | <repo> | issue #<n> (<phase>) | …`); registry commands
  (`/projects`, `/status all`, `/pause all`) work.

### 15.3 Failure isolation and restart

- [ ] Stop the Mac inference endpoint while project A runs: A blocks with the
  scoped endpoint error in its OWN state; project B keeps working.
- [ ] Bring the endpoint back: A resumes in a fresh session (or `/retry`).
- [ ] Restart the controller service: every project resumes from its own
  durable state; completed handoffs are not replayed (no re-run of a finished
  stage); no duplicate PR for any in-flight issue.

### 15.4 Concurrency (when `workers.max_parallel > 1`)

- [ ] With `max_concurrent_sessions` set on the Mac backend, `/projects` shows
  `held=<n>/<max>` never exceeding the cap; queued projects wait in FIFO order
  (priority tie-break) and start when a slot frees.

### 15.5 Optional second server (distributed coordination only)

- [ ] `coordination.mode: distributed` with the shared `fs` store on a mount
  both hosts can flock; `doctor` reports store reachability and the issued
  identity on both hosts.
- [ ] Exactly one instance polls the bot token; one repository/issue is
  processed by at most one instance at a time.
- [ ] A fenced instance performs no repository work (no checkout, no session,
  no artifact) until an operator `/retry` re-acquires the lease; a dead holder
  is fenced and replaced only after lease expiry — runbook:
  `docs/multi-instance.md`.
- [ ] Without coordination, a second host uses a distinct bot token and its own
  projects — never the same token.

## 17. Checklist summary

| # | Check | Pass |
|---|---|---|
| 1 | `version` reports correct GOOS/GOARCH | ☐ |
| 2 | `doctor --brief` reports tools present | ☐ |
| 3 | `doctor` exits 0 (full pre-flight) | ☐ |
| 4 | `status` reports repository | ☐ |
| 5 | Telegram bot reachable, chat ID set | ☐ |
| 6 | Triage queue populated | ☐ |
| 7 | Worktree created, origin correct | ☐ |
| 8 | Investigate report exists | ☐ |
| 9 | Plan report + checks block exist | ☐ |
| 10 | Implement commits exist | ☐ |
| 11 | Local checks passed (or BLOCKED with cause) | ☐ |
| 12 | Review APPROVE | ☐ |
| 13 | Exactly one PR, correct head SHA | ☐ |
| 14 | CI green | ☐ |
| 15 | Merge (manual: PR open / auto: PR merged) | ☐ |
| 16 | Report drafted, queue advanced | ☐ |
