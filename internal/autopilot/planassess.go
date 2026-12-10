// Planner-finalized complexity/risk assessments (issue #125): after the
// repository has been inspected, the planner's evidence-backed assessment is
// authoritative for implementation and review routing. The planner must
// reassess the preliminary triage ratings and record differences and
// rationale; deterministic safety floors from #123 still apply — the model
// can upgrade or justify a downgrade, but it can never override a floor or
// turn an unknown/invalid classification into a low rating.
package autopilot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// assessmentBlockRe finds the fenced ```assessment block in the planner
// report (same convention as the "checks" block).
var assessmentBlockRe = regexp.MustCompile("(?is)```assessment[ \t]*\r?\n(.*?)```")

// Reassessment verdicts the planner must emit after inspecting the repository.
const (
	ReassessmentUpgrade   = "upgrade"
	ReassessmentDowngrade = "downgrade"
	ReassessmentUnchanged = "unchanged"
)

// PlanAssessment extends the validated #123 contract with the plan-scoped
// evidence the router and the implement/review sessions need. Unknown fields
// are refused at parse time, so a provider or model ID can never ride along.
type PlanAssessment struct {
	ComplexityAssessment
	// RelevantModules lists the modules/files the change must touch.
	RelevantModules []string `json:"relevant_modules,omitempty"`
	// DependencyEdges describes ordering/coupling facts found in the repo.
	DependencyEdges []string `json:"dependency_edges,omitempty"`
	// ContractChanges lists public API/schema/state-tree contract changes.
	ContractChanges []string `json:"contract_changes,omitempty"`
	// MigrationNeeds describes data migration or compatibility requirements.
	MigrationNeeds string `json:"migration_needs,omitempty"`
	// TestStrategy describes how the change will be verified offline.
	TestStrategy string `json:"test_strategy,omitempty"`
	// Unknowns lists remaining unexplored code paths or unverified
	// assumptions after repository inspection.
	Unknowns []string `json:"unknowns,omitempty"`
	// TriageReassessment is the planner's verdict on the preliminary triage
	// rating: upgrade, downgrade or unchanged. It is REQUIRED.
	TriageReassessment string `json:"triage_reassessment"`
	// ReassessmentRationale explains the verdict with repo evidence; it is
	// mandatory whenever the verdict is not "unchanged".
	ReassessmentRationale string `json:"reassessment_rationale,omitempty"`
	// ComputedDelta is the deterministic comparison the Go writer stamps
	// against the triage artifact — never model-authored.
	ComputedDelta string `json:"computed_delta,omitempty"`
}

func validatePlanList(name string, list []string) error {
	if len(list) > maxEvidenceItems {
		return fmt.Errorf("%s list too long: %d > %d", name, len(list), maxEvidenceItems)
	}
	for _, item := range list {
		if strings.TrimSpace(item) == "" || len(item) > maxEvidenceItemLen {
			return fmt.Errorf("%s item must be 1..%d chars", name, maxEvidenceItemLen)
		}
		if containsSecretMaterial(item) {
			return fmt.Errorf("%s contains secret-looking material", name)
		}
	}
	return nil
}

func validatePlanText(name, text string) error {
	if len(text) > maxUncertaintyLen {
		return fmt.Errorf("%s too long: %d > %d", name, len(text), maxUncertaintyLen)
	}
	if containsSecretMaterial(text) {
		return fmt.Errorf("%s contains secret-looking material", name)
	}
	return nil
}

