package autopilot

// Structured task complexity and risk assessment contracts (issue #123).
//
// The assessment schema represents task complexity INDEPENDENTLY from
// urgency, repository priority, risk and estimated inference cost, and never
// names a provider: no provider/backend IDs appear anywhere in the schema, so
// an LLM response cannot select infrastructure by accident.
//
// Design rules (issue #123):
//   - Bounded enums only: every rating is low | medium | high | unknown.
//     "unknown" is the honest default — malformed, missing or inconsistent
//     model output parses to unknown, NEVER to low.
//   - Confidence is NOT a calibrated probability: the schema carries a bounded
//     free-text "uncertainty" note instead of a numeric confidence.
//   - Deterministic classification floors: missing evidence forces unknown;
//     a single high risk dimension forces high risk. A small edit can be
//     high risk (e.g. a one-line auth change) — dimensions, not diff size,
//     decide risk.
//   - Estimates stay separate from actual spend: nothing in this file reads
//     or writes the usage ledger; cost tracking remains a separate concern.
//   - Triage and planner assessments are DISTINCT immutable artifacts: each
//     phase writes its own canonical file plus an attempt-scoped copy; old
//     artifacts and fixed-model configuration remain untouched (the contract
//     is purely additive and adaptive routing itself stays opt-in, issue #126).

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

// ComplexitySchemaVersion is the versioned schema stamp recorded in every
// assessment artifact. Bump only with a deliberate, documented schema change.
const ComplexitySchemaVersion = 1

// ComplexityRating and RiskRating are bounded enums shared by both scales.
type ComplexityRating string
type RiskRating string

const (
	ComplexityLow     ComplexityRating = "low"
	ComplexityMedium  ComplexityRating = "medium"
	ComplexityHigh    ComplexityRating = "high"
	ComplexityUnknown ComplexityRating = "unknown"

	RiskLow     RiskRating = "low"
	RiskMedium  RiskRating = "medium"
	RiskHigh    RiskRating = "high"
	RiskUnknown RiskRating = "unknown"
)

func validComplexityRating(r ComplexityRating) bool {
	switch r {
	case ComplexityLow, ComplexityMedium, ComplexityHigh, ComplexityUnknown:
		return true
	}
	return false
}

func validRiskRating(r RiskRating) bool {
	switch r {
	case RiskLow, RiskMedium, RiskHigh, RiskUnknown:
		return true
	}
	return false
}

// complexityRank orders the enum for the deterministic max() fold; unknown
// ranks below low so an unknown dimension never silently dominates, and the
// evidence floor handles missing-evidence cases explicitly.
func complexityRank(r ComplexityRating) int {
	switch r {
	case ComplexityLow:
		return 1
	case ComplexityMedium:
		return 2
	case ComplexityHigh:
		return 3
	default:
		return 0
	}
}

func riskRank(r RiskRating) int {
	switch r {
	case RiskLow:
		return 1
	case RiskMedium:
		return 2
	case RiskHigh:
		return 3
	default:
		return 0
	}
}

// ComplexityDimensions are the anchored complexity dimensions (issue #123):
// scope and cross-module coupling, architectural novelty, external
// dependencies/unknowns, testability, and migration or compatibility needs.
type ComplexityDimensions struct {
	// ScopeCoupling: blast radius and how many modules/components must change
	// in lockstep.
	ScopeCoupling ComplexityRating `json:"scope_coupling"`
	// ArchitecturalNovelty: whether the change follows an established pattern
	// or introduces new structure.
	ArchitecturalNovelty ComplexityRating `json:"architectural_novelty"`
	// ExternalUnknowns: dependence on external services, unverified
	// assumptions or unexplored code paths.
	ExternalUnknowns ComplexityRating `json:"external_unknowns"`
	// Testability: how easily the change can be exercised by existing offline
	// tests and gates.
	Testability ComplexityRating `json:"testability"`
	// MigrationCompat: data migration, state-tree layout or public API
	// compatibility requirements.
	MigrationCompat ComplexityRating `json:"migration_compat"`
}

// RiskDimensions cover the risk scale's anchored dimensions (issue #123):
// auth/security, data loss, public contracts, concurrency,
// production/deployment and financial controls.
type RiskDimensions struct {
	AuthSecurity         RiskRating `json:"auth_security"`
	DataLoss             RiskRating `json:"data_loss"`
	PublicContracts      RiskRating `json:"public_contracts"`
	Concurrency          RiskRating `json:"concurrency"`
	ProductionDeployment RiskRating `json:"production_deployment"`
	FinancialControls    RiskRating `json:"financial_controls"`
}

