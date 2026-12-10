package autopilot

import (
	"os"
	"strings"
	"testing"
)

func TestDeliveryBenchValidationAndDiagnostics(t *testing.T) {
	if err := ValidateDeliveryBench(DeliveryBenchConfig{}); err != nil {
		t.Fatal(err)
	}
	if err := ValidateDeliveryBench(DeliveryBenchConfig{Enabled: true, Version: 7}); err == nil {
		t.Fatal("unsupported version must fail")
	}
	cfg := testConfig(t.TempDir())
	cfg.DeliveryBench = DeliveryBenchConfig{Enabled: true, Version: DeliveryBenchVersion}
	d := DeliveryBenchDiagnostics(cfg)
	if !strings.Contains(d[0], "replay-only") {
		t.Fatalf("default must be replay-only: %v", d)
	}
	cfg.DeliveryBench.AllowRealTrials = true
	if !strings.Contains(DeliveryBenchDiagnostics(cfg)[0], "REAL TRIALS") {
		t.Fatal("real trials must be loudly labeled")
	}
	if !strings.Contains(DeliveryBenchDiagnostics(testConfig(t.TempDir()))[0], "disabled") {
		t.Fatal("disabled diagnostics wrong")
	}
}

func TestDeliveryBenchLedgerRoundTrip(t *testing.T) {
	cfg := testConfig(t.TempDir())
	cfg.DeliveryBench = DeliveryBenchConfig{Enabled: true, Version: DeliveryBenchVersion}
	res := BenchResult{Scenario: ScenarioGoFeature, Arm: ArmOptimized, Revision: "abc",
		Success: true, Attempts: 2, Retries: 1, InputTokens: 1000, CacheReadTok: 400,
		Observed: false, SampleSize: 3}
	if err := RecordBenchResult(cfg, res); err != nil {
		t.Fatal(err)
	}
	out, err := LoadBenchResults(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 || out[0].Scenario != ScenarioGoFeature || out[0].SampleSize != 3 {
		t.Fatalf("round trip wrong: %+v", out)
	}
	// Disabled config writes nothing.
	off := testConfig(t.TempDir())
	if err := RecordBenchResult(off, res); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(BenchLedgerPath(off)); !os.IsNotExist(err) {
		t.Fatal("disabled config must not write the ledger")
	}
}

func TestDeliveryBenchRollupAndAcceptedCost(t *testing.T) {
	results := []BenchResult{
		{Scenario: ScenarioDocsFix, Arm: ArmBaseline, Success: true, CostMicro: 100},
		{Scenario: ScenarioDocsFix, Arm: ArmBaseline, Success: false, CostMicro: 50}, // failed spend counts
		{Scenario: ScenarioDocsFix, Arm: ArmOptimized, Success: true, CostMicro: 60},
	}
	roll := RollupBenchResults(results)
	base := roll[ArmBaseline]
	if base.Successes != 1 || base.Failures != 1 || base.CostMicro != 150 {
		t.Fatalf("baseline rollup wrong: %+v", base)
	}
	if base.CostPerAcceptedMicro() != 150 {
		t.Fatal("failed spend must be included in cost per accepted delivery")
	}
	zero := BenchRollup{Arm: ArmBaseline}
	if zero.CostPerAcceptedMicro() != 0 {
		t.Fatal("zero accepted deliveries must report 0, never free")
	}
}

func TestDeliveryBenchRegressions(t *testing.T) {
	// Cost regression: optimized costs more per accepted delivery.
	regressions := DetectBenchRegressions([]BenchResult{
		{Scenario: ScenarioGoFeature, Arm: ArmBaseline, Success: true, CostMicro: 100},
		{Scenario: ScenarioGoFeature, Arm: ArmOptimized, Success: true, CostMicro: 200},
	})
	if len(regressions) != 1 || !strings.Contains(regressions[0].Detail, "increased") {
		t.Fatalf("cost regression missed: %+v", regressions)
	}
	// Success regression: optimized fails where baseline succeeded.
	regressions = DetectBenchRegressions([]BenchResult{
		{Scenario: ScenarioSecurity, Arm: ArmBaseline, Success: true, CostMicro: 100},
		{Scenario: ScenarioSecurity, Arm: ArmOptimized, Success: false, CostMicro: 50},
	})
	found := false
	for _, r := range regressions {
		if strings.Contains(r.Detail, "failed where baseline succeeded") {
			found = true
		}
	}
	if !found {
		t.Fatalf("success regression missed: %+v", regressions)
	}
	// Unpaired arms are reported.
	if regs := DetectBenchRegressions([]BenchResult{
		{Scenario: ScenarioDocsFix, Arm: ArmBaseline, Success: true},
	}); len(regs) != 1 {
		t.Fatalf("unpaired detection wrong: %+v", regs)
	}
}

func TestDeliveryBenchReportHonesty(t *testing.T) {
	results := deliveryBenchFixture("rev-abc")
	report := FormatDeliveryBenchmark("rev-abc", results)
	// Failures are never excluded (blocked-work fails in both arms).
	if !strings.Contains(report, "failures=1") {
		t.Fatalf("report must include failures:\n%s", report)
	}
	if !strings.Contains(report, "projection (replay-only)") {
		t.Fatal("report must label projections explicitly")
	}
	if !strings.Contains(report, "30-50% target") {
		t.Fatal("report must frame the target as a target, not a gate")
	}
	if !strings.Contains(report, "gates identical in both arms") {
		t.Fatal("report must state gate equivalence")
	}
	if strings.Contains(report, "regressions: none detected") == false &&
		!strings.Contains(report, "regressions:") {
		t.Fatal("report must always show the regression section")
	}
	// Net cost decrease in the fixture: reported with cache rates.
	if !strings.Contains(report, "net cost:") && !strings.Contains(report, "NET COST: INCREASED") {
		t.Fatal("net cost line missing")
	}
}

func TestDeliveryBenchReportDeterministic(t *testing.T) {
	a := FormatDeliveryBenchmark("rev-1", deliveryBenchFixture("rev-1"))
	b := FormatDeliveryBenchmark("rev-1", deliveryBenchFixture("rev-1"))
	if a != b {
		t.Fatal("report must be deterministic")
	}
	cfg := testConfig(t.TempDir())
	r1 := FormatDeliveryBenchmarkReport(&cfg)
	r2 := FormatDeliveryBenchmarkReport(&cfg)
	if r1 != r2 {
		t.Fatal("full report must be deterministic")
	}
	if !strings.Contains(r1, "Delivery benchmark (issue #146") {
		t.Fatal("report header missing")
	}
}

func TestDeliveryBenchRolloutFlags(t *testing.T) {
	cfg := DeliveryBenchConfig{Enabled: true, Version: DeliveryBenchVersion, Rollout: []string{"investigate", "implement"}}
	if err := ValidateDeliveryBench(cfg); err != nil {
		t.Fatal(err)
	}
	// Rollout list is surfaced by diagnostics for conservative activation.
	full := testConfig(t.TempDir())
	full.DeliveryBench = cfg
	if !strings.Contains(DeliveryBenchDiagnostics(full)[0], "investigate") {
		t.Fatal("rollout profiles must be visible in diagnostics")
	}
}
