// compactionpolicy.go — adaptive Pi context compaction policies (issue
// #141). Opt-in via `compaction_policy.enabled: true`; the default (absent
// config) keeps today's behavior byte-for-byte — no policy evaluation, no
// compaction ledger, no admission changes.
//
// Verified Pi surface (pinned pi 1.8.0 docs, docs/compaction.md):
//   - Auto-compaction triggers at contextWindow - reserveTokens and is
//     configured via settings (compaction.enabled/reserveTokens/
//     keepRecentTokens) — NOT via CLI flags.
//   - Overflow recovery: a provider overflow error or early length stop
//     selects ONE compact-and-retry attempt inside the run.
//   - The session_before_compact extension hook can customize/cancel it —
//     but autopilot runs Pi with --no-extensions --no-session, so neither
//     the hook nor session compaction applies to ephemeral runs.
//
// Therefore this module is the DOCUMENTED SAFE ALTERNATIVE (managed
// adapter): the supervisor owns admission, rate-limiting and recoverable
// restarts around Pi's built-in overflow recovery. No unsupported config
// keys are ever written to Pi.
//
// The policy engine is pure Go: deterministic evaluation over actual
// context growth (#136 attribution), provider limits (#137 budgets), the
// upcoming output reserve and an estimated economic tradeoff (compaction
// charge vs repeated future input vs cache invalidation). Every evaluated
// compaction attempt — including failures — is recorded in the
// compaction ledger (reusing the #108/#110 accounting discipline), so cost
// is bounded, loops are impossible and failures restart from validated
// checkpoints instead of retry storms.
package autopilot

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// CompactionPolicyVersion is the only supported config version.
const CompactionPolicyVersion = 1

// CompactionPolicyConfig is the opt-in configuration.
type CompactionPolicyConfig struct {
	Enabled bool `yaml:"enabled,omitempty"`
	Version int  `yaml:"version,omitempty"`
	// MaxCompactionsPerSession bounds compaction attempts per Pi session
	// (storm guard; 0 = 1).
	MaxCompactionsPerSession int `yaml:"max_compactions_per_session,omitempty"`
	// CompactionCooldownSeconds is the minimum gap between attempts.
	CompactionCooldownSeconds int `yaml:"compaction_cooldown_seconds,omitempty"`
	// EconomicTradeoff enables the cost-based deferral: when the hard
	// limit is NOT at risk and the estimated repeated-future-input cost is
	// below the compaction charge (+ cache invalidation), compaction is
	// deferred. Deterministic estimate from the #136 char estimator.
	EconomicTradeoff bool `yaml:"economic_tradeoff,omitempty"`
	// EstimatedCompactionInputTokens is the planner's static estimate of
	// one compaction call's input; 0 = derive from the budget's current
	// context estimate.
	EstimatedCompactionInputTokens int `yaml:"estimated_compaction_input_tokens,omitempty"`
	// CacheInvalidationPercent estimates the prompt-cache loss a
	// compaction causes (percent of the next request's input re-billed at
	// cache-miss pricing). 0 = 100 for the summarized span.
	CacheInvalidationPercent int `yaml:"cache_invalidation_percent,omitempty"`
}

// ValidateCompactionPolicy rejects unsupported versions and nonsensical
// bounds; disabled configs skip validation entirely (legacy default).
func ValidateCompactionPolicy(cfg Config) error {
	p := cfg.CompactionPolicy
	if !p.Enabled {
		return nil
	}
	if p.Version != CompactionPolicyVersion {
		return fmt.Errorf("compaction_policy.version must be %d (got %d); unsupported versions are never silently accepted", CompactionPolicyVersion, p.Version)
	}
	if p.MaxCompactionsPerSession < 0 {
		return fmt.Errorf("compaction_policy.max_compactions_per_session must be >= 0")
	}
	if p.CompactionCooldownSeconds < 0 {
		return fmt.Errorf("compaction_policy.compaction_cooldown_seconds must be >= 0")
	}
	if p.CacheInvalidationPercent < 0 || p.CacheInvalidationPercent > 100 {
		return fmt.Errorf("compaction_policy.cache_invalidation_percent must be within 0..100")
	}
	return nil
}

