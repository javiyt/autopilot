package autopilot

// Complexity outcome metric tests (issue #127): the read-only report
// distinguishes initial/final assessments and observed outcomes, covers
// under/overestimation, malformed output, high-risk small changes,
// local/cloud switching, budget exhaustion, restart safety and escalation
// records — all offline, and proving no classification-only call is added
// on the standard path.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// metricFixture routes one attributed decision into the durable log.
func metricRoutingLine(t *testing.T, cfg Config, dir, role string, opts RouteOptions) RoutingDecision {
	t.Helper()
	cfg.IssueNumber = 42
	d := RouteStage(cfg, role, opts)
	recordRoutingDecision(dir, d)
	return d
}

func metricUsageRecord(t *testing.T, cfg Config, issue int, known bool, tokens UsageTokens) {
	t.Helper()
	r := NewUsageRecorder(cfg)
	rec := UsageRecord{
		Project: cfg.Repo, IssueNumber: issue, Role: "implement",
		Provider: "mac", Model: "coder", Timestamp: time.Now().UTC(),
		UsageKnown: known, CostSource: "unknown", Tokens: tokens,
		EstimatedCostNanos: 1_500_000_000, ReportedCostMicro: 250,
	}
	if !r.Record(rec) {
		t.Fatal("record must be new")
	}
}

func dirSnapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	var walk func(rel string)
	walk = func(rel string) {
		entries, err := os.ReadDir(filepath.Join(dir, rel))
		if err != nil {
			return
		}
		for _, e := range entries {
			sub := filepath.Join(rel, e.Name())
			if e.IsDir() {
				walk(sub)
				continue
			}
			data, err := os.ReadFile(filepath.Join(dir, sub))
			if err != nil {
				t.Fatal(err)
			}
			out[sub] = string(data)
		}
	}
	walk("")
	return out
}

// AC-1: the report distinguishes initial assessment, final assessment and
// the observed execution outcome — including underestimation (upgrade).
func TestMetricsDistinguishAssessmentsAndOutcome(t *testing.T) {
	a := newAssessApp(t)
	repo := tierGitRepo(t)
	a.checkout = repo
	s := a.snapshot()
	s.Issue.Number = 42
	s.RunID = "run-metrics"

	// Initial: triage rated LOW (an underestimation the planner corrects).
	recordTriageRating(t, a, 42, ComplexitySourceTriage, ComplexityLow, RiskLow)
	// Final: the planner assesses HIGH complexity with an upgrade verdict.
	recordPlanRating(t, a, s, ComplexityHigh, RiskLow)
	if err := a.recordIssue("completed.json", 42); err != nil {
		t.Fatal(err)
	}

	m, err := BuildIssueMetrics(a.cfg, s, 42)
	if err != nil {
		t.Fatal(err)
	}
	if m.Outcome != MetricOutcomeCompleted {
		t.Fatalf("outcome = %q", m.Outcome)
	}
	if m.Initial == nil || m.Initial.Complexity != "low" {
		t.Fatalf("initial assessment lost: %+v", m.Initial)
	}
	if m.Final == nil || m.Final.Complexity != "high" {
		t.Fatalf("final assessment lost: %+v", m.Final)
	}
	if m.Final.TriageReassessment != ReassessmentUpgrade {
		t.Fatalf("triage verdict lost: %+v", m.Final)
	}
	// The delta is Go-computed, never model-authored.
	if m.Final.Delta == "" || m.Final.Delta == m.Initial.Delta {
		t.Fatalf("delta missing: %+v", m.Final)
	}
	if got := FormatIssueMetrics(m); !strings.Contains(got, "Initial") || !strings.Contains(got, "Final") {
		t.Fatalf("report must separate initial and final: %s", got)
	}
}

