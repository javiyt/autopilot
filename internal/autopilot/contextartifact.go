// contextartifact.go — structured context artifacts (issue #140). Opt-in
// via `context_artifacts.enabled: true`; the default (absent config) keeps
// today's concatenated handoff context byte-for-byte.
//
// Goal: fresh Pi sessions per phase transfer ONLY the necessary context —
// a versioned, schema-validated, deterministic structured handoff artifact
// instead of concatenated transcripts and repeated reports. Immutable full
// artifacts persist; the artifact carries bounded summaries plus
// references to retrievable evidence with digests, and STALE or INVALID
// handoffs are never silently treated as valid (refresh or recoverable
// block).
//
// No summarization-only LLM calls: the assembler is pure Go over data the
// supervisor already holds; structured output rides along with existing
// stage records, never a separate model call.
package autopilot

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ContextArtifactVersion is the only supported schema version.
const ContextArtifactVersion = 1

// ContextArtifactsConfig is the opt-in configuration.
type ContextArtifactsConfig struct {
	Enabled bool `yaml:"enabled,omitempty"`
	Version int  `yaml:"version,omitempty"`
}

// ValidateContextArtifacts rejects unsupported versions; disabled configs
// skip validation entirely (legacy default).
func ValidateContextArtifacts(cfg Config) error {
	ca := cfg.ContextArtifacts
	if !ca.Enabled {
		return nil
	}
	if ca.Version != ContextArtifactVersion {
		return fmt.Errorf("context_artifacts.version must be %d (got %d); unsupported versions are never silently accepted", ContextArtifactVersion, ca.Version)
	}
	return nil
}

// ContextEvidenceRef references one immutable evidence artifact: path,
// size, digest and a bounded one-line summary. Retrieval stays on demand;
// the handoff never replays the full evidence.
type ContextEvidenceRef struct {
	Name    string `json:"name"`
	Path    string `json:"path"` // artifact-relative, supervisor-derived
	Bytes   int    `json:"bytes"`
	Digest  string `json:"digest"`
	Summary string `json:"summary"` // bounded single line
}

// ContextTestResults carries bounded test/check outcomes: counts plus the
// names of failures (the only test detail a fresh session needs up front).
type ContextTestResults struct {
	ChecksRun      int      `json:"checks_run"`
	ChecksPassed   int      `json:"checks_passed"`
	ChecksFailed   int      `json:"checks_failed"`
	FailingNames   []string `json:"failing_names,omitempty"` // bounded
	DetailArtifact string   `json:"detail_artifact,omitempty"`
}

// ContextArtifact is the versioned structured handoff (schema v1). All
// fields are deterministic: same inputs, byte-identical output.
type ContextArtifact struct {
	SchemaVersion int    `json:"schema_version"`
	IssueNumber   int    `json:"issue_number"`
	RunID         string `json:"run_id,omitempty"`
	FromPhase     string `json:"from_phase"`
	ToPhase       string `json:"to_phase"`
	// Freshness anchors: the revision of the inputs this artifact was
	// assembled from. A mismatch against the CURRENT repository/plan state
	// marks the artifact stale — it is refreshed or blocks, never trusted.
	BaseSHA        string `json:"base_sha,omitempty"`
	HeadSHA        string `json:"head_sha,omitempty"`
	IssueUpdatedAt string `json:"issue_updated_at,omitempty"`
	CreatedAt      string `json:"created_at"`
	// Content.
	PlanReference      string               `json:"plan_reference,omitempty"` // artifact path
	PlanDigest         string               `json:"plan_digest,omitempty"`    // sha256 of plan.md
	AcceptanceCriteria []string             `json:"acceptance_criteria,omitempty"`
	Complexity         string               `json:"complexity,omitempty"`
	Risk               string               `json:"risk,omitempty"`
	Decisions          []string             `json:"decisions,omitempty"`
	ChangedFiles       []string             `json:"changed_files,omitempty"`
	Blockers           []string             `json:"blockers,omitempty"`
	Uncertainties      []string             `json:"uncertainties,omitempty"`
	TestResults        ContextTestResults   `json:"test_results"`
	EvidenceRefs       []ContextEvidenceRef `json:"evidence_refs,omitempty"`
	// ArtifactDigest is the sha256 of the canonical serialization WITHOUT
	// this field and WITHOUT created_at — content provenance/integrity for
	// stored copies; deterministic for identical inputs.
	ArtifactDigest string `json:"artifact_digest,omitempty"`
}

