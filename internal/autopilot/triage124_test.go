// Tests for issue #124: the existing triage LLM call also emits validated
// preliminary complexity/risk assessments — no extra round trip, ordering
// untouched, invalid output degrades to unknown with a recorded reason.
package autopilot

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func sampleTriageIssues() []QueueIssue {
	return []QueueIssue{
		{Number: 7, Title: "docs: fix typo", Body: "One word in the README.", CreatedAt: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)},
		{Number: 8, Title: "feat: add lease fencing", Body: "Gate mutations behind the exec lease.", CreatedAt: time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC)},
	}
}

const wellRatedEntry = `{"n":7,"complexity":{"scope_coupling":"low","architectural_novelty":"low","external_unknowns":"low","testability":"low","migration_compat":"low"},"risk":{"auth_security":"low","data_loss":"low","public_contracts":"low","concurrency":"low","production_deployment":"low","financial_controls":"low"},"evidence":["single-word README fix"],"uncertainty":""}`

const vagueEntry = `{"n":8,"complexity":{"scope_coupling":"unknown","architectural_novelty":"unknown","external_unknowns":"unknown","testability":"unknown","migration_compat":"unknown"},"risk":{"auth_security":"unknown","data_loss":"unknown","public_contracts":"unknown","concurrency":"unknown","production_deployment":"unknown","financial_controls":"unknown"},"evidence":[],"uncertainty":"no target, no acceptance criteria"}`

const narrowHighRiskEntry = `{"n":8,"complexity":{"scope_coupling":"low","architectural_novelty":"low","external_unknowns":"low","testability":"low","migration_compat":"low"},"risk":{"auth_security":"high","data_loss":"low","public_contracts":"low","concurrency":"low","production_deployment":"low","financial_controls":"low"},"evidence":["touches the auth middleware"],"uncertainty":""}`

const brokenEntry = `{"n":7,"complexity":{"scope_coupling":"superhigh","architectural_novelty":"low","external_unknowns":"low","testability":"low","migration_compat":"low"},"risk":{"auth_security":"low","data_loss":"low","public_contracts":"low","concurrency":"low","production_deployment":"low","financial_controls":"low"},"evidence":["not grounded"],"uncertainty":""}`

func answerWithAssessments(entries ...string) string {
	return `{"assignments":[],"order":[{"n":7,"why":"first"},{"n":8,"why":"second"}],"assessments":[` + strings.Join(entries, ",") + `]}`
}

func TestTriagePromptRequestsAssessments(t *testing.T) {
	prompt := TriagePrompt(sampleTriageIssues())
	for _, want := range []string{"assessments", "unknown", "never change the order", "scope_coupling", "auth_security", "Never name providers or models"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt missing %q", want)
		}
	}
}

func TestParseTriageAssessmentsValid(t *testing.T) {
	issues := sampleTriageIssues()
	assign, order, _, assess := parseTriageAnswer(issues, answerWithAssessments(wellRatedEntry))
	if assign != nil || order == nil || len(order) != 2 || order[0] != 7 {
		t.Fatalf("order path broken: %+v %v", assign, order)
	}
	ca, ok := assess[7]
	if !ok {
		t.Fatalf("no assessment for #7: %+v", assess)
	}
	if ca.Complexity != ComplexityLow || ca.Risk != RiskLow || ca.SchemaVersion != ComplexitySchemaVersion {
		t.Fatalf("assessment = %+v", ca)
	}
	if len(ca.Evidence) != 1 || ca.Evidence[0] != "single-word README fix" {
		t.Fatalf("evidence = %v", ca.Evidence)
	}
}

func TestParseTriageAssessmentFloorsAndIndependence(t *testing.T) {
	issues := sampleTriageIssues()
	// Vague entry: missing evidence + unknown dimensions -> unknown/unknown,
	// uncertainty recorded verbatim.
	_, _, _, assess := parseTriageAnswer(issues, answerWithAssessments(vagueEntry))
	ca := assess[8]
	if ca.Complexity != ComplexityUnknown || ca.Risk != RiskUnknown {
		t.Fatalf("vague entry must floor to unknown: %+v", ca)
	}
	if !strings.Contains(ca.Uncertainty, "acceptance criteria") {
		t.Fatalf("uncertainty lost: %q", ca.Uncertainty)
	}
	// Narrow high-risk change stays low complexity / high risk: rating risk
	// is never averaged down by low complexity.
	_, _, _, assess = parseTriageAnswer(issues, answerWithAssessments(narrowHighRiskEntry))
	ca = assess[8]
	if ca.Complexity != ComplexityLow || ca.Risk != RiskHigh {
		t.Fatalf("narrow high-risk entry = %+v", ca)
	}
}

func TestParseTriageInvalidAssessmentDegradesToUnknown(t *testing.T) {
	issues := sampleTriageIssues()
	_, order, _, assess := parseTriageAnswer(issues, answerWithAssessments(brokenEntry))
	if order == nil {
		t.Fatal("broken assessment must not break the order")
	}
	ca, ok := assess[7]
	if !ok {
		t.Fatalf("invalid entry must still record an assessment: %+v", assess)
	}
	if ca.Complexity != ComplexityUnknown || ca.Risk != RiskUnknown {
		t.Fatalf("invalid entry must degrade to unknown: %+v", ca)
	}
	found := false
	for _, ev := range ca.Evidence {
		if strings.Contains(ev, "invalid preliminary assessment") {
			found = true
		}
	}
	if !found {
		t.Fatalf("degrade reason not recorded: %v", ca.Evidence)
	}
}