// Overestimation: triage HIGH, planner LOW — the delta says "down" and the
// report keeps both honest views.
func TestMetricsOverestimation(t *testing.T) {
	a := newAssessApp(t)
	a.checkout = tierGitRepo(t)
	s := a.snapshot()
	s.Issue.Number = 43
	s.RunID = "run-metrics"
	recordTriageRating(t, a, 43, ComplexitySourceTriage, ComplexityHigh, RiskHigh)
	recordPlanRating(t, a, s, ComplexityLow, RiskLow)
	m, _ := BuildIssueMetrics(a.cfg, s, 43)
	if m.Initial.Complexity != "high" || m.Final.Complexity != "low" {
		t.Fatalf("ratings lost: %+v %+v", m.Initial, m.Final)
	}
	if !strings.Contains(m.Final.Delta, "complexity high→low") || !strings.Contains(m.Final.Delta, "risk high→low") {
		t.Fatalf("delta must show the downgrade: %q", m.Final.Delta)
	}
}

// High-risk small change: low complexity, high risk — both streams keep the
// risk floor visible in the metrics.
func TestMetricsHighRiskSmallChange(t *testing.T) {
	a := newAssessApp(t)
	a.checkout = tierGitRepo(t)
	s := a.snapshot()
	s.Issue.Number = 44
	s.RunID = "run-metrics"
	recordTriageRating(t, a, 44, ComplexitySourceTriage, ComplexityLow, RiskHigh)
	recordPlanRating(t, a, s, ComplexityLow, RiskHigh)
	m, _ := BuildIssueMetrics(a.cfg, s, 44)
	if m.Initial.Complexity != "low" || m.Initial.Risk != "high" {
		t.Fatalf("initial ratings lost: %+v", m.Initial)
	}
	if m.Final.Risk != "high" {
		t.Fatalf("final risk floor lost: %+v", m.Final)
	}
}

// Malformed output: corrupt artifacts degrade to "no record", never to an
// invented rating — and the report still builds.
func TestMetricsMalformedOutput(t *testing.T) {
	a := newAssessApp(t)
	if err := os.MkdirAll(filepath.Join(a.cfg.StateDir, "artifacts", "45"), 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(a.cfg.StateDir, "artifacts", "45", "complexity-triage.json"), []byte("{broken"), 0o644)
	os.WriteFile(filepath.Join(a.cfg.StateDir, "artifacts", "45", "complexity-plan.json"), []byte("{\"schema_version\":99}"), 0o644)
	m, err := BuildIssueMetrics(a.cfg, State{}, 45)
	if err != nil {
		t.Fatal(err)
	}
	if m.Initial != nil || m.Final != nil {
		t.Fatalf("corrupt artifacts must not produce ratings: %+v %+v", m.Initial, m.Final)
	}
	if m.Outcome != MetricOutcomeUnattributed {
		t.Fatalf("outcome = %q", m.Outcome)
	}
	if got := FormatIssueMetrics(m); !strings.Contains(got, "Initial: none recorded") {
		t.Fatalf("report must say none recorded: %s", got)
	}
}

// Outcome distinction: abandoned (skipped), blocked and in_progress work.
func TestMetricsOutcomeDistinction(t *testing.T) {
	a := newAssessApp(t)
	if err := a.recordIssue("skipped.json", 46); err != nil {
		t.Fatal(err)
	}
	m, _ := BuildIssueMetrics(a.cfg, State{}, 46)
	if m.Outcome != MetricOutcomeAbandoned {
		t.Fatalf("skipped = %q", m.Outcome)
	}

	s := a.snapshot()
	s.Issue.Number = 47
	s.Phase = "blocked"
	s.Paused = true
	s.LastError = "ci failed"
	m, _ = BuildIssueMetrics(a.cfg, s, 47)
	if m.Outcome != MetricOutcomeBlocked || m.Phase != "blocked" {
		t.Fatalf("blocked = %+v", m)
	}

	s2 := a.snapshot()
	s2.Issue.Number = 48
	s2.Phase = "implement"
	m, _ = BuildIssueMetrics(a.cfg, s2, 48)
	if m.Outcome != MetricOutcomeInProgress {
		t.Fatalf("in flight = %q", m.Outcome)
	}

	// A completed issue stays completed even while state has moved on.
	if err := a.recordIssue("completed.json", 49); err != nil {
		t.Fatal(err)
	}
	m, _ = BuildIssueMetrics(a.cfg, State{}, 49)
	if m.Outcome != MetricOutcomeCompleted {
		t.Fatalf("completed = %q", m.Outcome)
	}
}

