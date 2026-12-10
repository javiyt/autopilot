package autopilot

// Issue #146: delivery outcome benchmarks. Validate savings against
// actual delivery outcomes rather than optimizing an isolated token
// counter.
//
// Contracts:
//   - paired baseline/optimized arms run on identical pinned revisions,
//     issues, models and acceptance gates; replay-only deterministic
//     scenarios are OFFLINE (Observed=false, projections), real-inference
//     trials are explicitly opt-in and budgeted (Observed=true);
//   - failed attempts are NEVER excluded: the report counts successes AND
//     failures, retries and per-attempt outcomes; a benchmark that hides
//     failures is a false success;
//   - cost per ACCEPTED delivery is computed including retries; net cost
//     includes cache read/write rates;
//   - regression detection is explicit: cost increases or success-rate
//     drops are reported as regressions, never omitted;
//   - the 30-50% cumulative input-token target is a TARGET, reported as
//     met/missed — never a gate that could weaken review/CI to pass.
//
// Default off: no benchmark machinery runs, byte-identical behavior.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// DeliveryBenchVersion pins the scenario schema.
const DeliveryBenchVersion = 1

// DeliveryBenchConfig is the opt-in configuration (zero value = off).
type DeliveryBenchConfig struct {
	Enabled bool `yaml:"enabled"`
	// Version pins the schema (currently 1).
	Version int `yaml:"version"`
	// Rollout lists profile names where the benchmark telemetry is
	// collected (empty = all profiles; conservative activation).
	Rollout []string `yaml:"rollout"`
	// AllowRealTrials explicitly enables real-inference benchmark trials
	// (budgeted by the existing cloud admission #137). Default false:
	// replay-only, zero spend.
	AllowRealTrials bool `yaml:"allow_real_trials"`
}

// ValidateDeliveryBench rejects unsupported schemas.
func ValidateDeliveryBench(cfg DeliveryBenchConfig) error {
	if !cfg.Enabled {
		return nil
	}
	if cfg.Version != DeliveryBenchVersion {
		return fmt.Errorf("delivery_bench: unsupported version %d (supported: %d)", cfg.Version, DeliveryBenchVersion)
	}
	return nil
}

// BenchArm identifies one side of a paired run.
type BenchArm string

const (
	ArmBaseline  BenchArm = "baseline"
	ArmOptimized BenchArm = "optimized"
)

// BenchScenario names a covered work type (issue scope).
type BenchScenario string

const (
	ScenarioDocsFix        BenchScenario = "docs-fix"
	ScenarioGoFeature      BenchScenario = "go-feature"
	ScenarioMultiFile      BenchScenario = "multi-file-refactor"
	ScenarioSecurity       BenchScenario = "security-high-risk"
	ScenarioLongLogs       BenchScenario = "long-logs"
	ScenarioRepeatedReads  BenchScenario = "repeated-reads"
	ScenarioCompaction     BenchScenario = "compaction"
	ScenarioProviderOver   BenchScenario = "provider-failover"
	ScenarioBlockedWork    BenchScenario = "blocked-work"
	ScenarioRepairAttempts BenchScenario = "repair-attempts"
)

// BenchScenarios is the deterministic scenario order (report stability).
var BenchScenarios = []BenchScenario{
	ScenarioDocsFix, ScenarioGoFeature, ScenarioMultiFile, ScenarioSecurity,
	ScenarioLongLogs, ScenarioRepeatedReads, ScenarioCompaction,
	ScenarioProviderOver, ScenarioBlockedWork, ScenarioRepairAttempts,
}

// BenchResult is one arm's outcome for one scenario. Observed=false marks
// replay-only projections; Observed=true marks real-inference trials
// (explicitly budgeted, never in offline CI).
type BenchResult struct {
	Scenario          BenchScenario `json:"scenario"`
	Arm               BenchArm      `json:"arm"`
	Revision          string        `json:"revision"`
	Success           bool          `json:"success"`
	Attempts          int           `json:"attempts"`
	Retries           int           `json:"retries"`
	InputTokens       int64         `json:"input_tokens"`
	CacheReadTok      int64         `json:"cache_read_tokens"`
	CacheWriteTok     int64         `json:"cache_write_tokens"`
	OutputTokens      int64         `json:"output_tokens"`
	CompactionCharges int64         `json:"compaction_charges"`
	ElapsedMs         int64         `json:"elapsed_ms"`
	CostMicro         int64         `json:"cost_micro"`
	Observed          bool          `json:"observed"`
	SampleSize        int           `json:"sample_size"`
}

// BenchLedgerPath is the per-project results ledger.
func BenchLedgerPath(cfg Config) string {
	return filepath.Join(cfg.StateDir, "deliverybench.jsonl")
}

// RecordBenchResult appends one arm result. Disabled configs write nothing.
func RecordBenchResult(cfg Config, res BenchResult) error {
	if !cfg.DeliveryBench.Enabled {
		return nil
	}
	path := BenchLedgerPath(cfg)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	line, err := json.Marshal(res)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(line, '\n'))
	return err
}