func validatePlanAssessment(pa PlanAssessment) error {
	if err := ValidateComplexityAssessment(pa.ComplexityAssessment); err != nil {
		return err
	}
	switch pa.TriageReassessment {
	case ReassessmentUpgrade, ReassessmentDowngrade, ReassessmentUnchanged:
	default:
		return fmt.Errorf("triage_reassessment must be %q, %q or %q (got %q)", ReassessmentUpgrade, ReassessmentDowngrade, ReassessmentUnchanged, pa.TriageReassessment)
	}
	if pa.TriageReassessment != ReassessmentUnchanged && strings.TrimSpace(pa.ReassessmentRationale) == "" {
		return errors.New("an upgrade or downgrade requires a reassessment rationale")
	}
	for name, list := range map[string][]string{
		"relevant_modules": pa.RelevantModules, "dependency_edges": pa.DependencyEdges,
		"contract_changes": pa.ContractChanges, "unknowns": pa.Unknowns,
	} {
		if err := validatePlanList(name, list); err != nil {
			return err
		}
	}
	for name, text := range map[string]string{
		"migration_needs": pa.MigrationNeeds, "test_strategy": pa.TestStrategy,
		"reassessment_rationale": pa.ReassessmentRationale, "computed_delta": pa.ComputedDelta,
	} {
		if err := validatePlanText(name, text); err != nil {
			return err
		}
	}
	return nil
}

// ParsePlanAssessment strictly validates the planner's structured output. Any
// malformed shape, bad enum, missing rationale, stale total or secret-looking
// material yields an unknown-rated assessment AND an error — callers treat
// the result as unknown, never as routine (the routing policy decides whether
// to wait or use a stronger allowed tier).
func ParsePlanAssessment(raw string) (PlanAssessment, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return PlanAssessment{ComplexityAssessment: unknownAssessment()}, errors.New("empty plan assessment")
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	var pa PlanAssessment
	if err := dec.Decode(&pa); err != nil {
		return PlanAssessment{ComplexityAssessment: unknownAssessment()}, fmt.Errorf("malformed plan assessment: %w", err)
	}
	if err := validatePlanAssessment(pa); err != nil {
		return PlanAssessment{ComplexityAssessment: unknownAssessment()}, err
	}
	return pa, nil
}

// parseAssessmentBlock extracts the fenced ```assessment block the planner
// must embed in its report (same convention as the "checks" block).
func parseAssessmentBlock(planText string) string {
	block := assessmentBlockRe.FindStringSubmatch(planText)
	if block == nil {
		return ""
	}
	return strings.TrimSpace(block[1])
}

// planDelta compares the planner's ratings with the preliminary triage
// assessment and renders the deterministic difference the record carries.
func planDelta(prev ComplexityAssessment, hasPrev bool, next PlanAssessment) string {
	if !hasPrev {
		return "no triage assessment available for this issue"
	}
	var changes []string
	if prev.Complexity != next.Complexity {
		changes = append(changes, fmt.Sprintf("complexity %s→%s", prev.Complexity, next.Complexity))
	}
	if prev.Risk != next.Risk {
		changes = append(changes, fmt.Sprintf("risk %s→%s", prev.Risk, next.Risk))
	}
	dimDiff := func(name string, old, nw int) {
		if old != nw {
			changes = append(changes, fmt.Sprintf("%s changed", name))
		}
	}
	pcd, lcd := prev.ComplexityDimensions, next.ComplexityDimensions
	dimDiff("scope_coupling", complexityRank(pcd.ScopeCoupling), complexityRank(lcd.ScopeCoupling))
	dimDiff("architectural_novelty", complexityRank(pcd.ArchitecturalNovelty), complexityRank(lcd.ArchitecturalNovelty))
	dimDiff("external_unknowns", complexityRank(pcd.ExternalUnknowns), complexityRank(lcd.ExternalUnknowns))
	dimDiff("testability", complexityRank(pcd.Testability), complexityRank(lcd.Testability))
	dimDiff("migration_compat", complexityRank(pcd.MigrationCompat), complexityRank(lcd.MigrationCompat))
	prr, lrr := prev.RiskDimensions, next.RiskDimensions
	dimDiff("auth_security", riskRank(prr.AuthSecurity), riskRank(lrr.AuthSecurity))
	dimDiff("data_loss", riskRank(prr.DataLoss), riskRank(lrr.DataLoss))
	dimDiff("public_contracts", riskRank(prr.PublicContracts), riskRank(lrr.PublicContracts))
	dimDiff("concurrency", riskRank(prr.Concurrency), riskRank(lrr.Concurrency))
	dimDiff("production_deployment", riskRank(prr.ProductionDeployment), riskRank(lrr.ProductionDeployment))
	dimDiff("financial_controls", riskRank(prr.FinancialControls), riskRank(lrr.FinancialControls))
	if len(changes) == 0 {
		return "unchanged from the preliminary triage assessment"
	}
	return strings.Join(changes, "; ")
}

