package autopilot

// Queue probe and eligibility classification (issue #118): distinct states,
// pagination, stale snapshots, rate-limit backoff, partial failures and
// claim-time revalidation — all over fake GitHub pages, hermetically.

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

// fakePages serves canned open-issue pages, optionally failing a chosen page.
type fakePages struct {
	pages     [][]QueueIssue
	failAt    map[int]error
	calls     int
	neverDone bool // never report the last page (bounded-scan tests)
}

func (f *fakePages) fetch(ctx context.Context, page int) ([]QueueIssue, bool, error) {
	f.calls++
	if err, ok := f.failAt[page]; ok {
		return nil, false, err
	}
	if page > len(f.pages) {
		if f.neverDone {
			return nil, false, nil
		}
		return nil, true, nil
	}
	if f.neverDone {
		return f.pages[page-1], false, nil
	}
	return f.pages[page-1], page == len(f.pages), nil
}

func issue(n int, body string) QueueIssue {
	return QueueIssue{Number: n, Title: fmt.Sprintf("issue %d", n), Body: body}
}

func baseReq(fetch func(ctx context.Context, page int) ([]QueueIssue, bool, error)) EligibilityRequest {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	return EligibilityRequest{ProjectID: "pilot", Enabled: true, Fetch: fetch, Now: now, TTL: time.Minute, Backoff: 30 * time.Second}
}

func TestProbeDistinctStates(t *testing.T) {
	ctx := context.Background()
	empty := &fakePages{pages: [][]QueueIssue{{}}}
	res, err := ProbeProject(ctx, baseReq(empty.fetch))
	if err != nil || res.State != QueueEmpty || res.Reason == "" {
		t.Fatalf("empty: %+v %v", res, err)
	}
	req := baseReq(empty.fetch)
	req.Enabled = false
	res, _ = ProbeProject(ctx, req)
	if res.State != QueueDisabled {
		t.Fatalf("disabled: %+v", res)
	}
	req = baseReq(empty.fetch)
	req.Paused = true
	res, _ = ProbeProject(ctx, req)
	if res.State != QueuePaused {
		t.Fatalf("paused: %+v", res)
	}
	req = baseReq(empty.fetch)
	req.Run = &ActiveRun{IssueNumber: 7, Stage: "implement", Waiting: RunWaitCI}
	res, _ = ProbeProject(ctx, req)
	if res.State != QueueWaitingCI || len(res.Runnable) != 0 {
		t.Fatalf("waiting_ci: %+v", res)
	}
	req.Run.Waiting = RunWaitManual
	res, _ = ProbeProject(ctx, req)
	if res.State != QueueWaitingManual {
		t.Fatalf("waiting_manual: %+v", res)
	}
	req.Run = &ActiveRun{IssueNumber: 7, Stage: "review"}
	res, _ = ProbeProject(ctx, req)
	if res.State != QueueWaitingRun {
		t.Fatalf("active run: %+v", res)
	}
	// Blocked: open issues exist but every one is dependency-blocked.
	blocked := &fakePages{pages: [][]QueueIssue{{issue(2, "Depends on #3"), issue(3, "plain")}}}
	req = baseReq(blocked.fetch)
	req.Exhausted = []int{3}
	res, _ = ProbeProject(ctx, req)
	if res.State != QueueBlocked || len(res.Runnable) != 0 {
		t.Fatalf("blocked: %+v", res)
	}
	// Runnable.
	req = baseReq(blocked.fetch)
	res, _ = ProbeProject(ctx, req)
	if res.State != QueueRunnable || len(res.Runnable) != 1 || res.Runnable[0] != 3 {
		t.Fatalf("runnable: %+v", res)
	}
	// Capacity gates only when eligible work exists.
	req = baseReq(blocked.fetch)
	req.BudgetExhausted = true
	res, _ = ProbeProject(ctx, req)
	if res.State != QueueWaitingBudget {
		t.Fatalf("budget: %+v", res)
	}
	req = baseReq(blocked.fetch)
	req.BudgetExhausted = false
	req.InferenceUnavailable = true
	res, _ = ProbeProject(ctx, req)
	if res.State != QueueWaitingInference {
		t.Fatalf("inference: %+v", res)
	}
	// Empty queue with gates open stays empty (no work to gate).
	req = baseReq(empty.fetch)
	req.BudgetExhausted = true
	res, _ = ProbeProject(ctx, req)
	if res.State != QueueEmpty {
		t.Fatalf("empty beats gates: %+v", res)
	}
}