func TestParseTriageAssessmentsSurviveRejectedOrder(t *testing.T) {
	// Duplicate order entry: the LLM order is rejected, but the
	// assessments from the same answer survive (they never gate ordering).
	issues := sampleTriageIssues()
	plan := PlanQueue(issues, `{"assignments":[],"order":[{"n":7},{"n":7}],"assessments":[`+wellRatedEntry+`]}`)
	if plan.FromLLM {
		t.Fatal("duplicate order must be rejected")
	}
	if _, ok := plan.Complexity[7]; !ok {
		t.Fatalf("assessments lost on rejected order: %+v", plan.Complexity)
	}
}

func TestParseTriageLegacyResponseHasNoAssessments(t *testing.T) {
	issues := sampleTriageIssues()
	plan := PlanQueue(issues, `[7,8]`)
	if len(plan.Order) != 2 {
		t.Fatalf("legacy parse broken: %+v", plan)
	}
	if plan.Complexity != nil {
		t.Fatalf("legacy response must not invent assessments: %+v", plan.Complexity)
	}
}

func TestTriageIssueRowsCarryAssessment(t *testing.T) {
	issues := sampleTriageIssues()
	plan := PlanQueue(issues, answerWithAssessments(wellRatedEntry, vagueEntry))
	rows := triageIssueRows(issues, plan)
	var row map[string]any
	for _, r := range rows {
		if r["n"] == 8 {
			row = r
		}
	}
	if row == nil {
		t.Fatal("row for #8 missing")
	}
	if row["complexity"] != string(ComplexityUnknown) || row["risk"] != string(RiskUnknown) {
		t.Fatalf("row ratings = %v / %v", row["complexity"], row["risk"])
	}
	if row["assessment_uncertainty"] == nil {
		t.Fatal("row lost the uncertainty note")
	}
}

func TestBeginIssueMaterializesTriageAssessment(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(dir)
	a := &App{cfg: cfg, statePath: filepath.Join(dir, "state.json"), state: DefaultState(cfg)}
	defer a.Close()
	prelim := allUnknownAssessment("queue snapshot")
	a.state.TriagedComplexity = map[int]ComplexityAssessment{7: prelim}
	if err := a.beginIssue(context.Background(), Issue{Number: 7, Title: "x"}, []int{7}); err != nil {
		t.Fatal(err)
	}
	ca, ok := a.LatestComplexityAssessment(7, ComplexitySourceTriage)
	if !ok {
		t.Fatal("preliminary assessment artifact missing after beginIssue")
	}
	if ca.SourcePhase != ComplexitySourceTriage || ca.IssueNumber != 7 || ca.RunID == "" {
		t.Fatalf("artifact metadata = %+v", ca)
	}
	if _, err := os.Stat(filepath.Join(dir, "artifacts", "7", "complexity-triage.json")); err != nil {
		t.Fatalf("artifact file missing: %v", err)
	}
	// Issues without a stored assessment produce no artifact: unknown stays
	// unknown, never an implicit rating.
	if err := a.beginIssue(context.Background(), Issue{Number: 9, Title: "y"}, []int{9}); err != nil {
		t.Fatal(err)
	}
	if _, ok := a.LatestComplexityAssessment(9, ComplexitySourceTriage); ok {
		t.Fatal("issue without assessment must not gain one")
	}
}

func TestPersistedTriagedComplexitySurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(dir)
	a := &App{cfg: cfg, statePath: filepath.Join(dir, "state.json"), state: DefaultState(cfg)}
	defer a.Close()
	prelim := allUnknownAssessment("fact")
	a.state.TriagedComplexity = map[int]ComplexityAssessment{7: prelim}
	if err := a.update(func(st *State) { st.TriagedComplexity = prelim2map(prelim) }); err != nil {
		t.Fatal(err)
	}
	// Round trip through state.json: fresh sessions read the same ratings.
	data, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var st State
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatal(err)
	}
	ca, ok := st.TriagedComplexity[7]
	if !ok || ca.Evidence[0] != "fact" {
		t.Fatalf("persisted assessment lost: %+v", st.TriagedComplexity)
	}
}

func prelim2map(ca ComplexityAssessment) map[int]ComplexityAssessment {
	return map[int]ComplexityAssessment{7: ca}
}

// allUnknownAssessment builds a fully valid all-unknown assessment: every
// dimension explicitly unknown, so it survives strict validation.
func allUnknownAssessment(evidence string) ComplexityAssessment {
	cd := ComplexityDimensions{ScopeCoupling: ComplexityUnknown, ArchitecturalNovelty: ComplexityUnknown,
		ExternalUnknowns: ComplexityUnknown, Testability: ComplexityUnknown, MigrationCompat: ComplexityUnknown}
	rd := RiskDimensions{AuthSecurity: RiskUnknown, DataLoss: RiskUnknown, PublicContracts: RiskUnknown,
		Concurrency: RiskUnknown, ProductionDeployment: RiskUnknown, FinancialControls: RiskUnknown}
	ca := ComplexityAssessment{SchemaVersion: ComplexitySchemaVersion,
		ComplexityDimensions: cd, RiskDimensions: rd, Evidence: []string{evidence}}
	ca.Complexity, ca.Risk = assessmentFloor(ca)
	if ca.Complexity != ComplexityUnknown || ca.Risk != RiskUnknown {
		panic("test bug: all-unknown assessment must floor to unknown")
	}
	return ca
}
