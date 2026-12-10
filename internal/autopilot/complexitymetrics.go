// Complexity outcome metrics (issue #127): a READ-ONLY, per-issue and
// per-phase view that ties the initial (triage, #124) and final (planner,
// #125) complexity/risk assessments to what actually happened — routing
// decisions with their effective tiers and rejection reasons (#126),
// escalations (#113), attempts, tokens/cache/spend (#108/#109) and the
// delivery outcome (completed / abandoned / blocked / in progress).
//
// Hard rules:
//   - Metrics measure successful DELIVERY, not cost per token: the report
//     distinguishes initial assessment, final assessment and observed
//     execution outcome.
//   - A merged/delivered PR is never proof of correctness; the report says
//     so explicitly and keeps post-merge failure context out of scope
//     instead of overclaiming.
//   - The export carries RATINGS, model/tier names, counts and Go-authored
//     reasons only — never source code, prompts, evidence text, issue
//     bodies or credentials.
//   - Building metrics performs ZERO inference and zero writes: no
//     classification-only call is added on the standard path, and legacy
//     (fixed-model) installs see plain legacy routing lines.
package autopilot

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// IssueMetricsSchemaVersion versions the metric VIEW (not the assessment
// contract): bump only on breaking reshapes of this report.
const IssueMetricsSchemaVersion = 1

// Delivery outcomes, distinguished on purpose: blocked work is resumable,
// abandoned work was skipped by operator decision, completed work is
// recorded locally.
const (
	MetricOutcomeCompleted    = "completed"
	MetricOutcomeAbandoned    = "abandoned"
	MetricOutcomeBlocked      = "blocked"
	MetricOutcomeInProgress   = "in_progress"
	MetricOutcomeUnattributed = "unattributed" // artifacts exist but state moved on
)

// MetricAssessment is one assessment as observed by the metrics view:
// ratings and provenance only — evidence strings stay in the source
// artifacts and never enter the export.
type MetricAssessment struct {
	Complexity string    `json:"complexity"`
	Risk       string    `json:"risk"`
	Source     string    `json:"source"`
	RecordedAt time.Time `json:"recorded_at,omitempty"`
	// TriageReassessment is the planner's verdict on the triage rating
	// (final assessment only).
	TriageReassessment string `json:"triage_reassessment,omitempty"`
	// ReassessmentRationale is the planner's Go-visible rationale (final
	// assessment only; Go-authored/validated text, never issue content).
	ReassessmentRationale string `json:"reassessment_rationale,omitempty"`
	// Delta is the Go-computed complexity/risk change triage -> plan.
	Delta string `json:"delta,omitempty"`
}

// RoutingMetric is one persisted routing decision attributed to the issue.
type RoutingMetric struct {
	Role             string    `json:"role"`
	Tier             string    `json:"tier,omitempty"`
	Provider         string    `json:"provider,omitempty"`
	Model            string    `json:"model,omitempty"`
	Reason           string    `json:"reason"`
	Complexity       string    `json:"complexity,omitempty"`
	Risk             string    `json:"risk,omitempty"`
	AssessmentSource string    `json:"assessment_source,omitempty"`
	Selected         bool      `json:"selected"`
	Legacy           bool      `json:"legacy,omitempty"`
	Rejections       int       `json:"rejections,omitempty"`
	DecidedAt        time.Time `json:"decided_at"`
}

// EscalationMetric is one durable per-role escalation record (#113).
type EscalationMetric struct {
	Role           string  `json:"role"`
	Model          string  `json:"model,omitempty"`
	LastReason     string  `json:"last_reason,omitempty"`
	Attempts       int     `json:"attempts"`
	IncrementalUSD float64 `json:"incremental_usd,omitempty"`
}

// IssueUsageMetrics aggregates the issue's usage records: tokens, cache
// hits, spend and honest unknown/failed accounting.
type IssueUsageMetrics struct {
	Requests           int         `json:"requests"`
	Tokens             UsageTokens `json:"tokens"`
	EstimatedCostNanos int64       `json:"estimated_cost_nanos"`
	ReportedCostMicro  int64       `json:"reported_cost_micro"`
	UnknownUsage       int         `json:"unknown_usage"`
	FailedRequests     int         `json:"failed_requests"`
	PartialRequests    int         `json:"partial_requests"`
}