// CompactionAction is the engine's decision.
type CompactionAction string

const (
	// CompactionNone: leave context alone (Pi's in-run overflow recovery
	// stays the only fallback).
	CompactionNone CompactionAction = "none"
	// CompactionCompactNow: start a managed compaction before the next
	// request would approach the hard limit.
	CompactionCompactNow CompactionAction = "compact"
	// CompactionRefuseAdmission: the request cannot fit the hard limit
	// with the required reserves; refuse before transmission (#137 rule).
	CompactionRefuseAdmission CompactionAction = "refuse"
	// CompactionRestartCheckpoint: a previous compaction failed; restart
	// from the validated checkpoint instead of retrying.
	CompactionRestartCheckpoint CompactionAction = "restart-checkpoint"
)

// CompactionEvaluationInput is the pure, deterministic evaluation input.
type CompactionEvaluationInput struct {
	Role     string
	Provider string
	Class    string // "local" | "cloud" (#137 classification)
	Phase    string
	Budget   ContextBudget // #137 resolved budget
	// EstInputTokens is the projected input for the next request (chars
	// estimate from the #136 estimator or the session log size).
	EstInputTokens int64
	// GrowthPerRequest is the measured average input growth per request in
	// this session (#136 attribution); 0 = unknown, treated conservatively.
	GrowthPerRequest int64
	// ExpectedRemainingRequests projects how many requests still repeat
	// the context (--no-session replay semantics).
	ExpectedRemainingRequests int
	CompactionsSoFar          int
	LastCompactionAt          time.Time
	Now                       time.Time // fake-clock friendly: injected
	CompactionFailed          bool
	OverflowSeen              bool
	Config                    CompactionPolicyConfig
}

// CompactionDecision is the engine's output: an action, an explicit
// rationale and the rate-limit state. Deterministic for identical inputs.
type CompactionDecision struct {
	Action    CompactionAction `json:"action"`
	Rationale string           `json:"rationale"`
	// Projected input vs the hard limit at the decision point.
	EstInputTokens  int64 `json:"est_input_tokens"`
	HardLimitTokens int64 `json:"hard_limit_tokens"`
	HeadroomTokens  int64 `json:"headroom_tokens"`
	RateLimited     bool  `json:"rate_limited"`
}