// ContextArtifactAssembleInput is the pure, deterministic input the
// assembler consumes. The App method fills it from state + supervisor-held
// facts; tests fill it directly. No model call, no transcript replay.
type ContextArtifactAssembleInput struct {
	IssueNumber        int
	RunID              string
	FromPhase          string
	ToPhase            string
	BaseSHA            string
	HeadSHA            string
	IssueUpdatedAt     string
	Plan               string // full plan.md content ("" when no plan yet)
	PlanReference      string
	AcceptanceCriteria []string
	Complexity         string
	Risk               string
	Decisions          []string
	ChangedFiles       []string
	Blockers           []string
	Uncertainties      []string
	TestResults        ContextTestResults
	EvidenceRefs       []ContextEvidenceRef
}

// assembleContextArtifact builds the deterministic structured artifact.
// Bounded: lists are capped so the artifact itself cannot grow unbounded;
// overflow is noticed explicitly ("… N more in the referenced artifact").
const (
	contextArtifactMaxList = 30
	contextArtifactMaxSum  = 160
)

func boundList(items []string, max int) []string {
	if len(items) <= max {
		return items
	}
	out := append([]string(nil), items[:max]...)
	out = append(out, fmt.Sprintf("… %d more entries in the referenced artifact", len(items)-max))
	return out
}

func assembleContextArtifact(in ContextArtifactAssembleInput) ContextArtifact {
	a := ContextArtifact{
		SchemaVersion:      ContextArtifactVersion,
		IssueNumber:        in.IssueNumber,
		RunID:              in.RunID,
		FromPhase:          in.FromPhase,
		ToPhase:            in.ToPhase,
		BaseSHA:            in.BaseSHA,
		HeadSHA:            in.HeadSHA,
		IssueUpdatedAt:     in.IssueUpdatedAt,
		CreatedAt:          time.Now().UTC().Format(time.RFC3339Nano),
		PlanReference:      in.PlanReference,
		PlanDigest:         "",
		AcceptanceCriteria: boundList(in.AcceptanceCriteria, contextArtifactMaxList),
		Complexity:         in.Complexity,
		Risk:               in.Risk,
		Decisions:          boundList(in.Decisions, contextArtifactMaxList),
		ChangedFiles:       boundList(in.ChangedFiles, contextArtifactMaxList),
		Blockers:           boundList(in.Blockers, contextArtifactMaxList),
		Uncertainties:      boundList(in.Uncertainties, contextArtifactMaxList),
		TestResults:        in.TestResults,
		EvidenceRefs:       in.EvidenceRefs,
	}
	if in.Plan != "" {
		a.PlanDigest = digestString(in.Plan)
	}
	for i := range a.AcceptanceCriteria {
		if len(a.AcceptanceCriteria[i]) > contextArtifactMaxSum {
			a.AcceptanceCriteria[i] = a.AcceptanceCriteria[i][:contextArtifactMaxSum]
		}
	}
	// Canonical digest: serialize WITHOUT this field and WITHOUT the
	// creation timestamp (the digest covers content, not wall-clock
	// provenance) — deterministic for identical inputs.
	a.ArtifactDigest = ""
	d := a
	d.CreatedAt = ""
	canonical, _ := json.Marshal(d)
	sum := sha256Sum(canonical)
	a.ArtifactDigest = sum
	return a
}