// IssueMetrics is the full read-only report for one issue.
type IssueMetrics struct {
	SchemaVersion int       `json:"schema_version"`
	IssueNumber   int       `json:"issue_number"`
	Project       string    `json:"project,omitempty"`
	GeneratedAt   time.Time `json:"generated_at"`
	// Outcome: completed | abandoned | blocked | in_progress | unattributed.
	Outcome     string             `json:"outcome"`
	Phase       string             `json:"phase,omitempty"`
	Paused      bool               `json:"paused,omitempty"`
	PRNumber    int                `json:"pr_number,omitempty"`
	Initial     *MetricAssessment  `json:"initial,omitempty"` // triage (#124)
	Final       *MetricAssessment  `json:"final,omitempty"`   // planner (#125)
	Routing     []RoutingMetric    `json:"routing"`
	Escalations []EscalationMetric `json:"escalations"`
	Attempts    map[string]int     `json:"attempts"`
	StageRuns   map[string]int     `json:"stage_runs"`
	// ReviewRounds/CIFixes/LocalFixes are the observed quality signals.
	ReviewRounds int               `json:"review_rounds"`
	CIFixes      int               `json:"ci_fixes"`
	LocalFixes   int               `json:"local_fixes"`
	Usage        IssueUsageMetrics `json:"usage"`
	// PostMerge states the correctness caveat explicitly.
	PostMerge string `json:"post_merge,omitempty"`
}

// BuildIssueMetrics assembles the read-only report for one issue from
// durable artifacts, logs and (when current) state. It performs no
// inference and no writes: the same inputs always yield the same report
// (restart-safe and race-safe by construction).
func BuildIssueMetrics(cfg Config, st State, issue int) (IssueMetrics, error) {
	m := IssueMetrics{
		SchemaVersion: IssueMetricsSchemaVersion,
		IssueNumber:   issue,
		Project:       cfg.SelectedProjectID,
		GeneratedAt:   time.Now().UTC(),
		Outcome:       MetricOutcomeUnattributed,
		Attempts:      map[string]int{},
		StageRuns:     map[string]int{},
	}
	if m.Project == "" {
		m.Project = cfg.Repo
	}

	// Outcome from the durable per-issue ledgers first, then live state.
	outcome := MetricOutcomeUnattributed
	if issueRecorded(cfg, "completed.json", issue) {
		outcome = MetricOutcomeCompleted
	} else if issueRecorded(cfg, "skipped.json", issue) {
		outcome = MetricOutcomeAbandoned
	}
	if st.Issue.Number == issue {
		m.Phase, m.Paused, m.PRNumber = st.Phase, st.Paused, st.PRNumber
		m.Attempts, m.StageRuns = st.Attempts, st.StageRuns
		m.ReviewRounds, m.CIFixes, m.LocalFixes = st.ReviewRounds, st.CIFixes, st.LocalFixes
		if outcome == MetricOutcomeUnattributed {
			if st.Phase == "blocked" || (st.Paused && strings.TrimSpace(st.LastError) != "") {
				outcome = MetricOutcomeBlocked
			} else {
				outcome = MetricOutcomeInProgress
			}
		}
		for role, rec := range st.Escalations {
			if rec == nil {
				continue
			}
			m.Escalations = append(m.Escalations, EscalationMetric{
				Role: role, Model: rec.Model, LastReason: rec.LastReason,
				Attempts: rec.Attempts, IncrementalUSD: rec.IncrementalUSD,
			})
		}
		sort.Slice(m.Escalations, func(i, j int) bool { return m.Escalations[i].Role < m.Escalations[j].Role })
	}
	m.Outcome = outcome

	// Assessments: initial (triage) and final (planner), provenance only.
	if a, ok := readMetricAssessment(cfg, issue, "complexity-triage.json"); ok {
		m.Initial = a
	}
	if raw, err := os.ReadFile(filepath.Join(cfg.StateDir, "artifacts", strconv.Itoa(issue), "complexity-plan.json")); err == nil {
		if pa, err := ParsePlanAssessment(string(raw)); err == nil {
			m.Final = &MetricAssessment{
				Complexity: string(pa.Complexity), Risk: string(pa.Risk),
				Source: ComplexitySourcePlan, RecordedAt: pa.AssessedAt,
				TriageReassessment:    string(pa.TriageReassessment),
				ReassessmentRationale: pa.ReassessmentRationale,
				Delta:                 pa.ComputedDelta,
			}
		}
	}
	if m.Initial != nil && m.Final != nil && m.Final.Delta == "" {
		// Go-computed delta when the plan record predates the delta stamp.
		m.Final.Delta = complexityDeltaLabel(m.Initial, m.Final)
	}

	// Routing decisions attributed to this issue (legacy lines without an
	// issue number are excluded from per-issue views by design).
	if data, err := os.ReadFile(routingDecisionLogPath(cfg.StateDir)); err == nil {
		sc := bufio.NewScanner(strings.NewReader(string(data)))
		sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			var d RoutingDecision
			if json.Unmarshal([]byte(line), &d) != nil || d.IssueNumber != issue {
				continue
			}
			m.Routing = append(m.Routing, RoutingMetric{
				Role: d.Role, Tier: d.Tier, Provider: d.Provider, Model: d.Model,
				Reason: d.Reason, Complexity: d.Complexity, Risk: d.Risk,
				AssessmentSource: d.AssessmentSource, Selected: d.HasSelection(),
				Legacy: d.Legacy, Rejections: len(d.Rejections), DecidedAt: d.DecidedAt,
			})
		}
	}

	// Usage records attributed to this issue (#108 accounting, honest
	// unknowns).
	if data, err := os.ReadFile(UsageLogPath(cfg)); err == nil {
		sc := bufio.NewScanner(strings.NewReader(string(data)))
		sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			var u UsageRecord
			if json.Unmarshal([]byte(line), &u) != nil || u.IssueNumber != issue {
				continue
			}
			m.Usage.Requests++
			m.Usage.Tokens.Input += u.Tokens.Input
			m.Usage.Tokens.CachedInputRead += u.Tokens.CachedInputRead
			m.Usage.Tokens.CachedInputWrite += u.Tokens.CachedInputWrite
			m.Usage.Tokens.Output += u.Tokens.Output
			m.Usage.Tokens.Reasoning += u.Tokens.Reasoning
			m.Usage.Tokens.Other += u.Tokens.Other
			m.Usage.EstimatedCostNanos += u.EstimatedCostNanos
			m.Usage.ReportedCostMicro += u.ReportedCostMicro
			if !u.UsageKnown {
				m.Usage.UnknownUsage++
			}
			if u.Failed {
				m.Usage.FailedRequests++
			}
			if u.Partial {
				m.Usage.PartialRequests++
			}
		}
	}

	if m.PRNumber > 0 {
		m.PostMerge = fmt.Sprintf("PR #%d was delivered; local completion is a record, not proof of post-merge correctness.", m.PRNumber)
	}
	return m, nil
}