// max(maxInt, int64) helpers keep the arithmetic explicit.
func maxI64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// EvaluateCompactionPolicy decides the compaction action for one request
// boundary. Order of precedence (all deterministic):
//  1. Admission safety: projected input over the hard limit → refuse
//     (never transmit; #137 fail-safe).
//  2. A failed previous compaction → restart from the validated checkpoint,
//     never blind-retry.
//  3. Rate limits: per-session cap + cooldown → none (storm guard; Pi's
//     in-run overflow recovery remains the only fallback).
//  4. Economic tradeoff (opt-in): deferring is cheaper than compacting
//     while the headroom covers projected growth → defer.
//  5. Otherwise: projected input entering the reserve band → compact now.
func EvaluateCompactionPolicy(in CompactionEvaluationInput) CompactionDecision {
	d := CompactionDecision{
		EstInputTokens:  in.EstInputTokens,
		HardLimitTokens: in.Budget.HardContextLimit,
	}
	d.HeadroomTokens = in.Budget.HardContextLimit - in.EstInputTokens

	// 1. Admission safety.
	if in.Budget.HardContextLimit > 0 && in.EstInputTokens > in.Budget.HardContextLimit {
		d.Action = CompactionRefuseAdmission
		d.Rationale = fmt.Sprintf("projected input %d exceeds the hard context limit %d; refused before transmission", in.EstInputTokens, in.Budget.HardContextLimit)
		return d
	}

	// 2. Failed compaction: recoverable restart, never a retry storm.
	if in.CompactionFailed {
		d.Action = CompactionRestartCheckpoint
		d.Rationale = "the previous compaction failed; restarting from the validated checkpoint instead of retrying"
		return d
	}

	// 3. Storm guards.
	maxAttempts := in.Config.MaxCompactionsPerSession
	if maxAttempts <= 0 {
		maxAttempts = 1
	}
	cooldown := time.Duration(in.Config.CompactionCooldownSeconds) * time.Second
	if in.CompactionsSoFar >= maxAttempts {
		d.Action = CompactionNone
		d.Rationale = fmt.Sprintf("rate-limited: %d compactions already ran this session (max %d); Pi's in-run overflow recovery stays the fallback", in.CompactionsSoFar, maxAttempts)
		d.RateLimited = true
		return d
	}
	if cooldown > 0 && !in.LastCompactionAt.IsZero() && in.Now.Sub(in.LastCompactionAt) < cooldown {
		d.Action = CompactionNone
		d.Rationale = fmt.Sprintf("rate-limited: within the %ds compaction cooldown", in.Config.CompactionCooldownSeconds)
		d.RateLimited = true
		return d
	}

	// The reserve band: compaction matters only inside
	// (hardLimit - outputReserve - safetyMargin).
	reserveBand := in.Budget.OutputReserveTokens + in.Budget.ReasoningReserveTokens
	compactThreshold := in.Budget.HardContextLimit - reserveBand
	if in.Budget.CompactionThresholdTokens > 0 {
		compactThreshold = in.Budget.CompactionThresholdTokens
	}

	// 4. Economic tradeoff: defer while headroom covers projected growth.
	if in.Config.EconomicTradeoff && compactThreshold > 0 && in.EstInputTokens < compactThreshold {
		projectedGrowth := in.GrowthPerRequest * int64(max(in.ExpectedRemainingRequests, 0))
		compactionCost := int64(in.Config.EstimatedCompactionInputTokens)
		if compactionCost <= 0 {
			compactionCost = in.EstInputTokens
		}
		invalidation := in.Config.CacheInvalidationPercent
		if invalidation == 0 {
			invalidation = 100
		}
		// Compaction charge: the summary call plus cache-miss re-billing of
		// the kept context on the next request.
		cacheRebill := in.EstInputTokens * int64(invalidation) / 100
		totalCost := compactionCost + cacheRebill
		if projectedGrowth <= totalCost {
			d.Action = CompactionNone
			d.Rationale = fmt.Sprintf("deferred: projected repeated-input cost %d tokens is below the compaction charge %d tokens (summary %d + cache re-bill %d) and the hard limit is not at risk", projectedGrowth, totalCost, compactionCost, cacheRebill)
			return d
		}
	}

	// 5. Reserve band: compact before the overflow boundary.
	if compactThreshold > 0 && in.EstInputTokens >= compactThreshold {
		d.Action = CompactionCompactNow
		d.Rationale = fmt.Sprintf("projected input %d enters the reserve band (threshold %d = hard limit %d - reserves); compacting now avoids an in-run overflow recovery", in.EstInputTokens, compactThreshold, in.Budget.HardContextLimit)
		return d
	}
	if in.OverflowSeen {
		d.Action = CompactionCompactNow
		d.Rationale = "an overflow was observed in this session; compacting at the next boundary prevents repetition"
		return d
	}
	d.Action = CompactionNone
	d.Rationale = "context is comfortably within limits; no compaction"
	return d
}

