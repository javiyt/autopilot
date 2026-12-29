package autopilot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Handoff is the durable contract between independent Pi sessions. A phase
// writes its report and this manifest before moving the supervisor's state.
type Handoff struct {
	IssueNumber int `json:"issue_number"`
	// RunID identifies the specific attempt (issue #19): repeated attempts on
	// the same issue number produce distinct handoff records.
	RunID       string    `json:"run_id,omitempty"`
	MergePolicy string    `json:"merge_policy"`
	FromPhase   string    `json:"from_phase"`
	ToPhase     string    `json:"to_phase"`
	Model       string    `json:"model,omitempty"`
	ReportFile  string    `json:"report_file"`
	StatusFile  string    `json:"status_file"`
	CompletedAt time.Time `json:"completed_at"`
	// Effective routing recorded at handoff time (issue #21, AC-5).
	// All omitempty: legacy receipts without these fields load unchanged.
	// Endpoint is host:port or "local" — never a full URL, never a credential.
	Provider string `json:"provider,omitempty"`
	Backend  string `json:"backend,omitempty"`
	Endpoint string `json:"endpoint,omitempty"`
	// FenceGen is the coordination lease generation this instance held for
	// the issue when the phase completed (issue #24, AC-3): post-incident
	// audit shows which generation published/merged what; a stale owner's
	// receipt carries a superseded generation. omitempty: legacy receipts
	// (standalone mode) stay byte-identical.
	FenceGen uint64 `json:"fence_gen,omitempty"`
	// Research is the explicit research status of the completed phase
	// (issue #64): "required-verified" (research-required and evidence
	// exists — green), "required-missing" (research-required and NO
	// evidence — never green; the publish gate blocks) or "degraded"
	// (optional research hit a provider failure). Empty when web research
	// is disabled or the run is neither research-required nor degraded
	// (legacy receipts stay byte-identical).
	Research string `json:"research,omitempty"`
}

func (a *App) latestHandoff(issueNumber int) (Handoff, error) {
	var h Handoff
	data, err := os.ReadFile(a.artifact(issueNumber, "handoff.json"))
	if err != nil {
		return h, err
	}
	if err := json.Unmarshal(data, &h); err != nil {
		return h, err
	}
	if h.IssueNumber != issueNumber {
		return h, fmt.Errorf("handoff issue mismatch: %d", h.IssueNumber)
	}
	return h, nil
}