// complexityDeltaLabel renders the triage -> plan rating change.
func complexityDeltaLabel(initial *MetricAssessment, final *MetricAssessment) string {
	ci, ri := complexityRank(ComplexityRating(initial.Complexity)), riskRank(RiskRating(initial.Risk))
	cf, rf := complexityRank(ComplexityRating(final.Complexity)), riskRank(RiskRating(final.Risk))
	delta := func(a, b int) string {
		switch {
		case b > a:
			return "up"
		case b < a:
			return "down"
		default:
			return "unchanged"
		}
	}
	return fmt.Sprintf("complexity %s, risk %s", delta(ci, cf), delta(ri, rf))
}

// readMetricAssessment loads one raw complexity artifact (triage stream).
func readMetricAssessment(cfg Config, issue int, name string) (*MetricAssessment, bool) {
	data, err := os.ReadFile(filepath.Join(cfg.StateDir, "artifacts", strconv.Itoa(issue), name))
	if err != nil {
		return nil, false
	}
	ca, err := ParseComplexityAssessment(string(data))
	if err != nil {
		return nil, false
	}
	return &MetricAssessment{
		Complexity: string(ca.Complexity), Risk: string(ca.Risk),
		Source: ca.SourcePhase, RecordedAt: ca.AssessedAt,
	}, true
}

