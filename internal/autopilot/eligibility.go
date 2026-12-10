package autopilot

// Queue probe and eligibility classification (issue #118, builds on #117).
//
// The probe answers ONE question per enabled repository: can it actually
// advance right now? It is deterministic Go — no LLM ever chooses a
// repository or classifies a queue. The contract:
//
//   - A failed or partial GitHub response is NEVER proof of an empty queue:
//     any fetch error classifies the project as QueueUnknown.
//   - "Closed issues, PRs, ineligible/owned issues and unresolved
//     dependencies are excluded" uses the EXISTING selection: the caller
//     fetches open issues (state=open, so closed issues and pull requests
//     never appear), and dependencies come from the supported contract —
//     parseIssueDeps (triage.go): "Depends on #N", "Blocks #N",
//     "Dependencies: #N" lists. Arbitrary issue-body references (the
//     "**Related:** #8" segment) are never treated as dependencies.
//   - A dependency is UNRESOLVED while the referenced issue number is still
//     present in the open set. A dependency is COMPLETE (the blocker is
//     closed or gone) exactly when its number leaves the open set — the
//     same rule the deterministic queue ordering already relies on.
//   - Exhausted retries are excluded via the caller-provided set (the
//     supervisor passes the state's retry budget), so a blocked issue is
//     never permanently skipped: its retry window still applies.
//   - A suspended (persisted, still-running) run never starts a SECOND
//     issue in the same project: the probe reports the wait state and an
//     empty runnable list, preserving state and the actionable reason.

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"sort"
	"strconv"
	"sync"
	"time"
)

// QueueState is the eligibility classification of a project's queue.
type QueueState string

const (
	// QueueRunnable: at least one open, eligible issue exists.
	QueueRunnable QueueState = "runnable"
	// QueueEmpty: the fetch succeeded and no eligible open issue exists.
	QueueEmpty QueueState = "empty"
	// QueueBlocked: open issues exist but every one is blocked by unresolved
	// dependencies, exhausted retries or ineligibility.
	QueueBlocked QueueState = "blocked"
	// QueuePaused: the operator paused the project (or stopped it in the
	// registry); the queue is untouched.
	QueuePaused QueueState = "paused"
	// QueueDisabled: the project is disabled in configuration.
	QueueDisabled QueueState = "disabled"
	// QueueWaitingRun: the active run occupies the project without a
	// specific wait marker (still progressing).
	QueueWaitingRun QueueState = "waiting_run"
	// QueueWaitingCI: the active run awaits CI results.
	QueueWaitingCI QueueState = "waiting_ci"
	// QueueWaitingManual: the active run awaits a manual/approval decision.
	QueueWaitingManual QueueState = "waiting_manual"
	// QueueWaitingInference: eligible work exists but inference is
	// unavailable (breaker open / provider outage).
	QueueWaitingInference QueueState = "waiting_inference"
	// QueueWaitingBudget: eligible work exists but the cloud budget cap is
	// exhausted; local capacity may still apply, the decision is the gate's.
	QueueWaitingBudget QueueState = "waiting_budget"
	// QueueUnknown: the probe could not reach GitHub (auth, network, rate
	// limit, partial page). Never treated as empty.
	QueueUnknown QueueState = "unknown"
)

// RunWait is what an active run is waiting on.
type RunWait string

const (
	RunWaitWork      RunWait = ""
	RunWaitCI        RunWait = "ci"
	RunWaitManual    RunWait = "manual"
	RunWaitInference RunWait = "inference"
	RunWaitBudget    RunWait = "budget"
)

// ActiveRun describes the project's persisted run, if any.
type ActiveRun struct {
	IssueNumber int
	Stage       string
	Waiting     RunWait
}

// EligibilityRequest is one project's probe input. Fetch pages are supplied
// by the caller (the App's gh wrapper in production, a fake in tests);
// page numbers start at 1 and the caller returns done=true on the last
// page. Fetching is bounded: the probe stops at maxPages pages and reports
// QueueUnknown instead of looping forever.
type EligibilityRequest struct {
	ProjectID string
	Enabled   bool
	Paused    bool
	Run       *ActiveRun
	// Exhausted holds issue numbers whose retry budget is exhausted.
	Exhausted []int
	// Capacity gates (breaker snapshot / ledger budget), evaluated by the
	// caller so the probe stays dependency-free.
	InferenceUnavailable bool
	BudgetExhausted      bool
	Fetch                func(ctx context.Context, page int) (issues []QueueIssue, done bool, err error)
	MaxPages             int           // default 20
	Now                  time.Time     // default time.Now()
	TTL                  time.Duration // snapshot freshness bound; default 60s
	Backoff              time.Duration // per-project failure backoff; default 30s
}