// ComplexityAssessment is the versioned, validated assessment record. The
// overall Complexity and Risk fields MUST equal the deterministic max of
// their dimensions (after floors); a mismatch is malformed output and parses
// to unknown. Evidence is bounded and scanned for secret-looking material —
// assessments never carry secrets.
type ComplexityAssessment struct {
	SchemaVersion        int                  `json:"schema_version"`
	Complexity           ComplexityRating     `json:"complexity"`
	Risk                 RiskRating           `json:"risk"`
	ComplexityDimensions ComplexityDimensions `json:"complexity_dimensions"`
	RiskDimensions       RiskDimensions       `json:"risk_dimensions"`
	// Evidence cites the issue/attempt facts the ratings rest on (bounded,
	// secret-scanned). Empty evidence triggers the unknown floor.
	Evidence []string `json:"evidence,omitempty"`
	// Uncertainty is bounded free text — never treated as a calibrated
	// probability.
	Uncertainty string `json:"uncertainty,omitempty"`
	// RequiredCapabilities lists capabilities the work needs (e.g. "web
	// research", "local verification") — capability NAMES, never provider or
	// model IDs.
	RequiredCapabilities []string `json:"required_capabilities,omitempty"`
	// EstimatedScope is a bounded free-text estimate of the change surface.
	// Estimates stay separate from actual spend: nothing here reads the usage
	// ledger.
	EstimatedScope string `json:"estimated_scope,omitempty"`
	// Artifact metadata — filled by the persistence writer, validated on read.
	IssueNumber    int       `json:"issue_number,omitempty"`
	RunID          string    `json:"run_id,omitempty"`
	BaseSHA        string    `json:"base_sha,omitempty"`
	SourcePhase    string    `json:"source_phase,omitempty"`
	RevisionReason string    `json:"revision_reason,omitempty"`
	AssessedAt     time.Time `json:"assessed_at,omitempty"`
}

// Assessment source phases: triage (preliminary) and planner (finalized) are
// distinct, immutable artifact streams (issue #123, persisted by #124/#125).
const (
	ComplexitySourceTriage = "triage"
	ComplexitySourcePlan   = "plan"
)

const (
	maxEvidenceItems     = 32
	maxEvidenceItemLen   = 500
	maxUncertaintyLen    = 2000
	maxCapabilities      = 32
	maxCapabilityLen     = 100
	maxEstimatedScopeLen = 2000
)

// secretPattern catches credential-looking material in free-text assessment
// fields. Best-effort guard, not a substitute for secret management: the
// contract simply refuses to persist anything resembling a secret.
var secretPattern = regexp.MustCompile(`(?i)(sk-[A-Za-z0-9_-]{8,}|ghp_[A-Za-z0-9]{8,}|github_pat_[A-Za-z0-9]{8,}|xox[bp]-[A-Za-z0-9-]{8,}|-----BEGIN [A-Z ]*PRIVATE KEY-----|://[^/\s:@]+:[^/\s:@]+@|(api[_-]?key|access[_-]?token|auth[_-]?token|secret[_-]?key|secret|password|token)\s*[:=]\s*\S+)`)

func containsSecretMaterial(s string) bool {
	return secretPattern.MatchString(s)
}

// unknownAssessment is the honest fallback: malformed or missing output is
// unknown, never low (issue #123 AC).
func unknownAssessment() ComplexityAssessment {
	return ComplexityAssessment{
		SchemaVersion: ComplexitySchemaVersion,
		Complexity:    ComplexityUnknown,
		Risk:          RiskUnknown,
	}
}

// ParseComplexityAssessment strictly validates structured model output. Any
// malformed shape, bad enum, schema-version mismatch, overall/dimension
// inconsistency, over-long text or secret-looking material yields an
// unknown-rated assessment AND an error — callers must treat the result as
// unknown, never as low complexity or low risk.
func ParseComplexityAssessment(raw string) (ComplexityAssessment, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return unknownAssessment(), errors.New("empty complexity assessment")
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	var a ComplexityAssessment
	if err := dec.Decode(&a); err != nil {
		return unknownAssessment(), fmt.Errorf("malformed complexity assessment: %w", err)
	}
	if err := ValidateComplexityAssessment(a); err != nil {
		return unknownAssessment(), err
	}
	return a, nil
}

