// Tests for issue #125: the planner's evidence-backed assessment is
// finalized, bound to the base revision, delta-recorded against triage, and
// never silently degrades to low. Deterministic safety floors stay on top.
package autopilot

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func planAssessFixture() PlanAssessment {
	cd := ComplexityDimensions{ScopeCoupling: ComplexityHigh, ArchitecturalNovelty: ComplexityMedium,
		ExternalUnknowns: ComplexityMedium, Testability: ComplexityMedium, MigrationCompat: ComplexityHigh}
	rd := RiskDimensions{AuthSecurity: RiskMedium, DataLoss: RiskLow, PublicContracts: RiskMedium,
		Concurrency: RiskLow, ProductionDeployment: RiskLow, FinancialControls: RiskLow}
	pa := PlanAssessment{ComplexityAssessment: ComplexityAssessment{
		SchemaVersion:        ComplexitySchemaVersion,
		ComplexityDimensions: cd,
		RiskDimensions:       rd,
		Evidence:             []string{"lease.go and supervisor.go change in lockstep"},
	}}
	pa.Complexity, pa.Risk = assessmentFloor(pa.ComplexityAssessment)
	pa.RelevantModules = []string{"internal/autopilot"}
	pa.DependencyEdges = []string{"scheduler.go -> execlease.go"}
	pa.ContractChanges = []string{"state.json adds triaged_complexity"}
	pa.MigrationNeeds = "none"
	pa.TestStrategy = "offline unit tests with injected probes"
	pa.TriageReassessment = ReassessmentUpgrade
	pa.ReassessmentRationale = "triage rated low but repository inspection found cross-module lockstep changes"
	return pa
}

func triageFixture(t *testing.T, a *App, issue int) {
	t.Helper()
	cd := ComplexityDimensions{ScopeCoupling: ComplexityLow, ArchitecturalNovelty: ComplexityLow,
		ExternalUnknowns: ComplexityLow, Testability: ComplexityLow, MigrationCompat: ComplexityLow}
	rd := RiskDimensions{AuthSecurity: RiskLow, DataLoss: RiskLow, PublicContracts: RiskLow,
		Concurrency: RiskLow, ProductionDeployment: RiskLow, FinancialControls: RiskLow}
	ta := ComplexityAssessment{SchemaVersion: ComplexitySchemaVersion,
		ComplexityDimensions: cd, RiskDimensions: rd, Evidence: []string{"issue text looked local"}}
	ta.Complexity, ta.Risk = assessmentFloor(ta)
	s := a.snapshot()
	s.Issue.Number = issue
	s.RunID = "run-fixture"
	if err := a.RecordComplexityAssessment(context.Background(), s, ComplexitySourceTriage, "triage", ta); err != nil {
		t.Fatal(err)
	}
}

func newAssessApp(t *testing.T) *App {
	t.Helper()
	dir := t.TempDir()
	cfg := testConfig(dir)
	a := &App{cfg: cfg, statePath: filepath.Join(dir, "state.json"), state: DefaultState(cfg)}
	t.Cleanup(func() { _ = a.Close() })
	return a
}

