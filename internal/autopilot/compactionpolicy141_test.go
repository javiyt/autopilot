// compactionpolicy141_test.go — offline tests for the issue #141 adaptive
// Pi context compaction policies: deterministic decisions, storm guards,
// economic tradeoff, ledger accounting (failures included) and benchmark
// stability. Fake clock and fixtures only — no model calls, no network.
package autopilot

import (
	"strings"
	"testing"
	"time"
)

func compactionTestBudget() ContextBudget {
	return ContextBudget{
		TargetInputTokens:         24000,
		HardContextLimit:          32000,
		OutputReserveTokens:       4000,
		ReasoningReserveTokens:    2000,
		CompactionThresholdTokens: 24000,
	}
}

func compactionTestConfig() CompactionPolicyConfig {
	return CompactionPolicyConfig{
		Enabled: true, Version: CompactionPolicyVersion,
		MaxCompactionsPerSession: 2, CompactionCooldownSeconds: 60,
		EconomicTradeoff: true, EstimatedCompactionInputTokens: 8000,
		CacheInvalidationPercent: 100,
	}
}

// TestCompactionDecisionMatrix: the engine's precedence — admission safety,
// failed-compaction restart, rate limits, economic deferral, reserve band.
func TestCompactionDecisionMatrix(t *testing.T) {
	base := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	in := CompactionEvaluationInput{
		Role: "implement", Provider: "cloud", Class: "cloud", Phase: "implement",
		Budget: compactionTestBudget(), EstInputTokens: 25000,
		GrowthPerRequest: 2000, ExpectedRemainingRequests: 5,
		Now: base, Config: compactionTestConfig(),
	}
	// Reserve band: compact now.
	d := EvaluateCompactionPolicy(in)
	if d.Action != CompactionCompactNow {
		t.Fatalf("want compact, got %s (%s)", d.Action, d.Rationale)
	}
	// Admission safety beats everything.
	in.EstInputTokens = 40000
	if d := EvaluateCompactionPolicy(in); d.Action != CompactionRefuseAdmission {
		t.Fatalf("want refuse, got %s", d.Action)
	}
	in.EstInputTokens = 25000
	// Failed compaction: recoverable restart, never blind retry.
	in.CompactionFailed = true
	if d := EvaluateCompactionPolicy(in); d.Action != CompactionRestartCheckpoint {
		t.Fatalf("want restart-checkpoint, got %s", d.Action)
	}
	in.CompactionFailed = false
	// Storm guard: per-session cap.
	in.CompactionsSoFar = 2
	d = EvaluateCompactionPolicy(in)
	if d.Action != CompactionNone || !d.RateLimited {
		t.Fatalf("want rate-limited none, got %s", d.Action)
	}
	// Storm guard: cooldown.
	in.CompactionsSoFar = 0
	in.LastCompactionAt = base.Add(-30 * time.Second)
	if d := EvaluateCompactionPolicy(in); d.Action != CompactionNone || !d.RateLimited {
		t.Fatalf("want cooldown none, got %s (%s)", d.Action, d.Rationale)
	}
	// Past cooldown: compact allowed again.
	in.LastCompactionAt = base.Add(-120 * time.Second)
	if d := EvaluateCompactionPolicy(in); d.Action != CompactionCompactNow {
		t.Fatalf("want compact after cooldown, got %s", d.Action)
	}
	// Economic deferral: below the band and repeated-input cost < charge.
	in.EstInputTokens = 10000
	in.GrowthPerRequest = 100
	in.ExpectedRemainingRequests = 2 // projected growth 200 << charge 18000
	d = EvaluateCompactionPolicy(in)
	if d.Action != CompactionNone || d.RateLimited {
		t.Fatalf("want deferred none, got %s (%s)", d.Action, d.Rationale)
	}
	// Economic tradeoff OFF: deferral never happens; band still governs.
	cfg := compactionTestConfig()
	cfg.EconomicTradeoff = false
	in.Config = cfg
	in.EstInputTokens = 10000
	if d := EvaluateCompactionPolicy(in); d.Action != CompactionNone {
		t.Fatalf("below band must stay none, got %s", d.Action)
	}
	// Overflow observed but below band: compact to prevent repetition.
	in.EstInputTokens = 23999
	in.OverflowSeen = true
	if d := EvaluateCompactionPolicy(in); d.Action != CompactionCompactNow {
		t.Fatalf("overflow observation must compact, got %s", d.Action)
	}
	// Comfortable context: none.
	in.OverflowSeen = false
	in.EstInputTokens = 5000
	if d := EvaluateCompactionPolicy(in); d.Action != CompactionNone || d.RateLimited {
		t.Fatalf("want plain none, got %s (%s)", d.Action, d.Rationale)
	}
	// Determinism: identical inputs, identical decisions.
	a := EvaluateCompactionPolicy(in)
	b := EvaluateCompactionPolicy(in)
	if a.Action != b.Action || a.Rationale != b.Rationale {
		t.Fatal("decisions not deterministic")
	}
}