// ValidateComplexityAssessment enforces the full contract on a decoded
// record (used by both the parser and the persistence writer).
func ValidateComplexityAssessment(a ComplexityAssessment) error {
	if a.SchemaVersion != ComplexitySchemaVersion {
		return fmt.Errorf("unsupported complexity schema version %d (want %d)", a.SchemaVersion, ComplexitySchemaVersion)
	}
	cd, rd := a.ComplexityDimensions, a.RiskDimensions
	for name, r := range map[string]ComplexityRating{
		"scope_coupling": cd.ScopeCoupling, "architectural_novelty": cd.ArchitecturalNovelty,
		"external_unknowns": cd.ExternalUnknowns, "testability": cd.Testability,
		"migration_compat": cd.MigrationCompat,
	} {
		if !validComplexityRating(r) {
			return fmt.Errorf("invalid complexity dimension %q: %q", name, r)
		}
	}
	for name, r := range map[string]RiskRating{
		"auth_security": rd.AuthSecurity, "data_loss": rd.DataLoss,
		"public_contracts": rd.PublicContracts, "concurrency": rd.Concurrency,
		"production_deployment": rd.ProductionDeployment, "financial_controls": rd.FinancialControls,
	} {
		if !validRiskRating(r) {
			return fmt.Errorf("invalid risk dimension %q: %q", name, r)
		}
	}
	if len(a.Evidence) > maxEvidenceItems {
		return fmt.Errorf("evidence list too long: %d > %d", len(a.Evidence), maxEvidenceItems)
	}
	for _, e := range a.Evidence {
		if strings.TrimSpace(e) == "" || len(e) > maxEvidenceItemLen {
			return fmt.Errorf("evidence item must be 1..%d chars", maxEvidenceItemLen)
		}
		if containsSecretMaterial(e) {
			return errors.New("evidence contains secret-looking material; assessments never carry secrets")
		}
	}
	if len(a.RequiredCapabilities) > maxCapabilities {
		return fmt.Errorf("required capabilities too long: %d > %d", len(a.RequiredCapabilities), maxCapabilities)
	}
	for _, c := range a.RequiredCapabilities {
		if strings.TrimSpace(c) == "" || len(c) > maxCapabilityLen {
			return fmt.Errorf("capability must be 1..%d chars", maxCapabilityLen)
		}
		if containsSecretMaterial(c) {
			return errors.New("required capabilities contain secret-looking material")
		}
	}
	if len(a.Uncertainty) > maxUncertaintyLen {
		return fmt.Errorf("uncertainty note too long: %d > %d", len(a.Uncertainty), maxUncertaintyLen)
	}
	if containsSecretMaterial(a.Uncertainty) {
		return errors.New("uncertainty note contains secret-looking material")
	}
	if len(a.EstimatedScope) > maxEstimatedScopeLen {
		return fmt.Errorf("estimated scope too long: %d > %d", len(a.EstimatedScope), maxEstimatedScopeLen)
	}
	if containsSecretMaterial(a.EstimatedScope) {
		return errors.New("estimated scope contains secret-looking material")
	}
	// Deterministic consistency: the overall ratings equal the max of the
	// dimensions AFTER the evidence floor. Stale or invented totals are
	// rejected instead of trusted.
	wantC, wantR := assessmentFloor(a)
	if a.Complexity != wantC || a.Risk != wantR {
		return fmt.Errorf("overall ratings %s/%s contradict the dimensions (floored: %s/%s)", a.Complexity, a.Risk, wantC, wantR)
	}
	return nil
}

// assessmentFloor computes the deterministic overall ratings: missing
// evidence forces unknown/unknown (malformed output becomes unknown, not
// low), ANY unknown dimension propagates to an unknown overall (an
// unanchored dimension cannot be silently averaged away), otherwise each
// overall rating is the max of its dimensions — a single high dimension
// (e.g. auth security on a one-line change) forces high risk regardless of
// how small the edit is.
func assessmentFloor(a ComplexityAssessment) (ComplexityRating, RiskRating) {
	if len(a.Evidence) == 0 {
		return ComplexityUnknown, RiskUnknown
	}
	c := ComplexityLow
	for _, d := range []ComplexityRating{
		a.ComplexityDimensions.ScopeCoupling, a.ComplexityDimensions.ArchitecturalNovelty,
		a.ComplexityDimensions.ExternalUnknowns, a.ComplexityDimensions.Testability,
		a.ComplexityDimensions.MigrationCompat,
	} {
		if d == ComplexityUnknown {
			return ComplexityUnknown, riskFloor(a)
		}
		if complexityRank(d) > complexityRank(c) {
			c = d
		}
	}
	return c, riskFloor(a)
}

