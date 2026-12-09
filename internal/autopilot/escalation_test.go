package autopilot

// Model escalation tests (issue #113): deterministic triggers, bounded
// attempts and incremental cost, infrastructure vs quality failures,
// allowlist and consent gates — all offline.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// escalationCfg builds a minimal legacy config with the implement role and
// the given escalation configuration.
func escalationCfg(t *testing.T, esc *ModelEscalation) Config {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := "repo: owner/repo\n" + strings.Replace(helperConfigBase(dir),
		"  implement:\n    provider: ollama\n    id: qwen2.5:7b\n    thinking: \"off\"",
		"  implement:\n    provider: ollama\n    id: qwen2.5:7b\n    thinking: \"off\"", 1)
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := ReadConfig(path)
	if err != nil {
		t.Fatalf("config must load: %v", err)
	}
	impl := cfg.Models["implement"]
	impl.Escalation = esc
	cfg.Models["implement"] = impl
	return cfg
}

// writeUsageRecordsForTest appends usage records to the state dir's usage
// log (one JSON record per line, the production format).
func writeUsageRecordsForTest(t *testing.T, cfg Config, records []UsageRecord) {
	t.Helper()
	f, err := os.OpenFile(UsageLogPath(cfg), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, r := range records {
		line, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(append(line, '\n')); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPlanEscalationRoutineWorkNeverEscalates(t *testing.T) {
	// AC-1: routine successful work never escalates — clean counters.
	cfg := escalationCfg(t, &ModelEscalation{Chain: []string{"qwen2.5:1.5b"}})
	s := State{Phase: "implement"}
	_, _, reason, ok := PlanEscalation(cfg, s, "implement", FailureExecution)
	if ok {
		t.Fatal("clean counters must never escalate")
	}
	if !strings.Contains(reason, "no escalation trigger") {
		t.Fatalf("reason must say why: %q", reason)
	}
	// One failure is below the default threshold (2).
	s.Attempts = map[string]int{"implement": 1}
	if _, _, _, ok := PlanEscalation(cfg, s, "implement", FailureExecution); ok {
		t.Fatal("a single failure must not escalate")
	}
}

func TestPlanEscalationDeterministicTriggers(t *testing.T) {
	cfg := escalationCfg(t, &ModelEscalation{Chain: []string{"qwen2.5:1.5b"}})
	// Repeated validated failures.
	s := State{Phase: "implement", Attempts: map[string]int{"implement": 2}}
	model, rec, reason, ok := PlanEscalation(cfg, s, "implement", FailureExecution)
	if !ok || model != "qwen2.5:1.5b" || rec.Attempts != 1 {
		t.Fatalf("repeated failures must trigger once: %v %v %q", ok, rec, reason)
	}
	if !strings.Contains(reason, "repeated validated failures") {
		t.Fatalf("reason must record the trigger: %q", reason)
	}
	// Exhausted context triggers after ONE episode.
	s2 := State{Phase: "implement", OOMCount: 1}
	model, _, reason, ok = PlanEscalation(cfg, s2, "implement", FailureOOM)
	if !ok || model != "qwen2.5:1.5b" {
		t.Fatalf("OOM must trigger: %v %q", ok, reason)
	}
	if !strings.Contains(reason, "exhausted context") {
		t.Fatalf("reason must record the trigger: %q", reason)
	}
	// Structured review rejection for the review role.
	cfg.Models["review"] = ModelProfile{Provider: "ollama", ID: "qwen2.5:1.5b",
		Escalation: &ModelEscalation{Chain: []string{"qwen2.5:7b"}}}
	s3 := State{Phase: "review", ReviewRounds: 2}
	if _, _, reason, ok := PlanEscalation(cfg, s3, "review", FailureExecution); !ok || !strings.Contains(reason, "review rejection") {
		t.Fatalf("review rejection must trigger: %v %q", ok, reason)
	}
}

func TestPlanEscalationInfrastructureNeverEscalates(t *testing.T) {
	cfg := escalationCfg(t, &ModelEscalation{Chain: []string{"qwen2.5:1.5b"}})
	// Even with tripped counters, an infrastructure failure never escalates.
	s := State{Phase: "implement", Attempts: map[string]int{"implement": 9}, OOMCount: 9}
	if _, _, reason, ok := PlanEscalation(cfg, s, "implement", FailureRemoteOutage); ok {
		t.Fatal("infrastructure failures must never escalate")
	} else if !strings.Contains(reason, "infrastructure") {
		t.Fatalf("reason must distinguish the class: %q", reason)
	}
}

func TestPlanEscalationBoundedAttempts(t *testing.T) {
	// AC-1/AC-2: configured repeated failures trigger AT MOST the allowed
	// attempts; exhaustion is reported, recovery stays resumable.
	cfg := escalationCfg(t, &ModelEscalation{Chain: []string{"qwen2.5:1.5b"}, MaxAttempts: 2})
	s := State{Phase: "implement", Attempts: map[string]int{"implement": 3}}
	// Attempt 1 and 2 allowed; the chain entry repeats (clamped).
	_, _, _, ok := PlanEscalation(cfg, s, "implement", FailureExecution)
	if !ok {
		t.Fatal("first escalation must be allowed")
	}
	s.Escalations = map[string]*EscalationRecord{"implement": {Attempts: 1, Model: "qwen2.5:1.5b"}}
	if _, _, _, ok := PlanEscalation(cfg, s, "implement", FailureExecution); !ok {
		t.Fatal("second escalation must be allowed (max_attempts=2)")
	}
	s.Escalations["implement"] = &EscalationRecord{Attempts: 2, Model: "qwen2.5:1.5b"}
	_, rec, reason, ok := PlanEscalation(cfg, s, "implement", FailureExecution)
	if ok {
		t.Fatal("escalation past max_attempts must be blocked")
	}
	if !strings.Contains(reason, "escalation attempts exhausted") {
		t.Fatalf("exhaustion must be reported distinctly: %q", reason)
	}
	if rec.Attempts != 2 {
		t.Fatalf("record must carry the exhausted count: %+v", rec)
	}
}

func TestPlanEscalationCostCap(t *testing.T) {
	cfg := escalationCfg(t, &ModelEscalation{Chain: []string{"qwen2.5:1.5b"}, MaxIncrementalUSD: 0.5})
	s := State{Phase: "implement", Attempts: map[string]int{"implement": 3},
		Escalations: map[string]*EscalationRecord{"implement": {Attempts: 1, IncrementalUSD: 0.5}}}
	_, _, reason, ok := PlanEscalation(cfg, s, "implement", FailureExecution)
	if ok || !strings.Contains(reason, "cap") {
		t.Fatalf("incremental spend at the cap must block: %v %q", ok, reason)
	}
}

func TestPlanEscalationDisabledAndUnauthorized(t *testing.T) {
	// Disabled: no chain configured.
	cfg := escalationCfg(t, nil)
	s := State{Phase: "implement", Attempts: map[string]int{"implement": 5}}
	if _, _, reason, ok := PlanEscalation(cfg, s, "implement", FailureExecution); ok || !strings.Contains(reason, "not configured") {
		t.Fatalf("escalation must be off by default: %v %q", ok, reason)
	}
	// Legacy allowlist gate: a model outside allowed_models is blocked.
	cfg2 := escalationCfg(t, &ModelEscalation{Chain: []string{"gpt-9-not-allowed"}})
	if _, _, reason, ok := PlanEscalation(cfg2, s, "implement", FailureExecution); ok || !strings.Contains(reason, "allowed_models") {
		t.Fatalf("unlisted model must be blocked: %v %q", ok, reason)
	}
	// Candidate mode with an unauthorized cloud candidate: blocked.
	cfg3 := mustRouterConfig(t)
	plan := cfg3.Models["plan"]
	plan.Candidates = []ModelCandidate{{Provider: "qwencloud", Model: "qwen3-coder"}}
	plan.Escalation = &ModelEscalation{Chain: []string{"qwen3-coder"}}
	cfg3.Models["plan"] = plan
	cfg3.CloudProviders = []string{"someone-else"} // project did NOT opt in
	s2 := State{Phase: "plan", Attempts: map[string]int{"plan": 5}}
	if _, _, reason, ok := PlanEscalation(cfg3, s2, "plan", FailureExecution); ok || !strings.Contains(reason, "not authorized") {
		t.Fatalf("unauthorized cloud escalation must be blocked: %v %q", ok, reason)
	}
	// Candidate mode: model outside the candidate list is blocked.
	cfg4 := mustRouterConfig(t)
	plan4 := cfg4.Models["plan"]
	plan4.Candidates = []ModelCandidate{{Provider: "mac-studio", Model: "qwen2.5:7b"}}
	plan4.Escalation = &ModelEscalation{Chain: []string{"some-model"}}
	cfg4.Models["plan"] = plan4
	if _, _, reason, ok := PlanEscalation(cfg4, s2, "plan", FailureExecution); ok || !strings.Contains(reason, "candidate list") {
		t.Fatalf("model outside candidates must be blocked: %v %q", ok, reason)
	}
}

func mustRouterConfig(t *testing.T) Config {
	t.Helper()
	cfg, _ := loadRouterConfig(t)
	return cfg
}

func TestEscalationValidation(t *testing.T) {
	cases := []struct {
		name string
		esc  *ModelEscalation
		want string
	}{
		{"empty chain", &ModelEscalation{Chain: nil}, "must not be empty"},
		{"empty entry", &ModelEscalation{Chain: []string{""}}, "non-empty"},
		{"negative attempts", &ModelEscalation{Chain: []string{"m"}, MaxAttempts: -1}, "max_attempts"},
		{"negative failures", &ModelEscalation{Chain: []string{"m"}, MinFailures: -2}, "min_failures"},
		{"negative cost", &ModelEscalation{Chain: []string{"m"}, MaxIncrementalUSD: -0.5}, "max_incremental_usd"},
		{"duplicate", &ModelEscalation{Chain: []string{"m", "m"}}, "duplicate"},
	}
	for _, c := range cases {
		err := validateEscalation(ModelProfile{Escalation: c.esc}, "models.plan")
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want %q", c.name, err, c.want)
		}
	}
	if err := validateEscalation(ModelProfile{}, "models.plan"); err != nil {
		t.Errorf("no escalation must validate: %v", err)
	}
	if err := validateEscalation(ModelProfile{Escalation: &ModelEscalation{Chain: []string{"a", "b"}}}, "models.plan"); err != nil {
		t.Errorf("valid escalation must pass: %v", err)
	}
}

func TestEscalationCostFromUsageLog(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{StateDir: dir}
	start := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	rec := UsageRecord{
		EventKey: "e1", Role: "implement", Provider: "ollama", Model: "big",
		Timestamp: start.Add(time.Minute), UsageKnown: true,
		Currency: "USD", EstimatedCostNanos: 3_000_000_000, // 3 USD
	}
	writeUsageRecordsForTest(t, cfg, []UsageRecord{
		rec,
		{EventKey: "e0", Role: "review", Timestamp: start.Add(time.Second), UsageKnown: true, Currency: "USD", EstimatedCostNanos: 9_000_000_000},
		{EventKey: "older", Role: "implement", Timestamp: start.Add(-time.Hour), UsageKnown: true, Currency: "USD", EstimatedCostNanos: 7_000_000_000},
	})
	got := usageCostSinceUSD(cfg, "implement", start)
	if got != 3.0 {
		t.Fatalf("expected 3.0 USD for the role since start, got %f", got)
	}
	_ = filepath.Join(dir, "usage.jsonl")
}

func TestEscalationExhaustionNotifierDedup(t *testing.T) {
	rec := EscalationRecord{Attempts: 2, ExhaustedNotified: true}
	if EscalationExhausted(rec, 2) {
		t.Fatal("already-notified exhaustion must not notify again")
	}
	rec.ExhaustedNotified = false
	if !EscalationExhausted(rec, 2) {
		t.Fatal("exhausted+unnotified must notify once")
	}
	rec.Attempts = 1
	if EscalationExhausted(rec, 2) {
		t.Fatal("below the bound must not notify")
	}
}