// issueRecorded checks the durable per-issue ledgers (completed/skipped).
func issueRecorded(cfg Config, filename string, issue int) bool {
	data, err := os.ReadFile(filepath.Join(cfg.StateDir, filename))
	if err != nil {
		return false
	}
	var rec map[string]bool
	if json.Unmarshal(data, &rec) != nil {
		return false
	}
	return rec[strconv.Itoa(issue)]
}

// ListMetricIssues returns every issue number with durable artifacts or a
// completed/skipped record (sorted), for whole-state exports.
func ListMetricIssues(cfg Config) []int {
	seen := map[int]bool{}
	add := func(nums map[string]bool) {
		for k := range nums {
			if n, err := strconv.Atoi(k); err == nil && n > 0 {
				seen[n] = true
			}
		}
	}
	for _, f := range []string{"completed.json", "skipped.json"} {
		data, err := os.ReadFile(filepath.Join(cfg.StateDir, f))
		if err != nil {
			continue
		}
		var rec map[string]bool
		if json.Unmarshal(data, &rec) == nil {
			add(rec)
		}
	}
	if entries, err := os.ReadDir(filepath.Join(cfg.StateDir, "artifacts")); err == nil {
		for _, e := range entries {
			if n, err := strconv.Atoi(e.Name()); err == nil && n > 0 {
				seen[n] = true
			}
		}
	}
	out := make([]int, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Ints(out)
	return out
}

// FormatIssueMetrics renders the human-readable report (Telegram /metrics,
// CLI): ratings, routing, accounting and outcome — no source code, no
// prompts, no secrets.
func FormatIssueMetrics(m IssueMetrics) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Complexity metrics — issue #%d (%s)\n", m.IssueNumber, m.Outcome)
	if m.Phase != "" {
		fmt.Fprintf(&b, "Phase: %s (paused=%t, PR=%d)\n", m.Phase, m.Paused, m.PRNumber)
	}
	if m.Initial != nil {
		fmt.Fprintf(&b, "Initial (%s): %s/%s\n", m.Initial.Source, m.Initial.Complexity, m.Initial.Risk)
	} else {
		b.WriteString("Initial: none recorded\n")
	}
	if m.Final != nil {
		fmt.Fprintf(&b, "Final (%s): %s/%s", m.Final.Source, m.Final.Complexity, m.Final.Risk)
		if m.Final.Delta != "" {
			fmt.Fprintf(&b, " [delta: %s]", m.Final.Delta)
		}
		if m.Final.TriageReassessment != "" {
			fmt.Fprintf(&b, " [triage: %s]", m.Final.TriageReassessment)
		}
		b.WriteString("\n")
	} else {
		b.WriteString("Final: none recorded\n")
	}
	if len(m.Routing) > 0 {
		b.WriteString("Routing decisions:\n")
		for _, r := range m.Routing {
			tier := r.Tier
			if tier == "" {
				tier = "-"
			}
			status := "rejected"
			if r.Selected {
				status = "selected"
			}
			fmt.Fprintf(&b, "  %s: %s %s/%s tier=%s (%d rejections)\n",
				r.Role, status, r.Provider, r.Model, tier, r.Rejections)
		}
	}
	if len(m.Escalations) > 0 {
		b.WriteString("Escalations:\n")
		for _, e := range m.Escalations {
			fmt.Fprintf(&b, "  %s: model=%s attempts=%d incremental_usd=%.2f\n", e.Role, e.Model, e.Attempts, e.IncrementalUSD)
		}
	}
	fmt.Fprintf(&b, "Attempts: %d stage runs: %d review rounds: %d CI fixes: %d\n",
		sumInts(m.Attempts), sumInts(m.StageRuns), m.ReviewRounds, m.CIFixes)
	fmt.Fprintf(&b, "Usage: %d requests, in=%d cached_read=%d out=%d, est_cost=%s reported=%dmicro, unknown=%d failed=%d\n",
		m.Usage.Requests, m.Usage.Tokens.Input, m.Usage.Tokens.CachedInputRead, m.Usage.Tokens.Output,
		FormatUSD(m.Usage.EstimatedCostNanos), m.Usage.ReportedCostMicro, m.Usage.UnknownUsage, m.Usage.FailedRequests)
	if m.PostMerge != "" {
		b.WriteString(m.PostMerge + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

func sumInts(m map[string]int) int {
	n := 0
	for _, v := range m {
		n += v
	}
	return n
}