func TestProbePaginationAndPartialFailure(t *testing.T) {
	ctx := context.Background()
	// Three pages; the probe follows them all.
	pages := &fakePages{pages: [][]QueueIssue{
		{issue(1, "a")},
		{issue(2, "b")},
		{issue(3, "c")},
	}}
	req := baseReq(pages.fetch)
	res, _ := ProbeProject(ctx, req)
	if res.State != QueueRunnable || len(res.Runnable) != 3 || res.Pages != 3 {
		t.Fatalf("pagination: %+v", res)
	}
	// A failed middle page is QueueUnknown, never empty — even though
	// page 1 already had issues.
	partial := &fakePages{pages: [][]QueueIssue{{issue(1, "a")}, {issue(2, "b")}}, failAt: map[int]error{2: errors.New("rate limited")}}
	req = baseReq(partial.fetch)
	res, _ = ProbeProject(ctx, req)
	if res.State != QueueUnknown || res.Pages != 1 {
		t.Fatalf("partial failure: %+v", res)
	}
	// Total failure with zero pages fetched is still unknown, not empty.
	total := &fakePages{failAt: map[int]error{1: errors.New("auth")}}
	req = baseReq(total.fetch)
	res, _ = ProbeProject(ctx, req)
	if res.State != QueueUnknown {
		t.Fatalf("total failure: %+v", res)
	}
	// Bounded scan: a repository that never reports the last page stops at
	// MaxPages and reports unknown-free partial data as runnable-with-cap.
	never := &fakePages{pages: [][]QueueIssue{{issue(1, "a")}}, neverDone: true}
	req = baseReq(never.fetch)
	req.MaxPages = 2
	res, _ = ProbeProject(ctx, req)
	if res.Pages != 2 || never.calls != 2 {
		t.Fatalf("bounded scan: %+v calls=%d", res, never.calls)
	}
	// Cancellation aborts the scan.
	pages2 := &fakePages{pages: [][]QueueIssue{{issue(1, "a")}}}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	req = baseReq(pages2.fetch)
	res, _ = ProbeProject(cctx, req)
	if res.State != QueueUnknown {
		t.Fatalf("cancelled: %+v", res)
	}
}

func TestProbeDependencyCompletion(t *testing.T) {
	ctx := context.Background()
	// #2 depends on #3 while #3 is open: #2 is blocked.
	pages := &fakePages{pages: [][]QueueIssue{{issue(2, "Depends on #3"), issue(3, "a")}}}
	req := baseReq(pages.fetch)
	req.Exhausted = []int{3}
	res, _ := ProbeProject(ctx, req)
	if res.State != QueueBlocked {
		t.Fatalf("with open blocker: %+v", res)
	}
	// Dependency completion: #3 closed (gone from the open set) makes #2
	// eligible again — same rule the queue ordering uses.
	after := &fakePages{pages: [][]QueueIssue{{issue(2, "Depends on #3")}}}
	res, _ = ProbeProject(ctx, baseReq(after.fetch))
	if res.State != QueueRunnable || len(res.Runnable) != 1 || res.Runnable[0] != 2 {
		t.Fatalf("dependency completed: %+v", res)
	}
	// The supported contract only: "**Related:** #9" is never a dependency.
	rel := &fakePages{pages: [][]QueueIssue{{issue(4, "**Related:** #9\nDepends on nothing")}}}
	res, _ = ProbeProject(ctx, baseReq(rel.fetch))
	if res.State != QueueRunnable {
		t.Fatalf("related refs must not block: %+v", res)
	}
	// Restored capacity: a waiting project becomes eligible when the gate
	// clears (new issues / budget headroom make it runnable again).
	req = baseReq(pages.fetch)
	req.InferenceUnavailable = true
	res, _ = ProbeProject(ctx, req)
	if res.State != QueueWaitingInference {
		t.Fatalf("gated: %+v", res)
	}
	req.InferenceUnavailable = false
	res, _ = ProbeProject(ctx, req)
	if res.State != QueueRunnable {
		t.Fatalf("ungated: %+v", res)
	}
}