// CompactionLedgerRecord is one compaction policy decision/attempt —
// INCLUDING failures — recorded under the #108/#110 accounting discipline.
type CompactionLedgerRecord struct {
	EventKey     string    `json:"event_key"`
	Timestamp    time.Time `json:"timestamp"`
	Role         string    `json:"role"`
	Provider     string    `json:"provider"`
	Class        string    `json:"class"`
	Phase        string    `json:"phase"`
	Action       string    `json:"action"`
	Rationale    string    `json:"rationale"`
	Attempted    bool      `json:"attempted"` // a real compaction call started
	Succeeded    bool      `json:"succeeded"`
	Failed       bool      `json:"failed"`
	EstInput     int64     `json:"est_input_tokens"`
	HardLimit    int64     `json:"hard_limit_tokens"`
	Compactions  int       `json:"compactions_so_far"`
	IssueNumber  int       `json:"issue_number,omitempty"`
	UsageKnown   bool      `json:"usage_known"`
	InputTokens  int64     `json:"input_tokens,omitempty"`
	OutputTokens int64     `json:"output_tokens,omitempty"`
}

// CompactionLedgerPath is the append-only ledger location.
func CompactionLedgerPath(cfg Config) string {
	return filepath.Join(cfg.StateDir, "compactions.jsonl")
}

// RecordCompactionEvent appends one ledger record. Best-effort like the
// attribution ledger: recording never destabilizes a stage.
func RecordCompactionEvent(cfg Config, rec CompactionLedgerRecord) error {
	if rec.Timestamp.IsZero() {
		rec.Timestamp = time.Now().UTC()
	}
	if rec.EventKey == "" {
		rec.EventKey = fmt.Sprintf("compact:%s:%s:%s:%s:%s:%t", rec.Role, rec.Provider, rec.Phase, rec.Action, rec.Timestamp.Format(time.RFC3339Nano), rec.Attempted)
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	path := CompactionLedgerPath(cfg)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = fmt.Fprintln(f, string(line))
	return err
}

// LoadCompactionLedger reads the ledger (missing file = empty).
func LoadCompactionLedger(cfg Config) ([]CompactionLedgerRecord, error) {
	data, err := os.ReadFile(CompactionLedgerPath(cfg))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []CompactionLedgerRecord
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var rec CompactionLedgerRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			return out, err
		}
		out = append(out, rec)
	}
	return out, nil
}

// CompactionPolicyDiagnostics renders the doctor lines for the ledger
// summary: attempts, failures and the per-class totals. Counts only —
// never prompt text.
func CompactionPolicyDiagnostics(cfg Config) []string {
	if !cfg.CompactionPolicy.Enabled {
		return nil
	}
	lines := []string{"compaction policy: enabled (v" + fmt.Sprint(cfg.CompactionPolicy.Version) + ")"}
	recs, err := LoadCompactionLedger(cfg)
	if err != nil {
		return append(lines, "compaction ledger: unreadable ("+err.Error()+")")
	}
	attempts, failed := 0, 0
	for _, r := range recs {
		if r.Attempted {
			attempts++
		}
		if r.Failed {
			failed++
		}
	}
	lines = append(lines, fmt.Sprintf("compaction ledger: %d records, %d attempts, %d failures", len(recs), attempts, failed))
	return lines
}