func (r EligibilityRequest) now() time.Time {
	if r.Now.IsZero() {
		return time.Now()
	}
	return r.Now
}

func (r EligibilityRequest) ttl() time.Duration {
	if r.TTL > 0 {
		return r.TTL
	}
	return 60 * time.Second
}

func (r EligibilityRequest) backoff() time.Duration {
	if r.Backoff > 0 {
		return r.Backoff
	}
	return 30 * time.Second
}

func (r EligibilityRequest) maxPages() int {
	if r.MaxPages > 0 {
		return r.MaxPages
	}
	return 20
}

// ProbeResult is one project's classification at one point in time.
type ProbeResult struct {
	ProjectID  string
	State      QueueState
	Reason     string
	Runnable   []int // eligible issue numbers, ascending; empty unless runnable
	Pages      int   // pages fetched for this probe (0 when cached/skipped)
	ProbedAt   time.Time
	RetryAfter time.Time // earliest next probe after a fetch failure (backoff)
	Cached     bool      // result served from the freshness-bounded snapshot
}

// ProbeProject classifies one project's queue. Precedence: disabled >
// paused > active run waits > fetch (unknown on any failure) > capacity
// gates (only when eligible work exists) > blocked/empty/runnable.
func ProbeProject(ctx context.Context, req EligibilityRequest) (ProbeResult, error) {
	now := req.now()
	res := ProbeResult{ProjectID: req.ProjectID, ProbedAt: now}
	if !req.Enabled {
		res.State, res.Reason = QueueDisabled, "project is disabled in configuration"
		return res, nil
	}
	if req.Paused {
		res.State, res.Reason = QueuePaused, "project is paused by the operator"
		return res, nil
	}
	if req.Run != nil {
		// A persisted run owns the project: report what it waits on and
		// never surface a second issue for this project.
		switch req.Run.Waiting {
		case RunWaitCI:
			res.State, res.Reason = QueueWaitingCI, fmt.Sprintf("run on issue #%d awaits CI", req.Run.IssueNumber)
		case RunWaitManual:
			res.State, res.Reason = QueueWaitingManual, fmt.Sprintf("run on issue #%d awaits a manual decision", req.Run.IssueNumber)
		case RunWaitInference:
			res.State, res.Reason = QueueWaitingInference, fmt.Sprintf("run on issue #%d awaits inference capacity", req.Run.IssueNumber)
		case RunWaitBudget:
			res.State, res.Reason = QueueWaitingBudget, fmt.Sprintf("run on issue #%d awaits budget headroom", req.Run.IssueNumber)
		default:
			// An active run without an explicit wait marker still occupies
			// the slot: report it distinctly from CI waits.
			res.State, res.Reason = QueueWaitingRun, fmt.Sprintf("run on issue #%d is active (stage %q)", req.Run.IssueNumber, req.Run.Stage)
		}
		return res, nil
	}
	if req.Fetch == nil {
		res.State, res.Reason = QueueUnknown, "no queue fetch function configured"
		return res, nil
	}
	open, pages, fetchErr := fetchOpenPages(ctx, req)
	res.Pages = pages
	if fetchErr != nil {
		// A failed or partial page is QueueUnknown — never evidence of an
		// empty queue; the per-project backoff paces the next probe.
		res.State = QueueUnknown
		res.Reason = fetchErr.reason
		res.RetryAfter = now.Add(req.backoff())
		return res, nil
	}
	exhausted := make(map[int]bool, len(req.Exhausted))
	for _, n := range req.Exhausted {
		exhausted[n] = true
	}
	// Dependency resolution uses the supported contract only: parseIssueDeps.
	// A dependency is unresolved while its target stays in the open set;
	// arbitrary body references are never dependencies (contract documented
	// in parseIssueDeps).
	openSet := make(map[int]bool, len(open))
	for _, issue := range open {
		openSet[issue.Number] = true
	}
	blockedReasons := map[int]string{}
	for _, issue := range open {
		if exhausted[issue.Number] {
			blockedReasons[issue.Number] = fmt.Sprintf("issue #%d: retry budget exhausted", issue.Number)
			continue
		}
		if dep := unresolvedDep(issue, openSet); dep > 0 {
			blockedReasons[issue.Number] = fmt.Sprintf("issue #%d: blocked by unresolved dependency #%d", issue.Number, dep)
		}
	}
	runnable := make([]int, 0, len(open))
	for _, issue := range open {
		if _, blocked := blockedReasons[issue.Number]; blocked {
			continue
		}
		runnable = append(runnable, issue.Number)
	}
	sort.Ints(runnable)
	switch {
	case len(open) == 0:
		res.State, res.Reason = QueueEmpty, "no open issues in the configured queue"
	case len(runnable) == 0:
		res.State = QueueBlocked
		res.Reason = "open issues exist but none is eligible"
		for _, issue := range open {
			if r, ok := blockedReasons[issue.Number]; ok {
				res.Reason += "; " + r
			}
		}
	default:
		// Capacity gates only matter when eligible work exists.
		if req.BudgetExhausted {
			res.State, res.Reason = QueueWaitingBudget, "eligible work exists; cloud budget cap is exhausted"
		} else if req.InferenceUnavailable {
			res.State, res.Reason = QueueWaitingInference, "eligible work exists; inference is unavailable"
		} else {
			res.State, res.Reason = QueueRunnable, fmt.Sprintf("%d eligible issue(s)", len(runnable))
			res.Runnable = runnable
		}
	}
	return res, nil
}