// TestCompactionPolicyValidation: unsupported versions and nonsensical
// bounds rejected; disabled configs skip validation.
func TestCompactionPolicyValidation(t *testing.T) {
	cfg := testConfig(t.TempDir())
	cfg.CompactionPolicy = compactionTestConfig()
	if err := ValidateCompactionPolicy(cfg); err != nil {
		t.Fatal(err)
	}
	bad := cfg
	bad.CompactionPolicy.Version = 2
	if err := ValidateCompactionPolicy(bad); err == nil {
		t.Fatal("unsupported version must be rejected")
	}
	bad = cfg
	bad.CompactionPolicy.MaxCompactionsPerSession = -1
	if err := ValidateCompactionPolicy(bad); err == nil {
		t.Fatal("negative cap must be rejected")
	}
	bad = cfg
	bad.CompactionPolicy.CacheInvalidationPercent = 101
	if err := ValidateCompactionPolicy(bad); err == nil {
		t.Fatal("invalid cache percent must be rejected")
	}
	bad = cfg
	bad.CompactionPolicy = CompactionPolicyConfig{}
	if err := ValidateCompactionPolicy(bad); err != nil {
		t.Fatalf("legacy config must load: %v", err)
	}
}

// TestCompactionLedgerAccounting: every decision/attempt — including
// failures — lands in the ledger with explicit unknown-usage semantics;
// the ledger survives round-trips and doctor summarises counts only.
func TestCompactionLedgerAccounting(t *testing.T) {
	cfg := testConfig(t.TempDir())
	cfg.CompactionPolicy = compactionTestConfig()
	rec := CompactionLedgerRecord{
		Timestamp: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
		Role:      "implement", Provider: "cloud", Class: "cloud", Phase: "implement",
		Action: string(CompactionCompactNow), Attempted: true, Failed: true,
		EstInput: 25000, HardLimit: 32000, Compactions: 1, UsageKnown: false,
	}
	if err := RecordCompactionEvent(cfg, rec); err != nil {
		t.Fatal(err)
	}
	// A second record appends; none overwrites.
	rec2 := rec
	rec2.EventKey = "second"
	rec2.Succeeded = true
	rec2.Failed = false
	if err := RecordCompactionEvent(cfg, rec2); err != nil {
		t.Fatal(err)
	}
	recs, err := LoadCompactionLedger(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 2 {
		t.Fatalf("want 2 records, got %d", len(recs))
	}
	if recs[0].UsageKnown {
		t.Fatal("failed compaction must record EXPLICITLY unknown usage")
	}
	if recs[0].Failed != rec.Failed || recs[1].Succeeded != true {
		t.Fatal("ledger content mismatch")
	}
	// Doctor lines: counts only, never prompt text.
	lines := CompactionPolicyDiagnostics(cfg)
	if len(lines) != 2 {
		t.Fatalf("want 2 diagnostics lines, got %d", len(lines))
	}
	if lines[1] == "" || !containsSub(lines[1], "2 records") {
		t.Fatalf("diagnostics wrong: %q", lines[1])
	}
	// Disabled policy: no diagnostics at all.
	cfg.CompactionPolicy = CompactionPolicyConfig{}
	if lines := CompactionPolicyDiagnostics(cfg); lines != nil {
		t.Fatalf("disabled policy must be silent, got %v", lines)
	}
	// Missing ledger: empty, never an error.
	cfg2 := testConfig(t.TempDir())
	cfg2.CompactionPolicy = compactionTestConfig()
	recs, err = LoadCompactionLedger(cfg2)
	if err != nil || len(recs) != 0 {
		t.Fatalf("missing ledger must be empty: %v %d", err, len(recs))
	}
}

func containsSub(s, sub string) bool {
	return strings.Contains(s, sub)
}

// TestCompactionBenchmarkDeterministic: the fake-clock benchmark is stable
// and reports the cost-per-task comparison, cache loss and overflow events
// — not only smaller requests.
func TestCompactionBenchmarkDeterministic(t *testing.T) {
	a := FormatCompactionBenchmark()
	b := FormatCompactionBenchmark()
	if a != b {
		t.Fatal("benchmark not deterministic")
	}
	for _, want := range []string{"no compaction", "early managed", "late managed", "cloud profile", "cache-lost input", "cost per successful task", "stopped recoverably"} {
		if !containsSub(a, want) {
			t.Fatalf("benchmark missing %q", want)
		}
	}
}