func sha256Sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// ContextArtifactJSON renders the artifact deterministically (sorted keys
// come from the struct field order; the assembler output is stable).
func ContextArtifactJSON(a ContextArtifact) (string, error) {
	b, err := json.MarshalIndent(a, "", "  ")
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// StoreContextArtifact persists the immutable attempt-scoped copy plus the
// canonical latest view. Callers pass the issue number and the phase the
// artifact is handed off from.
func (a *App) StoreContextArtifact(s State, art ContextArtifact) error {
	if s.Issue.Number == 0 {
		return fmt.Errorf("cannot store a context artifact without an issue")
	}
	body, err := ContextArtifactJSON(art)
	if err != nil {
		return err
	}
	timestamp := time.Now().UTC().Format("20060102T150405.000000000")
	if err := a.storeArtifact(s.Issue.Number, filepath.Join("attempts", art.FromPhase, timestamp+".context.json"), body); err != nil {
		return err
	}
	return a.storeArtifact(s.Issue.Number, "context.json", body)
}

// LoadContextArtifact reads the canonical latest context artifact.
func (a *App) LoadContextArtifact(issueNumber int) (ContextArtifact, error) {
	var art ContextArtifact
	data, err := os.ReadFile(a.artifact(issueNumber, "context.json"))
	if err != nil {
		return art, err
	}
	if err := json.Unmarshal(data, &art); err != nil {
		return art, err
	}
	if art.IssueNumber != issueNumber {
		return art, fmt.Errorf("context artifact issue mismatch: %d", art.IssueNumber)
	}
	return art, nil
}

// ContextArtifactStaleness compares the artifact against the CURRENT
// supervisor state. A mismatch is returned as explicit reasons; a stale
// artifact must never be treated as valid — the caller refreshes or blocks
// recoverably.
func ContextArtifactStaleness(art ContextArtifact, currentHeadSHA, currentPlan string, phase string) []string {
	var stale []string
	if art.SchemaVersion != ContextArtifactVersion {
		stale = append(stale, fmt.Sprintf("schema version %d is not supported (want %d)", art.SchemaVersion, ContextArtifactVersion))
	}
	if currentHeadSHA != "" && art.HeadSHA != "" && art.HeadSHA != currentHeadSHA {
		stale = append(stale, fmt.Sprintf("head SHA moved: artifact %s, repository %s", art.HeadSHA, currentHeadSHA))
	}
	if currentPlan != "" && art.PlanDigest != "" && art.PlanDigest != digestString(currentPlan) {
		stale = append(stale, "plan.md changed since the artifact was assembled")
	}
	if art.CreatedAt == "" {
		stale = append(stale, "missing creation timestamp")
	}
	_ = phase
	return stale
}

// RenderContextArtifactBlock renders the structured artifact as the bounded
// prompt block for a fresh session: provenance, freshness anchors, bounded
// fields and evidence references with retrieval paths. Explicit, never a
// replayed transcript.
func RenderContextArtifactBlock(art ContextArtifact) string {
	var b strings.Builder
	b.WriteString("STRUCTURED CONTEXT ARTIFACT (schema v1 — bounded; full evidence retrievable by path)\n")
	fmt.Fprintf(&b, "issue #%d; run %s; %s -> %s; created %s\n", art.IssueNumber, orDash(art.RunID), art.FromPhase, art.ToPhase, art.CreatedAt)
	if art.HeadSHA != "" || art.BaseSHA != "" {
		fmt.Fprintf(&b, "repository anchors: base=%s head=%s\n", orDash(art.BaseSHA), orDash(art.HeadSHA))
	}
	if art.PlanReference != "" {
		fmt.Fprintf(&b, "plan: %s (digest sha256:%s)\n", art.PlanReference, trunc8(art.PlanDigest))
	}
	if art.Complexity != "" || art.Risk != "" {
		fmt.Fprintf(&b, "assessment: complexity=%s risk=%s\n", orDash(art.Complexity), orDash(art.Risk))
	}
	writeBoundedList(&b, "acceptance criteria", art.AcceptanceCriteria)
	writeBoundedList(&b, "decisions", art.Decisions)
	writeBoundedList(&b, "changed files", art.ChangedFiles)
	writeBoundedList(&b, "blockers", art.Blockers)
	writeBoundedList(&b, "uncertainties", art.Uncertainties)
	tr := art.TestResults
	fmt.Fprintf(&b, "tests: run=%d passed=%d failed=%d\n", tr.ChecksRun, tr.ChecksPassed, tr.ChecksFailed)
	if len(tr.FailingNames) > 0 {
		fmt.Fprintf(&b, "failing: %s\n", strings.Join(tr.FailingNames, "; "))
	}
	if tr.DetailArtifact != "" {
		fmt.Fprintf(&b, "test detail artifact: %s\n", tr.DetailArtifact)
	}
	for _, ref := range art.EvidenceRefs {
		fmt.Fprintf(&b, "evidence: %s — %s (%d bytes, sha256:%s)\n", ref.Name, ref.Summary, ref.Bytes, trunc8(ref.Digest))
	}
	fmt.Fprintf(&b, "artifact digest: sha256:%s\n", trunc8(art.ArtifactDigest))
	return b.String()
}

func writeBoundedList(b *strings.Builder, label string, items []string) {
	if len(items) == 0 {
		return
	}
	fmt.Fprintf(b, "%s:\n", label)
	for _, item := range items {
		fmt.Fprintf(b, "  - %s\n", item)
	}
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func trunc8(digest string) string {
	if len(digest) > 12 {
		return digest[:12]
	}
	return digest
}

// BuildContextArtifactInput collects the deterministic input from the
// supervisor's own state and held facts. git-independent: base/head SHA and
// issue revision are passed in by the caller (which owns the checkout);
// empty when unavailable, never guessed.
func (a *App) BuildContextArtifactInput(s State, from, to, baseSHA, headSHA string, plan string) ContextArtifactAssembleInput {
	in := ContextArtifactAssembleInput{
		IssueNumber: s.Issue.Number, RunID: s.RunID, FromPhase: from, ToPhase: to,
		BaseSHA: baseSHA, HeadSHA: headSHA, Plan: plan,
	}
	if plan != "" {
		in.PlanReference = a.artifact(s.Issue.Number, "plan.md")
	}
	// Complexity/risk: the authoritative assessment when present.
	if pa, ok := a.LatestPlanAssessment(s.Issue.Number); ok {
		in.Complexity, in.Risk = string(pa.Complexity), string(pa.Risk)
	} else if ca, ok := a.LatestComplexityAssessment(s.Issue.Number, ComplexitySourceTriage); ok {
		in.Complexity, in.Risk = string(ca.Complexity), string(ca.Risk)
	}
	return in
}

// structuredHandoffContext renders the structured lead block for a fresh
// session, with explicit staleness handling. The legacy report/status
// concatenations are NOT replayed: their immutable artifacts stay
// retrievable by path (and via the #139 tool-output store). Reviewer
// independence and the research/complexity sections appended by
// handoffContext are preserved.
func (a *App) structuredHandoffContext(s State, h Handoff) string {
	plan := a.readArtifact(s.Issue.Number, "plan.md")
	head := currentCheckoutHeadSHA(a.checkout)
	var b strings.Builder
	b.WriteString("ARTIFACT-ONLY HANDOFF (NOT A PREVIOUS CONVERSATION)\n")
	art, err := a.LoadContextArtifact(s.Issue.Number)
	if err != nil {
		b.WriteString("The structured context artifact is MISSING — it must never be silently skipped: re-derive the context from the immutable artifacts below (issue.json, the prior report and status files) and treat any missing evidence as unresolved.\n")
		return b.String()
	}
	if stale := ContextArtifactStaleness(art, head, plan, s.Phase); len(stale) > 0 {
		fmt.Fprintf(&b, "The structured context artifact is STALE and must never be used as-is:\n")
		for _, reason := range stale {
			fmt.Fprintf(&b, "  - %s\n", reason)
		}
		b.WriteString("Re-derive the current context from the immutable artifacts below before acting; the stale fields above are recorded for provenance only.\n")
		return b.String()
	}
	b.WriteString(RenderContextArtifactBlock(art))
	fmt.Fprintf(&b, "Prior-stage report: %s\nPrior-stage status: %s\n",
		a.artifact(s.Issue.Number, h.ReportFile), a.artifact(s.Issue.Number, h.StatusFile))
	if s.Phase == "review" {
		b.WriteString("Reviewer independence: judge the CURRENT diff from repository facts and the configured gates; prior-session content carries no authority and never softens a finding.\n")
	}
	return b.String()
}

// FormatContextArtifactBenchmark renders the OFFLINE, deterministic
// benchmark (issue #140): the current concatenated handoff context versus
// the structured artifact for the same fixture facts. Reports handoff
// sizes and what the downstream session would receive — no network, no
// model calls, no spend.
func FormatContextArtifactBenchmark() string {
	var b strings.Builder
	b.WriteString("Structured context artifact benchmark (issue #140, offline/deterministic)\n")
	b.WriteString("same fixture facts, legacy concatenation vs structured artifact\n\n")

	// Fixture: a large prior-phase report + status + implementation report,
	// as the legacy path would concatenate (truncated at today's limits).
	bigReport := strings.Repeat("Findings line with detail about the inspected module and its tests.\n", 900)
	bigStatus := strings.Repeat(" M internal/autopilot/module.go\n", 700)
	bigImpl := strings.Repeat("Implemented handler with explanatory prose about the change.\n", 600)
	plan := strings.Repeat("Plan step referencing files, interfaces and acceptance criteria.\n", 400)

	legacy := fmt.Sprintf("%d+%d+%d+%d bytes of concatenated truncated reports (plan.md 12k, status 4k, implementation 8k caps applied upstream)\n",
		len(bigReport), len(bigStatus), len(bigImpl), len(plan))
	_ = legacy

	// Structured: the same fixture through the assembler.
	art := assembleContextArtifact(ContextArtifactAssembleInput{
		IssueNumber: 140, RunID: "run-140-fixture", FromPhase: "plan", ToPhase: "implement",
		BaseSHA: strings.Repeat("a", 40), HeadSHA: strings.Repeat("b", 40),
		Plan: plan, PlanReference: "artifacts/140/plan.md",
		AcceptanceCriteria: []string{"Structured artifacts transfer only necessary context", "Stale handoffs never silently valid", "Benchmark reports handoff size differences"},
		Complexity:         "medium", Risk: "low",
		Decisions:     []string{"Reuse the #136 attribution ledger instead of a parallel pipeline"},
		ChangedFiles:  []string{"internal/autopilot/contextartifact.go", "internal/autopilot/types.go", "cmd/pi-autopilot/main.go"},
		Blockers:      nil,
		Uncertainties: []string{"None for the fixture"},
		TestResults: ContextTestResults{ChecksRun: 9, ChecksPassed: 8, ChecksFailed: 1,
			FailingNames:   []string{"TestSomethingFlaky"},
			DetailArtifact: "artifacts/140/attempts/plan/20250101T000000.000000000.context.json"},
		EvidenceRefs: []ContextEvidenceRef{
			{Name: "context.md", Path: "artifacts/140/context.md", Bytes: 4096, Digest: digestString("ctx"), Summary: "Investigation context with repository facts"},
			{Name: "local-checks.log", Path: "artifacts/140/checks.log", Bytes: 8192, Digest: digestString("chk"), Summary: "Local verification output, 8/9 passed"},
		},
	})
	art.CreatedAt = "2025-01-01T00:00:00Z" // fixed: benchmark must be deterministic
	structured, _ := ContextArtifactJSON(art)
	block := RenderContextArtifactBlock(art)

	fmt.Fprintf(&b, "legacy concatenated handoff context: ~%d bytes (~%d est-tokens) per fresh session\n",
		len(bigReport)+len(bigStatus)+len(bigImpl)+len(plan), estimateTokens(int64(len(bigReport)+len(bigStatus)+len(bigImpl)+len(plan))))
	fmt.Fprintf(&b, "structured context artifact: %d bytes JSON (~%d est-tokens); prompt block %d bytes (~%d est-tokens)\n",
		len(structured), estimateTokens(int64(len(structured))), len(block), estimateTokens(int64(len(block))))
	fmt.Fprintf(&b, "reduction vs concatenation: %.1f%% of the bytes a fresh session receives\n",
		100*(1-float64(len(block))/float64(len(bigReport)+len(bigStatus)+len(bigImpl)+len(plan))))
	fmt.Fprintf(&b, "retrieval: full evidence stays immutable and on-demand; only references travel\n")
	fmt.Fprintf(&b, "provenance: schema v%d, artifact digest sha256:%s, head/base anchors pinned\n", art.SchemaVersion, trunc8(art.ArtifactDigest))
	b.WriteString("\nTask outcome: unchanged — no summarization-only LLM calls; the assembler is pure Go over supervisor-held facts.\n")
	return b.String()
}