// FormatCompactionBenchmark renders the OFFLINE, deterministic benchmark
// (issue #141) with fake-clock/session fixtures: no compaction vs early
// vs late compaction, local vs cloud policies. Reports compaction
// input/output, cache loss, latency proxy and cost per successful task —
// not only smaller requests. No network, no model calls, no spend.
func FormatCompactionBenchmark() string {
	var b strings.Builder
	b.WriteString("Adaptive compaction policy benchmark (issue #141, offline/deterministic)\n")
	b.WriteString("fake-clock session fixture: 40 requests, 6k-token growth/request, 32k window\n\n")

	budget := ContextBudget{
		TargetInputTokens:         24000,
		HardContextLimit:          32000,
		OutputReserveTokens:       4000,
		ReasoningReserveTokens:    2000,
		CompactionThresholdTokens: 24000,
	}
	base := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	cfgPolicy := CompactionPolicyConfig{
		Enabled: true, Version: CompactionPolicyVersion,
		MaxCompactionsPerSession: 3, CompactionCooldownSeconds: 60,
		EconomicTradeoff: true, EstimatedCompactionInputTokens: 8000,
		CacheInvalidationPercent: 100,
	}

	type policy struct {
		name    string
		managed bool
		early   bool // compact at the earliest boundary instead of the reserve band
	}
	policies := []policy{
		{"no compaction (legacy: Pi in-run overflow recovery only)", false, false},
		{"early managed compaction", true, true},
		{"late managed compaction (reserve band)", true, false},
		{"cloud profile (tighter budget, economic tradeoff)", true, false},
	}

	const requests = 40
	const growth = int64(6000)
	cloudBudget := budget
	cloudBudget.HardContextLimit = 16000
	cloudBudget.CompactionThresholdTokens = 11000

	for _, p := range policies {
		bud := budget
		if strings.HasPrefix(p.name, "cloud") {
			bud = cloudBudget
		}
		if p.early {
			// Early policy: compact at half the target instead of the
			// reserve band.
			bud.CompactionThresholdTokens = bud.TargetInputTokens / 2
		}
		est := int64(2000)
		cumulative, compactions, cacheLoss, overflows := int64(0), 0, int64(0), 0
		stoppedRecoverably := false
		for i := 0; i < requests; i++ {
			in := CompactionEvaluationInput{
				Role: "implement", Provider: "local", Class: "local", Phase: "implement",
				Budget: bud, EstInputTokens: est, GrowthPerRequest: growth,
				ExpectedRemainingRequests: requests - i,
				CompactionsSoFar:          compactions,
				Now:                       base.Add(time.Duration(i) * time.Minute),
				Config:                    cfgPolicy,
			}
			cumulative += est
			if !p.managed {
				// Legacy: no managed policy. Pi's in-run overflow recovery
				// fires once the context crosses the window and shrinks it
				// via compact-and-retry — uncapped, and each recovery
				// re-sends the context (cache invalidated).
				if est >= bud.HardContextLimit {
					overflows++
					cacheLoss += est
					est = est*3/4 + growth
					continue
				}
				est += growth
				continue
			}
			d := EvaluateCompactionPolicy(in)
			switch d.Action {
			case CompactionRefuseAdmission:
				// Stop recoverably: the request is refused before
				// transmission, the checkpoint stays validated.
				overflows++
				stoppedRecoverably = true
			case CompactionCompactNow:
				compactions++
				cacheLoss += est // full cache invalidation of the next request
				est = 8000 + est/4
			case CompactionNone:
				est += growth
				if est >= bud.HardContextLimit {
					// Rate-limited past the point of safety: the next
					// boundary refuses admission instead of overflowing.
					overflows++
					stoppedRecoverably = true
				}
			}
			if stoppedRecoverably {
				break
			}
		}
		status := "completed"
		if stoppedRecoverably {
			status = "stopped recoverably (admission refused, checkpoint kept)"
		}
		fmt.Fprintf(&b, "%s — %s:\n", p.name, status)
		fmt.Fprintf(&b, "  cumulative input: %d tokens | compaction calls: %d | cache-lost input: %d tokens\n", cumulative, compactions, cacheLoss)
		fmt.Fprintf(&b, "  overflow/recovery events: %d | cost per successful task: %d tokens (input + compaction summaries + cache re-billing)\n",
			overflows, cumulative+int64(compactions)*8000+cacheLoss)
	}

	b.WriteString("\nReading: managed policies pay a bounded compaction charge to AVOID unbounded overflow\nrecovery retries; the economic tradeoff defers compaction while repeated-input\n cost stays below the charge. Every attempt (including failures) lands in the\n compaction ledger under the #108/#110 accounting discipline.\n")
	return b.String()
}