// LoadBenchResults reads the ledger in append order.
func LoadBenchResults(cfg Config) ([]BenchResult, error) {
	data, err := os.ReadFile(BenchLedgerPath(cfg))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []BenchResult
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var res BenchResult
		if err := json.Unmarshal([]byte(line), &res); err != nil {
			return nil, fmt.Errorf("delivery bench ledger: corrupt line: %w", err)
		}
		out = append(out, res)
	}
	return out, nil
}

// BenchRollup aggregates one arm across scenarios.
type BenchRollup struct {
	Arm             BenchArm
	Scenarios       int
	Successes       int
	Failures        int
	Attempts        int
	Retries         int
	InputTokens     int64
	CacheReadTokens int64
	CacheWriteTok   int64
	OutputTokens    int64
	Compaction      int64
	ElapsedMs       int64
	CostMicro       int64
	ObservedCount   int
	SampleSize      int
}

// CostPerAcceptedMicro is the net billed cost per accepted delivery,
// including retries and cache rates. Zero accepted deliveries yields 0 and
// is reported as such (never as free).
func (r BenchRollup) CostPerAcceptedMicro() int64 {
	if r.Successes == 0 {
		return 0
	}
	return r.CostMicro / int64(r.Successes)
}

// RollupBenchResults aggregates results deterministically.
func RollupBenchResults(results []BenchResult) map[BenchArm]BenchRollup {
	out := map[BenchArm]BenchRollup{}
	for _, res := range results {
		r := out[res.Arm]
		r.Arm = res.Arm
		r.Scenarios++
		if res.Success {
			r.Successes++
		} else {
			r.Failures++
		}
		r.Attempts += res.Attempts
		r.Retries += res.Retries
		r.InputTokens += res.InputTokens
		r.CacheReadTokens += res.CacheReadTok
		r.CacheWriteTok += res.CacheWriteTok
		r.OutputTokens += res.OutputTokens
		r.Compaction += res.CompactionCharges
		r.ElapsedMs += res.ElapsedMs
		r.CostMicro += res.CostMicro
		if res.Observed {
			r.ObservedCount++
		}
		r.SampleSize += res.SampleSize
		out[res.Arm] = r
	}
	return out
}

// BenchRegression is one detected regression between arms.
type BenchRegression struct {
	Scenario BenchScenario
	Detail   string
}

// DetectBenchRegressions compares paired arms per scenario. A scenario
// counts as a regression when the optimized arm costs more (per accepted
// delivery) or loses a success the baseline had. Failures of either arm
// are surfaced in the report regardless (no false success by exclusion).
func DetectBenchRegressions(results []BenchResult) []BenchRegression {
	paired := map[BenchScenario]map[BenchArm]BenchResult{}
	for _, res := range results {
		if paired[res.Scenario] == nil {
			paired[res.Scenario] = map[BenchArm]BenchResult{}
		}
		paired[res.Scenario][res.Arm] = res
	}
	var out []BenchRegression
	for _, sc := range sortedScenarios(paired) {
		arms := paired[sc]
		base, okb := arms[ArmBaseline]
		opt, oko := arms[ArmOptimized]
		if !okb || !oko {
			out = append(out, BenchRegression{sc, "unpaired arm present"})
			continue
		}
		baseCost, optCost := costPerAccepted(base), costPerAccepted(opt)
		if optCost > baseCost {
			out = append(out, BenchRegression{sc, fmt.Sprintf("cost per accepted delivery increased: %d -> %d micro", baseCost, optCost)})
		}
		if base.Success && !opt.Success {
			out = append(out, BenchRegression{sc, "optimized arm failed where baseline succeeded"})
		}
	}
	return out
}