func TestProbeSnapshotFreshnessAndBackoff(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	s := NewProbeSnapshot()
	// Nothing cached yet.
	if _, ok := s.Get("pilot", now, time.Minute); ok {
		t.Fatal("empty cache must miss")
	}
	s.Put(ProbeResult{ProjectID: "pilot", State: QueueRunnable, ProbedAt: now})
	if res, ok := s.Get("pilot", now.Add(30*time.Second), time.Minute); !ok || res.State != QueueRunnable {
		t.Fatalf("fresh snapshot must hit: %+v", res)
	}
	// Stale beyond the freshness bound.
	if _, ok := s.Get("pilot", now.Add(2*time.Minute), time.Minute); ok {
		t.Fatal("stale snapshot must miss")
	}
	// Failure backoff: the failed result is served from cache until
	// RetryAfter passes (rate-limit awareness).
	fail := ProbeResult{ProjectID: "pilot", State: QueueUnknown, ProbedAt: now, RetryAfter: now.Add(30 * time.Second)}
	s.Put(fail)
	if res, ok := s.Get("pilot", now.Add(10*time.Second), time.Minute); !ok || res.State != QueueUnknown || !res.Cached {
		t.Fatalf("backoff must serve the cached failure: %+v", res)
	}
	if _, ok := s.Get("pilot", now.Add(31*time.Second), time.Minute); ok {
		t.Fatal("after backoff the probe must re-run")
	}
}

func TestRevalidateBeforeClaim(t *testing.T) {
	ctx := context.Background()
	pages := &fakePages{pages: [][]QueueIssue{{issue(1, "a"), issue(2, "Depends on #3")}, {issue(3, "c")}}}
	req := baseReq(pages.fetch)
	// Eligible now.
	if ok, reason := RevalidateIssue(ctx, req, 1); !ok || reason != "eligible" {
		t.Fatalf("eligible: %v %q", ok, reason)
	}
	// Dependency unresolved.
	if ok, _ := RevalidateIssue(ctx, req, 2); ok {
		t.Fatal("dependency-blocked issue must not be claimed")
	}
	// Race: the issue closed between probe and claim (gone from page 1).
	closed := &fakePages{pages: [][]QueueIssue{{issue(3, "c")}}}
	if ok, reason := RevalidateIssue(ctx, baseReq(closed.fetch), 1); ok {
		t.Fatalf("closed issue must not be claimed: %q", reason)
	}
	// Retry exhausted.
	req2 := baseReq(pages.fetch)
	req2.Exhausted = []int{1}
	if ok, _ := RevalidateIssue(ctx, req2, 1); ok {
		t.Fatal("exhausted issue must not be claimed")
	}
	// Fail closed on fetch failure.
	bad := &fakePages{failAt: map[int]error{1: errors.New("boom")}}
	if ok, _ := RevalidateIssue(ctx, baseReq(bad.fetch), 1); ok {
		t.Fatal("fetch failure must refuse the claim")
	}
	// Capacity gates refuse.
	req3 := baseReq(pages.fetch)
	req3.BudgetExhausted = true
	if ok, _ := RevalidateIssue(ctx, req3, 1); ok {
		t.Fatal("budget gate must refuse the claim")
	}
	// Paused/disabled/active-run refuse.
	req4 := baseReq(pages.fetch)
	req4.Paused = true
	if ok, _ := RevalidateIssue(ctx, req4, 1); ok {
		t.Fatal("paused project must refuse")
	}
	req5 := baseReq(pages.fetch)
	req5.Run = &ActiveRun{IssueNumber: 1}
	if ok, _ := RevalidateIssue(ctx, req5, 1); ok {
		t.Fatal("active run must refuse a second issue")
	}
}
func TestBlocksDrainSlot(t *testing.T) {
	for _, st := range []QueueState{QueueBlocked, QueueUnknown} {
		if !BlocksDrainSlot(ProbeResult{State: st}) {
			t.Fatalf("%s must block the drain slot", st)
		}
	}
	for _, st := range []QueueState{QueueRunnable, QueueEmpty, QueuePaused, QueueDisabled, QueueWaitingCI, QueueWaitingManual, QueueWaitingInference, QueueWaitingBudget, QueueWaitingRun} {
		if BlocksDrainSlot(ProbeResult{State: st}) {
			t.Fatalf("%s must not block the drain slot", st)
		}
	}
}

func TestProbeSupervisorProjectUnknownRegistry(t *testing.T) {
	snap := NewProbeSnapshot()
	res, ok := probeSupervisorProject(context.Background(), Config{}, snap, "ghost")
	if !ok || res.State != QueueUnknown {
		t.Fatalf("missing project must be unknown: %+v", res)
	}
	// The result is cached: the second call serves it without gh.
	res2, ok2 := probeSupervisorProject(context.Background(), Config{}, snap, "ghost")
	if !ok2 || res2.State != QueueUnknown || !res2.Cached {
		t.Fatalf("cache miss: %+v", res2)
	}
}