func riskFloor(a ComplexityAssessment) RiskRating {
	r := RiskLow
	for _, d := range []RiskRating{
		a.RiskDimensions.AuthSecurity, a.RiskDimensions.DataLoss,
		a.RiskDimensions.PublicContracts, a.RiskDimensions.Concurrency,
		a.RiskDimensions.ProductionDeployment, a.RiskDimensions.FinancialControls,
	} {
		if d == RiskUnknown {
			return RiskUnknown
		}
		if riskRank(d) > riskRank(r) {
			r = d
		}
	}
	return r
}

// complexityArtifactName maps an assessment source phase to its canonical
// artifact file: triage and planner assessments are distinct streams.
func complexityArtifactName(phase string) (string, error) {
	switch phase {
	case ComplexitySourceTriage:
		return "complexity-triage.json", nil
	case ComplexitySourcePlan:
		return "complexity-plan.json", nil
	default:
		return "", fmt.Errorf("unsupported complexity assessment phase %q (want %q or %q)", phase, ComplexitySourceTriage, ComplexitySourcePlan)
	}
}

// RecordComplexityAssessment persists one assessment as an immutable,
// attempt-scoped artifact plus the phase's canonical latest copy. The writer
// stamps issue/run/base SHA, schema version, source phase and revision
// reason; it never overwrites an earlier attempt's copy and never touches
// state, routing or spend tracking. BaseSHA is resolved best-effort from the
// issue worktree (empty when no worktree exists yet, e.g. triage).
func (a *App) RecordComplexityAssessment(ctx context.Context, s State, phase, revisionReason string, assessment ComplexityAssessment) error {
	name, err := complexityArtifactName(phase)
	if err != nil {
		return err
	}
	if s.Issue.Number == 0 {
		return errors.New("cannot record a complexity assessment without an issue")
	}
	assessment.SchemaVersion = ComplexitySchemaVersion
	assessment.IssueNumber = s.Issue.Number
	assessment.RunID = s.RunID
	assessment.SourcePhase = phase
	assessment.RevisionReason = strings.TrimSpace(revisionReason)
	if len(assessment.RevisionReason) > maxUncertaintyLen {
		return errors.New("revision reason too long")
	}
	if strings.TrimSpace(assessment.BaseSHA) == "" && a.checkout != "" {
		if out, err := command(ctx, a.checkout, "git", "rev-parse", "HEAD"); err == nil {
			assessment.BaseSHA = strings.TrimSpace(out)
		}
	}
	if err := ValidateComplexityAssessment(assessment); err != nil {
		return err
	}
	if assessment.AssessedAt.IsZero() {
		assessment.AssessedAt = time.Now().UTC()
	}
	// Immutable attempt copy first, then the canonical latest view — the same
	// order the handoff writer uses.
	timestamp := time.Now().UTC().Format("20060102T150405.000000000")
	attemptName := filepath.Join("attempts", phase, timestamp+".complexity.json")
	if err := atomicJSON(a.artifact(s.Issue.Number, attemptName), assessment); err != nil {
		return err
	}
	return atomicJSON(a.artifact(s.Issue.Number, name), assessment)
}

// LatestComplexityAssessment loads the canonical assessment for one phase.
// A missing or corrupt artifact reports ok=false — an unreadable assessment
// is unknown, never an implicit low rating.
func (a *App) LatestComplexityAssessment(issueNumber int, phase string) (ComplexityAssessment, bool) {
	name, err := complexityArtifactName(phase)
	if err != nil {
		return unknownAssessment(), false
	}
	data, err := os.ReadFile(a.artifact(issueNumber, name))
	if err != nil {
		return unknownAssessment(), false
	}
	parsed, err := ParseComplexityAssessment(string(data))
	if err != nil {
		return unknownAssessment(), false
	}
	return parsed, true
}