func (a *App) recordHandoff(ctx context.Context, s State, from, next, report string) error {
	if s.Issue.Number == 0 {
		return fmt.Errorf("cannot hand off without an issue")
	}
	if s.MergePolicy != "auto" && s.MergePolicy != "manual" {
		return fmt.Errorf("missing immutable merge policy")
	}
	if strings.TrimSpace(report) == "" {
		return fmt.Errorf("cannot hand off an empty report")
	}
	// Recovery audit (issue #208): when this stage failed before passing,
	// record which attempt produced the passing verdict so a post-hoc audit
	// can tell "passed first try" from "passed after a memory-killed (or
	// otherwise failed) attempt", and notify the recovery so the operator is
	// never left seeing only the next stage's first event.
	if n := s.Attempts[from]; n > 0 {
		report = fmt.Sprintf("%s\n\nRecovery audit: this stage failed %d time(s) before this passing attempt; the passing verdict is attempt %d.\n", report, n, n+1)
		a.notify(fmt.Sprintf("Issue #%d: %s re-ran and passed on attempt %d after %d failed attempt(s).", s.Issue.Number, from, n+1, n))
	}
	// Each successful attempt is immutable. The short canonical copy is just a
	// latest-view convenience; handoffs point to the attempt, never to its alias.
	timestamp := time.Now().UTC().Format("20060102T150405.000000000")
	reportName := filepath.Join("attempts", from, timestamp+".md")
	if err := a.storeArtifact(s.Issue.Number, reportName, report); err != nil {
		return err
	}
	if err := a.storeArtifact(s.Issue.Number, canonicalReport(from), report); err != nil {
		return err
	}
	gitStatus, err := command(ctx, a.checkout, "git", "status", "--short")
	if err != nil {
		return err
	}
	statusName := filepath.Join("attempts", from, timestamp+".status.txt")
	if err := a.storeArtifact(s.Issue.Number, statusName, gitStatus); err != nil {
		return err
	}
	model := ""
	var routing RoleRouting
	if _, ok := a.cfg.Models[from]; ok {
		model = a.modelFor(s, from).ID
		// Record the effective routing for the receipt (issue #21, AC-5).
		routing = ResolveRole(a.cfg, s, from)
	}
	handoff := Handoff{
		IssueNumber: s.Issue.Number, RunID: s.RunID, MergePolicy: s.MergePolicy, FromPhase: from, ToPhase: next, Model: model,
		ReportFile: reportName, StatusFile: statusName, CompletedAt: time.Now().UTC(),
		Provider: routing.Provider, Backend: routing.BackendName, Endpoint: routing.EndpointHost,
	}
	// Record the fence generation held at handoff time (issue #24, AC-3):
	// zero in standalone mode (field omitted, byte-identical receipt).
	if a.leaser != nil {
		repo := s.Repo
		if repo == "" {
			repo = a.cfg.Repo
		}
		handoff.FenceGen = a.leaser.HoldGen(IssueResourceKey(repo, s.Issue.Number))
	}
	// Research status (issue #64): research-required handoffs are stamped
	// with the evidence verdict — a required handoff WITHOUT evidence is
	// never green — and an active optional-research failure episode is
	// recorded as an explicit degradation. Empty when web research is off
	// or the run is neither research-required nor degraded (the field is
	// omitted, keeping legacy receipts byte-identical).
	if a.cfg.WebResearch.Enabled {
		cur := a.snapshot()
		if status, _ := decideResearchHandoff(cur.ResearchRequired, a.runHasResearchEvidence(s.Issue.Number), cur.ResearchDegraded); status != "" {
			handoff.Research = status
		}
	}
	// Structured context artifact (issue #140, opt-in): persisted for the
	// next fresh session; failures never break the handoff.
	a.storeStructuredContext(s, from, next, report)
	// Historical handoffs help diagnose past corrections; the latest handoff
	// is read by the next session. The state transition happens only after it.
	if err := atomicJSON(a.artifact(s.Issue.Number, filepath.Join("attempts", from, timestamp+".handoff.json")), handoff); err != nil {
		return err
	}
	return atomicJSON(a.artifact(s.Issue.Number, "handoff.json"), handoff)
}

// storeStructuredContext persists the structured context artifact for this
// handoff when the opt-in (#140) is enabled. Best-effort: a persistence or
// assembly failure logs and never breaks the handoff — the legacy context
// path remains authoritative in that case.
func (a *App) storeStructuredContext(s State, from, to, report string) {
	if !a.cfg.ContextArtifacts.Enabled {
		return
	}
	in := a.BuildContextArtifactInput(s, from, to, "", currentCheckoutHeadSHA(a.checkout), a.readArtifact(s.Issue.Number, "plan.md"))
	// Bounded facts the supervisor already holds: the report's test outcome
	// lines and the artifact paths of this handoff's evidence.
	for _, line := range strings.Split(report, "\n") {
		if strings.HasPrefix(line, "- `") && strings.Contains(line, "exit ") {
			if len(in.TestResults.FailingNames) < 10 && strings.Contains(line, "FAIL") {
				in.TestResults.FailingNames = append(in.TestResults.FailingNames, line)
			}
			in.TestResults.ChecksRun++
			if !strings.Contains(line, "FAIL") {
				in.TestResults.ChecksPassed++
			} else {
				in.TestResults.ChecksFailed++
			}
		}
	}
	if err := a.StoreContextArtifact(s, assembleContextArtifact(in)); err != nil {
		log.Printf("context-artifact: store failed (%v); the legacy handoff context stays authoritative", err)
	}
}