// unresolvedDep returns the first dependency target of issue that is still
// open (unresolved), or 0 when every dependency is complete. Self
// references and references outside the queue contract are ignored (the
// same rules DeterministicQueue applies).
func unresolvedDep(issue QueueIssue, openSet map[int]bool) int {
	for _, ref := range parseIssueDeps(issue.Body) {
		if ref.target == issue.Number || !openSet[ref.target] {
			continue
		}
		return ref.target
	}
	return 0
}

// ProbeSnapshot caches per-project results with a freshness bound and a
// per-project failure backoff, so bounded idle polling does not hammer the
// GitHub API or the rate limit. Snapshots are in-memory (a probe re-runs
// after a restart; nothing durable depends on them).
type ProbeSnapshot struct {
	mu        sync.Mutex
	byProject map[string]ProbeResult
}

func NewProbeSnapshot() *ProbeSnapshot {
	return &ProbeSnapshot{byProject: map[string]ProbeResult{}}
}

// Get returns the cached result for a project when it is fresh enough and
// not in failure backoff. ok reports whether the snapshot is usable.
func (s *ProbeSnapshot) Get(projectID string, now time.Time, ttl time.Duration) (ProbeResult, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, ok := s.byProject[projectID]
	if !ok || !res.ProbedAt.IsZero() && now.Sub(res.ProbedAt) > ttl {
		return ProbeResult{}, false
	}
	if !res.RetryAfter.IsZero() && now.Before(res.RetryAfter) {
		res.Cached = true
		return res, true
	}
	if !res.RetryAfter.IsZero() {
		// The failure backoff elapsed: the snapshot is expired and the
		// probe must re-run against GitHub.
		return ProbeResult{}, false
	}
	res.Cached = true
	return res, true
}

// Put stores a probe result.
func (s *ProbeSnapshot) Put(res ProbeResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.byProject == nil {
		s.byProject = map[string]ProbeResult{}
	}
	s.byProject[res.ProjectID] = res
}

// probeFetchError reports a bounded paginated scan failure: any failed or
// missing page means the queue is UNKNOWN, never empty.
type probeFetchError struct {
	reason string
	pages  int // pages fetched successfully before the failure
}

// fetchOpenPages runs the bounded, cancellable paginated scan shared by the
// probe and claim-time revalidation.
func fetchOpenPages(ctx context.Context, req EligibilityRequest) (open []QueueIssue, pages int, fetchErr *probeFetchError) {
	page := 1
	for {
		if err := ctx.Err(); err != nil {
			return nil, page - 1, &probeFetchError{reason: "probe cancelled: " + err.Error(), pages: page - 1}
		}
		issues, done, err := req.Fetch(ctx, page)
		if err != nil {
			return nil, page - 1, &probeFetchError{reason: fmt.Sprintf("GitHub fetch failed on page %d: %v", page, err), pages: page - 1}
		}
		open = append(open, issues...)
		pages = page
		if done || len(issues) == 0 || page >= req.maxPages() {
			return open, pages, nil
		}
		page++
	}
}