// Local/cloud switching, budget exhaustion and escalation records surface
// per issue; unknown usage is counted, never free.
func TestMetricsRoutingSwitchingBudgetEscalation(t *testing.T) {
	os.Setenv("HYBRID_TEST_CLOUD_KEY", "sk-metrics-not-real")
	t.Cleanup(func() { os.Unsetenv("HYBRID_TEST_CLOUD_KEY") })
	a := newAssessApp(t)
	dir := a.cfg.StateDir
	base := Config{
		Repo: "owner/repo", StateDir: dir, IssueNumber: 42,
		Inference: Inference{Providers: []InferenceProvider{
			{Name: "mac", Kind: "local", Protocol: "omlx", BaseURL: "http://mac:8000/v1"},
			{Name: "cloudy", Kind: "cloud", Protocol: "openai-compatible", BaseURL: "https://c.example/v1",
				APIKey: "sk-metrics-not-real", Budget: ProviderBudget{MaxUSDPerMonth: 0.001}},
		}},
		Models: map[string]ModelProfile{"implement": {Provider: "mac", ID: "qwen2.5:7b",
			Candidates: []ModelCandidate{{Provider: "mac", Model: "qwen2.5:7b"}}}},
	}
	// Attempt 1: local selected with tier context.
	d1 := metricRoutingLine(t, base, dir, "implement", RouteOptions{Tier: "economy", Complexity: "low", Risk: "low", AssessmentSource: "triage"})
	if d1.Provider != "mac" {
		t.Fatalf("first route = %+v", d1)
	}
	// Attempt 2: cloud candidate without a local fallback — budget-exhausted
	// rejection recorded with the tier context.
	base.Models = map[string]ModelProfile{"implement": {Provider: "cloudy", ID: "big", Candidates: []ModelCandidate{
		{Provider: "cloudy", Model: "big"},
	}}}
	base.Inference.Cloud = CloudGate{Enabled: true, Budget: CloudBudget{MonthlyUSD: 5}}
	base.CloudEnabled = true // load-time sets both gates; mirror it here.
	base.Inference.Tariffs = []Tariff{{Provider: "cloudy", Currency: "USD", Version: "t",
		Models: []TariffModel{{ID: "big", InputMicroPerMTok: 1, OutputMicroPerMTok: 2}}}}
	committed := func(provider string) (int64, bool) { return 1_000_000_000_000, true } // >> monthly cap
	d2 := RouteStage(base, "implement", RouteOptions{CommittedMicro: committed, Tier: "strong"})
	if d2.HasSelection() || len(d2.Rejections) != 1 || d2.Rejections[0].Reason != RejectBudgetExhausted {
		t.Fatalf("budget must reject: %+v", d2)
	}
	recordRoutingDecision(dir, d2)

	// Usage: one known, one explicit-unknown and one failed request.
	metricUsageRecord(t, a.cfg, 42, true, UsageTokens{Input: 100, Output: 20, CachedInputRead: 10})
	metricUsageRecord(t, a.cfg, 42, false, UsageTokens{})
	r := NewUsageRecorder(a.cfg)
	failed := UsageRecord{IssueNumber: 42, Role: "implement", Provider: "mac", Model: "coder",
		Timestamp: time.Now().UTC(), UsageKnown: true, Failed: true, CostSource: "unknown",
		Tokens: UsageTokens{Input: 5}}
	if !r.Record(failed) {
		t.Fatal("failed record must be new")
	}

	st := a.snapshot()
	st.Issue.Number = 42
	st.Escalations = map[string]*EscalationRecord{"implement": {Attempts: 2, Model: "xl", LastReason: "quality", IncrementalUSD: 0.4}}

	m, err := BuildIssueMetrics(base, st, 42)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Routing) != 2 || m.Routing[0].Provider != "mac" || m.Routing[1].Selected {
		t.Fatalf("routing history lost: %+v", m.Routing)
	}
	if m.Routing[0].Tier != "economy" || m.Routing[0].Rejections != 0 {
		t.Fatalf("tier context lost: %+v", m.Routing[0])
	}
	if m.Routing[1].Rejections != 1 {
		t.Fatalf("rejection count lost: %+v", m.Routing[1])
	}
	if m.Usage.Requests != 3 || m.Usage.UnknownUsage != 1 || m.Usage.FailedRequests != 1 {
		t.Fatalf("usage accounting lost: %+v", m.Usage)
	}
	if m.Usage.Tokens.Input != 105 || m.Usage.Tokens.CachedInputRead != 10 {
		t.Fatalf("token aggregation wrong: %+v", m.Usage.Tokens)
	}
	if len(m.Escalations) != 1 || m.Escalations[0].Model != "xl" || m.Escalations[0].Attempts != 2 {
		t.Fatalf("escalation record lost: %+v", m.Escalations)
	}
	if m.PRNumber == 0 && m.PostMerge != "" {
		t.Fatal("post-merge note without a PR")
	}
}