// RecordPlanAssessment persists the planner's FINAL assessment as the
// issue's complexity-plan.json stream plus an immutable attempt copy. It
// stamps issue/run/base SHA and deterministically computes the delta against
// the triage assessment, so the recorded comparison is never model-authored.
func (a *App) RecordPlanAssessment(ctx context.Context, s State, pa PlanAssessment) error {
	if s.Issue.Number == 0 {
		return errors.New("cannot record a plan assessment without an issue")
	}
	pa.SchemaVersion = ComplexitySchemaVersion
	pa.IssueNumber = s.Issue.Number
	pa.RunID = s.RunID
	pa.SourcePhase = ComplexitySourcePlan
	pa.RevisionReason = strings.TrimSpace(pa.ReassessmentRationale)
	if len(pa.RevisionReason) > maxUncertaintyLen {
		return errors.New("revision reason too long")
	}
	if strings.TrimSpace(pa.BaseSHA) == "" && a.checkout != "" {
		if out, err := command(ctx, a.checkout, "git", "rev-parse", "HEAD"); err == nil {
			pa.BaseSHA = strings.TrimSpace(out)
		}
	}
	prev, hasPrev := a.LatestComplexityAssessment(s.Issue.Number, ComplexitySourceTriage)
	pa.ComputedDelta = planDelta(prev, hasPrev, pa)
	if err := validatePlanAssessment(pa); err != nil {
		return err
	}
	if pa.AssessedAt.IsZero() {
		pa.AssessedAt = time.Now().UTC()
	}
	timestamp := time.Now().UTC().Format("20060102T150405.000000000")
	name, err := complexityArtifactName(ComplexitySourcePlan)
	if err != nil {
		return err
	}
	if err := atomicJSON(a.artifact(s.Issue.Number, filepath.Join("attempts", ComplexitySourcePlan, timestamp+".complexity.json")), pa); err != nil {
		return err
	}
	return atomicJSON(a.artifact(s.Issue.Number, name), pa)
}

// LatestPlanAssessment loads the canonical final assessment. Missing or
// corrupt artifacts report ok=false — an unreadable classification is
// unknown, never an implicit low rating.
func (a *App) LatestPlanAssessment(issueNumber int) (PlanAssessment, bool) {
	name, err := complexityArtifactName(ComplexitySourcePlan)
	if err != nil {
		return PlanAssessment{ComplexityAssessment: unknownAssessment()}, false
	}
	data, err := os.ReadFile(a.artifact(issueNumber, name))
	if err != nil {
		return PlanAssessment{ComplexityAssessment: unknownAssessment()}, false
	}
	parsed, err := ParsePlanAssessment(string(data))
	if err != nil {
		return PlanAssessment{ComplexityAssessment: unknownAssessment()}, false
	}
	return parsed, true
}

// PlanAssessmentFreshness reports whether the stored final assessment is
// still bound to the current base revision. A stale plan is never reused
// blindly: consumers must treat its assumptions as unverified and let the
// planner reassess (a moved base or a missing/invalid record both count as
// stale — unknown never becomes low).
func (a *App) PlanAssessmentFreshness(ctx context.Context, issueNumber int) (bool, string) {
	pa, ok := a.LatestPlanAssessment(issueNumber)
	if !ok {
		return false, "no valid plan assessment recorded (classification unknown)"
	}
	if strings.TrimSpace(pa.BaseSHA) == "" {
		return false, "plan assessment is not bound to a base revision"
	}
	if a.checkout == "" {
		return false, "no worktree to verify the plan against the current base"
	}
	head, err := command(ctx, a.checkout, "git", "rev-parse", "HEAD")
	if err != nil {
		return false, "cannot verify the plan against the current base"
	}
	head = strings.TrimSpace(head)
	if head != pa.BaseSHA {
		return false, fmt.Sprintf("base moved since planning (%s → %s)", shortSHA(pa.BaseSHA), shortSHA(head))
	}
	return true, "plan assessment bound to the current base"
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