// RevalidateIssue re-checks eligibility IMMEDIATELY before claiming work,
// so a probe raced by closures/merges cannot start stale work. It re-runs
// the same bounded fetch and the same dependency/retry rules. Any fetch
// failure refuses the claim (fail closed). It returns the verdict and the
// reason.
func RevalidateIssue(ctx context.Context, req EligibilityRequest, number int) (bool, string) {
	if !req.Enabled {
		return false, "project disabled"
	}
	if req.Paused {
		return false, "project paused"
	}
	if req.Run != nil {
		return false, fmt.Sprintf("run on issue #%d already active", req.Run.IssueNumber)
	}
	if req.Fetch == nil {
		return false, "no queue fetch function configured"
	}
	open, _, fetchErr := fetchOpenPages(ctx, req)
	if fetchErr != nil {
		return false, "revalidation " + fetchErr.reason
	}
	openSet := make(map[int]bool, len(open))
	byNumber := map[int]QueueIssue{}
	for _, issue := range open {
		openSet[issue.Number] = true
		byNumber[issue.Number] = issue
	}
	if !openSet[number] {
		return false, fmt.Sprintf("issue #%d is no longer open", number)
	}
	issue := byNumber[number]
	for _, n := range req.Exhausted {
		if n == number {
			return false, fmt.Sprintf("issue #%d: retry budget exhausted", number)
		}
	}
	if dep := unresolvedDep(issue, openSet); dep > 0 {
		return false, fmt.Sprintf("issue #%d: blocked by unresolved dependency #%d", number, dep)
	}
	if req.BudgetExhausted {
		return false, "cloud budget cap exhausted"
	}
	if req.InferenceUnavailable {
		return false, "inference unavailable"
	}
	return true, "eligible"
}

// BlocksDrainSlot reports whether a probe result prevents a project from
// taking the drain slot (issue #118 integration with #117): a project whose
// queue is blocked (unresolved dependencies, exhausted retries) or
// unreachable (GitHub failure, rate limit — QueueUnknown is NEVER treated
// as empty) yields to an independent runnable lower-priority project when
// the skip policy is configured. Runnable, empty, paused/disabled and wait
// states do not block: an empty queue still gets the slot so the runner can
// poll for new work.
func BlocksDrainSlot(res ProbeResult) bool {
	return res.State == QueueBlocked || res.State == QueueUnknown
}

// probeSupervisorProject runs (or serves from the freshness-bounded cache)
// the queue probe for one configured project. The fetch uses the local gh
// CLI with explicit pagination; any failed or partial page classifies the
// project as QueueUnknown and the per-project backoff paces the next probe
// (rate-limit awareness). Capacity gates and retry budgets belong to the
// per-project App; the supervisor probe answers reachability only.
func probeSupervisorProject(ctx context.Context, cfg Config, snap *ProbeSnapshot, projectID string) (ProbeResult, bool) {
	now := time.Now()
	if res, ok := snap.Get(projectID, now, 60*time.Second); ok {
		return res, true
	}
	var proj *Project
	for i := range cfg.Projects {
		if cfg.Projects[i].ID == projectID {
			proj = &cfg.Projects[i]
			break
		}
	}
	if proj == nil {
		res := ProbeResult{ProjectID: projectID, State: QueueUnknown, Reason: "project not in registry", ProbedAt: now}
		snap.Put(res)
		return res, true
	}
	req := EligibilityRequest{
		ProjectID: projectID,
		Enabled:   true,
		Fetch: func(ctx context.Context, page int) ([]QueueIssue, bool, error) {
			return ghListOpenIssues(ctx, proj.Repo, proj.Milestone, proj.Label, page)
		},
		Now: now,
	}
	res, err := ProbeProject(ctx, req)
	if err != nil {
		res = ProbeResult{ProjectID: projectID, State: QueueUnknown, Reason: err.Error(), ProbedAt: now}
	}
	snap.Put(res)
	return res, true
}

// ghListOpenIssues fetches one page of a repository's open issues with the
// local gh CLI (bounded, cancellable). A gh failure is an error — the
// caller classifies the queue as unknown, never empty.
func ghListOpenIssues(ctx context.Context, repo, milestone, label string, page int) ([]QueueIssue, bool, error) {
	args := []string{"issue", "list", "--repo", repo, "--state", "open", "--limit", "100", "--page", strconv.Itoa(page), "--json", "number,title,body,url,createdAt,milestone,labels"}
	if milestone != "" {
		args = append(args, "--milestone", milestone)
	}
	if label != "" {
		args = append(args, "--label", label)
	}
	cmd := exec.CommandContext(ctx, "gh", args...)
	out, err := cmd.Output()
	if err != nil {
		return nil, false, fmt.Errorf("gh issue list page %d: %w", page, err)
	}
	var issues []QueueIssue
	if err := json.Unmarshal(out, &issues); err != nil {
		return nil, false, fmt.Errorf("parse issue list page %d: %w", page, err)
	}
	// gh returns short pages below the limit as the last page.
	return issues, len(issues) < 100, nil
}