// Restart safety: two independent builds from the same durable files agree
// (apart from the generation timestamp), and building NEVER mutates any
// durable file — no classification-only call or write on the standard path.
func TestMetricsRestartSafeAndReadOnly(t *testing.T) {
	a := newAssessApp(t)
	a.checkout = tierGitRepo(t)
	s := a.snapshot()
	s.Issue.Number = 50
	s.RunID = "run-restart"
	recordTriageRating(t, a, 50, ComplexitySourceTriage, ComplexityMedium, RiskLow)
	recordPlanRating(t, a, s, ComplexityHigh, RiskMedium)
	metricUsageRecord(t, a.cfg, 50, true, UsageTokens{Input: 7})

	before := dirSnapshot(t, a.cfg.StateDir)
	m1, err := BuildIssueMetrics(a.cfg, s, 50)
	if err != nil {
		t.Fatal(err)
	}
	m2, err := BuildIssueMetrics(a.cfg, s, 50)
	if err != nil {
		t.Fatal(err)
	}
	m1.GeneratedAt, m2.GeneratedAt = time.Time{}, time.Time{}
	r1, _ := json.Marshal(m1)
	r2, _ := json.Marshal(m2)
	if string(r1) != string(r2) {
		t.Fatalf("rebuild diverged:\n%s\n%s", r1, r2)
	}
	after := dirSnapshot(t, a.cfg.StateDir)
	if len(before) != len(after) {
		t.Fatalf("build mutated durable state: %d -> %d files", len(before), len(after))
	}
	for k, v := range before {
		if after[k] != v {
			t.Fatalf("build mutated %s", k)
		}
	}
}