func TestParsePlanAssessmentValid(t *testing.T) {
	raw, err := json.Marshal(planAssessFixture())
	if err != nil {
		t.Fatal(err)
	}
	pa, err := ParsePlanAssessment(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	if pa.Complexity != ComplexityHigh || pa.Risk != RiskMedium {
		t.Fatalf("ratings = %s/%s", pa.Complexity, pa.Risk)
	}
	if pa.TriageReassessment != ReassessmentUpgrade || len(pa.RelevantModules) != 1 {
		t.Fatalf("plan fields lost: %+v", pa)
	}
}

func TestParsePlanAssessmentRejectsUnsafeShapes(t *testing.T) {
	raw, _ := json.Marshal(planAssessFixture())
	base := string(raw)
	cases := map[string]string{
		"unknown field":  strings.Replace(base, `"triage_reassessment"`, `"model_id"`, 1),
		"bad enum":       strings.Replace(base, `"upgrade"`, `"rocket"`, 1),
		"floor mismatch": strings.Replace(base, `"complexity":"high"`, `"complexity":"low"`, 1),
		"missing rationale": strings.Replace(base,
			`"reassessment_rationale":"`+paRationaleFixture(``)+`"`, `"reassessment_rationale":""`, 1),
	}
	for name, bad := range cases {
		if bad == base && name != "floor mismatch" {
			t.Fatalf("%s: replacement did not change the fixture", name)
		}
		pa, err := ParsePlanAssessment(bad)
		if err == nil {
			t.Fatalf("%s: must be rejected", name)
		}
		if pa.Complexity != ComplexityUnknown || pa.Risk != RiskUnknown {
			t.Fatalf("%s: rejected assessment must be unknown, got %+v", name, pa)
		}
	}
}

// paRationaleFixture returns the rationale string of the shared fixture so
// replacement-based fixtures can target it.
func paRationaleFixture(_ string) string {
	return planAssessFixture().ReassessmentRationale
}

func TestParsePlanAssessmentUpgradeNeedsRationale(t *testing.T) {
	pa := planAssessFixture()
	pa.ReassessmentRationale = "  "
	raw, _ := json.Marshal(pa)
	if _, err := ParsePlanAssessment(string(raw)); err == nil {
		t.Fatal("upgrade without rationale must be rejected")
	}
	pa.TriageReassessment = ReassessmentUnchanged
	pa.ReassessmentRationale = ""
	raw, _ = json.Marshal(pa)
	if _, err := ParsePlanAssessment(string(raw)); err != nil {
		t.Fatalf("unchanged without rationale is fine: %v", err)
	}
}

func TestParseAssessmentBlock(t *testing.T) {
	text := "some plan\n```assessment\n{\"schema_version\":1}\n```\nafter"
	block := parseAssessmentBlock(text)
	if block != `{"schema_version":1}` {
		t.Fatalf("block = %q", block)
	}
	if got := parseAssessmentBlock("no block here"); got != "" {
		t.Fatalf("missing block must be empty, got %q", got)
	}
}

func TestRecordPlanAssessmentDeltaAndImmutability(t *testing.T) {
	a := newAssessApp(t)
	triageFixture(t, a, 7)
	s := a.snapshot()
	s.Issue.Number = 7
	s.RunID = "run-plan"
	pa := planAssessFixture()
	if err := a.RecordPlanAssessment(context.Background(), s, pa); err != nil {
		t.Fatal(err)
	}
	got, ok := a.LatestPlanAssessment(7)
	if !ok {
		t.Fatal("plan assessment not readable")
	}
	if !strings.Contains(got.ComputedDelta, "complexity low→high") {
		t.Fatalf("computed delta wrong: %q", got.ComputedDelta)
	}
	if got.SourcePhase != ComplexitySourcePlan || got.IssueNumber != 7 || got.RevisionReason == "" {
		t.Fatalf("metadata wrong: %+v", got)
	}
	// The triage stream is untouched by the planner write.
	if _, ok := a.LatestComplexityAssessment(7, ComplexitySourceTriage); !ok {
		t.Fatal("triage assessment was destroyed")
	}
	// A second recording appends an attempt copy and keeps the old one.
	first := filepath.Join(a.cfg.StateDir, "artifacts", "7", "attempts", "plan")
	before, _ := os.ReadDir(first)
	if err := a.RecordPlanAssessment(context.Background(), s, pa); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadDir(first)
	if len(after) <= len(before) {
		t.Fatalf("second recording did not append an attempt copy: %d -> %d", len(before), len(after))
	}
}

func TestRecordPlanAssessmentWithoutTriageStillRecords(t *testing.T) {
	a := newAssessApp(t)
	s := a.snapshot()
	s.Issue.Number = 9
	s.RunID = "run-9"
	if err := a.RecordPlanAssessment(context.Background(), s, planAssessFixture()); err != nil {
		t.Fatal(err)
	}
	got, ok := a.LatestPlanAssessment(9)
	if !ok {
		t.Fatal("plan assessment missing")
	}
	if got.ComputedDelta != "no triage assessment available for this issue" {
		t.Fatalf("delta = %q", got.ComputedDelta)
	}
}

func TestPlanAssessmentUnknownNeverLow(t *testing.T) {
	a := newAssessApp(t)
	if err := os.MkdirAll(filepath.Join(a.cfg.StateDir, "artifacts", "7"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Corrupt artifact: unreadable classification is unknown, never low.
	if err := os.WriteFile(filepath.Join(a.cfg.StateDir, "artifacts", "7", "complexity-plan.json"), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	pa, ok := a.LatestPlanAssessment(7)
	if ok {
		t.Fatal("corrupt artifact must not read as valid")
	}
	if pa.Complexity != ComplexityUnknown || pa.Risk != RiskUnknown {
		t.Fatalf("corrupt read must be unknown: %+v", pa)
	}
	fresh, reason := a.PlanAssessmentFreshness(context.Background(), 7)
	if fresh || !strings.Contains(reason, "no valid plan assessment") {
		t.Fatalf("freshness = %t %q", fresh, reason)
	}
}

func TestPlanAssessmentFreshnessBindsBaseSHA(t *testing.T) {
	dir := t.TempDir()
	// A tiny git worktree to bind (and unbind) the assessment to.
	repo := filepath.Join(dir, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "f.txt"), []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-q", "-m", "one")

	a := newAssessApp(t)
	a.checkout = repo
	s := a.snapshot()
	s.Issue.Number = 7
	s.RunID = "run-fresh"
	// Record with a worktree: BaseSHA must be stamped and freshness holds.
	if err := a.RecordPlanAssessment(context.Background(), s, planAssessFixture()); err != nil {
		t.Fatal(err)
	}
	fresh, reason := a.PlanAssessmentFreshness(context.Background(), 7)
	if !fresh {
		t.Fatalf("freshness after record = %t (%q)", fresh, reason)
	}
	// A base move invalidates the plan: never reused blindly.
	if err := os.WriteFile(filepath.Join(repo, "f.txt"), []byte("two"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-q", "-m", "two")
	fresh, reason = a.PlanAssessmentFreshness(context.Background(), 7)
	if fresh || !strings.Contains(reason, "base moved") {
		t.Fatalf("stale base not detected: %t (%q)", fresh, reason)
	}
	// No worktree at all: unverifiable counts as stale, not as fresh.
	a.checkout = ""
	if fresh, reason := a.PlanAssessmentFreshness(context.Background(), 7); fresh || !strings.Contains(reason, "no worktree") {
		t.Fatalf("worktree-less freshness = %t (%q)", fresh, reason)
	}
}

func TestPlanPromptRequiresAssessmentBlock(t *testing.T) {
	// The assessment contract the plan-phase prompt requires is exercised
	// end-to-end through the block parser and the strict reader.
	pa := planAssessFixture()
	raw, err := json.Marshal(pa)
	if err != nil {
		t.Fatal(err)
	}
	block := parseAssessmentBlock("report\n```assessment\n" + string(raw) + "\n```\n")
	if block == "" {
		t.Fatal("assessment block not extracted")
	}
	got, err := ParsePlanAssessment(block)
	if err != nil {
		t.Fatal(err)
	}
	if got.Complexity != ComplexityHigh {
		t.Fatalf("round trip lost ratings: %+v", got)
	}
}
