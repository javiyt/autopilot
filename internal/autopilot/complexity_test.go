package autopilot

// Issue #123: structured complexity/risk assessment contract tests.
// Fixtures live in testdata/complexity: four valid examples (docs fix,
// cross-module refactor, one-line auth change, underspecified issue) and the
// malformed shapes that must degrade to unknown — never to low.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func readFixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "complexity", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// TestComplexityFixturesValid exercises every enum value across all
// dimensions through the four documented examples.
func TestComplexityFixturesValid(t *testing.T) {
	cases := []struct {
		file       string
		complexity ComplexityRating
		risk       RiskRating
	}{
		{"docs-fix.json", ComplexityLow, RiskLow},
		{"cross-module-refactor.json", ComplexityHigh, RiskMedium},
		{"oneline-auth.json", ComplexityLow, RiskHigh},
		{"underspecified.json", ComplexityUnknown, RiskUnknown},
	}
	for _, tc := range cases {
		a, err := ParseComplexityAssessment(readFixture(t, tc.file))
		if err != nil {
			t.Errorf("%s: %v", tc.file, err)
			continue
		}
		if a.Complexity != tc.complexity || a.Risk != tc.risk {
			t.Errorf("%s: got %s/%s, want %s/%s", tc.file, a.Complexity, a.Risk, tc.complexity, tc.risk)
		}
		if a.SchemaVersion != ComplexitySchemaVersion {
			t.Errorf("%s: schema version %d", tc.file, a.SchemaVersion)
		}
	}
	// The one-line auth change proves small edits can be high risk: low
	// complexity coexists with high risk.
	auth, _ := ParseComplexityAssessment(readFixture(t, "oneline-auth.json"))
	if auth.ComplexityDimensions.ScopeCoupling != ComplexityLow || auth.RiskDimensions.AuthSecurity != RiskHigh {
		t.Errorf("auth fixture lost its dimension detail: %+v / %+v", auth.ComplexityDimensions, auth.RiskDimensions)
	}
}

// TestComplexityFixturesInvalid: malformed, missing or inconsistent output
// becomes unknown, not low (issue #123 AC).
func TestComplexityFixturesInvalid(t *testing.T) {
	cases := []struct {
		file   string
		reason string
	}{
		{"bad-enum.json", "enum outside the bounded scale"},
		{"bad-version.json", "unsupported schema version"},
		{"mismatch-overall.json", "overall contradicts the dimensions"},
		{"secret-evidence.json", "secret-looking evidence"},
		{"missing-dims.json", "missing dimension objects"},
		{"not-json.txt", "not JSON"},
		{"empty.json", "empty output"},
	}
	for _, tc := range cases {
		a, err := ParseComplexityAssessment(readFixture(t, tc.file))
		if err == nil {
			t.Errorf("%s (%s): expected rejection", tc.file, tc.reason)
			continue
		}
		if a.Complexity != ComplexityUnknown || a.Risk != RiskUnknown {
			t.Errorf("%s (%s): degraded result must be unknown/unknown, got %s/%s", tc.file, tc.reason, a.Complexity, a.Risk)
		}
	}
	// Unknown fields are refused: provider IDs must never sneak into an
	// assessment response.
	withProvider := strings.Replace(readFixture(t, "docs-fix.json"),
		`"schema_version": 1,`, `"schema_version": 1, "provider": "openai",`, 1)
	if _, err := ParseComplexityAssessment(withProvider); err == nil {
		t.Error("a provider field must be refused (no provider selection inside assessments)")
	}
}