// Concurrency: read-only builds are race-safe under parallel execution.
func TestMetricsConcurrentBuilds(t *testing.T) {
	a := newAssessApp(t)
	for i := 1; i <= 4; i++ {
		metricUsageRecord(t, a.cfg, 51, true, UsageTokens{Input: int64(i)})
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := BuildIssueMetrics(a.cfg, State{}, 51); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
}

// Usage attribution: records carry the issue number, and the dedupe
// fingerprint is UNCHANGED by attribution (legacy replay dedupe still
// holds; fixed-model records simply stay unattributed).
func TestUsageIssueAttributionDedupe(t *testing.T) {
	c := newUsageCollector(Config{IssueNumber: 99, SelectedProjectID: "p"}, "implement", "mac", "coder", "s1")
	c.add("msg-1", &piUsage{InputTokens: ptrI(10), OutputTokens: ptrI(5)})
	recs := c.finalize(false, false)
	if len(recs) != 1 || recs[0].IssueNumber != 99 {
		t.Fatalf("collector lost attribution: %+v", recs)
	}
	// Same content, different attribution: the fingerprint must still match
	// (attribution never changes what a request WAS).
	dup := recs[0]
	dup.IssueNumber = 0
	if usageFingerprint(recs[0]) != usageFingerprint(dup) {
		t.Fatal("attribution changed the dedupe fingerprint")
	}
	// Legacy collector (no issue number) records unattributed, as before.
	legacy := newUsageCollector(Config{}, "plan", "mac", "planner", "s2")
	legacy.add("msg-2", &piUsage{InputTokens: ptrI(1)})
	lrecs := legacy.finalize(false, false)
	if len(lrecs) != 1 || lrecs[0].IssueNumber != 0 {
		t.Fatalf("legacy records must stay unattributed: %+v", lrecs)
	}
}

// Fixed-model compatibility: legacy routing lines are attributed and marked
// legacy; adaptive metrics only appear when tiers are configured.
func TestMetricsFixedModelCompatibility(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{Repo: "owner/repo", StateDir: dir, IssueNumber: 60,
		Models: map[string]ModelProfile{"implement": {Provider: "ollama", ID: "coder"}}}
	d := RouteStage(cfg, "implement", RouteOptions{})
	if !d.Legacy || d.IssueNumber != 60 || d.Tier != "" {
		t.Fatalf("legacy decision lost shape: %+v", d)
	}
	recordRoutingDecision(dir, d)
	m, err := BuildIssueMetrics(cfg, State{}, 60)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Routing) != 1 || !m.Routing[0].Legacy || m.Routing[0].Model != "coder" {
		t.Fatalf("legacy routing metric lost: %+v", m.Routing)
	}
	if m.Initial != nil || m.Final != nil {
		t.Fatal("fixed-model installs must not invent assessments")
	}
}

func ptrI(v int64) *int64 { return &v }

// Telegram /metrics (issue #127): read-only inspection under the existing
// authorization — current issue, an explicit number, "all" and bad input.
func TestTelegramMetricsCommand(t *testing.T) {
	a := newTestRunner(t, t.TempDir(), "alpha", "owner/alpha")
	a.telegram = NewTelegram("token", 1)
	sink := newCaptureSink()
	withCapturedTelegram(t, sink)
	ctx := context.Background()

	// No issue in flight: the command guides, never fails.
	a.HandleTelegram(ctx, 1, "/metrics")
	msgs := sink.waitForExact(1, notifyWaitTimeout)
	if !strings.Contains(safeIndex(msgs, 0), "/metrics <issue number>") {
		t.Fatalf("idle /metrics must guide: %q", safeIndex(msgs, 0))
	}

	// A recorded issue: the report distinguishes outcome and assessments.
	if err := a.recordIssue("completed.json", 71); err != nil {
		t.Fatal(err)
	}
	if err := a.recordIssue("skipped.json", 72); err != nil {
		t.Fatal(err)
	}
	a.HandleTelegram(ctx, 1, "/metrics 71")
	msgs = sink.waitForExact(2, notifyWaitTimeout)
	if !strings.Contains(safeIndex(msgs, 1), "issue #71 (completed)") {
		t.Fatalf("metrics report missing: %q", safeIndex(msgs, 1))
	}
	a.HandleTelegram(ctx, 1, "/metrics all")
	msgs = sink.waitForExact(3, notifyWaitTimeout)
	if !strings.Contains(safeIndex(msgs, 2), "#71") || !strings.Contains(safeIndex(msgs, 2), "#72") {
		t.Fatalf("all-export incomplete: %q", safeIndex(msgs, 2))
	}
	a.HandleTelegram(ctx, 1, "/metrics banana")
	msgs = sink.waitForExact(4, notifyWaitTimeout)
	if !strings.Contains(safeIndex(msgs, 3), "Usage:") {
		t.Fatalf("bad input must show usage: %q", safeIndex(msgs, 3))
	}
}