// currentCheckoutHeadSHA resolves the checkout HEAD deterministically; ""
// when unavailable (never guessed — staleness checks skip empty anchors).
func currentCheckoutHeadSHA(dir string) string {
	if dir == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func (a *App) handoffContext(s State) string {
	h, err := a.latestHandoff(s.Issue.Number)
	if err != nil || h.ToPhase != s.Phase {
		return ""
	}
	// Only read known files inside the issue artifact directory, never a path
	// provided by a model or Telegram message.
	if !safeArtifactRelative(h.ReportFile) || !safeArtifactRelative(h.StatusFile) {
		return ""
	}
	report := a.readArtifact(s.Issue.Number, h.ReportFile)
	status := a.readArtifact(s.Issue.Number, h.StatusFile)
	if strings.TrimSpace(report) == "" {
		return ""
	}
	// Build the header line: include provider/endpoint only when the receipt
	// carries them (new receipts after #21); legacy receipts omit these fields
	// so the header is byte-identical to the pre-#21 format (AC-8).
	header := fmt.Sprintf("ARTIFACT-ONLY HANDOFF (NOT A PREVIOUS CONVERSATION)\nIssue #%d; completed phase: %s; next phase: %s; model: %s", h.IssueNumber, h.FromPhase, h.ToPhase, h.Model)
	if h.Provider != "" {
		header += "; provider: " + h.Provider
	}
	if h.Research != "" {
		header += "; research: " + h.Research
	}
	if h.Endpoint != "" {
		header += "; endpoint: " + h.Endpoint
	}
	header += "; merge policy: " + h.MergePolicy
	// Structured context artifact (issue #140, opt-in): the fresh session
	// receives the validated bounded artifact INSTEAD of concatenated
	// transcripts. Stale or missing artifacts are never silently used: an
	// explicit refresh instruction keeps the transition recoverable.
	var context string
	if a.cfg.ContextArtifacts.Enabled {
		context = a.structuredHandoffContext(s, h)
	} else {
		context = fmt.Sprintf("%s\nImmutable artifact paths:\n%s\n%s\nPrior stage evidence (%s):\n%s\nSaved git status:\n%s\n",
			header,
			a.artifact(s.Issue.Number, h.ReportFile), a.artifact(s.Issue.Number, h.StatusFile),
			h.ReportFile, truncate(report, 12000), truncate(status, 4000))
	}
	if s.Phase == "review" {
		context += "Implementation report (" + a.artifact(s.Issue.Number, "implementation.md") + "):\n" + truncate(a.readArtifact(s.Issue.Number, "implementation.md"), 8000) + "\n"
	}
	if s.Phase == "implement" && h.FromPhase != "plan" {
		context += "Original plan (plan.md):\n" + truncate(a.readArtifact(s.Issue.Number, "plan.md"), 8000) + "\n"
	}
	for _, stage := range deliveryStages {
		file := a.artifact(s.Issue.Number, canonicalReport(stage))
		if _, err := os.Stat(file); err == nil {
			context += "Earlier factual artifact: " + file + "\n"
		}
	}
	// Preliminary complexity assessment (issue #124): the triage ratings
	// travel with the run. They inform model tiers only — they never gate a
	// stage, skip or close an issue — and the planner records the FINAL
	// assessment separately (issue #125).
	if ca, ok := a.LatestComplexityAssessment(s.Issue.Number, ComplexitySourceTriage); ok {
		context += fmt.Sprintf("Preliminary complexity assessment (triage, schema v%d): complexity=%s risk=%s\n", ca.SchemaVersion, ca.Complexity, ca.Risk)
		if len(ca.Evidence) > 0 {
			context += "  evidence: " + strings.Join(ca.Evidence, "; ") + "\n"
		}
		if ca.Uncertainty != "" {
			context += "  uncertainty: " + ca.Uncertainty + "\n"
		}
		context += "  Ratings are preliminary and informational — the investigation/planning stages produce the authoritative assessment.\n"
	}
	if pa, ok := a.LatestPlanAssessment(s.Issue.Number); ok {
		context += fmt.Sprintf("Final implementation assessment (planner, schema v%d): complexity=%s risk=%s triage reassessment=%s\n", pa.SchemaVersion, pa.Complexity, pa.Risk, pa.TriageReassessment)
		if pa.ComputedDelta != "" {
			context += "  delta vs triage: " + pa.ComputedDelta + "\n"
		}
		if len(pa.RelevantModules) > 0 {
			context += "  relevant modules: " + strings.Join(pa.RelevantModules, ", ") + "\n"
		}
		if len(pa.Evidence) > 0 {
			context += "  evidence: " + strings.Join(pa.Evidence, "; ") + "\n"
		}
		if strings.TrimSpace(pa.ReassessmentRationale) != "" {
			context += "  reassessment rationale: " + pa.ReassessmentRationale + "\n"
		}
	} else if ca, ok := a.LatestComplexityAssessment(s.Issue.Number, ComplexitySourcePlan); ok {
		context += fmt.Sprintf("Final implementation assessment (planner, schema v%d): complexity=%s risk=%s\n", ca.SchemaVersion, ca.Complexity, ca.Risk)
	}
	// Web research evidence (issue #63): the completed phase's bounded
	// source records (query/URL, provider, retrieval timestamp, digest,
	// short extracts) become citable in this fresh session WITHOUT injecting
	// whole pages. A missing or corrupt evidence file simply omits the
	// section (fail-safe); the paths are supervisor-derived (traversal-safe).
	if ev := a.researchEvidenceContext(s.Issue.Number, h.FromPhase); ev != "" {
		context += ev + "\n"
	}
	// Research-required warning (issue #64): when the completed phase's
	// handoff is research-required WITHOUT evidence, the next session is
	// told explicitly that the external contract is unverified and that
	// publication stays blocked until research evidence exists.
	if h.Research == researchHandoffMissing {
		context += "WARNING: this handoff is RESEARCH-REQUIRED but carries no verified web research evidence: the external contract is unverified and publication is blocked until a research-capable session records evidence.\n"
	}
	context += "Raw GitHub issue: " + a.artifact(s.Issue.Number, "issue.json") + "\n"
	return context + "END HANDOFF\n\n"
}

// researchEvidenceContext builds the bounded handoff-prompt section for the
// newest loadable research evidence file of one stage phase ("" when the
// phase produced none, the phase name is unsafe, or the issue has no
// artifacts). The section carries citations + persisted short extracts
// only — never whole pages — and labels the content as untrusted.
func (a *App) researchEvidenceContext(issueNumber int, phase string) string {
	if issueNumber <= 0 || !safeEvidencePhaseName(phase) {
		return ""
	}
	f, name, ok := latestResearchEvidence(a.artifact(issueNumber, filepath.Join("attempts", phase)))
	if !ok {
		return ""
	}
	return researchEvidenceSummary(f, a.artifact(issueNumber, filepath.Join("attempts", phase, name)), researchEvidenceSummaryCap)
}

func safeArtifactRelative(name string) bool {
	clean := filepath.Clean(name)
	return name != "" && clean == name && !filepath.IsAbs(name) &&
		clean != ".." && !strings.HasPrefix(clean, ".."+string(filepath.Separator))
}

// If the supervisor died after persisting a handoff but before updating
// state.json, complete that transition without rerunning the prior phase.
func (a *App) reconcileHandoff(s State) (bool, error) {
	h, err := a.latestHandoff(s.Issue.Number)
	if err != nil || h.FromPhase != s.Phase || h.ToPhase == "" || h.ToPhase == s.Phase {
		return false, nil
	}
	if strings.TrimSpace(a.readArtifact(s.Issue.Number, h.ReportFile)) == "" {
		return false, nil
	}
	if h.MergePolicy != s.MergePolicy {
		return false, errors.New("handoff merge policy differs from immutable run policy")
	}
	if h.FromPhase == "report" && h.ToPhase == "done" {
		if err := a.complete(s.Issue); err != nil {
			return false, err
		}
		return true, nil
	}
	if err := a.transition(h.ToPhase); err != nil {
		return false, err
	}
	return true, nil
}