// TestComplexityFloors: missing evidence forces unknown; a single high risk
// dimension forces high risk even for a tiny change.
func TestComplexityFloors(t *testing.T) {
	base := func() ComplexityAssessment {
		a, err := ParseComplexityAssessment(readFixture(t, "docs-fix.json"))
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	// Missing evidence -> unknown, never low.
	noEvidence := base()
	noEvidence.Evidence = nil
	noEvidence.Complexity, noEvidence.Risk = ComplexityLow, RiskLow
	err := ValidateComplexityAssessment(noEvidence)
	if err == nil {
		t.Fatal("overall low with missing evidence must be rejected")
	}
	c, r := assessmentFloor(noEvidence)
	if c != ComplexityUnknown || r != RiskUnknown {
		t.Fatalf("floor: got %s/%s, want unknown/unknown", c, r)
	}
	// A one-line change with a high auth dimension floors to high risk.
	auth := base()
	auth.RiskDimensions.AuthSecurity = RiskHigh
	auth.Risk = RiskLow
	err = ValidateComplexityAssessment(auth)
	if err == nil {
		t.Fatal("overall low with a high risk dimension must be rejected")
	}
	c, r = assessmentFloor(auth)
	if c != ComplexityLow || r != RiskHigh {
		t.Fatalf("floor: got %s/%s, want low/high (small edit, high risk)", c, r)
	}
}

// TestComplexitySecretGuard: secret-looking material is refused in every
// free-text field, and the guard does not fire on benign text.
func TestComplexitySecretGuard(t *testing.T) {
	if containsSecretMaterial("compare "+mkToken()+" with the docs") == false {
		t.Error("cloud-style key not caught")
	}
	if containsSecretMaterial("https://user:hunter2@host/v1") == false {
		t.Error("URL credential not caught")
	}
	if containsSecretMaterial("the issue mentions the login button") {
		t.Error("benign text flagged as secret")
	}
	a, _ := ParseComplexityAssessment(readFixture(t, "docs-fix.json"))
	a.Uncertainty = "token: " + mkToken()
	if err := ValidateComplexityAssessment(a); err == nil {
		t.Error("secret in uncertainty must be refused")
	}
}

// complexityTestState is the durable run context the writer stamps.
// mkToken builds a credential-looking string at runtime so no literal
// secret-like token exists in source or fixtures.
func mkToken() string {
	return "sk" + "-" + "proj" + "-" + strings.Join([]string{"abc", "123", "XYZ"}, "")
}

func complexityTestState(t *testing.T, a *App) State {
	t.Helper()
	err := a.update(func(st *State) {
		st.Issue = Issue{Number: 42, Title: "sample"}
		st.RunID = "run-123"
		st.Phase = "triage"
		st.MergePolicy = "manual"
	})
	if err != nil {
		t.Fatal(err)
	}
	return a.snapshot()
}

func sampleAssessment(t *testing.T) ComplexityAssessment {
	t.Helper()
	a, err := ParseComplexityAssessment(readFixture(t, "docs-fix.json"))
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// TestComplexityArtifactsDistinctImmutable: triage and planner assessments
// are separate durable streams; every record is an immutable attempt copy
// stamped with issue/run/schema/phase, and the canonical file is the latest
// view. Old artifacts stay untouched.
func TestComplexityArtifactsDistinctImmutable(t *testing.T) {
	dir := t.TempDir()
	app := newTestRunner(t, dir, "alpha", "owner/alpha")
	s := complexityTestState(t, app)
	ctx := context.Background()

	// A pre-existing legacy artifact must survive untouched.
	legacyPath := app.artifact(42, "handoff.json")
	if err := os.MkdirAll(filepath.Dir(legacyPath), 0o755); err != nil {
		t.Fatal(err)
	}
	legacy := []byte(`{"issue_number":42,"merge_policy":"manual","from_phase":"plan","to_phase":"implement","report_file":"plan.md","status_file":"plan.status.txt","completed_at":"2025-01-01T00:00:00Z"}`)
	if err := os.WriteFile(legacyPath, legacy, 0o644); err != nil {
		t.Fatal(err)
	}

	tr := sampleAssessment(t)
	if err := app.RecordComplexityAssessment(ctx, s, ComplexitySourceTriage, "initial triage estimate", tr); err != nil {
		t.Fatal(err)
	}
	pl := sampleAssessment(t)
	pl.ComplexityDimensions.ScopeCoupling = ComplexityMedium
	pl.Complexity = ComplexityMedium
	pl.RiskDimensions.AuthSecurity = RiskMedium
	pl.Risk = RiskMedium
	if err := app.RecordComplexityAssessment(ctx, s, ComplexitySourcePlan, "planner finalized after investigation", pl); err != nil {
		t.Fatal(err)
	}
	// A second triage attempt appends another immutable copy.
	if err := app.RecordComplexityAssessment(ctx, s, ComplexitySourceTriage, "re-triage after reworded issue", tr); err != nil {
		t.Fatal(err)
	}

	gotTriage, ok := app.LatestComplexityAssessment(42, ComplexitySourceTriage)
	if !ok {
		t.Fatal("triage assessment missing")
	}
	if gotTriage.IssueNumber != 42 || gotTriage.RunID != "run-123" || gotTriage.SourcePhase != ComplexitySourceTriage ||
		gotTriage.RevisionReason != "re-triage after reworded issue" || gotTriage.SchemaVersion != ComplexitySchemaVersion {
		t.Errorf("triage stamp wrong: %+v", gotTriage)
	}
	gotPlan, ok := app.LatestComplexityAssessment(42, ComplexitySourcePlan)
	if !ok {
		t.Fatal("plan assessment missing")
	}
	if gotPlan.Complexity != ComplexityMedium || gotPlan.Risk != RiskMedium {
		t.Errorf("plan assessment wrong: %+v", gotPlan)
	}
	if gotTriage.Complexity != ComplexityLow {
		t.Error("the plan write must not touch the triage stream")
	}

	// Immutable attempt copies: two triage records => two attempt files.
	attempts, err := filepath.Glob(app.artifact(42, filepath.Join("attempts", ComplexitySourceTriage, "*.complexity.json")))
	if err != nil {
		t.Fatal(err)
	}
	if len(attempts) != 2 {
		t.Errorf("expected 2 immutable triage attempt copies, got %d", len(attempts))
	}
	// Legacy artifact untouched.
	data, _ := os.ReadFile(legacyPath)
	if string(data) != string(legacy) {
		t.Error("a legacy artifact was modified")
	}
	// Unsupported phases are refused.
	if err := app.RecordComplexityAssessment(ctx, s, "implement", "", tr); err == nil {
		t.Error("only triage and plan are assessment sources")
	}
}

// TestComplexityReaderFailsSafe: a corrupt canonical artifact reads as
// unknown (ok=false), never as an implicit low rating.
func TestComplexityReaderFailsSafe(t *testing.T) {
	dir := t.TempDir()
	app := newTestRunner(t, dir, "alpha", "owner/alpha")
	s := complexityTestState(t, app)
	if err := app.RecordComplexityAssessment(context.Background(), s, ComplexitySourcePlan, "", sampleAssessment(t)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(app.artifact(42, "complexity-plan.json"), []byte(`{"schema_version":1,"complexity":"low"`), 0o644); err != nil {
		t.Fatal(err)
	}
	got, ok := app.LatestComplexityAssessment(42, ComplexitySourcePlan)
	if ok {
		t.Fatal("corrupt artifact must not report ok")
	}
	if got.Complexity != ComplexityUnknown || got.Risk != RiskUnknown {
		t.Fatalf("corrupt artifact must degrade to unknown, got %s/%s", got.Complexity, got.Risk)
	}
	// Missing issue artifacts also fail safe.
	if _, ok := app.LatestComplexityAssessment(7, ComplexitySourceTriage); ok {
		t.Fatal("missing artifact must report ok=false")
	}
}

// TestComplexityWriterRejectsInvalid: invalid assessments never persist —
// the writer validates the fully stamped record before any file write.
func TestComplexityWriterRejectsInvalid(t *testing.T) {
	dir := t.TempDir()
	app := newTestRunner(t, dir, "alpha", "owner/alpha")
	s := complexityTestState(t, app)
	ctx := context.Background()
	// No issue -> refused.
	s2 := s
	s2.Issue.Number = 0
	if err := app.RecordComplexityAssessment(ctx, s2, ComplexitySourceTriage, "", sampleAssessment(t)); err == nil {
		t.Error("without an issue the write must be refused")
	}
	// Secret-bearing evidence -> refused, nothing written.
	bad := sampleAssessment(t)
	bad.Evidence = []string{"api_key: ***"}
	if err := app.RecordComplexityAssessment(ctx, s, ComplexitySourceTriage, "", bad); err == nil {
		t.Error("secret evidence must be refused")
	}
	if _, err := os.Stat(app.artifact(42, "complexity-triage.json")); !os.IsNotExist(err) {
		t.Error("a rejected assessment must not persist")
	}
	// Contradictory totals -> refused.
	mismatch := sampleAssessment(t)
	mismatch.Complexity = ComplexityUnknown
	mismatch.Risk = RiskUnknown
	if err := app.RecordComplexityAssessment(ctx, s, ComplexitySourcePlan, "", mismatch); err == nil {
		t.Error("contradictory overall ratings must be refused")
	}
}

// TestComplexityRoundTripJSON: the persisted artifact is exactly the
// validated schema (stable, versioned field names).
func TestComplexityRoundTripJSON(t *testing.T) {
	data, err := json.Marshal(sampleAssessment(t))
	if err != nil {
		t.Fatal(err)
	}
	back, err := ParseComplexityAssessment(string(data))
	if err != nil {
		t.Fatal(err)
	}
	if back.EstimatedScope == "" || len(back.Evidence) == 0 {
		t.Error("round trip lost content")
	}
}