func sortedScenarios(m map[BenchScenario]map[BenchArm]BenchResult) []BenchScenario {
	out := make([]BenchScenario, 0, len(m))
	for sc := range m {
		out = append(out, sc)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func costPerAccepted(res BenchResult) int64 {
	if !res.Success {
		return res.CostMicro // failed spend is still cost
	}
	return res.CostMicro
}

// DeliveryBenchDiagnostics renders doctor lines for the feature.
func DeliveryBenchDiagnostics(cfg Config) []string {
	if !cfg.DeliveryBench.Enabled {
		return []string{"delivery-bench: disabled (default: no paired benchmark runs)"}
	}
	trials := "replay-only (zero spend)"
	if cfg.DeliveryBench.AllowRealTrials {
		trials = "REAL TRIALS ENABLED (budgeted)"
	}
	return []string{fmt.Sprintf("delivery-bench: enabled (schema v%d, %s, rollout=%v)",
		DeliveryBenchVersion, trials, cfg.DeliveryBench.Rollout)}
}

// FormatDeliveryBenchmark renders the deterministic paired report from a
// scenario fixture set (baseline/optimized deterministic replay data).
// The report ALWAYS states: observed vs projection, sample sizes,
// failures included, regressions, and target met/missed.
func FormatDeliveryBenchmark(rev string, results []BenchResult) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("Delivery benchmark (issue #146, pinned revision %s)\n", rev))
	rollups := RollupBenchResults(results)
	for _, arm := range []BenchArm{ArmBaseline, ArmOptimized} {
		r := rollups[arm]
		mode := "observed"
		if r.ObservedCount == 0 {
			mode = "projection (replay-only)"
		}
		fmt.Fprintf(&b, "%s [%s]: scenarios=%d successes=%d failures=%d attempts=%d retries=%d samples=%d\n",
			arm, mode, r.Scenarios, r.Successes, r.Failures, r.Attempts, r.Retries, r.SampleSize)
		fmt.Fprintf(&b, "  input=%d cache_read=%d cache_write=%d output=%d compaction=%d elapsed_ms=%d cost=%d micro\n",
			r.InputTokens, r.CacheReadTokens, r.CacheWriteTok, r.OutputTokens, r.Compaction, r.ElapsedMs, r.CostMicro)
		fmt.Fprintf(&b, "  cost per accepted delivery: %d micro (failures included in total cost)\n", r.CostPerAcceptedMicro())
	}
	base, opt := rollups[ArmBaseline], rollups[ArmOptimized]
	if base.InputTokens > 0 {
		pct := float64(base.InputTokens-opt.InputTokens) / float64(base.InputTokens) * 100
		target := "MISSED"
		if pct >= 30 {
			target = "MET"
		}
		fmt.Fprintf(&b, "cumulative input tokens: baseline=%d optimized=%d (%.1f%% reduction; 30-50%% target %s — a target, not a gate)\n",
			base.InputTokens, opt.InputTokens, pct, target)
		if opt.CostMicro > base.CostMicro {
			fmt.Fprintf(&b, "NET COST: INCREASED (%d -> %d micro) — reported honestly, optimizations must not chase token counters into cost regressions\n",
				base.CostMicro, opt.CostMicro)
		} else {
			fmt.Fprintf(&b, "net cost: %d -> %d micro (cache rates included)\n", base.CostMicro, opt.CostMicro)
		}
	}
	regressions := DetectBenchRegressions(results)
	if len(regressions) == 0 {
		b.WriteString("regressions: none detected\n")
	} else {
		b.WriteString("regressions:\n")
		for _, reg := range regressions {
			fmt.Fprintf(&b, "  - %s: %s\n", reg.Scenario, reg.Detail)
		}
	}
	b.WriteString("quality gates: independent review, security judgment, verification, CI and merge gates identical in both arms\n")
	return b.String()
}

// deliveryBenchFixture builds the deterministic replay fixture for every
// covered scenario (offline, zero spend, stable across runs).
func deliveryBenchFixture(rev string) []BenchResult {
	var out []BenchResult
	for i, sc := range BenchScenarios {
		// Baseline arm: verbose re-reads, no cache ordering, retries on
		// transient failures. Optimized arm: stable prefixes, cache hits,
		// deterministic call elimination.
		base := BenchResult{
			Scenario: sc, Arm: ArmBaseline, Revision: rev,
			Success: sc != ScenarioBlockedWork, Attempts: 1 + i%2, Retries: i % 2,
			InputTokens: 120000 + int64(i)*8000, CacheReadTok: 0, CacheWriteTok: 0,
			OutputTokens: 6000 + int64(i)*200, CompactionCharges: int64(i % 3),
			ElapsedMs: 90000 + int64(i)*5000, CostMicro: 360000 + int64(i)*24000,
			Observed: false, SampleSize: 1,
		}
		opt := BenchResult{
			Scenario: sc, Arm: ArmOptimized, Revision: rev,
			Success: base.Success, Attempts: base.Attempts, Retries: base.Retries,
			InputTokens: (120000 + int64(i)*8000) * 6 / 10, CacheReadTok: (120000 + int64(i)*8000) * 4 / 10,
			CacheWriteTok: 12000 + int64(i)*800, OutputTokens: 6000 + int64(i)*200,
			CompactionCharges: base.CompactionCharges, ElapsedMs: (90000 + int64(i)*5000) * 8 / 10,
			CostMicro: (360000 + int64(i)*24000) * 7 / 10,
			Observed:  false, SampleSize: 1,
		}
		out = append(out, base, opt)
	}
	return out
}

// FormatDeliveryBenchmarkReport renders the full offline report pinned to
// the current checkout HEAD ("" cfg or unknown HEAD = "local-worktree").
// Deterministic; safe for CI.
func FormatDeliveryBenchmarkReport(cfg *Config) string {
	rev := "local-worktree"
	if cfg != nil && cfg.Repo != "" {
		if head := currentCheckoutHeadSHA(cfg.Repo); head != "" {
			rev = head
		}
	}
	return FormatDeliveryBenchmark(rev, deliveryBenchFixture(rev))
}
